package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
)

const (
	uid = "11111111-1111-4111-8111-111111111111"
	aid = "aaaaaaaa-0000-4000-8000-000000000001"
	pid = "bbbbbbbb-0000-4000-8000-000000000001"
)

// Column and table names as they were in Immich 1.1xx.
var oldDump = strings.Join([]string{
	`SET client_encoding = 'UTF8';`,
	`COPY public.albums (id, "ownerId", "albumName", "createdAt", "albumThumbnailAssetId", "updatedAt", description, "deletedAt", "isActivityEnabled", "order") FROM stdin;`,
	"al1\t" + uid + "\tStary album\t2024-01-01 10:00:00+00\t\\N\t2024-01-01 10:00:00+00\tdwie\\nlinie\t\\N\tt\tdesc", `\.`,
	`COPY public.albums_assets_assets ("albumsId", "assetsId", "createdAt") FROM stdin;`, "al1\t" + aid + "\t2024-01-01 10:00:00+00", `\.`,
	`COPY public.assets (id, "ownerId", type, "originalPath", "fileCreatedAt", "fileModifiedAt", "isFavorite", duration, "isVisible", "livePhotoVideoId", "updatedAt", "createdAt", "isArchived", "originalFileName", thumbhash, "isOffline", "libraryId", "isExternal", "deletedAt", "localDateTime", "stackId", "duplicateId", status, checksum, "previewPath") FROM stdin;`,
	aid + "\t" + uid + "\tVIDEO\tupload/upload/" + uid + "/aa/aa/x.mp4\t2024-05-01 22:30:00.5+02\t2024-05-01 20:30:00+00\tt\t0:01:02.345000\tt\t\\N\t2024-05-01 20:30:00+00\t2024-05-01 20:30:00+00\tt\tfilm\\tz tabem.mp4\t\\\\x0102\tf\t\\N\tf\t\\N\t2024-05-01 22:30:00.5+00\t\\N\t\\N\tactive\t\\\\xff\tupload/thumbs/p.jpeg", `\.`,
	`COPY public.exif ("assetId", make, "exifImageWidth", "exifImageHeight", orientation, latitude, longitude, "fNumber") FROM stdin;`, aid + "\tCanon\t4000\t3000\t6\t50.5\t0\tNaN", `\.`,
	`COPY public.smart_search ("assetId", embedding) FROM stdin;`, aid + "\t[" + strings.Repeat("0.1,", 1<<20) + "1]", `\.`,
	`COPY public.asset_faces ("assetId", "personId", "imageWidth", id) FROM stdin;`, aid + "\t" + pid + "\t100\tf1", `\.`,
	`COPY public.person (id, "ownerId", name) FROM stdin;`, pid + "\t" + uid + "\tŁucja", `\.`,
	`COPY public.users (id, email, "isAdmin", "createdAt", name, "deletedAt") FROM stdin;`, uid + "\ta@b.pl\tt\t2023-01-01 00:00:00+00\tAdam\t\\N", `\.`, ""}, "\n")

func write(t *testing.T, path, text string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestOldSchema(t *testing.T) {
	dir := t.TempDir()
	dump, index := write(t, filepath.Join(dir, "d.sql"), oldDump), filepath.Join(dir, "index.bin")
	for _, pass := range []string{"import", "index"} {
		l, err := OpenLibrary(dump, index, &atomic.Int64{})
		if err != nil {
			t.Fatal(pass, err)
		}
		a := l.byID[aid]
		if a == nil || a.Name != "film\tz tabem.mp4" || a.Duration != 62345 || a.Visibility != "archive" || a.W != 3000 || a.H != 4000 ||
			a.Checksum != "/w==" || len(a.Faces) != 1 || len(a.Files) != 1 || a.Files[0].Type != "preview" || a.Exif.Lat != (Num{50.5, true}) || a.Exif.Lon != (Num{0, true}) || a.Exif.FNumber.OK {
			t.Fatalf("%s: %+v", pass, a)
		}
		if iso(a.FileCreated) != "2024-05-01T20:30:00.500Z" || iso(a.Local) != "2024-05-01T22:30:00.500Z" {
			t.Fatal(pass, iso(a.FileCreated), iso(a.Local))
		}
		al := l.Albums[0]
		if al.Description != "dwie\nlinie" || len(al.Assets) != 1 || len(al.Users) != 1 || al.Users[0].Role != "owner" {
			t.Fatalf("%s: %+v", pass, al)
		}
		if l.person[uid+"/"+pid].Name != "Łucja" {
			t.Fatal("person")
		}
	}
}

func TestBrokenDumps(t *testing.T) {
	dir := t.TempDir()
	for name, text := range map[string]string{
		"cut":    oldDump[:strings.Index(oldDump, "Stary")],
		"custom": "PGDMP\x01\x0e",
		"other":  "COPY public.things (id) FROM stdin;\n1\n\\.\n",
		"empty":  "",
	} {
		if _, err := BuildLibrary(write(t, filepath.Join(dir, name+".sql"), text), &atomic.Int64{}); err == nil {
			t.Error(name, "accepted")
		}
	}
}

func TestResolver(t *testing.T) {
	root := t.TempDir()
	media := filepath.Join(root, "backup")
	a := write(t, filepath.Join(media, "upload", "u", "x.jpg"), "a")
	b := write(t, filepath.Join(media, "library", "admin", "2024", "y.jpg"), "b")
	c := write(t, filepath.Join(root, "zewnetrzne", "2010", "z.jpg"), "c")
	r := NewResolver(media, media)
	for in, want := range map[string]string{
		"/data/upload/u/x.jpg":                         a,
		"upload/upload/u/x.jpg":                        a,
		"/usr/src/app/upload/upload/u/x.jpg":           a,
		"/usr/src/app/upload/library/admin/2024/y.jpg": b,
		"/mnt/zewnetrzne/2010/z.jpg":                   c,
		"/data/upload/../../../etc/passwd":             "",
		"/data/upload/u/none.jpg":                      "",
		"x.jpg":                                        "",
		"":                                             "",
	} {
		for range 2 {
			if got := r.Find(in); got != want {
				t.Errorf("%s: got %q, want %q", in, got, want)
			}
		}
	}
}

func TestDiscover(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "immich", "upload", "u", "x.jpg"), "a")
	write(t, filepath.Join(root, "immich", "upload", "u", "trap.sql"), "a")
	write(t, filepath.Join(root, "immich", "backups", "immich-db-backup-20251201T020000-v2.3.0-pg14.sql.gz"), "a")
	want := write(t, filepath.Join(root, "immich", "backups", "immich-db-backup-20261201T020000-v4.0.1-pg18.sql.gz"), "a")
	write(t, filepath.Join(root, "immich", "backups", "immich-db-backup-1700000000000.sql.gz"), "a")
	for _, from := range []string{root, filepath.Join(root, "immich")} {
		if d, m := Discover(from); len(d) != 3 || d[0] != want || len(m) == 0 || m[0] != filepath.Join(root, "immich") {
			t.Errorf("from %s: %s, %s", from, d, m)
		}
	}
}

// The layout of Immich's own example.env: UPLOAD_LOCATION=./library
func TestDiscoverDefaultLayout(t *testing.T) {
	root := t.TempDir()
	app := filepath.Join(root, "immich-app")
	media := filepath.Join(app, "library")
	write(t, filepath.Join(media, "upload", "u", "x.jpg"), "a")
	write(t, filepath.Join(media, "library", "admin", "y.jpg"), "a")
	want := write(t, filepath.Join(media, "backups", "immich-db-backup-20261201T020000-v4.0.1-pg18.sql.gz"), "a")
	write(t, filepath.Join(media, "backups", "._immich-db-backup-20261201T020000-v4.0.1-pg18.sql.gz"), "a")
	for _, from := range []string{root, app, media} {
		if d, m := Discover(from); len(d) != 1 || d[0] != want || len(m) != 1 || m[0] != media {
			t.Errorf("from %s: %s, %s", from, d, m)
		}
	}
	if got := MediaRoot(app); got != media {
		t.Error(got)
	}
	only := t.TempDir() // a backup of the originals alone
	write(t, filepath.Join(only, "library", "admin", "2024", "y.jpg"), "a")
	if _, m := Discover(only); len(m) != 1 || m[0] != only {
		t.Error(m)
	}
}

func testView(t *testing.T, assets ...*Asset) (*View, string) {
	dir := t.TempDir()
	u := &User{ID: uid}
	l := &Library{Assets: assets, Users: []*User{u}, Stacks: map[string]string{}}
	l.link()
	s := &Server{exeDir: dir, dataDir: filepath.Join(dir, dataDirName), genSlots: make(chan struct{}, 1)}
	return &View{s, l, u, NewResolver(dir, dir)}, dir
}

func TestDownloads(t *testing.T) {
	edited := &Asset{ID: "edited", Owner: uid, Type: "IMAGE", Name: "a.png", Path: "/data/upload/u/a.png", Edited: true, LiveVideo: "motion", Visibility: "timeline",
		Files: []AssetFile{{"fullsize", "/data/thumbs/u/a_edited.jpeg", true}}}
	motion := &Asset{ID: "motion", Owner: uid, Type: "VIDEO", Name: "a.mov", Path: "/data/upload/u/a.mov", Visibility: "hidden"}
	external := &Asset{ID: "ext", Owner: uid, Type: "IMAGE", Name: "b.jpg", Path: "/mnt/other/upload/u/b.jpg", Library: "x", Exif: Exif{Size: 99}, Visibility: "timeline"}
	v, dir := testView(t, edited, motion, external)
	write(t, filepath.Join(dir, "upload", "u", "a.png"), "original")
	write(t, filepath.Join(dir, "thumbs", "u", "a_edited.jpeg"), "edited")
	write(t, filepath.Join(dir, "upload", "u", "b.jpg"), "someone else's file")
	get := func(method, url, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		v.api(w, httptest.NewRequest(method, url, strings.NewReader(body)))
		return w
	}
	if w := get("GET", "/api/assets/edited/original?edited=true", ""); w.Body.String() != "edited" || !strings.Contains(w.Header().Get("Content-Disposition"), "a.jpeg") {
		t.Error(w.Body, w.Header())
	}
	if w := get("GET", "/api/assets/edited/original", ""); w.Body.String() != "original" {
		t.Error(w.Body)
	}
	if w := get("GET", "/api/assets/ext/original", ""); w.Code != 404 {
		t.Error("a different file with the same name was served")
	}
	var info struct{ Archives []struct{ AssetIds []string } }
	json.Unmarshal(get("POST", "/api/download/info", `{"assetIds":["edited"]}`).Body.Bytes(), &info)
	if len(info.Archives) != 1 || len(info.Archives[0].AssetIds) != 2 {
		t.Error(info)
	}
	if w := get("POST", "/api/search/metadata", `{"ocr":"abc"}`); !strings.Contains(w.Body.String(), `"count":0`) {
		t.Error(w.Body)
	}
}

func TestLockedAndMisplacedFiles(t *testing.T) {
	day := time.Date(2020, 5, 1, 12, 0, 0, 0, time.UTC).UnixMilli()
	locked := &Asset{ID: "locked", Owner: uid, Type: "IMAGE", Name: "l.jpg", Visibility: "locked", Stack: "st"}
	open := &Asset{ID: "open", Owner: uid, Type: "IMAGE", Name: "o.jpg", Visibility: "timeline", Stack: "st", Local: day}
	moved := &Asset{ID: "moved", Owner: uid, Type: "IMAGE", Name: "IMG_1.jpg", Path: "/data/library/admin/2024/IMG_1.jpg", Visibility: "timeline", Exif: Exif{Size: 99}}
	cut := &Asset{ID: "cut", Owner: uid, Type: "IMAGE", Name: "c.jpg", Path: "/data/upload/u/c.jpg", Visibility: "timeline", Exif: Exif{Size: 99}}
	v, dir := testView(t, locked, open, moved, cut)
	write(t, filepath.Join(dir, "2024", "IMG_1.jpg"), "another photo")
	write(t, filepath.Join(dir, "upload", "u", "c.jpg"), "cut short")
	get := func(url string) string {
		w := httptest.NewRecorder()
		v.api(w, httptest.NewRequest("GET", url, nil))
		return w.Body.String()
	}
	if v.source(moved) != "" || v.source(cut) == "" {
		t.Error("wrong original", v.source(moved), v.source(cut))
	}
	if b := get("/api/stacks/st"); strings.Contains(b, "l.jpg") || !strings.Contains(b, "o.jpg") {
		t.Error("stack:", b)
	}
	v.unlock()
	if b := get("/api/stacks/st"); !strings.Contains(b, "l.jpg") {
		t.Error("unlocked stack:", b)
	}
	v.unlockedUntil.Store(time.Now().Add(-time.Second).UnixMilli())
	if v.asset(nil, "locked") != nil || v.isUnlocked() {
		t.Error("still unlocked")
	}
	var ms, again []struct{ ID string }
	json.Unmarshal([]byte(get("/api/memories?for=2026-05-01")), &ms)
	if len(ms) != 1 {
		t.Fatal(ms)
	}
	if json.Unmarshal([]byte(get("/api/memories?id="+ms[0].ID)), &again); len(again) != 1 || again[0] != ms[0] {
		t.Error("memory after a reload:", again)
	}
	if json.Unmarshal([]byte(get("/api/memories?id=other")), &again); len(again) != 0 {
		t.Error(again)
	}
}

func TestDamagedFileInArchive(t *testing.T) {
	bad := &Asset{ID: "bad", Owner: uid, Type: "IMAGE", Name: "bad.jpg", Path: "/data/upload/u/bad.jpg", Visibility: "timeline"}
	good := &Asset{ID: "good", Owner: uid, Type: "IMAGE", Name: "good.jpg", Path: "/data/upload/u/good.jpg", Visibility: "timeline"}
	v, dir := testView(t, bad, good)
	write(t, filepath.Join(dir, "upload", "u", "bad.jpg"), "x")
	write(t, filepath.Join(dir, "upload", "u", "good.jpg"), "good")
	openFile = func(p string) (io.ReadCloser, error) {
		if strings.HasSuffix(p, "bad.jpg") {
			return io.NopCloser(io.MultiReader(strings.NewReader("half"), iotest.ErrReader(errors.New("bad sector")))), nil
		}
		return os.Open(p)
	}
	defer func() { openFile = func(p string) (io.ReadCloser, error) { return os.Open(p) } }()
	w := httptest.NewRecorder()
	v.archive(w, httptest.NewRequest("POST", "/", nil), []string{"bad", "good"}, "", false)
	z, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil || len(z.File) != 3 || z.File[1].Name != "good.jpg" {
		t.Fatal(err, z)
	}
	f, _ := z.File[2].Open()
	if b, _ := io.ReadAll(f); !strings.Contains(string(b), "bad.jpg") {
		t.Error(string(b))
	}
}

func TestCancelledThumbnail(t *testing.T) {
	v, _ := testView(t)
	v.genSlots <- struct{}{} // busy
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	render := func() (image.Image, error) { return image.NewRGBA(image.Rect(0, 0, 2, 2)), nil }
	if _, err := v.cached(ctx, "400", "abcdef", render); err == nil {
		t.Fatal("did not give up")
	}
	<-v.genSlots
	if p, err := v.cached(context.Background(), "400", "abcdef", render); err != nil || !isFile(p) {
		t.Fatal(p, err)
	}
}

func getJSON(t *testing.T, v *View, url string, out any) {
	t.Helper()
	w := httptest.NewRecorder()
	v.api(w, httptest.NewRequest("GET", url, nil))
	if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
		t.Fatal(url, err, w.Body)
	}
}

type withID struct{ ID string }

func ids(as []withID) string {
	out := []string{}
	for _, a := range as {
		out = append(out, a.ID)
	}
	return strings.Join(out, " ")
}

// People reach into the photos of partners and shared albums, and count only what their page shows.
func TestPeopleOfOthers(t *testing.T) {
	photo := func(id, owner, visibility string, face int32) *Asset {
		return &Asset{ID: id, Owner: owner, Type: "IMAGE", Visibility: visibility, Faces: []int32{face},
			Exif: Exif{Lat: Num{1, true}, Lon: Num{2, true}}}
	}
	v, _ := testView(t, photo("mine", uid, "timeline", 0), photo("partner", "p", "timeline", 1), photo("shared", "s", "timeline", 2),
		photo("stranger", "x", "timeline", 3), photo("archived", uid, "archive", 4))
	l := v.library
	for _, id := range []string{"mine", "partner", "shared", "stranger"} {
		l.Faces = append(l.Faces, Face{Asset: id, Person: "ala"})
	}
	l.Faces = append(l.Faces, Face{Asset: "archived", Person: "ola"})
	l.People = []*Person{{ID: "ala", Owner: uid, Name: "Ala"}, {ID: "ola", Owner: uid, Name: "Ola"}}
	l.Partners = []Partner{{By: "p", With: uid}} // not shown in the main timeline
	l.Albums = []*Album{{ID: "al", Users: []AlbumUser{{"s", "owner"}, {uid, "viewer"}}, Assets: []string{"shared"}}}
	l.link()

	var bucket struct{ ID []string }
	getJSON(t, v, "/api/timeline/bucket?timeBucket=1970-01-01&visibility=timeline&withPartners=true&personId=ala", &bucket)
	if got := strings.Join(bucket.ID, " "); got != "mine partner shared" {
		t.Error("photos of a person:", got)
	}
	var stats struct{ Assets int }
	if getJSON(t, v, "/api/people/ala/statistics", &stats); stats.Assets != 3 {
		t.Error("count of a person:", stats)
	}
	var people struct{ People []withID }
	if getJSON(t, v, "/api/people", &people); ids(people.People) != "ala" { // the page of "ola" would be empty
		t.Error("people:", people)
	}
	var markers []withID
	if getJSON(t, v, "/api/map/markers", &markers); ids(markers) != "mine" {
		t.Error("map:", markers)
	}
	if getJSON(t, v, "/api/map/markers?withSharedAlbums=true", &markers); ids(markers) != "mine shared" {
		t.Error("map with shared albums:", markers)
	}
	// the list beside the map follows the same setting, see MapTimelinePanel in web/patch.mjs
	for box, want := range map[string]string{"1,0,3,2": "mine archived", "1,0,3,2,shared": "mine shared archived", "5,5,6,6,shared": ""} {
		getJSON(t, v, "/api/timeline/bucket?timeBucket=1970-01-01&bbox="+box, &bucket)
		if got := strings.Join(bucket.ID, " "); got != want {
			t.Errorf("list beside the map, %s: %s", box, got)
		}
	}
	// what others have archived or deleted is not shown
	l.byID["shared"].Visibility = "archive"
	getJSON(t, v, "/api/timeline/bucket?timeBucket=1970-01-01&personId=ala", &bucket)
	if got := strings.Join(bucket.ID, " "); got != "mine" {
		t.Error("archived by others:", got)
	}
}

func TestAlbumCoverAndStatistics(t *testing.T) {
	v, _ := testView(t,
		&Asset{ID: "newest", Owner: uid, Visibility: "timeline", FileCreated: 3},
		&Asset{ID: "motion", Owner: uid, Visibility: "hidden", FileCreated: 4},
		&Asset{ID: "locked", Owner: uid, Visibility: "locked", FileCreated: 5},
		&Asset{ID: "trashed", Owner: uid, Visibility: "timeline", Deleted: true, FileCreated: 6},
		&Asset{ID: "old", Owner: uid, Visibility: "timeline", FileCreated: 1})
	all := []string{"motion", "locked", "trashed", "old", "newest"}
	for thumb, want := range map[string]string{"old": "old", "": "newest", "gone": "newest", "motion": "newest", "locked": "newest", "trashed": "newest"} {
		if got := v.albumDto(&Album{Thumb: thumb, Assets: all})["albumThumbnailAssetId"]; got != want {
			t.Errorf("cover %q: got %v, want %s", thumb, got, want)
		}
	}
	mine, other := AlbumUser{uid, "owner"}, AlbumUser{"x", "owner"}
	v.library.Albums = []*Album{{Users: []AlbumUser{mine}}, {Users: []AlbumUser{other, {uid, "viewer"}}}, {Users: []AlbumUser{other, {uid, "viewer"}}}}
	var n struct{ Owned, Shared, NotShared int }
	if getJSON(t, v, "/api/albums/statistics", &n); n.Owned != 1 || n.Shared != 2 || n.NotShared != 1 {
		t.Errorf("%+v", n)
	}
}

func TestMemories(t *testing.T) {
	day := time.Date(2020, 5, 1, 12, 0, 0, 0, time.UTC).UnixMilli()
	v, _ := testView(t,
		&Asset{ID: "late", Owner: uid, Type: "IMAGE", Visibility: "timeline", Local: day + 5, FileCreated: day + 5},
		&Asset{ID: "hidden", Owner: uid, Type: "IMAGE", Visibility: "timeline", Local: day + 1, FileCreated: day + 1, Faces: []int32{0}},
		&Asset{ID: "early", Owner: uid, Type: "IMAGE", Visibility: "timeline", Local: day, FileCreated: day})
	l := v.library
	l.Faces = []Face{{Asset: "hidden", Person: "ex"}}
	l.People = []*Person{{ID: "ex", Owner: uid, Hidden: true}}
	local := time.Local
	time.Local = time.FixedZone("CET", 3600)
	defer func() { time.Local = local }()
	show, soon := time.Now().Add(30*time.Minute).UnixMilli(), time.Now().Add(90*time.Minute).UnixMilli() // Immich stores the local time as UTC
	all := []string{"late", "hidden", "early"}
	l.Memories = []*Memory{
		{ID: "2019", Owner: uid, Data: "{}", At: 1, Show: show, Assets: all}, {ID: "2021", Owner: uid, Data: "{}", At: 3, Show: show, Assets: all},
		{ID: "2020", Owner: uid, Data: "{}", At: 2, Show: show, Assets: all}, {ID: "tomorrow", Owner: uid, Data: "{}", Show: soon, Assets: all},
		{ID: "ex", Owner: uid, Data: "{}", Show: show, Assets: []string{"hidden"}}}
	l.link()
	var ms []struct {
		ID     string
		Assets []withID
	}
	if getJSON(t, v, "/api/memories?for=2026-05-01", &ms); len(ms) != 1 || ids(ms[0].Assets) != "early late" {
		t.Error("on this day:", ms)
	}
	getJSON(t, v, "/api/memories?isUpcoming=false", &ms)
	if len(ms) != 3 || ms[0].ID != "2021" || ms[1].ID != "2020" || ms[2].ID != "2019" || ids(ms[0].Assets) != "early late" {
		t.Error("saved:", ms)
	}
}

func TestNamesInArchive(t *testing.T) {
	assets, list := []*Asset{}, []string{}
	for i, n := range []string{"a.jpg", "a.jpg", "a+1.jpg", "A.JPG", "12:30.jpg", "CON.jpg", "nul", "com1.tar.gz", "end.", "end ", "..", "console.jpg"} {
		id := string(rune('a' + i))
		assets, list = append(assets, &Asset{ID: id, Owner: uid, Name: n, Path: "/data/upload/u/" + id, Visibility: "timeline"}), append(list, id)
	}
	v, dir := testView(t, assets...)
	for _, id := range list {
		write(t, filepath.Join(dir, "upload", "u", id), id)
	}
	w := httptest.NewRecorder()
	v.archive(w, httptest.NewRequest("POST", "/", nil), list, "", false)
	z, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil || len(z.File) != len(list) {
		t.Fatal(err, z)
	}
	if last := z.File[len(z.File)-1].Name; last != "console.jpg" {
		t.Error("changed for no reason:", last)
	}
	seen := map[string]bool{}
	for _, f := range z.File {
		if n := strings.ToLower(f.Name); seen[n] || strings.Contains(n, ":") || strings.HasPrefix(n, "con.") || strings.HasPrefix(n, "nul") || strings.HasPrefix(n, "com1.") || strings.TrimRight(n, ". ") != n {
			t.Error("Windows cannot unpack", f.Name)
		} else {
			seen[n] = true
		}
	}
}

// Scans often have only a date, so their time is exactly midnight.
func TestOrderBefore1970(t *testing.T) {
	at := func(id string, d, h int) *Asset {
		ms := time.Date(1965, 1, d, h, 0, 0, 0, time.UTC).UnixMilli()
		return &Asset{ID: id, Owner: uid, Type: "IMAGE", Visibility: "timeline", Local: ms, FileCreated: ms}
	}
	// taken in another time zone: later on the clock of that day, but earlier in absolute time
	abroad := at("abroad", 2, 10)
	abroad.FileCreated -= 14 * 3600000
	v, _ := testView(t, at("noon", 2, 12), at("midnight", 2, 0), abroad, at("before", 1, 23))
	var bucket struct{ ID []string }
	getJSON(t, v, "/api/timeline/bucket?timeBucket=1965-01-01&visibility=timeline", &bucket)
	if got := strings.Join(bucket.ID, " "); got != "noon midnight abroad before" {
		t.Error(got)
	}
}

func TestStackCountWithoutLocked(t *testing.T) {
	v, _ := testView(t, &Asset{ID: "a", Owner: uid, Visibility: "timeline", Stack: "st"}, &Asset{ID: "b", Owner: uid, Visibility: "timeline", Stack: "st"},
		&Asset{ID: "c", Owner: uid, Visibility: "locked", Stack: "st"})
	v.library.Stacks["st"] = "a"
	var bucket struct{ Stack [][]string }
	getJSON(t, v, "/api/timeline/bucket?timeBucket=1970-01-01&visibility=timeline&withStacked=true", &bucket)
	if len(bucket.Stack) != 1 || bucket.Stack[0][1] != "2" {
		t.Error(bucket)
	}
}
