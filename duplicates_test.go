package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// fakeImmich has two accounts, "ka" and "kb" by API key. A also sees the photos of B as a partner.
func fakeImmich(t *testing.T) *httptest.Server {
	asset := func(owner, id, sum, extra string) string {
		return fmt.Sprintf(`{"id":"%s","ownerId":"%s","type":"IMAGE","checksum":"%s","originalPath":"/data/%s.jpg","originalFileName":"%s.jpg","localDateTime":"2026-01-01T10:00:00.000Z","libraryId":null,"isOffline":false,"isTrashed":false,"exifInfo":{"fileSizeInByte":1000}%s}`, id, owner, sum, id, id, extra)
	}
	b := []string{asset("B", "b1", "same", ""), asset("B", "b2", "external", `,"libraryId":"lib"`), asset("B", "b3", "onlyB", "")}
	pages := map[string][][]string{
		"ka timeline": {{asset("A", "a1", "onlyA", ""), b[0]}, {asset("A", "a2", "external", ""), b[2]}},
		"ka archive":  {{asset("A", "a3", "same", "")}},
		"kb timeline": {b},
		"kb archive":  {{}},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("x-api-key")
		user := map[string]string{"ka": "A", "kb": "B"}[key]
		switch {
		case key == "elsewhere":
			http.Redirect(w, r, "http://example.com/", 302)
		case user == "":
			http.Error(w, "{}", 401)
		case r.URL.Path == "/api/users/me":
			fmt.Fprintf(w, `{"id":"%s","name":"Konto %s","email":"x@example.com"}`, user, user)
		case r.URL.Path == "/api/search/metadata":
			var q struct {
				Page       int
				Visibility string
			}
			json.NewDecoder(r.Body).Decode(&q)
			p := pages[key+" "+q.Visibility]
			next := "null"
			if q.Page < len(p) {
				next = fmt.Sprintf(`"%d"`, q.Page+1)
			}
			fmt.Fprintf(w, `{"assets":{"items":[%s],"nextPage":%s}}`, strings.Join(p[q.Page-1], ","), next)
		case r.URL.Path == "/api/albums" && r.URL.Query().Get("assetId") == "a3":
			io := `[{"albumName":"Wakacje"}]`
			w.Write([]byte(io))
		case r.URL.Path == "/api/assets/b1/thumbnail" && key == "kb":
			w.Header().Set("Content-Type", "image/webp")
			w.Write([]byte("picture"))
		default:
			http.Error(w, "{}", 404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func callViewer(s *Server, method, action, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/_viewer/"+action, strings.NewReader(body))
	r.Header.Set("X-Viewer", "1")
	w := httptest.NewRecorder()
	s.viewer(w, r, strings.SplitN(action, "?", 2)[0])
	return w
}

func searchGroups(t *testing.T, s *Server, source string) []*Group {
	t.Helper()
	if w := callViewer(s, "POST", "duplicates/search", `{"source":"`+source+`"}`); w.Code != 204 {
		t.Fatal(w.Code, w.Body)
	}
	for range 500 {
		var st struct {
			Running bool
			Message string
		}
		json.Unmarshal(callViewer(s, "GET", "duplicates/state", "").Body.Bytes(), &st)
		if st.Message != "" {
			t.Fatal(st.Message)
		}
		if !st.Running {
			var gs []*Group
			if err := json.Unmarshal(callViewer(s, "GET", "duplicates/groups", "").Body.Bytes(), &gs); err != nil {
				t.Fatal(err)
			}
			return gs
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the search did not end")
	return nil
}

func TestDuplicatesOnServer(t *testing.T) {
	srv, dir := fakeImmich(t), t.TempDir()
	s := &Server{dataDir: dir}
	add := func(key string) *httptest.ResponseRecorder {
		return callViewer(s, "POST", "duplicates/account", fmt.Sprintf(`{"url":"%s/photos","key":"%s"}`, srv.URL, key))
	}
	if w := add("wrong"); w.Code != 400 || !strings.Contains(w.Body.String(), "klucza") {
		t.Error(w.Code, w.Body)
	}
	if w := add("elsewhere"); w.Code != 400 || !strings.Contains(w.Body.String(), "example.com") {
		t.Error(w.Code, w.Body)
	}
	if w := add("ka"); w.Code != 204 {
		t.Fatal(w.Code, w.Body)
	}
	if w := callViewer(s, "POST", "duplicates/search", `{"source":"server"}`); w.Code != 400 {
		t.Error("one account is not enough", w.Code)
	}
	if w := add("kb"); w.Code != 204 {
		t.Fatal(w.Code, w.Body)
	}
	gs := searchGroups(t, s, "server")
	if len(gs) != 1 || gs[0].Checksum != "same" || len(gs[0].Copies) != 2 || gs[0].Copies[0].ID != "a3" || gs[0].Copies[1].ID != "b1" || gs[0].Copies[1].Size != 1000 {
		t.Fatalf("%+v", gs)
	}
	if w := callViewer(s, "GET", "duplicates/albums?id=a3", ""); w.Body.String() != `["Wakacje"]`+"\n" && w.Body.String() != `["Wakacje"]` {
		t.Error(w.Code, w.Body)
	}
	if w := callViewer(s, "GET", "duplicates/thumbnail?id=b1", ""); w.Body.String() != "picture" || w.Header().Get("Content-Type") != "image/webp" {
		t.Error(w.Code, w.Body)
	}
	if w := callViewer(s, "GET", "duplicates/thumbnail?id=b3", ""); w.Code != 404 {
		t.Error("a photo outside the results", w.Code)
	}
	if w := callViewer(s, "GET", "duplicates/script", ""); w.Code != 409 {
		t.Error("nothing is marked yet", w.Code)
	}
	if w := callViewer(s, "POST", "duplicates/decide", `{"checksums":["same","unknown"],"decision":"merge"}`); w.Code != 204 {
		t.Fatal(w.Code, w.Body)
	}
	if w := callViewer(s, "GET", "duplicates/script", ""); !strings.Contains(w.Body.String(), "\npair '/data/a3.jpg' '/data/b1.jpg'\n") {
		t.Error(w.Code, w.Body)
	}
	saved, _ := os.ReadFile(filepath.Join(dir, "duplicates.json"))
	if text := string(saved); !strings.Contains(text, `"same": "merge"`) || strings.Contains(text, "unknown") || strings.Contains(text, `"ka"`) || strings.Contains(text, `"kb"`) {
		t.Error("saved:", text)
	}
	// decisions are still there after a restart, keys are not
	s = &Server{dataDir: dir}
	add("ka")
	add("kb")
	if gs := searchGroups(t, s, "server"); len(gs) != 1 || gs[0].Decision != "merge" {
		t.Errorf("%+v", gs)
	}
	callViewer(s, "POST", "duplicates/remove", `{"id":"B"}`)
	if w := callViewer(s, "GET", "duplicates/thumbnail?id=b1", ""); w.Code != 404 {
		t.Error("results of a removed account", w.Code)
	}
}

func TestDuplicatesInBackup(t *testing.T) {
	as := []*Asset{}
	add := func(id, owner, sum string, change func(*Asset)) {
		a := &Asset{ID: id, Owner: owner, Checksum: sum, Visibility: "timeline", Type: "IMAGE", Path: "/data/" + id}
		if change != nil {
			change(a)
		}
		as = append(as, a)
	}
	add("a1", uid, "same", nil)
	add("b1", "u2", "same", func(a *Asset) { a.Visibility = "archive" })
	add("a2", uid, "locked", nil)
	add("b2", "u2", "locked", func(a *Asset) { a.Visibility = "locked" })
	add("a3", uid, "deleted", nil)
	add("b3", "u2", "deleted", func(a *Asset) { a.Deleted = true })
	add("a4", uid, "external", nil)
	add("b4", "u2", "external", func(a *Asset) { a.Library = "lib" })
	add("a5", uid, "", nil)
	add("b5", "u2", "", nil)
	v, _ := testView(t, as...)
	os.MkdirAll(v.dataDir, 0o755)
	v.library.Users = append(v.library.Users, &User{ID: "u2", Name: "Druga"})
	v.library.Albums = []*Album{{ID: "al", Name: "Rodzina", Assets: []string{"b1"}}}
	v.view.Store(v)
	gs := searchGroups(t, v.Server, "backup")
	if len(gs) != 1 || gs[0].Checksum != "same" {
		t.Fatalf("%+v", gs)
	}
	if w := callViewer(v.Server, "GET", "duplicates/albums?id=b1", ""); !strings.Contains(w.Body.String(), "Rodzina") {
		t.Error(w.Body)
	}
}

func TestServerURL(t *testing.T) {
	for in, want := range map[string]string{
		"192.168.1.10:2283":               "http://192.168.1.10:2283",
		" https://foto.example.com/ ":     "https://foto.example.com",
		"http://host:2283/api":            "http://host:2283",
		"http://host/immich/photos?x=1#y": "http://host/immich",
		"":                                "",
		"ftp://host":                      "",
	} {
		if got, err := serverURL(in); got != want || (err != nil) != (want == "") {
			t.Errorf("%q: %q, %v", in, got, err)
		}
	}
}

func TestLinkScript(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the script runs on a Linux server")
	}
	dir := t.TempDir()
	file := func(name, text string) string { return write(t, filepath.Join(dir, name), text) }
	group := func(paths ...string) *Group {
		g := &Group{Decision: "merge"}
		for _, p := range paths {
			g.Copies = append(g.Copies, Copy{Path: p})
		}
		return g
	}
	a, b, c := file("a/it's $(touch hacked) ż.jpg", "photo"), file("b/x y.jpg", "photo"), file("c/z.jpg", "photo")
	d, e := file("a/d.jpg", "one"), file("b/d.jpg", "two")
	f, g := file("a/f.jpg", "skipped"), file("b/f.jpg", "skipped")
	p, q := file("a/p.jpg", "mode"), file("b/p.jpg", "mode")
	os.Chmod(q, 0o600)
	skip := group(f, g)
	skip.Decision = "skip"
	pairs := mergePairs([]*Group{group(a, b, c), group(d, e), skip, group(p, q), group(a, filepath.Join(dir, "missing")), group("upload/x", "upload/y")})
	if len(pairs) != 6 {
		t.Error("pairs:", pairs)
	}
	sh := file("polacz.sh", script(pairs))
	run := func(problems bool, want string, args ...string) {
		t.Helper()
		cmd := exec.Command("sh", append([]string{sh}, args...)...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if !strings.Contains(string(out), want) || (err != nil) != problems {
			t.Errorf("%v: %v\n%s", args, err, out)
		}
	}
	same := func(x, y string) bool {
		i, err1 := os.Stat(x)
		j, err2 := os.Stat(y)
		return err1 == nil && err2 == nil && os.SameFile(i, j)
	}
	run(true, "Do połączenia: 2, już połączone: 0, pominięte: 4")
	if same(a, b) {
		t.Fatal("the check changed something")
	}
	run(true, "Połączone: 2", "--polacz")
	if !same(a, b) || !same(a, c) || same(d, e) || same(f, g) || same(p, q) {
		t.Fatal("wrong files joined")
	}
	run(true, "Połączone: 0, już wcześniej połączone: 2", "--polacz")
	// what Immich does when one account deletes its photo for good
	os.Remove(a)
	if got, _ := os.ReadFile(b); string(got) != "photo" {
		t.Error("the other account lost its photo")
	}
	os.Link(b, a)
	run(true, "Rozdzielone: 2", "--cofnij")
	if same(a, b) || same(a, c) {
		t.Error("still joined")
	}
	for _, x := range []string{a, b, c} {
		if got, _ := os.ReadFile(x); string(got) != "photo" {
			t.Error(x, "changed")
		}
	}
	run(true, "Użycie", "--inne")
	if _, err := os.Stat(filepath.Join(dir, "hacked")); err == nil {
		t.Error("a file name was run as a command")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*", "*.backup-viewer-*")); len(left) > 0 {
		t.Error("left behind:", left)
	}
}

func TestRememberKeys(t *testing.T) {
	realSeal, realUnseal := seal, unseal
	defer func() { seal, unseal = realSeal, realUnseal }()
	flip := func(b []byte) ([]byte, error) {
		out := []byte{}
		for _, c := range b {
			out = append(out, c^0x55)
		}
		return out, nil
	}
	seal, unseal = flip, flip
	srv, dir := fakeImmich(t), t.TempDir()
	s := &Server{dataDir: dir}
	add := func(key string) {
		t.Helper()
		if w := callViewer(s, "POST", "duplicates/account", fmt.Sprintf(`{"url":"%s","key":"%s"}`, srv.URL, key)); w.Code != 204 {
			t.Fatal(w.Code, w.Body)
		}
	}
	saved := func() string { b, _ := os.ReadFile(filepath.Join(dir, "duplicates.json")); return string(b) }
	add("ka")
	if strings.Contains(saved(), "encryptedKey") {
		t.Error("saved without being asked:", saved())
	}
	callViewer(s, "POST", "duplicates/remember", `{"remember":true}`)
	add("kb")
	if text := saved(); strings.Count(text, "encryptedKey") != 2 || strings.Contains(text, `"ka"`) {
		t.Error(text)
	}
	s = &Server{dataDir: dir} // after a restart the search works without typing the keys again
	if gs := searchGroups(t, s, "server"); len(gs) != 1 {
		t.Error(gs)
	}
	callViewer(s, "POST", "duplicates/remove", `{"id":"A"}`)
	if strings.Count(saved(), "encryptedKey") != 1 {
		t.Error("removed account still saved:", saved())
	}
	// on another computer the key stays in the file, but is not used
	unseal = func([]byte) ([]byte, error) { return nil, os.ErrPermission }
	s = &Server{dataDir: dir}
	add("ka")
	if strings.Count(saved(), "encryptedKey") != 2 || len(s.dup.accounts) != 1 {
		t.Error(saved())
	}
	callViewer(s, "POST", "duplicates/remember", `{"remember":false}`)
	if strings.Contains(saved(), "encryptedKey") {
		t.Error("keys left after the user turned it off:", saved())
	}

	s.dup.accounts[0].sealed = nil
	// without a password store the choice is refused, and nothing else gets lost
	seal = func([]byte) ([]byte, error) { return nil, errNoStore }
	if w := callViewer(s, "POST", "duplicates/remember", `{"remember":true}`); w.Code != 500 || s.dup.remember {
		t.Error(w.Code, w.Body)
	}
	s.dup.remember, s.dup.decisions["x"] = true, "skip"
	if s.saveDuplicates(&s.dup) == nil || !strings.Contains(saved(), `"skip"`) || strings.Contains(saved(), `"ka"`) {
		t.Error(saved())
	}
}
