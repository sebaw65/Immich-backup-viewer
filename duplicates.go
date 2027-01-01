package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The duplicates page looks for identical files that are stored once for each of several accounts,
// either on a running Immich server or in the open backup. The program itself changes nothing in
// either: it only writes a script, which the user runs on the server.

//go:embed duplicates.html
var duplicatesPage string

//go:embed link-duplicates.sh
var linkScript string

type account struct {
	ID, Name, Email string
	key             string
}

// Copy is one account's entry for a file.
type Copy struct {
	ID      string `json:"id"`
	Owner   string `json:"owner"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	Path    string `json:"path"`
	Taken   string `json:"taken"`
	Size    int64  `json:"size"`
	account *account
}

type Group struct {
	Checksum string `json:"checksum"`
	Copies   []Copy `json:"copies"`
	Decision string `json:"decision"` // "merge", "skip" or "" while undecided
}

// Duplicates is the state of the page. API keys stay in memory and are never written to the disk.
type Duplicates struct {
	mu        sync.Mutex
	loaded    bool
	url       string
	accounts  []*account
	decisions map[string]string // checksum -> decision
	source    string            // where the groups come from: "server", "backup" or ""
	groups    []*Group
	copies    map[string]Copy // asset id -> copy
	view      *View           // the backup that the groups come from
	running   bool
	checked   int
	message   string
	cancel    context.CancelFunc
}

// what is kept between runs
type savedDuplicates struct {
	URL       string            `json:"url"`
	Decisions map[string]string `json:"decisions"`
}

func (s *Server) duplicatesPath() string { return filepath.Join(s.dataDir, "duplicates.json") }

// lockDuplicates returns the state with its lock held.
func (s *Server) lockDuplicates() *Duplicates {
	d := &s.dup
	d.mu.Lock()
	if !d.loaded {
		d.loaded = true
		var f savedDuplicates
		if b, err := os.ReadFile(s.duplicatesPath()); err == nil {
			if err := json.Unmarshal(b, &f); err != nil {
				logf("duplicates.json ignored: %v", err)
			}
		}
		d.url, d.decisions = f.URL, f.Decisions
		if d.decisions == nil {
			d.decisions = map[string]string{}
		}
	}
	return d
}

func (s *Server) saveDuplicates(d *Duplicates) error {
	b, _ := json.MarshalIndent(savedDuplicates{d.url, d.decisions}, "", "  ")
	tmp := s.duplicatesPath() + ".tmp"
	err := os.WriteFile(tmp, b, 0o644)
	if err == nil {
		err = os.Rename(tmp, s.duplicatesPath())
	}
	if err != nil {
		logf("duplicates.json not saved: %v", err)
	}
	return err
}

// A redirect could carry the API key to another address, so none is followed.
var immichClient = &http.Client{
	Timeout:       2 * time.Minute,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// serverURL accepts what people copy from the address bar and returns scheme://host[:port][/path].
func serverURL(in string) (string, error) {
	in = strings.TrimSpace(in)
	if in != "" && !strings.Contains(in, "://") {
		in = "http://" + in
	}
	u, err := url.Parse(in)
	if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("Podaj adres serwera, na przykład http://192.168.1.10:2283")
	}
	p := strings.TrimRight(u.Path, "/")
	for _, page := range []string{"/api", "/photos", "/user-settings", "/auth/login"} {
		p = strings.TrimSuffix(p, page)
	}
	return u.Scheme + "://" + u.Host + p, nil
}

func immichRequest(ctx context.Context, base, key, method, path string, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+"/api/"+path, rd)
	if err != nil {
		return nil, errors.New("Nieprawidłowy adres serwera albo klucz API")
	}
	req.Header.Set("x-api-key", key)
	req.Header.Set("Accept", "application/json, image/*")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := immichClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		logf("immich: %v", err)
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return nil, errors.New("Serwer Immich nie odpowiedział na czas")
		}
		return nil, errors.New("Nie udało się połączyć z serwerem Immich. Sprawdź adres i port.")
	}
	if res.StatusCode/100 == 2 {
		return res, nil
	}
	text, _ := io.ReadAll(io.LimitReader(res.Body, 1000))
	res.Body.Close()
	logf("immich: %s %s: %d %s", method, path, res.StatusCode, text)
	switch res.StatusCode {
	case 301, 302, 303, 307, 308:
		return nil, fmt.Errorf("Serwer przekierowuje na inny adres (%s). Wpisz od razu ten docelowy.", res.Header.Get("Location"))
	case 401:
		return nil, errors.New("Serwer nie przyjął klucza API")
	case 403:
		return nil, errors.New("Klucz API nie ma potrzebnych uprawnień: user.read, asset.read, asset.view i album.read")
	case 404:
		return nil, errors.New("Pod tym adresem nie ma Immicha")
	}
	return nil, fmt.Errorf("Serwer Immich odpowiedział błędem %d", res.StatusCode)
}

func immichJSON(ctx context.Context, base, key, method, path string, body, out any) error {
	res, err := immichRequest(ctx, base, key, method, path, body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if err := json.NewDecoder(res.Body).Decode(out); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("Pod tym adresem odpowiada coś innego niż Immich")
	}
	return nil
}

type serverAsset struct {
	ID, OwnerID, Type, Checksum, OriginalPath, OriginalFileName, LocalDateTime string
	LibraryID                                                                  *string
	IsOffline, IsTrashed                                                       bool
	ExifInfo                                                                   struct{ FileSizeInByte int64 }
}

// serverPage reads one page of an account's photos. next is 0 after the last one.
func serverPage(ctx context.Context, base string, a *account, visibility string, page, size int) (items []serverAsset, next int, err error) {
	var r struct {
		Assets struct {
			Items    []serverAsset
			NextPage *string
		}
	}
	err = immichJSON(ctx, base, a.key, http.MethodPost, "search/metadata",
		M{"page": page, "size": size, "visibility": visibility, "withExif": true, "withStacked": true}, &r)
	if err == nil && r.Assets.NextPage != nil {
		next, _ = strconv.Atoi(*r.Assets.NextPage)
	}
	return r.Assets.Items, next, err
}

func serverCopies(ctx context.Context, base string, accounts []*account, progress func(int)) (map[string][]Copy, error) {
	found := map[string][]Copy{}
	seen := map[string]bool{}
	for _, a := range accounts {
		for _, visibility := range []string{"timeline", "archive"} { // the locked folder stays private
			for page := 1; page > 0; {
				items, next, err := serverPage(ctx, base, a, visibility, page, 1000)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", a.Name, err)
				}
				for _, x := range items {
					// the search also returns photos that partners share; external libraries are not Immich's files
					if x.OwnerID != a.ID || x.LibraryID != nil || x.IsOffline || x.IsTrashed || x.Checksum == "" || seen[x.ID] {
						continue
					}
					seen[x.ID] = true
					found[x.Checksum] = append(found[x.Checksum], Copy{x.ID, a.Name, x.OriginalFileName, x.Type, x.OriginalPath, x.LocalDateTime, x.ExifInfo.FileSizeInByte, a})
				}
				progress(len(items))
				if next <= page {
					break
				}
				page = next
			}
		}
	}
	return found, nil
}

func backupCopies(l *Library) map[string][]Copy {
	found := map[string][]Copy{}
	owners := map[string]*account{}
	for _, u := range l.Users {
		owners[u.ID] = &account{ID: u.ID, Name: u.Name, Email: u.Email}
	}
	for _, a := range l.Assets {
		o := owners[a.Owner]
		if o == nil || a.Deleted || a.Offline || a.Library != "" || a.Checksum == "" || a.Visibility != "timeline" && a.Visibility != "archive" {
			continue
		}
		found[a.Checksum] = append(found[a.Checksum], Copy{a.ID, o.Name, a.Name, a.Type, a.Path, iso(a.Local), a.Exif.Size, o})
	}
	return found
}

// acrossAccounts keeps the files that more than one account has, newest first.
func acrossAccounts(found map[string][]Copy) []*Group {
	groups := []*Group{}
	for sum, cs := range found {
		owners := map[string]bool{}
		for _, c := range cs {
			owners[c.account.ID] = true
		}
		if len(owners) < 2 {
			continue
		}
		sort.Slice(cs, func(i, j int) bool {
			if cs[i].Owner != cs[j].Owner {
				return cs[i].Owner < cs[j].Owner
			}
			return cs[i].ID < cs[j].ID
		})
		groups = append(groups, &Group{Checksum: sum, Copies: cs})
	}
	sort.Slice(groups, func(i, j int) bool {
		a, b := groups[i], groups[j]
		if a.Copies[0].Taken != b.Copies[0].Taken {
			return a.Copies[0].Taken > b.Copies[0].Taken
		}
		return a.Checksum < b.Checksum
	})
	return groups
}

func (s *Server) searchDuplicates(source string) error {
	d := s.lockDuplicates()
	defer d.mu.Unlock()
	var v *View
	if source == "backup" {
		if v = s.view.Load(); v == nil {
			return errors.New("Żaden backup nie jest otwarty")
		}
	} else if len(d.accounts) < 2 {
		return errors.New("Dodaj co najmniej dwa konta")
	}
	if d.cancel != nil {
		d.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.cancel = cancel
	d.source, d.view, d.groups, d.copies, d.running, d.checked, d.message = source, v, nil, nil, true, 0, ""
	base, accounts := d.url, append([]*account(nil), d.accounts...)
	go func() {
		defer cancel()
		var found map[string][]Copy
		var err error
		if v != nil {
			found = backupCopies(v.library)
		} else {
			found, err = serverCopies(ctx, base, accounts, func(n int) {
				d.mu.Lock()
				if ctx.Err() == nil {
					d.checked += n
				}
				d.mu.Unlock()
			})
		}
		groups := acrossAccounts(found)
		d.mu.Lock()
		defer d.mu.Unlock()
		if ctx.Err() != nil {
			return // another search has started
		}
		d.running = false
		if err != nil {
			d.message = err.Error()
			return
		}
		d.groups, d.copies = groups, map[string]Copy{}
		for _, g := range groups {
			g.Decision = d.decisions[g.Checksum]
			for _, c := range g.Copies {
				d.copies[c.ID] = c
			}
		}
		logf("duplicates: %d groups from the %s", len(groups), source)
	}()
	return nil
}

// stop forgets the results, which may belong to an account that is no longer there.
func (d *Duplicates) stop() {
	if d.cancel != nil {
		d.cancel()
	}
	d.source, d.view, d.groups, d.copies, d.running, d.message = "", nil, nil, nil, false, ""
}

func (s *Server) addAccount(ctx context.Context, address, key string) error {
	base, err := serverURL(address)
	if err != nil {
		return err
	}
	if key = strings.TrimSpace(key); key == "" {
		return errors.New("Wklej klucz API")
	}
	var me struct{ ID, Name, Email string }
	if err := immichJSON(ctx, base, key, http.MethodGet, "users/me", nil, &me); err != nil {
		return err
	}
	if me.ID == "" {
		return errors.New("Pod tym adresem odpowiada coś innego niż Immich")
	}
	a := &account{me.ID, me.Name, me.Email, key}
	if a.Name == "" {
		a.Name = a.Email
	}
	if _, _, err := serverPage(ctx, base, a, "timeline", 1, 1); err != nil {
		return err
	}
	d := s.lockDuplicates()
	defer d.mu.Unlock()
	if d.url != base {
		d.stop()
		d.url, d.accounts = base, nil // keys belong to one server
	}
	for i, x := range d.accounts {
		if x.ID == a.ID {
			d.accounts[i] = a // a new key for the same account
			return nil
		}
	}
	d.accounts = append(d.accounts, a)
	s.saveDuplicates(d)
	return nil
}

func (d *Duplicates) state() M {
	accounts := []M{}
	for _, a := range d.accounts {
		accounts = append(accounts, M{"id": a.ID, "name": a.Name, "email": a.Email})
	}
	return M{"url": d.url, "accounts": accounts, "source": d.source, "running": d.running, "checked": d.checked, "message": d.message, "found": d.groups != nil}
}

// albums names the albums that hold a copy.
func (d *Duplicates) albums(ctx context.Context, base string, v *View, c Copy) ([]string, error) {
	names := []string{}
	if v != nil {
		for _, al := range v.library.Albums {
			for _, id := range al.Assets {
				if id == c.ID {
					names = append(names, al.Name)
					break
				}
			}
		}
		return names, nil
	}
	var as []struct{ AlbumName string }
	err := immichJSON(ctx, base, c.account.key, http.MethodGet, "albums?assetId="+url.QueryEscape(c.ID), nil, &as)
	for _, a := range as {
		names = append(names, a.AlbumName)
	}
	return names, err
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// script returns the shell script that joins the groups marked "merge", and how many copies it is about.
func script(groups []*Group) (string, int) {
	var b strings.Builder
	n := 0
	for _, g := range groups {
		if g.Decision != "merge" {
			continue
		}
		for _, c := range g.Copies[1:] {
			if kept := g.Copies[0].Path; fullPath(kept) && fullPath(c.Path) {
				fmt.Fprintf(&b, "pair %s %s\n", shellQuote(kept), shellQuote(c.Path))
			} else {
				fmt.Fprintf(&b, "problem 'nieznany folder pliku' %s\n", shellQuote(c.Path))
			}
			n++
		}
	}
	// git on Windows may have changed the line ends, which sh does not accept
	text := strings.ReplaceAll(linkScript, "\r\n", "\n")
	return strings.Replace(text, "#PAIRS#\n", b.String(), 1), n
}

// fullPath is false for paths that depend on the server's working folder, as in old Immich versions.
func fullPath(p string) bool {
	return strings.HasPrefix(p, "/") && !strings.Contains(p+"/", "/../")
}

// duplicatesAPI answers the page under /_viewer/duplicates/
func (s *Server) duplicatesAPI(w http.ResponseWriter, r *http.Request, action string) {
	w.Header().Set("Cache-Control", "no-store")
	var in struct {
		URL, Key, ID, Source, Decision string
		Checksums                      []string
	}
	if r.Method == http.MethodPost {
		if json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&in) != nil {
			fail(w, 400, "Nieprawidłowe dane")
			return
		}
	}
	post := r.Method == http.MethodPost
	switch {
	case action == "state":
		d := s.lockDuplicates()
		defer d.mu.Unlock()
		m := d.state()
		m["backup"] = s.view.Load() != nil
		send(w, m)
	case action == "groups":
		d := s.lockDuplicates()
		defer d.mu.Unlock()
		groups := d.groups
		if groups == nil {
			groups = []*Group{}
		}
		send(w, groups)
	case action == "account" && post:
		if err := s.addAccount(r.Context(), in.URL, in.Key); err != nil {
			fail(w, 400, err.Error())
			return
		}
		w.WriteHeader(204)
	case action == "remove" && post:
		d := s.lockDuplicates()
		defer d.mu.Unlock()
		for i, a := range d.accounts {
			if a.ID == in.ID {
				d.accounts = append(d.accounts[:i:i], d.accounts[i+1:]...)
				if d.source == "server" {
					d.stop()
				}
				break
			}
		}
		w.WriteHeader(204)
	case action == "search" && post:
		if err := s.searchDuplicates(in.Source); err != nil {
			fail(w, 400, err.Error())
			return
		}
		w.WriteHeader(204)
	case action == "decide" && post:
		if in.Decision != "merge" && in.Decision != "skip" && in.Decision != "" {
			fail(w, 400, "Nieprawidłowe dane")
			return
		}
		d := s.lockDuplicates()
		defer d.mu.Unlock()
		known := map[string]*Group{}
		for _, g := range d.groups {
			known[g.Checksum] = g
		}
		for _, sum := range in.Checksums {
			if g := known[sum]; g != nil {
				g.Decision = in.Decision
				if d.decisions[sum] = in.Decision; in.Decision == "" {
					delete(d.decisions, sum)
				}
			}
		}
		if s.saveDuplicates(d) != nil {
			fail(w, 500, "Nie udało się zapisać decyzji. Sprawdź miejsce na dysku.")
			return
		}
		w.WriteHeader(204)
	case action == "albums" || action == "thumbnail":
		d := s.lockDuplicates()
		c, ok := d.copies[r.URL.Query().Get("id")]
		base, v := d.url, d.view
		d.mu.Unlock()
		if !ok {
			fail(w, 404, "Nie znaleziono")
			return
		}
		if action == "albums" {
			names, err := d.albums(r.Context(), base, v, c)
			if err != nil {
				fail(w, 502, err.Error())
				return
			}
			send(w, names)
			return
		}
		w.Header().Set("Cache-Control", "private, max-age=3600")
		if v != nil {
			v.thumbnail(w, r, v.library.byID[c.ID])
			return
		}
		size := "thumbnail"
		if r.URL.Query().Get("size") == "preview" {
			size = "preview"
		}
		res, err := immichRequest(r.Context(), base, c.account.key, http.MethodGet, "assets/"+url.PathEscape(c.ID)+"/thumbnail?size="+size, nil)
		if err != nil {
			fail(w, 502, err.Error())
			return
		}
		defer res.Body.Close()
		ct := res.Header.Get("Content-Type")
		if !strings.HasPrefix(ct, "image/") || strings.HasPrefix(ct, "image/svg") {
			fail(w, 502, "Serwer nie zwrócił obrazu")
			return
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		io.Copy(w, res.Body)
	case action == "script":
		d := s.lockDuplicates()
		text, n := script(d.groups)
		d.mu.Unlock()
		if n == 0 {
			fail(w, 409, "Żadna para nie jest oznaczona do połączenia")
			return
		}
		w.Header().Set("Content-Type", "application/x-sh")
		w.Header().Set("Content-Disposition", `attachment; filename="polacz-duplikaty.sh"`)
		io.WriteString(w, text)
	default:
		fail(w, 404, "Nie znaleziono")
	}
}
