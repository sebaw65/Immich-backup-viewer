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
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// The duplicates page looks for identical files that are stored once for each of several accounts,
// either on a running Immich server or in the open backup. The backup is never changed. On the
// server, a shell script joins the chosen files; the user runs it, or the program does over SSH.

//go:embed duplicates.html
var duplicatesPage string

//go:embed link-duplicates.sh
var linkScript string

type account struct {
	ID, Name, Email string
	key             string
	sealed          []byte // the encrypted key, once it has been saved
}

// savedAccount is an account whose API key the user wants to keep, encrypted with the help of the system.
type savedAccount struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
	Key   []byte `json:"encryptedKey"`
}

// replaced in tests, which cannot count on a password store
var seal, unseal = sealBytes, unsealBytes

var errNoStore = errors.New("password store not available")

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
	Joined   bool   `json:"joined"`   // all copies lead to the same data already
}

// Pair holds the paths of two identical files on the server.
type Pair struct {
	Kept string `json:"kept"`
	Copy string `json:"copy"`
	Done bool   `json:"done"` // false when the connection broke before the result was known
}

// Duplicates is the state of the page. API keys are written to the disk only when the user
// asks for that, and only encrypted. The SSH password never is.
type Duplicates struct {
	mu        sync.Mutex
	loaded    bool
	url       string
	accounts  []*account
	remember  bool              // keep the API keys
	unread    []savedAccount    // saved by another user or computer, or the password store is locked
	decisions map[string]string // checksum -> decision
	source    string            // where the groups come from: "server", "backup" or ""
	groups    []*Group
	copies    map[string]Copy // asset id -> copy
	view      *View           // the backup that the groups come from
	running   bool
	checked   int
	message   string
	cancel    context.CancelFunc

	sshAddr, sshUser string
	login            *sshLogin         // nil while not connected
	hostKeys         map[string]string // SSH address -> key that the user has accepted
	joined           map[string][]Pair // SSH address -> what the program joined there
	place            *place            // where the script runs, nil until it is known
	places           []place           // more than one while the user has to choose
	job              *job
	reviewed         string // the pairs that the last check has looked at; only these can be joined
}

// job is the script at work on the server, or the result of its last run.
type job struct {
	Mode    string         `json:"mode"` // "check", "link" or "undo"
	Running bool           `json:"running"`
	Total   int            `json:"total"`
	Done    int            `json:"done"`
	Counts  map[string]int `json:"counts"`
	Bytes   int64          `json:"bytes"`
	Notes   []string       `json:"notes"`
	Message string         `json:"message"`
}

// what is kept between runs
type savedDuplicates struct {
	URL       string            `json:"url"`
	Decisions map[string]string `json:"decisions"`
	Remember  bool              `json:"rememberKeys,omitempty"`
	Accounts  []savedAccount    `json:"accounts,omitempty"`
	SSH       string            `json:"ssh,omitempty"`
	SSHUser   string            `json:"sshUser,omitempty"`
	HostKeys  map[string]string `json:"hostKeys,omitempty"`
	Joined    map[string][]Pair `json:"joined,omitempty"`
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
		d.remember = f.Remember
		var err error
		for _, a := range f.Accounts {
			var key []byte
			if !errors.Is(err, errNoStore) { // otherwise a locked store would ask once per account
				key, err = unseal(a.Key)
			}
			if err != nil {
				logf("saved key of account %s not readable: %v", a.ID, err)
				d.unread = append(d.unread, a)
				continue
			}
			d.accounts = append(d.accounts, &account{a.ID, a.Name, a.Email, string(key), a.Key})
		}
		d.sshAddr, d.sshUser, d.hostKeys, d.joined = f.SSH, f.SSHUser, f.HostKeys, f.Joined
		if d.decisions == nil {
			d.decisions = map[string]string{}
		}
		if d.hostKeys == nil {
			d.hostKeys = map[string]string{}
		}
		if d.joined == nil {
			d.joined = map[string][]Pair{}
		}
	}
	return d
}

func (s *Server) saveDuplicates(d *Duplicates) error {
	var unsaved error // the rest is saved even when a key cannot be encrypted
	var accounts []savedAccount
	if d.remember {
		for _, a := range d.accounts {
			if a.sealed == nil {
				if unsaved != nil {
					continue
				}
				var err error
				if a.sealed, err = seal([]byte(a.key)); err != nil {
					logf("key not encrypted, so not saved: %v", err)
					a.sealed, unsaved = nil, err
					continue
				}
			}
			accounts = append(accounts, savedAccount{a.ID, a.Name, a.Email, a.sealed})
		}
		accounts = append(accounts, d.unread...)
	}
	b, _ := json.MarshalIndent(savedDuplicates{d.url, d.decisions, d.remember, accounts, d.sshAddr, d.sshUser, d.hostKeys, d.joined}, "", "  ")
	tmp := s.duplicatesPath() + ".tmp"
	err := os.WriteFile(tmp, b, 0o600)
	if err == nil {
		err = os.Rename(tmp, s.duplicatesPath())
	}
	if err != nil {
		logf("duplicates.json not saved: %v", err)
		return err
	}
	return unsaved
}

// A redirect could carry the API key to another address, so none is followed.
var immichClient = &http.Client{
	Timeout:       2 * time.Minute,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func noStoreText() string {
	if runtime.GOOS == "darwin" {
		return "Klucze nie zostały zapisane, bo Pęk kluczy na to nie pozwolił. Odblokuj go i spróbuj jeszcze raz."
	}
	return "Klucze nie zostały zapisane, bo program nie mógł użyć portfela haseł. Odblokuj go albo zainstaluj, na przykład GNOME Keyring lub KWallet, i spróbuj jeszcze raz."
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
	return immichDo(immichClient, req)
}

// immichError is an answer from Immich that refuses a request. Other errors mean that there was no answer.
type immichError struct {
	code   int
	text   string
	detail string // Immich's own words, in English
}

func (e immichError) Error() string { return e.text }

func immichDo(client *http.Client, req *http.Request) (*http.Response, error) {
	res, err := client.Do(req)
	if err != nil {
		if ctx := req.Context(); ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, errDamaged) {
			return nil, errDamaged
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
	logf("immich: %s %s: %d %s", req.Method, req.URL.Path, res.StatusCode, text)
	var said struct{ Message any } // a text or a list of texts
	json.Unmarshal(text, &said)
	refuse := func(format string, args ...any) (*http.Response, error) {
		e := immichError{code: res.StatusCode, text: fmt.Sprintf(format, args...)}
		if said.Message != nil {
			e.detail = fmt.Sprint(said.Message)
		}
		return nil, e
	}
	if bytes.Contains(text, []byte("Quota has been exceeded")) {
		return nil, immichError{code: http.StatusInsufficientStorage, text: "Konto, które ma dostać zdjęcia, nie ma już miejsca w swoim limicie (quota)"}
	}
	switch res.StatusCode {
	case 301, 302, 303, 307, 308:
		return refuse("Serwer przekierowuje na inny adres (%s). Wpisz od razu ten docelowy.", res.Header.Get("Location"))
	case 401:
		return refuse("Serwer nie przyjął klucza API")
	case 403:
		if m := missingPermission.FindSubmatch(text); m != nil {
			return refuse("Klucz API nie ma uprawnienia %s", m[1])
		}
		return refuse("Klucz API nie ma potrzebnych uprawnień: user.read, asset.read, asset.view i album.read")
	case 404:
		return refuse("Pod tym adresem nie ma Immicha")
	case 413:
		return refuse("Plik jest za duży dla serwera pośredniczącego (proxy) przed Immichem. Podaj adres, który prowadzi prosto do Immicha.")
	}
	return refuse("Serwer Immich odpowiedział błędem %d", res.StatusCode)
}

var missingPermission = regexp.MustCompile(`Missing required permission: ([A-Za-z.]+)`)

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
	return searchPage(ctx, base, a, M{"page": page, "size": size, "visibility": visibility, "withExif": true, "withStacked": true})
}

func searchPage(ctx context.Context, base string, a *account, query M) (items []serverAsset, next int, err error) {
	var r struct {
		Assets struct {
			Items    []serverAsset
			NextPage *string
		}
	}
	err = immichJSON(ctx, base, a.key, http.MethodPost, "search/metadata", query, &r)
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
		d.markJoined()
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
	a := &account{me.ID, me.Name, me.Email, key, nil}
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
		d.forgetServer()
		d.url, d.accounts, d.unread = base, nil, nil // keys belong to one server
	}
	d.unread = slices.DeleteFunc(d.unread, func(x savedAccount) bool { return x.ID == a.ID })
	if i := slices.IndexFunc(d.accounts, func(x *account) bool { return x.ID == a.ID }); i >= 0 {
		d.accounts[i] = a // a new key for the same account
	} else {
		d.accounts = append(d.accounts, a)
	}
	if s.saveDuplicates(d) != nil && d.remember {
		return errors.New("Konto jest dodane, ale nie udało się zapisać klucza na dysku")
	}
	return nil
}

func (d *Duplicates) state() M {
	accounts := []M{}
	for _, a := range d.accounts {
		accounts = append(accounts, M{"id": a.ID, "name": a.Name, "email": a.Email})
	}
	where, places := "", []string{}
	if d.place != nil {
		where = d.place.Label()
	}
	for _, p := range d.places {
		places = append(places, p.Label())
	}
	return M{"system": runtime.GOOS, "remember": d.remember, "unread": len(d.unread), "place": where, "places": places, "ssh": M{"address": d.sshAddr, "user": d.sshUser, "connected": d.login != nil, "joined": len(d.joined[d.sshAddr])},
		"job": d.job, "reviewed": d.reviewed != "" && d.reviewed == pairLines(mergePairs(d.groups)),
		"url": d.url, "accounts": accounts, "source": d.source, "running": d.running, "checked": d.checked, "message": d.message, "found": d.groups != nil}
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

// mergePairs lists the files of the groups marked "merge" that are not joined yet.
func mergePairs(groups []*Group) []Pair {
	pairs := []Pair{}
	for _, g := range groups {
		if g.Decision != "merge" || g.Joined {
			continue
		}
		for _, c := range g.Copies[1:] {
			pairs = append(pairs, Pair{Kept: g.Copies[0].Path, Copy: c.Path})
		}
	}
	return pairs
}

func pairLines(pairs []Pair) string {
	var b strings.Builder
	for _, p := range pairs {
		fmt.Fprintf(&b, "pair %s %s\n", shellQuote(p.Kept), shellQuote(p.Copy))
	}
	return b.String()
}

// script returns the shell script for these pairs.
func script(pairs []Pair) string {
	// git on Windows may have changed the line ends, which sh does not accept
	text := strings.ReplaceAll(linkScript, "\r\n", "\n")
	return strings.Replace(text, "#PAIRS#\n", pairLines(pairs), 1)
}

// markJoined sets Group.Joined from what the program has joined on the server.
func (d *Duplicates) markJoined() {
	done := map[string]bool{}
	for _, p := range d.joined[d.sshAddr] {
		if p.Done {
			done[p.Copy] = true
		}
	}
	for _, g := range d.groups {
		n := 0
		for _, c := range g.Copies {
			if done[c.Path] {
				n++
			}
		}
		g.Joined = d.source == "server" && n >= len(g.Copies)-1
	}
}

func (d *Duplicates) forgetServer() {
	d.login, d.place, d.places, d.job, d.reviewed = nil, nil, nil, nil, ""
}

// connect checks the SSH login. trust is the host key that the user has just accepted.
func (s *Server) connect(ctx context.Context, address, user, password, keyFile, trust string) error {
	l, err := newLogin(address, user, password, keyFile)
	if err != nil {
		return err
	}
	d := s.lockDuplicates()
	known := d.hostKeys[l.addr]
	d.mu.Unlock()
	if known == "" {
		known = trust
	}
	c, err := l.dial(ctx, known)
	if err != nil {
		return err
	}
	c.Close()
	d = s.lockDuplicates()
	defer d.mu.Unlock()
	if d.job != nil && d.job.Running {
		return errors.New("Poczekaj, aż skrypt na serwerze skończy pracę")
	}
	d.forgetServer()
	d.login, d.sshAddr, d.sshUser = l, l.addr, l.user
	d.hostKeys[l.addr] = known
	d.markJoined()
	return s.saveDuplicates(d)
}

// startJob runs the script on the server: "check" changes nothing, "link" joins exactly the pairs
// that were checked before, "undo" splits what the program has joined.
func (s *Server) startJob(mode string) error {
	d := s.lockDuplicates()
	defer d.mu.Unlock()
	if d.login == nil {
		return errors.New("Najpierw połącz się z serwerem przez SSH")
	}
	if d.job != nil && d.job.Running {
		return errors.New("Skrypt na serwerze jeszcze pracuje")
	}
	l, known, at := d.login, d.hostKeys[d.login.addr], d.place
	var pairs []Pair
	option := ""
	switch mode {
	case "check", "link":
		if d.source != "server" || d.running {
			return errors.New("Najpierw wyszukaj duplikaty na serwerze. Backup może być starszy niż to, co jest na nim teraz.")
		}
		pairs = mergePairs(d.groups)
		if mode == "link" {
			option = "--link"
			if at == nil || d.reviewed == "" || d.reviewed != pairLines(pairs) {
				return errors.New("Wybór zmienił się od ostatniego sprawdzenia. Sprawdź pliki jeszcze raz.")
			}
		}
	case "undo":
		option = "--undo"
		pairs = append(pairs, d.joined[l.addr]...)
	default:
		return errors.New("Nieprawidłowe dane")
	}
	if len(pairs) == 0 {
		return errors.New("Żadna para nie jest do tego oznaczona")
	}
	if mode == "link" {
		// saved first, so that undo knows them even if the program or the connection breaks
		old := d.joined[l.addr]
		d.joined[l.addr] = withPairs(old, pairs)
		if s.saveDuplicates(d) != nil {
			d.joined[l.addr] = old
			return errors.New("Nie udało się zapisać listy plików do cofnięcia, więc nic nie zostało zmienione. Sprawdź miejsce na dysku.")
		}
	}
	d.reviewed = ""
	j := &job{Mode: mode, Running: true, Total: len(pairs), Counts: map[string]int{}, Notes: []string{}}
	d.job = j
	s.active.Add(1) // the program stays open until the script ends, even without its window
	go func() {
		defer s.active.Add(-1)
		ctx := context.Background()
		run := &scriptRun{}
		c, err := l.dial(ctx, known)
		if err == nil && at == nil {
			if at, err = s.findPlace(ctx, c, pairs); err != nil {
				c.Close()
			}
		}
		if err == nil {
			run, err = runScript(ctx, c, at.command(option), script(pairs), func(result string) {
				d.mu.Lock()
				j.Done++
				j.Counts[result]++
				d.mu.Unlock()
			})
			c.Close()
			if run == nil {
				run = &scriptRun{}
			}
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		j.Running, j.Bytes, j.Notes = false, run.bytes, append(j.Notes, run.notes...)
		if err != nil {
			j.Message = err.Error()
		}
		results := run.results[:min(len(run.results), len(pairs))]
		switch mode {
		case "check":
			if err == nil && j.Counts["ready"]+j.Counts["already"] > 0 {
				d.reviewed = pairLines(pairs)
			}
		case "link":
			done, failed := []Pair{}, map[string]bool{}
			for i, r := range results {
				if p := pairs[i]; r == "problem" {
					failed[p.Copy] = true
				} else {
					done = append(done, Pair{p.Kept, p.Copy, true})
				}
			}
			d.joined[l.addr] = withPairs(withoutPairs(d.joined[l.addr], failed), done)
		case "undo":
			split := map[string]bool{}
			for i, r := range results {
				split[pairs[i].Copy] = r != "problem"
			}
			d.joined[l.addr] = withoutPairs(d.joined[l.addr], split)
		}
		d.markJoined()
		s.saveDuplicates(d)
		logf("duplicates: %s on the server: %v of %d", mode, j.Counts, j.Total)
	}()
	return nil
}

// findPlace finds out where on the server the script has to run.
func (s *Server) findPlace(ctx context.Context, c *ssh.Client, pairs []Pair) (*place, error) {
	paths := []string{}
	for i := 0; i < len(pairs); i += max(1, len(pairs)/10) {
		if fullPath(pairs[i].Kept) {
			paths = append(paths, pairs[i].Kept)
		}
	}
	if len(paths) == 0 {
		return nil, errors.New("Ten Immich nie podaje pełnych ścieżek plików. Zaktualizuj go do nowszej wersji.")
	}
	places, err := findPlaces(ctx, c, paths)
	if err != nil {
		return nil, err
	}
	for _, p := range places {
		logf("photos found: %s, %d of %d, %d writable", p.Label(), p.found, len(paths), p.writable)
	}
	d := s.lockDuplicates()
	defer d.mu.Unlock()
	switch len(places) {
	case 0:
		return nil, errors.New("Na tym serwerze nie widać zdjęć Immicha: ani bezpośrednio, ani w działających kontenerach Dockera, Podmana i LXC. Sprawdź, czy to właściwy serwer i czy ten użytkownik ma dostęp do kontenerów (jest rootem, należy do grupy docker albo ma sudo bez hasła).")
	case 1:
		d.place, d.places = &places[0], nil
		return d.place, nil
	}
	d.places = places
	return nil, errors.New("Te same ścieżki są w kilku miejscach. Wybierz to, w którym działa Immich.")
}

// fullPath is false for paths that depend on the server's working folder, as in old Immich versions.
func fullPath(p string) bool { return strings.HasPrefix(p, "/") }

// withPairs adds pairs to a list, in place of older entries for the same copies.
func withPairs(list, add []Pair) []Pair {
	again := map[string]bool{}
	for _, p := range add {
		again[p.Copy] = true
	}
	return append(withoutPairs(list, again), add...)
}

func withoutPairs(list []Pair, copies map[string]bool) []Pair {
	out := []Pair{}
	for _, p := range list {
		if !copies[p.Copy] {
			out = append(out, p)
		}
	}
	return out
}

// duplicatesAPI answers the page under /_viewer/duplicates/
func (s *Server) duplicatesAPI(w http.ResponseWriter, r *http.Request, action string) {
	w.Header().Set("Cache-Control", "no-store")
	var in struct {
		URL, Key, ID, Source, Decision, Mode    string
		Address, User, Password, KeyFile, Trust string
		Checksums                               []string
		Place                                   int
		Remember                                bool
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
				if s.saveDuplicates(d) != nil {
					fail(w, 500, "Nie udało się usunąć zapisanego klucza z dysku")
					return
				}
				if d.source == "server" {
					d.stop()
				}
				break
			}
		}
		w.WriteHeader(204)
	case action == "remember" && post:
		d := s.lockDuplicates()
		defer d.mu.Unlock()
		old, unread := d.remember, d.unread
		if d.remember = in.Remember; !d.remember {
			d.unread = nil
		}
		if err := s.saveDuplicates(d); err != nil {
			d.remember, d.unread = old, unread
			if errors.Is(err, errNoStore) {
				s.saveDuplicates(d) // without the choice that could not be carried out
				fail(w, 500, noStoreText())
				return
			}
			fail(w, 500, "Nie udało się zmienić zapisanych kluczy. Szczegóły są w log.txt.")
			return
		}
		w.WriteHeader(204)
	case action == "search" && post:
		if err := s.searchDuplicates(in.Source); err != nil {
			fail(w, 400, err.Error())
			return
		}
		w.WriteHeader(204)
	case action == "connect" && post:
		err := s.connect(r.Context(), in.Address, in.User, in.Password, in.KeyFile, in.Trust)
		var unknown unknownHost
		if errors.As(err, &unknown) {
			key, _, _, _, _ := ssh.ParseAuthorizedKey([]byte(unknown.key))
			send(w, M{"unknown": unknown.key, "fingerprint": ssh.FingerprintSHA256(key), "type": key.Type()})
			return
		}
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		w.WriteHeader(204)
	case action == "place" && post:
		d := s.lockDuplicates()
		defer d.mu.Unlock()
		if in.Place < 0 || in.Place >= len(d.places) {
			fail(w, 400, "Nieprawidłowe dane")
			return
		}
		d.place, d.places, d.job, d.reviewed = &d.places[in.Place], nil, nil, ""
		w.WriteHeader(204)
	case action == "disconnect" && post:
		d := s.lockDuplicates()
		defer d.mu.Unlock()
		if d.job != nil && d.job.Running {
			fail(w, 409, "Poczekaj, aż skrypt na serwerze skończy pracę")
			return
		}
		d.forgetServer()
		w.WriteHeader(204)
	case action == "run" && post:
		if err := s.startJob(in.Mode); err != nil {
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
		serverThumbnail(w, r, base, c.account.key, c.ID)
	case action == "script":
		d := s.lockDuplicates()
		pairs := mergePairs(d.groups)
		d.mu.Unlock()
		if len(pairs) == 0 {
			fail(w, 409, "Żadna para nie jest oznaczona do połączenia")
			return
		}
		w.Header().Set("Content-Type", "application/x-sh")
		w.Header().Set("Content-Disposition", `attachment; filename="link-duplicates.sh"`)
		io.WriteString(w, script(pairs))
	default:
		fail(w, 404, "Nie znaleziono")
	}
}

// serverThumbnail passes on a picture from the Immich server.
func serverThumbnail(w http.ResponseWriter, r *http.Request, base, key, id string) {
	size := "thumbnail"
	if r.URL.Query().Get("size") == "preview" {
		size = "preview"
	}
	res, err := immichRequest(r.Context(), base, key, http.MethodGet, "assets/"+url.PathEscape(id)+"/thumbnail?size="+size, nil)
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
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	io.Copy(w, res.Body)
}
