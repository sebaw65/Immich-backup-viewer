// Backup Viewer for Immich shows an Immich backup (photo folders + database dump) in Immich's own
// interface, without a server. Photos and the dump are only ever opened for reading. The duplicates
// page can also read from a running Immich server and, over SSH, join identical files on it. The owner page
// moves photos from one account of that server to another. The copy page clones an Immich folder into places
// that the user chooses.
package main

import (
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	dataDirName   = "BackupViewer-data"
	preferredPort = 38217 // a fixed port keeps the interface settings that the browser stores per address
)

//go:embed all:web/dist
var webFS embed.FS

//go:embed LICENSE
var licenseText string

//go:embed start.html
var startPage string

var version = "dev"

type Config struct {
	Dump  string `json:"dump"`  // empty = look for the newest one
	Media string `json:"media"` // empty = look for it
	User  string `json:"user"`
}

type Server struct {
	exeDir, dataDir, token string
	web                    fs.FS
	view                   atomic.Pointer[View]
	unlockedUntil          atomic.Int64 // when the locked folder asks for its PIN again
	genSlots               chan struct{}
	genKeys                keyLock
	dup                    Duplicates
	clone                  Clone
	owner                  Owner

	mu       sync.Mutex
	cfg      Config
	state    string // "loading", "setup", "users", "ready"
	message  string
	dump     string
	media    string
	dumpSize int64
	read     atomic.Int64

	windows atomic.Int32 // open pages
	active  atomic.Int32 // requests in progress
	opened  atomic.Bool
}

// View is one loaded backup as seen by one user. A request keeps the view it started with, so
// loading another backup meanwhile cannot mix the two.
type View struct {
	*Server
	library *Library
	current *User // nil until a user is chosen
	paths   *Resolver
}

func (v *View) lib() *Library { return v.library }
func (v *View) user() *User   { return v.current }

// unlock opens the locked folder. As in Immich it closes again after 15 minutes without use.
func (s *Server) unlock()          { s.unlockedUntil.Store(time.Now().Add(15 * time.Minute).UnixMilli()) }
func (s *Server) lock()            { s.unlockedUntil.Store(0) }
func (s *Server) isUnlocked() bool { return time.Now().UnixMilli() < s.unlockedUntil.Load() }

// useLocked is isUnlocked for requests that really show the locked folder, which keep it open.
func (s *Server) useLocked() bool {
	until := s.unlockedUntil.Load()
	now := time.Now()
	if now.UnixMilli() >= until {
		return false
	}
	s.unlockedUntil.CompareAndSwap(until, now.Add(15*time.Minute).UnixMilli()) // unless it was locked meanwhile
	return true
}

func logf(f string, a ...any) { log.Printf(f, a...) }

func (s *Server) set(state, msg string) {
	s.mu.Lock()
	s.state, s.message = state, msg
	s.mu.Unlock()
	logf("state: %s %s", state, msg)
}

func (s *Server) configPath() string { return filepath.Join(s.dataDir, "config.json") }

func (s *Server) saveConfig() {
	s.mu.Lock()
	b, _ := json.MarshalIndent(s.cfg, "", "  ")
	s.mu.Unlock()
	if err := os.WriteFile(s.configPath(), b, 0o644); err != nil {
		logf("config not saved: %v", err)
	}
}

// abs reads paths from the config relative to the program, so they survive a changed drive letter.
func (s *Server) abs(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(s.exeDir, p)
}

func (s *Server) rel(p string) string {
	if r, err := filepath.Rel(s.exeDir, p); err == nil {
		return r
	}
	return p
}

func (s *Server) load() {
	s.read.Store(0)
	s.set("loading", "")
	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	dumps, medias := Discover(s.exeDir)
	if cfg.Dump != "" {
		dumps = []string{s.abs(cfg.Dump)}
	}
	if cfg.Media != "" {
		medias = []string{MediaRoot(s.abs(cfg.Media))}
	}
	var dump, media string
	if len(dumps) > 0 {
		dump = dumps[0]
	}
	if len(medias) > 0 {
		media = medias[0]
	}
	s.mu.Lock()
	s.dump, s.media, s.dumpSize = dump, media, 0
	s.mu.Unlock()
	if dump == "" {
		s.set("setup", "Nie znalazłem zrzutu bazy (.sql.gz) obok programu.")
		return
	}
	st, err := os.Stat(dump)
	if err != nil || st.IsDir() {
		s.set("setup", "Nie mogę otworzyć zrzutu bazy: "+dump)
		return
	}
	if media == "" {
		s.set("setup", "Nie znalazłem folderu ze zdjęciami (z podfolderami upload, library albo thumbs).")
		return
	}
	s.mu.Lock()
	s.dumpSize = st.Size()
	s.mu.Unlock()
	start := time.Now()
	l, err := OpenLibrary(dump, filepath.Join(s.dataDir, "index.bin"), &s.read)
	if err != nil {
		s.set("setup", err.Error())
		return
	}
	debug.FreeOSMemory() // the import leaves a lot behind
	// several folders can look right, so take the one that really holds the files from this dump
	paths, found := NewResolver(media, s.exeDir), -1
	for _, m := range medias {
		r := NewResolver(m, s.exeDir)
		if n := r.Sample(l); n > found {
			media, paths, found = m, r, n
		}
	}
	s.mu.Lock()
	s.media = media
	s.mu.Unlock()
	logf("library: %d assets, %d albums, %d people from %s in %s, files in %s, %d of the sample found", len(l.Assets), len(l.Albums), len(l.People), dump, time.Since(start), media, found)
	if found == 0 && len(l.Assets) > 0 {
		s.set("setup", "Zrzut jest dobry, ale w tym folderze nie ma żadnego ze sprawdzonych zdjęć. Wskaż folder, w którym leżą upload, library i thumbs.")
		return
	}
	u := l.userByID[cfg.User]
	if u == nil && len(l.Users) == 1 {
		u = l.Users[0]
	}
	s.lock()
	s.view.Store(&View{s, l, u, paths})
	if u == nil {
		s.set("users", "")
		return
	}
	s.set("ready", "")
}

func (s *Server) status(w http.ResponseWriter) {
	s.mu.Lock()
	m := M{"state": s.state, "message": s.message, "dump": s.dump, "media": s.media, "read": s.read.Load(), "size": s.dumpSize, "version": version}
	s.mu.Unlock()
	if v := s.view.Load(); v != nil {
		l := v.library
		count := map[string]int{}
		for _, a := range l.Assets {
			count[a.Owner]++
		}
		us := []M{}
		for _, u := range l.Users {
			us = append(us, M{"id": u.ID, "name": u.Name, "email": u.Email, "count": count[u.ID]})
		}
		m["users"], m["dumpName"], m["release"] = us, l.DumpName, l.Release
	}
	send(w, m)
}

// viewer handles the program's own pages and actions under /_viewer/
func (s *Server) viewer(w http.ResponseWriter, r *http.Request, action string) {
	if r.Method == http.MethodPost && r.Header.Get("X-Viewer") != "1" {
		fail(w, 403, "Nieprawidłowe zapytanie") // a header that other sites cannot add
		return
	}
	switch {
	case action == "status":
		s.status(w)
	case action == "alive":
		s.alive(w, r)
	case action == "alive.js":
		w.Header().Set("Content-Type", "text/javascript")
		w.Header().Set("Cache-Control", "no-store")
		io.WriteString(w, aliveJS)
	case action == "icon.svg":
		r.URL.Path = "/icon.svg"
		s.static(w, r)
	case action == "licenses":
		s.licenses(w)
	case action == "users":
		s.page(w)
	case action == "duplicates":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		io.WriteString(w, duplicatesPage)
	case strings.HasPrefix(action, "duplicates/"):
		s.duplicatesAPI(w, r, strings.TrimPrefix(action, "duplicates/"))
	case action == "owner":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		io.WriteString(w, ownerPage)
	case strings.HasPrefix(action, "owner/"):
		s.ownerAPI(w, r, strings.TrimPrefix(action, "owner/"))
	case action == "clone":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		io.WriteString(w, clonePage)
	case strings.HasPrefix(action, "clone/"):
		s.cloneAPI(w, r, strings.TrimPrefix(action, "clone/"))
	case action == "open" && r.Method == http.MethodPost:
		s.openWindow()
		w.WriteHeader(204)
	case action == "user" && r.Method == http.MethodPost:
		var d struct{ ID string }
		json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&d)
		s.mu.Lock()
		v := s.view.Load()
		if s.state == "loading" || v == nil || v.library.userByID[d.ID] == nil {
			s.mu.Unlock()
			fail(w, 409, "Nie ma takiego użytkownika")
			return
		}
		s.lock()
		s.view.Store(&View{s, v.library, v.library.userByID[d.ID], v.paths})
		s.cfg.User = d.ID
		s.state, s.message = "ready", ""
		s.mu.Unlock()
		s.saveConfig()
		w.WriteHeader(204)
	case action == "config" && r.Method == http.MethodPost:
		var d Config
		if json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&d) != nil {
			fail(w, 400, "Nieprawidłowe dane")
			return
		}
		clean := func(p string) string {
			if p = strings.Trim(strings.TrimSpace(p), `"`); p == "" {
				return ""
			}
			return s.rel(p)
		}
		s.mu.Lock()
		busy := s.state == "loading"
		if !busy {
			s.cfg.Dump, s.cfg.Media = clean(d.Dump), clean(d.Media)
			// what the program finds by itself is not pinned, so a newer dump is picked up next time
			dumps, medias := Discover(s.exeDir)
			if len(dumps) > 0 && s.abs(s.cfg.Dump) == dumps[0] {
				s.cfg.Dump = ""
			}
			if len(medias) > 0 && s.abs(s.cfg.Media) == medias[0] {
				s.cfg.Media = ""
			}
			s.state = "loading"
		}
		s.mu.Unlock()
		if !busy {
			s.saveConfig()
			go s.load()
		}
		w.WriteHeader(204)
	default:
		fail(w, 404, "Nie znaleziono")
	}
}

// alive stays open as long as a page is open; when the last one closes, the program ends.
func (s *Server) alive(w http.ResponseWriter, r *http.Request) {
	s.windows.Add(1)
	if !s.opened.Swap(true) {
		logf("window opened")
	}
	defer s.windows.Add(-1)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	fl, _ := w.(http.Flusher)
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		if _, err := io.WriteString(w, ": ok\n\n"); err != nil {
			return
		}
		if fl != nil {
			fl.Flush()
		}
		select {
		case <-r.Context().Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) waitForClose() error {
	idle, waited := 0, 0
	for range time.Tick(time.Second) {
		if !s.opened.Load() {
			// no window has come up, for example because the browser could not create its profile
			switch waited++; waited {
			case 60:
				logf("no window after 60 s, trying the default browser")
				if err := openDefault(windowURL); err != nil {
					logf("default browser: %v", err)
				}
			case 180:
				return errors.New("Okno przeglądarki się nie otworzyło. Sprawdź, czy na dysku jest wolne miejsce i czy działa Edge, Chrome albo inna przeglądarka.")
			}
		}
		// alive requests are active too, so only count what is on top of them
		if s.opened.Load() && s.windows.Load() == 0 && s.active.Load() == 0 {
			if idle++; idle >= 10 {
				return nil
			}
		} else {
			idle = 0
		}
	}
	return nil
}

func (s *Server) page(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	io.WriteString(w, startPage)
}

const repoURL = "https://github.com/sebaw65/Immich-backup-viewer"

// sourceURL points to the exact code this program was built from.
func sourceURL() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, x := range bi.Settings {
			if x.Key == "vcs.revision" {
				return repoURL + "/tree/" + x.Value
			}
		}
	}
	return repoURL
}

func (s *Server) licenses(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprintf(w, `Backup Viewer for Immich %s
Copyright (c) 2026 Sebastian Wierzbicki

Program jest wolnym oprogramowaniem na licencji GNU AGPL w wersji 3. Możesz go za darmo używać,
kopiować, zmieniać i rozpowszechniać, prywatnie i komercyjnie, na warunkach tej licencji.
Program nie ma ŻADNEJ GWARANCJI.

Kod źródłowy tej wersji: %s

Interfejs to zmieniona wersja interfejsu Immicha 4.0.1 (https://github.com/immich-app/immich, AGPL-3.0),
przerobiona w 2026 roku na tylko do odczytu. Zmiany są w pliku web/patch.mjs.
Projekt nie jest powiązany z zespołem Immicha ani z FUTO.

Niżej: pełny tekst licencji, potem licencje użytych bibliotek.

%s
`, version, sourceURL(), licenseText)
	if b, err := fs.ReadFile(s.web, "licenses.txt"); err == nil {
		w.Write(b)
	}
}

// One shared connection for all windows: browsers allow only six per address.
const aliveJS = `const s = new EventSource("/_viewer/alive"); onconnect = () => {};`

const aliveScript = `<script>try{new SharedWorker("/_viewer/alive.js")}catch{new EventSource("/_viewer/alive")}</script>`

func (s *Server) static(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	if name == "custom.css" {
		w.Header().Set("Content-Type", "text/css")
		return
	}
	if name != "" && name != "index.html" && fs.ValidPath(name) {
		for _, gz := range []bool{true, false} {
			n := name
			if gz {
				n += ".gz"
			}
			b, err := fs.ReadFile(s.web, n)
			if err != nil {
				continue
			}
			if gz {
				w.Header().Set("Content-Encoding", "gzip")
			}
			w.Header().Set("Content-Type", webType(name))
			if strings.HasPrefix(name, "_app/immutable/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			} else {
				w.Header().Set("Cache-Control", "no-cache")
			}
			w.Write(b)
			return
		}
		if strings.HasPrefix(name, "_app/") {
			http.NotFound(w, r)
			return
		}
	}
	b, err := fs.ReadFile(s.web, "index.html")
	if err != nil {
		http.Error(w, "Program zbudowano bez interfejsu (web/dist). Zobacz README.", 500)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "immich_is_authenticated", Value: "true", Path: "/", SameSite: http.SameSiteStrictMode})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	io.WriteString(w, strings.Replace(string(b), "</head>", aliveScript+"</head>", 1))
}

func webType(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json":
		return "application/json"
	case ".svg":
		return "image/svg+xml"
	case ".wasm":
		return "application/wasm"
	case ".woff2":
		return "font/woff2"
	case ".ttf":
		return "font/ttf"
	case ".ico":
		return "image/x-icon"
	case ".txt":
		return "text/plain; charset=utf-8"
	}
	return mimeOf(name)
}

const cookieName = "immich_viewer"

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if e := recover(); e != nil {
			if e == http.ErrAbortHandler {
				panic(e)
			}
			logf("panic %s: %v", r.URL.Path, e)
			fail(w, 500, "Błąd programu, szczegóły są w log.txt")
		}
	}()
	// Only this computer, and only the window that the program opened itself.
	host, _, _ := net.SplitHostPort(r.Host)
	if host != "127.0.0.1" && host != "localhost" {
		http.Error(w, "forbidden", 403)
		return
	}
	if r.URL.Path == "/_viewer/start" {
		if r.URL.Query().Get("key") != s.token {
			http.Error(w, "forbidden", 403)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: cookieName, Value: s.token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
		// a page instead of a redirect: a strict cookie set during the very first visit is then sent for sure
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Cache-Control", "no-store")
		io.WriteString(w, `<script>location.replace("/")</script>`)
		return
	}
	// Immich's own script files hold nothing private, and browsers fetch the service worker without the cookie.
	if r.URL.Path == "/service-worker.js" || strings.HasPrefix(r.URL.Path, "/_app/") {
		s.static(w, r)
		return
	}
	if c, err := r.Cookie(cookieName); (err != nil || c.Value != s.token) && r.Header.Get("X-Viewer-Key") != s.token {
		http.Error(w, "Otworz przegladarke backupu, uruchamiajac program.", 403)
		return
	}
	action, own := strings.CutPrefix(r.URL.Path, "/_viewer/")
	if !own {
		s.active.Add(1)
		defer s.active.Add(-1)
	}
	s.mu.Lock()
	ready := s.state == "ready"
	s.mu.Unlock()
	switch {
	case own:
		s.viewer(w, r, action)
	case !ready && strings.HasPrefix(r.URL.Path, "/api/"):
		fail(w, 503, "Backup jest jeszcze wczytywany")
	case !ready:
		s.page(w)
	case strings.HasPrefix(r.URL.Path, "/api/"):
		if v := s.view.Load(); v != nil && v.current != nil {
			(&View{s, v.library, v.current, v.paths}).api(w, r)
		} else {
			fail(w, 503, "Backup jest jeszcze wczytywany")
		}
	default:
		s.static(w, r)
	}
}

type running struct {
	URL, Key string
}

func (s *Server) runPath() string { return filepath.Join(s.dataDir, "running.json") }

// alreadyRunning asks an earlier copy of the program to show its window.
func (s *Server) alreadyRunning() bool {
	b, err := os.ReadFile(s.runPath())
	var r running
	if err != nil || json.Unmarshal(b, &r) != nil || !strings.HasPrefix(r.URL, "http://127.0.0.1:") {
		return false
	}
	req, err := http.NewRequest(http.MethodPost, r.URL+"/_viewer/open", nil)
	if err != nil {
		return false
	}
	req.Header.Set("X-Viewer-Key", r.Key)
	req.Header.Set("X-Viewer", "1")
	res, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		return false
	}
	res.Body.Close()
	return res.StatusCode == 204
}

var windowURL string

func (s *Server) openWindow() {
	if err := openBrowser(windowURL, filepath.Join(s.dataDir, "browser")); err != nil {
		logf("browser: %v", err)
		showError("Nie udało się otworzyć okna przeglądarki. Otwórz ręcznie adres:\n" + windowURL)
	}
}

func run() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	dir := flag.String("dir", filepath.Dir(exe), "folder, w którym program szuka backupu")
	noWindow := flag.Bool("no-window", false, "nie otwieraj okna, wypisz adres")
	flag.Parse()
	exeDir, err := filepath.Abs(*dir)
	if err != nil {
		return err
	}
	s := &Server{exeDir: exeDir, dataDir: filepath.Join(exeDir, dataDirName), state: "loading", genSlots: make(chan struct{}, 3)}
	if err := os.MkdirAll(s.dataDir, 0o755); err != nil {
		return fmt.Errorf("Program musi móc zapisywać w folderze %s, obok którego leży. Sprawdź, czy dysk nie jest tylko do odczytu.\n\n%w", exeDir, err)
	}
	if !*noWindow && s.alreadyRunning() {
		return nil
	}
	if f, err := os.Create(filepath.Join(s.dataDir, "log.txt")); err == nil {
		log.SetOutput(f)
		defer f.Close()
	}
	logf("Backup Viewer for Immich %s, folder %s", version, exeDir)
	if s.web, err = fs.Sub(webFS, "web/dist"); err != nil {
		return err
	}
	if b, err := os.ReadFile(s.configPath()); err == nil {
		if err := json.Unmarshal(b, &s.cfg); err != nil {
			logf("config ignored: %v", err)
		}
	}
	key := make([]byte, 24)
	if _, err := rand.Read(key); err != nil {
		return err
	}
	s.token = hex.EncodeToString(key)
	debug.SetGCPercent(50) // a large library stays in memory for the whole run; keep the garbage on top small

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", preferredPort))
	if err != nil {
		if ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			return err
		}
	}
	base := "http://" + ln.Addr().String()
	windowURL = base + "/_viewer/start?key=" + s.token
	b, _ := json.Marshal(running{base, s.token})
	os.WriteFile(s.runPath(), b, 0o600)
	defer os.Remove(s.runPath())

	done := make(chan error, 1)
	go func() { done <- (&http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}).Serve(ln) }()
	go s.load()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP) // also a closed terminal
	closed := make(chan error, 1)
	if *noWindow {
		fmt.Println(windowURL)
	} else {
		s.openWindow()
		go func() { closed <- s.waitForClose() }()
	}
	select {
	case err := <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-stop:
	case err := <-closed:
		logf("closing")
		return err
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		logf("fatal: %v", err)
		showError(err.Error())
		os.Exit(1)
	}
}
