package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// The owner page moves photos from one account of a running Immich server to another. Immich cannot
// change the owner of a photo, so the program uploads the original to the other account, makes sure that
// Immich has received exactly the same file, and only then moves the old photo to the trash of its account.
// Everything goes through Immich's own API. The accounts and their keys are those of the duplicates page.

//go:embed owner.html
var ownerPage string

// Owner is the state of the page.
type Owner struct {
	mu     sync.Mutex
	loaded bool
	moves  []movedPhoto // what the program has moved and not put back yet

	base   string // where the found photos are
	from   *account
	photos map[string]bool // ids that the last search has found

	job    *job
	cancel context.CancelFunc
}

// movedPhoto is one line of owner-moves.jsonl. Lines are only ever added, so that a broken
// connection or program costs at most the last one.
type movedPhoto struct {
	Batch    string `json:"batch"` // when the move was started
	Server   string `json:"server"`
	From     string `json:"from"` // account ids
	To       string `json:"to"`
	Source   string `json:"source"` // photo ids
	Target   string `json:"target"`
	Uploaded bool   `json:"uploaded"`         // so an undo moves it to the trash; false when the other account already had the file
	Undone   bool   `json:"undone,omitempty"` // a later line, which ends the one with the same source
}

// ownerAsset is a photo with everything that has to survive the move.
type ownerAsset struct {
	serverAsset
	FileCreatedAt, FileModifiedAt, Visibility string
	IsFavorite, IsEdited                      bool
	LivePhotoVideoID                          *string
	Tags                                      []struct{ Value string }
	ExifInfo                                  struct {
		FileSizeInByte      int64
		Description         string
		DateTimeOriginal    *string
		TimeZone            *string
		Latitude, Longitude *float64
		Rating              *float64
	}
}

// what the keys have to allow: the account that gives photos away, and the one that gets them
var (
	giverNeeds    = []string{"asset.read", "asset.download", "asset.delete"}
	receiverNeeds = []string{"asset.read", "asset.upload", "asset.delete"}
)

var errDamaged = errors.New("plik na serwerze nie zgadza się z sumą kontrolną w Immichu, więc został tam, gdzie był")

// transferClient has no time limit for a whole file. stalled ends a transfer that does not move.
var transferClient = &http.Client{CheckRedirect: immichClient.CheckRedirect}

const stallLimit = 3 * time.Minute

func (s *Server) movesPath() string { return filepath.Join(s.dataDir, "owner-moves.jsonl") }

// lockOwner returns the state with its lock held.
func (s *Server) lockOwner() *Owner {
	o := &s.owner
	o.mu.Lock()
	if o.loaded {
		return o
	}
	o.loaded = true
	f, err := os.Open(s.movesPath())
	if err != nil {
		return o
	}
	defer f.Close()
	lines := bufio.NewScanner(f)
	open := map[string]movedPhoto{}
	order := []string{}
	for lines.Scan() {
		var m movedPhoto
		if json.Unmarshal(lines.Bytes(), &m) != nil || m.Source == "" {
			continue // the program was ended in the middle of a line
		}
		key := m.Server + " " + m.Source
		if m.Undone {
			delete(open, key)
			continue
		}
		open[key] = m
		order = append(order, key)
	}
	for _, key := range order {
		if m, ok := open[key]; ok {
			o.moves = append(o.moves, m)
			delete(open, key)
		}
	}
	return o
}

// record writes one line. The caller holds the lock.
func (s *Server) record(m movedPhoto) error {
	f, err := os.OpenFile(s.movesPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	b, _ := json.Marshal(m)
	// starts a new line first, because the last one may have been cut off
	_, err = fmt.Fprintf(f, "\n%s\n", b)
	return errors.Join(err, f.Close())
}

// lastBatch returns what the newest move on this server has moved.
func (o *Owner) lastBatch(base string) []movedPhoto {
	batch := ""
	for _, m := range o.moves {
		if m.Server == base {
			batch = max(batch, m.Batch)
		}
	}
	out := []movedPhoto{}
	for _, m := range o.moves {
		if m.Server == base && m.Batch == batch {
			out = append(out, m)
		}
	}
	return out
}

// serverAccounts returns the address of the server and the accounts with these ids, nil for unknown ones.
func (s *Server) serverAccounts(ids ...string) (string, []*account) {
	d := s.lockDuplicates()
	defer d.mu.Unlock()
	out := make([]*account, len(ids))
	for i, id := range ids {
		if j := slices.IndexFunc(d.accounts, func(a *account) bool { return a.ID == id }); j >= 0 {
			out[i] = d.accounts[j]
		}
	}
	return d.url, out
}

// keyAllows tells which permissions a key lacks. A server that does not say is asked no further:
// the first refused request then ends the work.
func keyAllows(ctx context.Context, base string, a *account, needs []string) error {
	var k struct{ Permissions []string }
	var refused immichError
	if err := immichJSON(ctx, base, a.key, http.MethodGet, "api-keys/me", nil, &k); errors.As(err, &refused) && refused.code != 401 {
		return nil
	} else if err != nil {
		return err
	}
	if len(k.Permissions) == 0 || slices.Contains(k.Permissions, "all") {
		return nil
	}
	missing := []string{}
	for _, n := range needs {
		if !slices.Contains(k.Permissions, n) {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("Klucz API konta %s nie ma uprawnień: %s. Dodaj je w Immichu (Ustawienia konta, Klucze API) albo utwórz nowy klucz.", a.Name, strings.Join(missing, ", "))
	}
	return nil
}

type choice struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// filters lists what the photos of an account can be chosen by. A list that the key may not read stays empty.
func ownerFilters(ctx context.Context, base string, a *account) (M, error) {
	albums, people, cameras, locked := []choice{}, []choice{}, []choice{}, []string{}
	note := func(err error, permission string) error {
		var refused immichError
		if errors.As(err, &refused) && refused.code == 403 {
			locked = append(locked, permission)
			return nil
		}
		return err
	}
	var as []struct{ ID, AlbumName string }
	if err := note(immichJSON(ctx, base, a.key, http.MethodGet, "albums", nil, &as), "album.read"); err != nil {
		return nil, err
	}
	for _, x := range as {
		albums = append(albums, choice{x.ID, x.AlbumName})
	}
	for page := 1; page > 0; {
		var r struct {
			People      []struct{ ID, Name string }
			HasNextPage bool
		}
		if err := note(immichJSON(ctx, base, a.key, http.MethodGet, fmt.Sprintf("people?size=1000&page=%d", page), nil, &r), "person.read"); err != nil {
			return nil, err
		}
		for _, x := range r.People {
			if x.Name != "" {
				people = append(people, choice{x.ID, x.Name})
			}
		}
		if page++; !r.HasNextPage {
			break
		}
	}
	var models []*string
	if err := note(immichJSON(ctx, base, a.key, http.MethodGet, "search/suggestions?type=camera-model", nil, &models), "asset.read"); err != nil {
		return nil, err
	}
	for _, m := range models {
		if m != nil && *m != "" {
			cameras = append(cameras, choice{*m, *m})
		}
	}
	for _, list := range [][]choice{albums, people, cameras} {
		slices.SortFunc(list, func(a, b choice) int { return strings.Compare(fold(a.Name), fold(b.Name)) })
	}
	return M{"albums": albums, "people": people, "cameras": cameras, "locked": locked}, nil
}

type ownerQuery struct{ From, Album, Person, Camera, Type, After, Before string }

// findPhotos returns the account's own photos that match, newest first.
func findPhotos(ctx context.Context, base string, a *account, q ownerQuery) ([]Copy, error) {
	body := M{"size": 1000, "withExif": true, "withStacked": true}
	if q.Album != "" {
		body["albumIds"] = []string{q.Album}
	}
	if q.Person != "" {
		body["personIds"] = []string{q.Person}
	}
	if q.Camera != "" {
		body["model"] = q.Camera
	}
	if q.Type != "" {
		body["type"] = q.Type
	}
	// Immich compares moments, the user means days as they were where the photo was taken. So ask for
	// a day more on both sides and compare the local dates here.
	for _, d := range []struct {
		name, day string
		days      int
	}{{"takenAfter", q.After, -1}, {"takenBefore", q.Before, 2}} {
		if d.day == "" {
			continue
		}
		t, err := time.Parse(time.DateOnly, d.day)
		if err != nil {
			return nil, errors.New("Nieprawidłowa data")
		}
		body[d.name] = t.AddDate(0, 0, d.days).Format("2006-01-02T15:04:05.000Z")
	}
	found, seen := []Copy{}, map[string]bool{}
	for _, visibility := range []string{"timeline", "archive"} { // the locked folder stays private
		body["visibility"] = visibility
		for page := 1; page > 0; {
			body["page"] = page
			items, next, err := searchPage(ctx, base, a, body)
			if err != nil {
				return nil, err
			}
			for _, x := range items {
				day := x.LocalDateTime[:min(10, len(x.LocalDateTime))]
				// albums and partners also show photos of others; external libraries are not Immich's files
				if x.OwnerID != a.ID || x.LibraryID != nil || x.IsOffline || x.IsTrashed || x.Checksum == "" || seen[x.ID] ||
					q.After != "" && day < q.After || q.Before != "" && day > q.Before {
					continue
				}
				seen[x.ID] = true
				found = append(found, Copy{ID: x.ID, Owner: a.Name, Name: x.OriginalFileName, Type: x.Type, Path: x.OriginalPath, Taken: x.LocalDateTime, Size: x.ExifInfo.FileSizeInByte})
			}
			if next <= page {
				break
			}
			page = next
		}
	}
	slices.SortStableFunc(found, func(a, b Copy) int { return strings.Compare(b.Taken, a.Taken) })
	return found, nil
}

// trashDays tells how long Immich keeps deleted photos. Without the trash nothing is moved.
func trashDays(ctx context.Context, base string, a *account) (int, error) {
	var features struct{ Trash bool }
	var config struct{ TrashDays int }
	if err := immichJSON(ctx, base, a.key, http.MethodGet, "server/features", nil, &features); err != nil {
		return 0, err
	}
	if err := immichJSON(ctx, base, a.key, http.MethodGet, "server/config", nil, &config); err != nil {
		return 0, err
	}
	if !features.Trash || config.TrashDays < 1 {
		return 0, errors.New("Na tym serwerze kosz jest wyłączony, więc przeniesienia nie dałoby się cofnąć. Włącz kosz w Immichu: Administracja, Ustawienia, Kosz.")
	}
	return config.TrashDays, nil
}

// startMove moves these photos in the background.
func (s *Server) startMove(ctx context.Context, from, to string, ids []string) error {
	base, as := s.serverAccounts(from, to)
	if as[0] == nil || as[1] == nil {
		return errors.New("Wybierz oba konta")
	}
	if from == to {
		return errors.New("Wybierz inne konto niż to, na którym zdjęcia są teraz")
	}
	giver, receiver := as[0], as[1]
	if err := keyAllows(ctx, base, giver, giverNeeds); err != nil {
		return err
	}
	if err := keyAllows(ctx, base, receiver, receiverNeeds); err != nil {
		return err
	}
	if _, err := trashDays(ctx, base, giver); err != nil {
		return err
	}
	o := s.lockOwner()
	defer o.mu.Unlock()
	if o.base != base || o.from == nil || o.from.ID != from {
		return errors.New("Wyszukaj zdjęcia jeszcze raz")
	}
	chosen, seen := []string{}, map[string]bool{}
	for _, id := range ids {
		if o.photos[id] && !seen[id] {
			seen[id] = true
			chosen = append(chosen, id)
		}
	}
	if len(chosen) == 0 {
		return errors.New("Żadne zdjęcie nie jest zaznaczone")
	}
	batch := time.Now().UTC().Format(time.RFC3339Nano)
	return s.startOwnerJob(o, "move", len(chosen), func(ctx context.Context, i int) (string, string, error) {
		return s.movePhoto(ctx, base, giver, receiver, batch, chosen[i])
	})
}

// startUndo takes the last move back.
func (s *Server) startUndo(ctx context.Context) error {
	base, _ := s.serverAccounts()
	o := s.lockOwner()
	batch := o.lastBatch(base)
	o.mu.Unlock()
	if len(batch) == 0 {
		return errors.New("Nie ma czego cofać")
	}
	_, as := s.serverAccounts(batch[0].From, batch[0].To)
	if as[0] == nil || as[1] == nil {
		return errors.New("Do cofnięcia potrzebne są klucze API obu kont, których dotyczyło przeniesienie")
	}
	for _, a := range as {
		if err := keyAllows(ctx, base, a, []string{"asset.read", "asset.delete"}); err != nil {
			return err
		}
	}
	if _, err := trashDays(ctx, base, as[0]); err != nil {
		return err
	}
	o = s.lockOwner()
	defer o.mu.Unlock()
	return s.startOwnerJob(o, "undo", len(batch), func(ctx context.Context, i int) (string, string, error) {
		return s.unmovePhoto(ctx, base, as[0], as[1], batch[i])
	})
}

// startOwnerJob calls work for every photo, a few at a time. work returns "moved", "existed" or "problem",
// a note about the photo, and an error when it makes no sense to go on. The caller holds the lock.
func (s *Server) startOwnerJob(o *Owner, mode string, total int, work func(context.Context, int) (string, string, error)) error {
	if o.job != nil && o.job.Running {
		return errors.New("Poprzednie przenoszenie jeszcze trwa")
	}
	ctx, cancel := context.WithCancel(context.Background())
	j := &job{Mode: mode, Running: true, Total: total, Counts: map[string]int{}, Notes: []string{}}
	o.job, o.cancel = j, cancel
	s.active.Add(1) // the program stays open until the end, even without its window
	go func() {
		defer s.active.Add(-1)
		defer cancel()
		var wg sync.WaitGroup
		next, inRow := 0, 0
		for range 4 {
			wg.Go(func() {
				for {
					o.mu.Lock()
					i := next
					next++
					o.mu.Unlock()
					if i >= total || ctx.Err() != nil {
						return
					}
					// without ctx, so that a photo that has been started is also finished
					result, note, err := work(context.Background(), i)
					o.mu.Lock()
					if err != nil {
						if ctx.Err() == nil {
							j.Message = err.Error()
							cancel()
						}
						o.mu.Unlock()
						return
					}
					j.Done++
					j.Counts[result]++
					if note != "" && len(j.Notes) < 5000 {
						j.Notes = append(j.Notes, note)
					}
					if inRow++; result != "problem" {
						inRow = 0
					}
					if inRow >= 20 && ctx.Err() == nil {
						j.Message = "Program przerwał pracę, bo 20 zdjęć z rzędu się nie udało. Powody są w szczegółach."
						cancel()
					}
					o.mu.Unlock()
				}
			})
		}
		wg.Wait()
		o.mu.Lock()
		defer o.mu.Unlock()
		if j.Message == "" && j.Done < total {
			j.Message = "Zatrzymane."
		}
		j.Running = false
		logf("owner: %s: %v of %d %s", mode, j.Counts, total, j.Message)
	}()
	return nil
}

// onlyThis tells whether an error concerns one photo. The others, such as a wrong key, a full
// account or a server that does not answer, would meet every photo.
func onlyThis(err error) bool {
	var refused immichError
	if errors.As(err, &refused) {
		switch refused.code {
		case 401, 403, 502, 503, 504, http.StatusInsufficientStorage:
			return false
		}
		return true
	}
	return errors.Is(err, errDamaged)
}

func readAsset(ctx context.Context, base string, a *account, id string) (*ownerAsset, error) {
	x := &ownerAsset{}
	return x, immichJSON(ctx, base, a.key, http.MethodGet, "assets/"+url.PathEscape(id), nil, x)
}

func (s *Server) movePhoto(ctx context.Context, base string, from, to *account, batch, id string) (string, string, error) {
	name := id
	problem := func(why string) (string, string, error) { return "problem", name + ": " + why, nil }
	failed := func(err error) (string, string, error) {
		var refused immichError
		switch {
		case !onlyThis(err):
			return "", "", err
		case errors.As(err, &refused):
			return problem(fmt.Sprintf("Immich odmówił (błąd %d) %s", refused.code, refused.detail))
		}
		return problem(err.Error())
	}
	x, err := readAsset(ctx, base, from, id)
	if err != nil {
		return failed(err)
	}
	name = x.OriginalFileName
	if x.OwnerID != from.ID || x.IsTrashed || x.IsOffline || x.LibraryID != nil || x.Visibility == "locked" || x.Visibility == "hidden" {
		return problem("zmieniło się od wyszukania, wyszukaj zdjęcia jeszcze raz")
	}
	target, trashed, err := sameFile(ctx, base, to, x.Checksum)
	if err != nil {
		return failed(err)
	}
	result := "existed"
	if target == "" {
		result = "moved"
		video := ""
		// Immich takes the video out of Android motion photos by itself
		if x.LivePhotoVideoID != nil && *x.LivePhotoVideoID != "" {
			v, err := readAsset(ctx, base, from, *x.LivePhotoVideoID)
			if err != nil {
				return failed(err)
			}
			if !strings.Contains(v.OriginalPath, "encoded-video/") {
				if video, _, err = sameFile(ctx, base, to, v.Checksum); err != nil {
					return failed(err)
				}
				if video == "" {
					v.Visibility, v.IsFavorite = "hidden", false
					if video, err = copyAsset(ctx, base, from, to, v, ""); err != nil {
						return failed(err)
					}
				}
			}
		}
		if target, err = copyAsset(ctx, base, from, to, x, video); err != nil {
			return failed(err)
		}
	}
	// what the other account really has now decides whether the old photo may go
	y, err := readAsset(ctx, base, to, target)
	if err != nil {
		return failed(err)
	}
	if y.OwnerID != to.ID || y.IsTrashed || y.IsOffline || y.Checksum != x.Checksum || target == id {
		return problem("nie udało się potwierdzić, że konto " + to.Name + " ma to zdjęcie, więc zostało też na starym")
	}
	if y.Visibility == "hidden" {
		return problem("konto " + to.Name + " ma ten plik jako ruchomą część innego zdjęcia, więc został tam, gdzie był")
	}
	m := movedPhoto{Batch: batch, Server: base, From: from.ID, To: to.ID, Source: id, Target: target, Uploaded: result == "moved" || trashed}
	o := s.lockOwner()
	if err = s.record(m); err == nil {
		o.moves = append(o.moves, m)
	}
	o.mu.Unlock()
	if err != nil {
		logf("owner-moves.jsonl not saved: %v", err)
		return "", "", errors.New("Nie udało się zapisać listy do cofnięcia, więc program przerwał pracę. Sprawdź miejsce na dysku.")
	}
	if err := trashAsset(ctx, base, from, id); err != nil {
		return failed(err)
	}
	if x.IsEdited && result == "moved" {
		return result, name + ": przeniesione jako oryginał, bez kadrowania i obrotu zrobionych w Immichu", nil
	}
	return result, "", nil
}

func (s *Server) unmovePhoto(ctx context.Context, base string, from, to *account, m movedPhoto) (string, string, error) {
	var refused immichError
	done := func(result, note string) (string, string, error) {
		end := m
		end.Undone = true
		o := s.lockOwner()
		defer o.mu.Unlock()
		if err := s.record(end); err != nil {
			logf("owner-moves.jsonl not saved: %v", err)
		}
		o.moves = slices.DeleteFunc(o.moves, func(x movedPhoto) bool { return x.Server == m.Server && x.Source == m.Source })
		return result, note, nil
	}
	err := immichSend(ctx, base, from, http.MethodPost, "trash/restore/assets", M{"ids": []string{m.Source}})
	if errors.As(err, &refused) && (refused.code == 400 || refused.code == 404) {
		return done("problem", m.Source+": nie ma go już w koszu, więc zostaje na koncie "+to.Name)
	}
	var x *ownerAsset
	if err == nil {
		x, err = readAsset(ctx, base, from, m.Source)
	}
	if err == nil && (x.IsTrashed || x.OwnerID != from.ID) {
		return "problem", x.OriginalFileName + ": nie udało się go przywrócić z kosza, więc zostaje na koncie " + to.Name, nil
	}
	if err == nil && m.Uploaded {
		err = trashAsset(ctx, base, to, m.Target)
		if errors.As(err, &refused) && (refused.code == 400 || refused.code == 404) {
			err = nil // the user has deleted it meanwhile
		}
	}
	if err != nil {
		if onlyThis(err) {
			return "problem", m.Source + ": " + err.Error(), nil
		}
		return "", "", err
	}
	return done("moved", "")
}

func immichSend(ctx context.Context, base string, a *account, method, path string, body any) error {
	res, err := immichRequest(ctx, base, a.key, method, path, body)
	if err == nil {
		res.Body.Close()
	}
	return err
}

func trashAsset(ctx context.Context, base string, a *account, id string) error {
	return immichSend(ctx, base, a, http.MethodDelete, "assets", M{"ids": []string{id}, "force": false})
}

// sameFile looks for a file with this checksum in an account. Immich does not accept a second copy of a
// file that is in the trash, for example after an undo, so such a file is taken out of it.
func sameFile(ctx context.Context, base string, a *account, sum string) (id string, trashed bool, err error) {
	var r struct {
		Results []struct {
			Action, AssetID string
			IsTrashed       bool
		}
	}
	err = immichJSON(ctx, base, a.key, http.MethodPost, "assets/bulk-upload-check", M{"assets": []M{{"id": "1", "checksum": sum}}}, &r)
	if err != nil || len(r.Results) == 0 || r.Results[0].Action != "reject" {
		return "", false, err
	}
	id, trashed = r.Results[0].AssetID, r.Results[0].IsTrashed
	if trashed {
		err = immichSend(ctx, base, a, http.MethodPost, "trash/restore/assets", M{"ids": []string{id}})
	}
	return id, trashed, err
}

// stalled cancels a transfer when nothing has been read for a while.
type stalled struct {
	r     io.Reader
	timer *time.Timer
}

func (s stalled) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	s.timer.Reset(stallLimit)
	return n, err
}

// verified fails at the end of a file with another checksum, before the upload is complete.
type verified struct {
	r    io.Reader
	hash hash.Hash
	want string
}

func (v verified) Read(p []byte) (int, error) {
	n, err := v.r.Read(p)
	v.hash.Write(p[:n])
	if err == io.EOF && base64.StdEncoding.EncodeToString(v.hash.Sum(nil)) != v.want {
		return n, errDamaged
	}
	return n, err
}

// copyAsset streams an original from one account into the other and returns its new id.
func copyAsset(ctx context.Context, base string, from, to *account, x *ownerAsset, video string) (string, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	slow := errors.New("Przesyłanie pliku stanęło, serwer nie odpowiada")
	timer := time.AfterFunc(stallLimit, func() { cancel(slow) })
	defer timer.Stop()
	id, err := streamAsset(ctx, base, from, to, x, video, timer)
	if err != nil && context.Cause(ctx) == slow {
		return "", slow
	}
	return id, err
}

func streamAsset(ctx context.Context, base string, from, to *account, x *ownerAsset, video string, timer *time.Timer) (string, error) {
	get, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/assets/"+url.PathEscape(x.ID)+"/original", nil)
	if err != nil {
		return "", err
	}
	get.Header.Set("x-api-key", from.key)
	get.Header.Set("Accept-Encoding", "identity") // the file itself, and its real length
	res, err := immichDo(transferClient, get)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()

	var head bytes.Buffer
	form := multipart.NewWriter(&head)
	field := func(name, value string) { form.WriteField(name, value) }
	field("deviceAssetId", x.ID) // older versions of Immich require these two
	field("deviceId", "backup-viewer")
	field("fileCreatedAt", x.FileCreatedAt)
	field("fileModifiedAt", x.FileModifiedAt)
	// no "filename" field: Immich would take it for the name of the sidecar too, and refuse that
	field("visibility", x.Visibility)
	if x.IsFavorite {
		field("isFavorite", "true")
	}
	if video != "" {
		field("livePhotoVideoId", video)
	}
	if text := sidecar(x); text != "" {
		w, _ := form.CreateFormFile("sidecarData", x.OriginalFileName+".xmp")
		io.WriteString(w, text)
	}
	form.CreateFormFile("assetData", x.OriginalFileName)
	start := bytes.Clone(head.Bytes())
	head.Reset()
	form.Close()
	file := verified{stalled{res.Body, timer}, sha1.New(), x.Checksum}
	post, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/assets", io.MultiReader(bytes.NewReader(start), file, bytes.NewReader(head.Bytes())))
	if err != nil {
		return "", err
	}
	if post.ContentLength = -1; res.ContentLength >= 0 {
		post.ContentLength = int64(len(start)) + res.ContentLength + int64(head.Len())
	}
	post.Header.Set("x-api-key", to.key)
	post.Header.Set("Accept", "application/json")
	post.Header.Set("Content-Type", form.FormDataContentType())
	answer, err := immichDo(transferClient, post)
	if err != nil {
		return "", err
	}
	defer answer.Body.Close()
	var created struct{ ID string }
	if err := json.NewDecoder(answer.Body).Decode(&created); err != nil || created.ID == "" {
		return "", errors.New("Pod tym adresem odpowiada coś innego niż Immich")
	}
	return created.ID, nil
}

// sidecar writes the description, date, place, rating and tags as XMP, the way Immich itself stores what
// a user has changed. Immich prefers it to what is in the photo, so changes made on the old account stay.
func sidecar(x *ownerAsset) string {
	var b strings.Builder
	text := func(s string) string {
		var t bytes.Buffer
		xml.EscapeText(&t, []byte(s))
		return t.String()
	}
	e := x.ExifInfo
	if e.Description != "" {
		for _, tag := range []string{"dc:description", "tiff:ImageDescription"} {
			fmt.Fprintf(&b, "  <%s><rdf:Alt><rdf:li xml:lang=\"x-default\">%s</rdf:li></rdf:Alt></%s>\n", tag, text(e.Description), tag)
		}
	}
	if taken := takenAt(x); taken != "" {
		fmt.Fprintf(&b, "  <exif:DateTimeOriginal>%s</exif:DateTimeOriginal>\n", taken)
	}
	if e.Latitude != nil && e.Longitude != nil {
		fmt.Fprintf(&b, "  <exif:GPSLatitude>%s</exif:GPSLatitude>\n", degrees(*e.Latitude, "N", "S"))
		fmt.Fprintf(&b, "  <exif:GPSLongitude>%s</exif:GPSLongitude>\n", degrees(*e.Longitude, "E", "W"))
	}
	if e.Rating != nil && *e.Rating != 0 {
		fmt.Fprintf(&b, "  <xmp:Rating>%g</xmp:Rating>\n", *e.Rating)
	}
	if len(x.Tags) > 0 {
		b.WriteString("  <digiKam:TagsList><rdf:Seq>")
		for _, t := range x.Tags {
			fmt.Fprintf(&b, "<rdf:li>%s</rdf:li>", text(t.Value))
		}
		b.WriteString("</rdf:Seq></digiKam:TagsList>\n")
	}
	if b.Len() == 0 {
		return ""
	}
	return `<?xpacket begin="` + "\ufeff" + `" id="W5M0MpCehiHzreSzNTczkc9d"?>
<x:xmpmeta xmlns:x="adobe:ns:meta/">
<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">
 <rdf:Description rdf:about="" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:tiff="http://ns.adobe.com/tiff/1.0/" xmlns:exif="http://ns.adobe.com/exif/1.0/" xmlns:xmp="http://ns.adobe.com/xap/1.0/" xmlns:digiKam="http://www.digikam.org/ns/1.0/">
` + b.String() + ` </rdf:Description>
</rdf:RDF>
</x:xmpmeta>
<?xpacket end="w"?>`
}

// takenAt returns the date with its time zone, if Immich knows the zone. localDateTime is the time on
// the photographer's clock written as if it were UTC, so its distance to the real moment is the zone.
func takenAt(x *ownerAsset) string {
	if x.ExifInfo.DateTimeOriginal == nil {
		return ""
	}
	moment, err1 := time.Parse(time.RFC3339, *x.ExifInfo.DateTimeOriginal)
	local, err2 := time.Parse(time.RFC3339, x.LocalDateTime)
	if err1 != nil || err2 != nil {
		return ""
	}
	clock := local.UTC().Format("2006-01-02T15:04:05.000")
	offset := local.Sub(moment)
	if x.ExifInfo.TimeZone == nil || offset%time.Minute != 0 || offset.Abs() > 15*time.Hour {
		return clock
	}
	return clock + time.Unix(0, 0).In(time.FixedZone("", int(offset.Seconds()))).Format("-07:00")
}

// degrees writes a coordinate as XMP does: 52,13.7800000N
func degrees(v float64, positive, negative string) string {
	side := positive
	if v < 0 {
		v, side = -v, negative
	}
	whole := math.Floor(v)
	return fmt.Sprintf("%d,%.8f%s", int(whole), (v-whole)*60, side)
}

// ownerAPI answers the page under /_viewer/owner/
func (s *Server) ownerAPI(w http.ResponseWriter, r *http.Request, action string) {
	w.Header().Set("Cache-Control", "no-store")
	var in struct {
		ownerQuery
		To  string
		IDs []string
	}
	post := r.Method == http.MethodPost
	if post && json.NewDecoder(io.LimitReader(r.Body, 64<<20)).Decode(&in) != nil {
		fail(w, 400, "Nieprawidłowe dane")
		return
	}
	// answers with v, or with nothing when v is nil
	answer := func(v any, err error) {
		switch {
		case err != nil:
			fail(w, 400, err.Error())
		case v == nil:
			w.WriteHeader(204)
		default:
			send(w, v)
		}
	}
	switch {
	case action == "state":
		base, _ := s.serverAccounts()
		o := s.lockOwner()
		last := o.lastBatch(base)
		m := M{"job": nil, "undo": len(last)}
		if o.job != nil {
			j := *o.job // a copy, because the work goes on while this is sent
			j.Counts, j.Notes = map[string]int{}, slices.Clone(o.job.Notes)
			for k, n := range o.job.Counts {
				j.Counts[k] = n
			}
			if j.Running {
				j.Notes = []string{}
			}
			m["job"] = j
		}
		if len(last) > 0 {
			m["undoFrom"], m["undoTo"] = last[0].From, last[0].To
		}
		o.mu.Unlock()
		send(w, m)
	case action == "filters" && post:
		base, as := s.serverAccounts(in.From)
		if as[0] == nil {
			fail(w, 400, "Wybierz konto")
			return
		}
		m, err := ownerFilters(r.Context(), base, as[0])
		answer(m, err)
	case action == "find" && post:
		base, as := s.serverAccounts(in.From)
		if as[0] == nil {
			fail(w, 400, "Wybierz konto")
			return
		}
		found, err := findPhotos(r.Context(), base, as[0], in.ownerQuery)
		if err != nil {
			answer(nil, err)
			return
		}
		o := s.lockOwner()
		o.base, o.from, o.photos = base, as[0], make(map[string]bool, len(found))
		for _, c := range found {
			o.photos[c.ID] = true
		}
		o.mu.Unlock()
		send(w, found)
	case action == "trash" && post:
		base, as := s.serverAccounts(in.From)
		if as[0] == nil {
			fail(w, 400, "Wybierz konto")
			return
		}
		days, err := trashDays(r.Context(), base, as[0])
		answer(M{"days": days}, err)
	case action == "move" && post:
		answer(nil, s.startMove(r.Context(), in.From, in.To, in.IDs))
	case action == "undo" && post:
		answer(nil, s.startUndo(r.Context()))
	case action == "stop" && post:
		o := s.lockOwner()
		if o.cancel != nil {
			o.cancel()
		}
		o.mu.Unlock()
		w.WriteHeader(204)
	case action == "thumbnail":
		id := r.URL.Query().Get("id")
		o := s.lockOwner()
		base, from, ok := o.base, o.from, o.photos[id]
		o.mu.Unlock()
		if !ok {
			fail(w, 404, "Nie znaleziono")
			return
		}
		serverThumbnail(w, r, base, from.key, id)
	default:
		fail(w, 404, "Nie znaleziono")
	}
}
