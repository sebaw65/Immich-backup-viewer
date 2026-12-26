package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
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
	`COPY public.exif ("assetId", make, "exifImageWidth", "exifImageHeight", orientation, latitude) FROM stdin;`, aid + "\tCanon\t4000\t3000\t6\t50.5", `\.`,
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
			a.Checksum != "/w==" || len(a.Faces) != 1 || len(a.Files) != 1 || a.Files[0].Type != "preview" || *a.Exif.Lat != 50.5 {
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
		if dump, media := Discover(from); dump != want || media != filepath.Join(root, "immich") {
			t.Errorf("from %s: %s, %s", from, dump, media)
		}
	}
}
