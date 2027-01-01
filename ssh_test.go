package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func newKey(t *testing.T) (ssh.Signer, string) {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := ssh.NewSignerFromKey(k)
	block, err := ssh.MarshalPrivateKeyWithPassphrase(k, "", []byte("haslo klucza"))
	if err != nil {
		t.Fatal(err)
	}
	return s, string(pem.EncodeToMemory(block))
}

// sshServer runs commands for user "immich" in a real shell. cut > 0 breaks each connection after that many bytes of output.
func sshServer(t *testing.T, host ssh.Signer, client ssh.PublicKey, logins *atomic.Int32, cut *atomic.Int64) string {
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) {
			logins.Add(1)
			if c.User() == "immich" && string(p) == "tajne" {
				return nil, nil
			}
			return nil, fmt.Errorf("no")
		},
		PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			if string(k.Marshal()) == string(client.Marshal()) {
				return nil, nil
			}
			return nil, fmt.Errorf("no")
		},
	}
	cfg.AddHostKey(host)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, chans, reqs, err := ssh.NewServerConn(conn, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					ch, rs, _ := nc.Accept()
					go func() {
						for r := range rs {
							if r.Type != "exec" {
								r.Reply(false, nil)
								continue
							}
							r.Reply(true, nil)
							var p struct{ Command string }
							ssh.Unmarshal(r.Payload, &p)
							cmd := exec.Command("sh", "-c", p.Command)
							cmd.Stdin, cmd.Stderr = ch, ch.Stderr()
							out, _ := cmd.StdoutPipe()
							cmd.Start()
							if n := cut.Load(); n > 0 && strings.Contains(p.Command, "REPORT") {
								io.CopyN(ch, out, n)
								conn.Close()
								cmd.Process.Kill()
								cmd.Wait()
								return
							}
							io.Copy(ch, out)
							code := uint32(0)
							if cmd.Wait() != nil {
								code = 1
							}
							ch.SendRequest("exit-status", false, ssh.Marshal(struct{ C uint32 }{code}))
							ch.Close()
						}
					}()
				}
			}()
		}
	}()
	return ln.Addr().String()
}

func TestJoinOverSSH(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the script runs on a Linux server")
	}
	dir := t.TempDir()
	host, _ := newKey(t)
	client, clientPEM := newKey(t)
	var logins atomic.Int32
	var cut atomic.Int64
	addr := sshServer(t, host, client.PublicKey(), &logins, &cut)
	s := &Server{dataDir: dir}
	d := s.lockDuplicates()
	d.source = "server"
	var files []string
	for i := range 4 {
		text := strings.Repeat(fmt.Sprint(i), 1000)
		a, b := write(t, filepath.Join(dir, "a", fmt.Sprint(i)), text), write(t, filepath.Join(dir, "b", fmt.Sprint(i)), text)
		d.groups = append(d.groups, &Group{Checksum: fmt.Sprint(i), Decision: "merge", Copies: []Copy{{Path: a}, {Path: b}}})
		files = append(files, a, b)
	}
	os.WriteFile(files[7], []byte("other"), 0o644) // changed since the search
	d.mu.Unlock()
	same := func(i int) bool {
		x, _ := os.Stat(files[2*i])
		y, _ := os.Stat(files[2*i+1])
		return os.SameFile(x, y)
	}
	connect := func(password, keyFile, trust string) (int, string, string) {
		b, _ := json.Marshal(M{"address": addr, "user": "immich", "password": password, "keyFile": keyFile, "trust": trust})
		w := callViewer(s, "POST", "duplicates/connect", string(b))
		var r struct{ Unknown string }
		json.Unmarshal(w.Body.Bytes(), &r)
		return w.Code, r.Unknown, w.Body.String()
	}
	run := func(mode string) *job {
		t.Helper()
		if w := callViewer(s, "POST", "duplicates/run", `{"mode":"`+mode+`"}`); w.Code != 204 {
			t.Fatal(mode, w.Code, w.Body)
		}
		for range 1000 {
			var st struct{ Job *job }
			json.Unmarshal(callViewer(s, "GET", "duplicates/state", "").Body.Bytes(), &st)
			if !st.Job.Running {
				return st.Job
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("the script did not end")
		return nil
	}
	refuse := func(mode string) {
		t.Helper()
		if w := callViewer(s, "POST", "duplicates/run", `{"mode":"`+mode+`"}`); w.Code != 400 {
			t.Error(mode, "was allowed", w.Code)
		}
	}

	refuse("check") // not connected
	code, unknown, _ := connect("tajne", "", "")
	if code != 200 || unknown == "" || logins.Load() != 0 {
		t.Fatal("an unknown server has to be accepted before the password is sent", code, unknown, logins.Load())
	}
	if code, _, text := connect("zle", "", unknown); code != 400 || !strings.Contains(text, "logowania") {
		t.Error(code, text)
	}
	if code, _, text := connect("tajne", "", unknown); code != 204 {
		t.Fatal(code, text)
	}
	refuse("link") // not checked
	if j := run("check"); j.Message != "" || j.Done != 4 || j.Counts["ready"] != 3 || j.Counts["problem"] != 1 || j.Bytes != 3000 || len(j.Notes) != 1 || same(0) {
		t.Fatalf("%+v", j)
	}
	callViewer(s, "POST", "duplicates/decide", `{"checksums":["2"],"decision":"skip"}`)
	refuse("link") // not what was checked
	run("check")
	if j := run("link"); j.Counts["changed"] != 2 || j.Counts["problem"] != 1 || !same(0) || !same(1) || same(2) || same(3) {
		t.Fatalf("%+v", j)
	}

	// the joined pairs are known after a restart; this time log in with a key
	s = &Server{dataDir: dir}
	keyFile := write(t, filepath.Join(dir, "id"), clientPEM)
	if code, _, text := connect("haslo klucza", keyFile, ""); code != 204 {
		t.Fatal(code, text)
	}
	if len(s.dup.joined[addr]) != 2 {
		t.Fatal(s.dup.joined)
	}
	cut.Store(9) // "@changed\n" and then silence
	if j := run("undo"); j.Message == "" || j.Done != 1 || len(s.dup.joined[addr]) != 1 {
		t.Errorf("broken connection: %+v, %v", j, s.dup.joined)
	}
	cut.Store(0)
	if j := run("undo"); j.Message != "" || j.Done != 1 || same(0) || same(1) || len(s.dup.joined[addr]) != 0 {
		t.Errorf("%+v, %v", j, s.dup.joined)
	}
	for i := range 6 {
		if b, _ := os.ReadFile(files[i]); string(b) != strings.Repeat(fmt.Sprint(i/2), 1000) {
			t.Error(files[i], "changed")
		}
	}

	saved, _ := os.ReadFile(filepath.Join(dir, "duplicates.json"))
	if text := string(saved); strings.Contains(text, "tajne") || strings.Contains(text, "haslo") {
		t.Error("a password was saved:", text)
	}
	// another machine at the same address
	other, _ := newKey(t)
	s.dup.hostKeys[addr] = string(ssh.MarshalAuthorizedKey(other.PublicKey()))
	before := logins.Load()
	if code, _, text := connect("tajne", "", ""); code != 400 || !strings.Contains(text, "innym kluczem") || logins.Load() != before {
		t.Error(code, text)
	}
}

func TestSSHAddress(t *testing.T) {
	for in, want := range map[string]string{"192.168.1.10": "192.168.1.10:22", " immich.lan:2222 ": "immich.lan:2222", "fe80::1": "[fe80::1]:22", "": "", "root@host": "", "host:x": ""} {
		if got, err := sshAddress(in); got != want || (err != nil) != (want == "") {
			t.Errorf("%q: %q, %v", in, got, err)
		}
	}
}

func TestPlaces(t *testing.T) {
	got := choosePlaces([]string{
		"banner", "@place|||||3|0|8:1", "@place|sudo -n|||||3|3|8:1", // the same files, writable with sudo
		"@place|sudo -n||docker|abc123|immich_server|2|2|9:5", "@place|sudo -n|101|||immich|3|3|8:1",
		"@place|sudo -n|101|docker|def|immich / server|1|1|9:6", "@place||1;reboot|||x|3|3|7:7", "@place||1|docker|$(x)|y|3|3|7:8", "@end",
	})
	want := []string{
		"exec sudo -n env BACKUP_VIEWER_REPORT=1 sh -s -- --polacz'",
		"exec sudo -n docker exec -i abc123 env BACKUP_VIEWER_REPORT=1 sh -s -- --polacz'",
		"exec sudo -n pct exec 101 -- docker exec -i def env BACKUP_VIEWER_REPORT=1 sh -s -- --polacz'",
	}
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
	for i, p := range got {
		if c := p.command("--polacz"); !strings.HasSuffix(c, want[i]) {
			t.Error(c)
		}
	}
}
