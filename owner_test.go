package main

import (
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakePhoto struct {
	owner, name, file, sum, video, visibility, sidecar string
	trashed                                            bool
}

// photoServer is an Immich that keeps photos of the accounts A and B, with the API keys "ka" and "kb".
type photoServer struct {
	*httptest.Server
	mu          sync.Mutex
	photos      map[string]*fakePhoto
	trash       bool
	permissions string
	uploads     int
}

func sum(s string) string {
	h := sha1.Sum([]byte(s))
	return base64.StdEncoding.EncodeToString(h[:])
}

func (f *photoServer) dto(id string) M {
	p := f.photos[id]
	return M{"id": id, "ownerId": p.owner, "type": "IMAGE", "checksum": p.sum, "originalPath": "/data/" + id, "originalFileName": p.name,
		"localDateTime": "2026-01-01T10:00:00.000Z", "fileCreatedAt": "2026-01-01T09:00:00.000Z", "fileModifiedAt": "2026-01-01T09:00:00.000Z",
		"visibility": p.visibility, "livePhotoVideoId": null(p.video), "isTrashed": p.trashed, "tags": []M{{"value": "A & B"}},
		"exifInfo": M{"fileSizeInByte": len(p.file), "dateTimeOriginal": "2026-01-01T09:00:00.000Z", "timeZone": "Europe/Warsaw", "description": "opis"}}
}

func newPhotoServer(t *testing.T) *photoServer {
	f := &photoServer{trash: true, permissions: `["all"]`, photos: map[string]*fakePhoto{
		"a1":     {owner: "A", name: "łódź.jpg", file: "one", sum: sum("one"), visibility: "timeline"},
		"a2":     {owner: "A", name: "live.jpg", file: "two", sum: sum("two"), visibility: "archive", video: "a2v"},
		"a2v":    {owner: "A", name: "live.mov", file: "clip", sum: sum("clip"), visibility: "hidden"},
		"a3":     {owner: "A", name: "both.jpg", file: "three", sum: sum("three"), visibility: "timeline"},
		"a4":     {owner: "A", name: "broken.jpg", file: "changed on the disk", sum: sum("four"), visibility: "timeline"},
		"b3":     {owner: "B", name: "both.jpg", file: "three", sum: sum("three"), visibility: "timeline"},
		"b-only": {owner: "B", name: "b.jpg", file: "five", sum: sum("five"), visibility: "timeline"},
	}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := map[string]string{"ka": "A", "kb": "B"}[r.Header.Get("x-api-key")]
		path := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api/")
		var form struct {
			IDs        []string
			Visibility string
			Assets     []struct{ Checksum string }
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if path == "POST assets" {
			mr, _ := r.MultipartReader()
			p := &fakePhoto{owner: user}
			for {
				part, err := mr.NextPart()
				if err != nil {
					break
				}
				b, err := io.ReadAll(part)
				if err != nil {
					return // the upload was broken off, so nothing is kept
				}
				switch part.FormName() {
				case "assetData":
					p.name, p.file, p.sum = part.FileName(), string(b), sum(string(b))
				case "sidecarData":
					p.sidecar = string(b)
				case "visibility":
					p.visibility = string(b)
				case "livePhotoVideoId":
					p.video = string(b)
				}
			}
			f.uploads++
			id := fmt.Sprintf("new%d", f.uploads)
			f.photos[id] = p
			send(w, M{"id": id, "status": "created"})
			return
		}
		json.NewDecoder(r.Body).Decode(&form)
		for _, id := range form.IDs {
			if p := f.photos[id]; p == nil || p.owner != user {
				http.Error(w, `{"message":"Not found or no access"}`, 400)
				return
			}
		}
		id := strings.Split(path+"///", "/")[1]
		switch {
		case user == "":
			http.Error(w, "{}", 401)
		case path == "GET users/me":
			send(w, M{"id": user, "name": "Konto " + user})
		case path == "GET api-keys/me":
			fmt.Fprintf(w, `{"permissions":%s}`, f.permissions)
		case path == "GET server/features":
			send(w, M{"trash": f.trash})
		case path == "GET server/config":
			send(w, M{"trashDays": 30})
		case path == "POST search/metadata":
			items := []M{}
			for id, p := range f.photos {
				if !p.trashed && p.visibility == form.Visibility { // also the partner's photos
					items = append(items, f.dto(id))
				}
			}
			send(w, M{"assets": M{"items": items, "nextPage": nil}})
		case path == "POST assets/bulk-upload-check":
			for id, p := range f.photos {
				if p.owner == user && p.sum == form.Assets[0].Checksum {
					send(w, M{"results": []M{{"action": "reject", "assetId": id, "isTrashed": p.trashed}}})
					return
				}
			}
			send(w, M{"results": []M{{"action": "accept"}}})
		case path == "DELETE assets" || path == "POST trash/restore/assets":
			for _, id := range form.IDs {
				f.photos[id].trashed = r.Method == "DELETE"
			}
			w.WriteHeader(204)
		case strings.HasSuffix(path, "/original") && f.photos[id] != nil:
			io.WriteString(w, f.photos[id].file)
		case strings.HasPrefix(path, "GET assets/") && f.photos[id] != nil:
			send(w, f.dto(id))
		default:
			http.Error(w, "{}", 404)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func ownerJob(t *testing.T, s *Server, action, body string) (j job) {
	t.Helper()
	if w := callViewer(s, "POST", "owner/"+action, body); w.Code != 204 {
		t.Fatal(w.Code, w.Body)
	}
	for range 500 {
		var st struct{ Job job }
		json.Unmarshal(callViewer(s, "GET", "owner/state", "").Body.Bytes(), &st)
		if !st.Job.Running {
			return st.Job
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the work did not end")
	return
}

func TestChangeOwner(t *testing.T) {
	f, dir := newPhotoServer(t), t.TempDir()
	s := &Server{dataDir: dir}
	for _, key := range []string{"ka", "kb"} {
		if w := callViewer(s, "POST", "duplicates/account", fmt.Sprintf(`{"url":"%s","key":"%s"}`, f.URL, key)); w.Code != 204 {
			t.Fatal(w.Code, w.Body)
		}
	}
	all := `{"from":"A","to":"B","ids":["a1","a2","a3","a4","b-only","a2v"]}`
	refused := func(why, body, want string) {
		t.Helper()
		if w := callViewer(s, "POST", "owner/move", body); w.Code != 400 || !strings.Contains(w.Body.String(), want) {
			t.Error(why, w.Code, w.Body)
		}
	}
	refused("nothing was searched", all, "Wyszukaj")
	var found []Copy
	json.Unmarshal(callViewer(s, "POST", "owner/find", `{"from":"A"}`).Body.Bytes(), &found)
	if len(found) != 4 {
		t.Fatalf("only the account's own visible photos: %+v", found)
	}
	json.Unmarshal(callViewer(s, "POST", "owner/find", `{"from":"A","after":"2026-01-02"}`).Body.Bytes(), &found)
	if len(found) != 0 {
		t.Errorf("another day: %+v", found)
	}
	callViewer(s, "POST", "owner/find", `{"from":"A"}`)
	refused("same account", `{"from":"A","to":"A","ids":["a1"]}`, "inne konto")
	refused("a photo that was not found", `{"from":"A","to":"B","ids":["b-only"]}`, "zaznaczone")
	f.trash = false
	refused("no trash", all, "kosz")
	f.trash, f.permissions = true, `["asset.read","asset.download"]`
	refused("a key without permissions", all, "asset.delete")
	f.permissions = `["all"]`

	j := ownerJob(t, s, "move", all)
	if j.Counts["moved"] != 2 || j.Counts["existed"] != 1 || j.Counts["problem"] != 1 || j.Message != "" {
		t.Fatalf("%+v", j)
	}
	if f.photos["a4"].trashed || !strings.Contains(strings.Join(j.Notes, ""), "broken.jpg") {
		t.Error("a damaged file has to stay where it is", j.Notes)
	}
	moved := map[string]*fakePhoto{}
	for id, p := range f.photos {
		if strings.HasPrefix(id, "new") {
			moved[p.name] = p
		}
	}
	a1, a2 := moved["łódź.jpg"], moved["live.jpg"]
	if len(moved) != 3 || a1 == nil || a1.owner != "B" || a1.file != "one" || a2 == nil || a2.visibility != "archive" || a2.video == "" || f.photos[a2.video].file != "clip" || f.photos[a2.video].visibility != "hidden" {
		t.Fatalf("%+v %+v", a1, a2)
	}
	for _, want := range []string{">opis<", "<exif:DateTimeOriginal>2026-01-01T10:00:00.000+01:00<", "<rdf:li>A &amp; B</rdf:li>"} {
		if !strings.Contains(a1.sidecar, want) {
			t.Errorf("%s is not in %s", want, a1.sidecar)
		}
	}
	for _, id := range []string{"a1", "a2", "a3"} {
		if !f.photos[id].trashed {
			t.Error(id, "is not in the trash")
		}
	}

	// another run of the program still knows what can be undone, also after a line that was cut off
	log, _ := os.OpenFile(s.movesPath(), os.O_APPEND|os.O_WRONLY, 0)
	log.WriteString("{\"batch\":\"cut")
	log.Close()
	accounts := s.dup.accounts
	s = &Server{dataDir: dir}
	s.lockDuplicates().accounts = accounts
	s.dup.mu.Unlock()
	if j = ownerJob(t, s, "undo", "{}"); j.Counts["moved"] != 3 || j.Message != "" {
		t.Fatalf("%+v", j)
	}
	if f.photos["a1"].trashed || f.photos["a3"].trashed || f.photos["b3"].trashed || !a1.trashed || !a2.trashed {
		t.Error("undo has to restore the old photos and remove only the uploaded ones")
	}
	if w := callViewer(s, "POST", "owner/undo", "{}"); w.Code != 400 {
		t.Error("nothing is left to undo", w.Code)
	}

	// moving again after an undo takes the photo out of the other account's trash
	uploads := f.uploads
	callViewer(s, "POST", "owner/find", `{"from":"A"}`)
	if j = ownerJob(t, s, "move", `{"from":"A","to":"B","ids":["a1"]}`); j.Counts["existed"] != 1 || a1.trashed || !f.photos["a1"].trashed || f.uploads != uploads {
		t.Errorf("%+v", j)
	}
	again := (&Server{dataDir: dir}).lockOwner()
	if len(again.moves) != 1 || again.moves[0].Source != "a1" {
		t.Errorf("%+v", again.moves)
	}
}

func TestSidecar(t *testing.T) {
	x := &ownerAsset{}
	if sidecar(x) != "" {
		t.Error("nothing to write")
	}
	moment, zone := "2023-06-15T15:00:00.000Z", "UTC+5:30"
	x.LocalDateTime, x.ExifInfo.DateTimeOriginal = "2023-06-15T20:30:00.000Z", &moment
	if got := takenAt(x); got != "2023-06-15T20:30:00.000" {
		t.Error("unknown zone", got)
	}
	x.ExifInfo.TimeZone = &zone
	if got := takenAt(x); got != "2023-06-15T20:30:00.000+05:30" {
		t.Error(got)
	}
	if got := degrees(-21.5, "E", "W"); got != "21,30.00000000W" {
		t.Error(got)
	}
}
