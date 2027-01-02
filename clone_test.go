package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type cloneState struct {
	Phase, Message string
	ID             int
	Warnings       []string
	Targets        []struct {
		Path, Error                                       string
		Files, Same, Kept, Extra, Done, Deleted, Problems int
		Notes                                             []string
	}
}

func cloneWait(t *testing.T, s *Server) (st cloneState) {
	t.Helper()
	for range 1000 {
		r := callViewer(s, "GET", "clone/state", "")
		st = cloneState{}
		if err := json.Unmarshal(r.Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
		if st.Phase != "checking" && st.Phase != "copying" {
			return st
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the copy does not end")
	return
}

func cloneCheck(t *testing.T, s *Server, mirror bool, source string, targets ...string) cloneState {
	t.Helper()
	b, _ := json.Marshal(M{"source": source, "targets": targets, "overwrite": true, "mirror": mirror})
	if r := callViewer(s, "POST", "clone/check", string(b)); r.Code != 204 {
		t.Fatalf("check: %d %s", r.Code, r.Body)
	}
	return cloneWait(t, s)
}

func cloneRun(t *testing.T, s *Server, mirror bool, source string, targets ...string) cloneState {
	t.Helper()
	st := cloneCheck(t, s, mirror, source, targets...)
	if st.Phase != "ready" {
		t.Fatalf("not ready: %+v", st)
	}
	if r := callViewer(s, "POST", "clone/start", fmt.Sprintf(`{"id":%d}`, st.ID)); r.Code != 204 {
		t.Fatalf("start: %d %s", r.Code, r.Body)
	}
	return cloneWait(t, s)
}

// tree returns all files below a folder with their contents.
func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	m := map[string]string{}
	err := filepath.WalkDir(root, func(p string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		rel, _ := filepath.Rel(root, p)
		m[filepath.ToSlash(rel)] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func cloneSource(t *testing.T) (*Server, string, string) {
	dir := t.TempDir()
	src := filepath.Join(dir, "źródło")
	old := time.Date(2020, 5, 1, 10, 0, 0, 0, time.UTC)
	for _, n := range []string{"upload/a/1.jpg", "upload/a/2.jpg", "thumbs/x/1.webp", "backups/immich-db-backup-1.sql.gz"} {
		os.Chtimes(write(t, filepath.Join(src, filepath.FromSlash(n)), "content of "+n), old, old)
	}
	write(t, filepath.Join(src, "upload", "big.mp4"), strings.Repeat("0123456789", 300_000)) // several reads
	write(t, filepath.Join(src, dataDirName, "index.bin"), "not part of the backup")
	return &Server{dataDir: t.TempDir()}, src, dir
}

func TestCloneToSeveralPlaces(t *testing.T) {
	s, src, dir := cloneSource(t)
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	write(t, filepath.Join(b, "upload", "a", "1.jpg"), "older")
	write(t, filepath.Join(b, "upload", "a", "gone.jpg"), "deleted in Immich")
	write(t, filepath.Join(b, "upload", "a", "2.jpg"+partSuffix), "half a fi")

	st := cloneCheck(t, s, false, src, a, b)
	if len(st.Targets) != 2 || st.Targets[0].Files != 5 || st.Targets[1].Files != 5 || len(st.Warnings) != 0 {
		t.Fatalf("plan: %+v", st)
	}
	if isDir(a) || tree(t, b)["upload/a/1.jpg"] != "older" {
		t.Fatal("the check changed something")
	}
	if r := callViewer(s, "POST", "clone/start", fmt.Sprintf(`{"id":%d}`, st.ID-1)); r.Code != 400 {
		t.Fatal("an older check was accepted")
	}
	st = cloneRun(t, s, false, src, a, b)
	want := tree(t, src)
	delete(want, dataDirName+"/index.bin")
	if got := tree(t, a); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("a: %d files, want %d; %+v", len(got), len(want), st)
	}
	want["upload/a/gone.jpg"] = "deleted in Immich"
	if got := tree(t, b); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("b: %d files, want %d; %+v", len(got), len(want), st)
	}
	if st.Phase != "done" || st.Message != "" || st.Targets[0].Done != 5 || st.Targets[0].Problems+st.Targets[1].Problems != 0 {
		t.Errorf("result: %+v", st)
	}
	if info, err := os.Stat(filepath.Join(a, "upload", "a", "1.jpg")); err != nil || info.ModTime().UTC().Year() != 2020 {
		t.Error("the file time is not kept")
	}
	// the second time there is nothing to do
	if st = cloneCheck(t, s, false, src, a, b); st.Targets[0].Files != 0 || st.Targets[0].Same != 5 || st.Targets[1].Files != 0 || st.Targets[1].Extra != 0 {
		t.Errorf("second check: %+v", st)
	}
}

func TestCloneMirror(t *testing.T) {
	s, src, dir := cloneSource(t)
	a := filepath.Join(dir, "a")
	write(t, filepath.Join(a, "upload", "old", "deep", "x.jpg"), "gone")
	write(t, filepath.Join(a, "upload", "A", "1.JPG"), "the same name on most disks")
	write(t, filepath.Join(a, "Music", "song.mp3"), "not from Immich")
	write(t, filepath.Join(a, "letter.txt"), "not from Immich")
	st := cloneRun(t, s, true, src, a)
	got := tree(t, a)
	if st.Targets[0].Deleted != 1 || got["upload/old/deep/x.jpg"] != "" || isDir(filepath.Join(a, "upload", "old")) {
		t.Errorf("not deleted: %+v", st)
	}
	if got["Music/song.mp3"] == "" || got["letter.txt"] == "" || !isFile(filepath.Join(a, "upload", "a", "1.jpg")) {
		t.Errorf("too much deleted: %v", st)
	}

	// a file that cannot be copied stops the deleting
	write(t, filepath.Join(a, "upload", "old.jpg"), "gone")
	write(t, filepath.Join(src, "upload", "new.jpg"), "new")
	write(t, filepath.Join(a, "upload", "new.jpg", "folder in the way"), "x")
	st = cloneRun(t, s, true, src, a)
	if st.Targets[0].Problems == 0 || st.Targets[0].Deleted != 0 || !isFile(filepath.Join(a, "upload", "old.jpg")) {
		t.Errorf("deleted after a problem: %+v", st)
	}

	// an empty source, such as a disk that is not mounted, must not empty the copy
	empty := filepath.Join(dir, "empty")
	os.Mkdir(empty, 0o755)
	if st = cloneCheck(t, s, true, empty, a); st.Phase == "ready" || st.Message == "" {
		t.Errorf("an empty source was accepted: %+v", st)
	}
}

func TestCloneMissingTarget(t *testing.T) {
	s, src, dir := cloneSource(t)
	a, missing := filepath.Join(dir, "a"), filepath.Join(dir, "unplugged", "immich")
	st := cloneRun(t, s, false, src, missing, a)
	if st.Targets[0].Error == "" || st.Targets[1].Done != 5 || isDir(filepath.Dir(missing)) {
		t.Errorf("%+v", st)
	}
}

func TestClonePlaces(t *testing.T) {
	_, src, dir := cloneSource(t)
	a := filepath.Join(dir, "a")
	bad := [][]string{{}, {""}, {"relative"}, {src}, {dir}, {filepath.Join(src, "upload", "new")}, {a, a}, {a, filepath.Join(a, "b")}}
	link := filepath.Join(dir, "link")
	if os.Symlink(src, link) == nil {
		bad = append(bad, []string{link}, []string{filepath.Join(link, "new")})
	}
	if runtime.GOOS != "linux" {
		bad = append(bad, []string{strings.ToUpper(src)})
	}
	for _, targets := range bad {
		if _, err := checkPlaces(cloneSettings{Source: src, Targets: targets}); err == nil {
			t.Errorf("accepted %q", targets)
		}
	}
	got, err := checkPlaces(cloneSettings{Source: ` "` + src + `" `, Targets: []string{a, "", a + "2"}})
	if err != nil || got.Source != src || len(got.Targets) != 2 {
		t.Errorf("%+v %v", got, err)
	}
}

func TestCloneLinksInSource(t *testing.T) {
	s, src, dir := cloneSource(t)
	if err := os.Symlink(dir, filepath.Join(src, "library")); err != nil {
		t.Skip(err)
	}
	a := filepath.Join(dir, "a")
	write(t, filepath.Join(a, "upload", "old.jpg"), "gone")
	if st := cloneCheck(t, s, true, src, a); len(st.Warnings) != 1 || st.Targets[0].Extra != 0 {
		t.Errorf("%+v", st)
	}
}

func TestCloneFolders(t *testing.T) {
	_, src, dir := cloneSource(t)
	if len(disks()) == 0 {
		t.Error("no disks")
	}
	m, err := listFolders(src)
	if err != nil || m["up"] != dir || len(m["folders"].([]folder)) != 4 {
		t.Errorf("%v %v", m, err)
	}
	if n, err := freeSpace(dir); err != nil || n <= 0 {
		t.Errorf("free space: %d %v", n, err)
	}
}

func TestCloneAtOnce(t *testing.T) {
	s, src, dir := cloneSource(t)
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for i := range 300 { // many folders, as Immich has
		write(t, filepath.Join(src, "thumbs", fmt.Sprintf("%02x", i%16), fmt.Sprint(i), "t.webp"), fmt.Sprint("thumb ", i))
	}
	write(t, filepath.Join(b, "upload", "a", "1.jpg"), "older")
	write(t, filepath.Join(b, "upload", "a", "gone.jpg"), "deleted in Immich")
	write(t, filepath.Join(b, "upload", "a", "left.jpg"+partSuffix), "half a fi")
	run := func(mirror bool, targets ...string) (int, cloneState) {
		body, _ := json.Marshal(M{"source": src, "targets": targets, "overwrite": true, "mirror": mirror})
		r := callViewer(s, "POST", "clone/copy", string(body))
		return r.Code, cloneWait(t, s)
	}
	code, st := run(false, a, filepath.Join(dir, "unplugged", "x"), b)
	want := tree(t, src)
	delete(want, dataDirName+"/index.bin")
	if got := tree(t, a); code != 204 || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("a: %d files, want %d; %+v", len(got), len(want), st)
	}
	want["upload/a/gone.jpg"] = "deleted in Immich"
	if got := tree(t, b); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("b: %d files, want %d; %+v", len(got), len(want), st)
	}
	if st.Phase != "done" || st.Message != "" || st.Targets[0].Done != 305 || st.Targets[0].Problems != 0 || st.Targets[1].Error == "" {
		t.Errorf("result: %+v", st)
	}
	if _, st = run(false, a, b); st.Targets[0].Files != 0 || st.Targets[0].Same != 305 || st.Targets[1].Files != 0 {
		t.Errorf("second run: %+v", st)
	}
	// deleting, also of a whole folder
	write(t, filepath.Join(a, "upload", "old", "deep", "x.jpg"), "gone")
	write(t, filepath.Join(a, "Music", "song.mp3"), "not from Immich")
	write(t, filepath.Join(a, "letter.txt"), "not from Immich")
	_, st = run(true, a, b)
	delete(want, "upload/a/gone.jpg")
	if got := tree(t, b); st.Targets[1].Deleted != 1 || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("b not mirrored: %+v", st)
	}
	want["Music/song.mp3"], want["letter.txt"] = "not from Immich", "not from Immich"
	if got := tree(t, a); st.Targets[0].Deleted != 1 || fmt.Sprint(got) != fmt.Sprint(want) || isDir(filepath.Join(a, "upload", "old")) {
		t.Errorf("a not mirrored: %+v", st)
	}
	// after a problem nothing is deleted
	write(t, filepath.Join(a, "upload", "old.jpg"), "gone")
	write(t, filepath.Join(src, "upload", "new.jpg"), "new")
	write(t, filepath.Join(a, "upload", "new.jpg", "folder in the way"), "x")
	if _, st = run(true, a); st.Targets[0].Problems == 0 || st.Targets[0].Deleted != 0 || !isFile(filepath.Join(a, "upload", "old.jpg")) {
		t.Errorf("deleted after a problem: %+v", st)
	}
	// a folder too deep in an earlier copy
	if code, _ = run(false, filepath.Join(b, "thumbs")); code != 400 {
		t.Error("a target with another layout was accepted")
	}
	if st = cloneCheck(t, s, false, src, filepath.Join(b, "thumbs")); len(st.Warnings) != 1 {
		t.Errorf("no warning about the layout: %+v", st)
	}
}

func TestCloneStop(t *testing.T) {
	s, src, dir := cloneSource(t)
	for i := range 2000 {
		write(t, filepath.Join(src, "thumbs", fmt.Sprint(i), "t.webp"), "x")
	}
	for _, action := range []string{"clone/check", "clone/copy"} {
		b, _ := json.Marshal(M{"source": src, "targets": []string{filepath.Join(dir, "a")}})
		if r := callViewer(s, "POST", action, string(b)); r.Code != 204 {
			t.Fatal(r.Body)
		}
		callViewer(s, "POST", "clone/stop", "{}")
		if st := cloneWait(t, s); st.Message == "" {
			t.Errorf("%s not stopped: %+v", action, st)
		}
	}
	for i := 0; s.active.Load() != 0 && i < 100; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if s.active.Load() != 0 {
		t.Error("the program would not close")
	}
}

func TestCloneSafely(t *testing.T) {
	for _, check := range []bool{false, true} {
		s, src, dir := cloneSource(t)
		a := filepath.Join(dir, "a")
		write(t, filepath.Join(a, "upload", "a", "1.jpg"), "edited")
		write(t, filepath.Join(a, "upload", "a", "gone.jpg"), "deleted in Immich")
		write(t, filepath.Join(a, "thumbs", "X", "1.WEBP"), "the same name on some disks")
		_, err := os.Lstat(filepath.Join(a, "thumbs", "x", "1.webp"))
		sameName := err == nil
		// deleting without overwriting has no effect
		b, _ := json.Marshal(M{"source": src, "targets": []string{a}, "mirror": true, "check": check})
		if check {
			if r := callViewer(s, "POST", "clone/check", string(b)); r.Code != 204 {
				t.Fatal(r.Body)
			}
			if r := callViewer(s, "POST", "clone/start", fmt.Sprintf(`{"id":%d}`, cloneWait(t, s).ID)); r.Code != 204 {
				t.Fatal(r.Body)
			}
		} else if r := callViewer(s, "POST", "clone/copy", string(b)); r.Code != 204 {
			t.Fatal(r.Body)
		}
		st := cloneWait(t, s)
		got := tree(t, a)
		kept := 1
		if sameName {
			kept = 2
		}
		if got["upload/a/1.jpg"] != "edited" || got["upload/a/gone.jpg"] == "" || got["thumbs/X/1.WEBP"] != "the same name on some disks" {
			t.Errorf("check %v: changed what was there: %+v", check, st)
		}
		if got["upload/a/2.jpg"] == "" || st.Targets[0].Kept != kept || st.Targets[0].Done != 5-kept || st.Targets[0].Files != 5-kept || st.Targets[0].Problems != 0 {
			t.Errorf("check %v: %+v", check, st)
		}
	}
}
