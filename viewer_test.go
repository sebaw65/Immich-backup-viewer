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
