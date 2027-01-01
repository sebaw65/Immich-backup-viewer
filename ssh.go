package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// The duplicates page can run its script on the server by itself, over SSH. Like the API keys,
// the password stays in memory; only the address, the user name and the server's key are saved.

type sshLogin struct {
	addr, user string
	auth       []ssh.AuthMethod
}

// unknownHost asks the user to compare the fingerprint of a server that was never seen before.
type unknownHost struct{ key string }

func (unknownHost) Error() string { return "Nieznany serwer" }

var errHostChanged = errors.New("Serwer przedstawia się innym kluczem SSH niż poprzednio. Hasło nie zostało wysłane. Jeśli serwer był instalowany od nowa, usuń wpis „hostKeys” z pliku BackupViewer-data\\duplicates.json. Jeśli nie, ktoś może się pod niego podszywać.")

// sshAddress accepts "host" and "host:port".
func sshAddress(in string) (string, error) {
	in = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(in), "ssh://"))
	host, port, err := net.SplitHostPort(in)
	if err != nil {
		host, port = strings.Trim(in, "[]"), "22"
	}
	if n, err := strconv.Atoi(port); host == "" || strings.ContainsAny(host, "/@ ") || err != nil || n < 1 || n > 65535 {
		return "", errors.New("Podaj adres SSH serwera, na przykład 192.168.1.10 albo 192.168.1.10:22")
	}
	return net.JoinHostPort(host, port), nil
}

func newLogin(address, user, password, keyFile string) (*sshLogin, error) {
	addr, err := sshAddress(address)
	if err != nil {
		return nil, err
	}
	l := &sshLogin{addr: addr, user: strings.TrimSpace(user)}
	if l.user == "" {
		return nil, errors.New("Podaj nazwę użytkownika SSH")
	}
	if keyFile = strings.Trim(strings.TrimSpace(keyFile), `"`); keyFile != "" {
		b, err := os.ReadFile(keyFile)
		if err != nil {
			return nil, errors.New("Nie mogę odczytać pliku z kluczem prywatnym")
		}
		signer, err := ssh.ParsePrivateKey(b)
		var locked *ssh.PassphraseMissingError
		if errors.As(err, &locked) {
			signer, err = ssh.ParsePrivateKeyWithPassphrase(b, []byte(password))
		}
		if err != nil {
			return nil, errors.New("Nie mogę otworzyć klucza prywatnego. Sprawdź jego hasło i to, czy jest w formacie OpenSSH albo PEM.")
		}
		l.auth = []ssh.AuthMethod{ssh.PublicKeys(signer)}
		return l, nil
	}
	if password == "" {
		return nil, errors.New("Podaj hasło albo plik z kluczem prywatnym")
	}
	l.auth = []ssh.AuthMethod{
		ssh.Password(password),
		// how some servers ask for the same password
		ssh.KeyboardInteractive(func(_, _ string, questions []string, echos []bool) ([]string, error) {
			answers := make([]string, len(questions))
			for i := range questions {
				if !echos[i] {
					answers[i] = password
				}
			}
			return answers, nil
		}),
	}
	return l, nil
}

// dial connects when the server has the known key. Nothing secret is sent before that check.
func (l *sshLogin) dial(ctx context.Context, known string) (*ssh.Client, error) {
	var refused error
	cfg := &ssh.ClientConfig{User: l.user, Auth: l.auth, Timeout: 15 * time.Second}
	var want ssh.PublicKey
	if known != "" {
		var err error
		if want, _, _, _, err = ssh.ParseAuthorizedKey([]byte(known)); err != nil {
			return nil, errHostChanged
		}
		// a server has keys of several types, so ask for the one that is known
		cfg.HostKeyAlgorithms = []string{want.Type()}
		if want.Type() == ssh.KeyAlgoRSA {
			cfg.HostKeyAlgorithms = []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}
		}
	}
	cfg.HostKeyCallback = func(_ string, _ net.Addr, key ssh.PublicKey) error {
		switch {
		case want == nil:
			refused = unknownHost{string(ssh.MarshalAuthorizedKey(key))}
		case !bytes.Equal(key.Marshal(), want.Marshal()):
			refused = errHostChanged
		}
		return refused
	}
	conn, err := (&net.Dialer{Timeout: cfg.Timeout, KeepAlive: 15 * time.Second}).DialContext(ctx, "tcp", l.addr)
	if err != nil {
		logf("ssh: %v", err)
		return nil, errors.New("Nie udało się połączyć z serwerem przez SSH. Sprawdź adres, port i czy serwer SSH jest włączony.")
	}
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	c, chans, reqs, err := ssh.NewClientConn(conn, l.addr, cfg)
	if err != nil {
		conn.Close()
		if refused != nil {
			return nil, refused
		}
		logf("ssh: %v", err)
		if strings.Contains(err.Error(), "no common algorithm for host key") {
			return nil, errHostChanged
		}
		if strings.Contains(err.Error(), "unable to authenticate") {
			return nil, errors.New("Serwer SSH nie przyjął logowania. Sprawdź użytkownika i hasło. Wiele serwerów nie pozwala na logowanie roota hasłem, wtedy potrzebny jest klucz prywatny.")
		}
		return nil, errors.New("Nie udało się nawiązać połączenia SSH. Szczegóły są w log.txt.")
	}
	conn.SetDeadline(time.Time{})
	return ssh.NewClient(c, chans, reqs), nil
}

// scriptRun is what the script reports. A result is "ready", "changed", "already" or "problem".
type scriptRun struct {
	results []string
	notes   []string // what the script says about skipped pairs
	bytes   int64
	ended   bool
}

// runScript sends the script to a shell on the server. each is called after every pair.
func runScript(ctx context.Context, c *ssh.Client, text, option string, each func(result string)) (*scriptRun, error) {
	s, err := c.NewSession()
	if err != nil {
		return nil, err
	}
	defer s.Close()
	defer context.AfterFunc(ctx, func() { c.Close() })()
	s.Stdin = strings.NewReader(text)
	var stderr limited
	s.Stderr = &stderr
	out, err := s.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := s.Start(strings.TrimSpace("env BACKUP_VIEWER_REPORT=1 sh -s -- " + option)); err != nil {
		return nil, err
	}
	run := &scriptRun{}
	lines := bufio.NewScanner(out)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		switch l := lines.Text(); {
		case strings.HasPrefix(l, "@end "):
			run.bytes, _ = strconv.ParseInt(l[5:], 10, 64)
			run.ended = true
		case l == "@ready" || l == "@changed" || l == "@already" || l == "@problem":
			run.results = append(run.results, l[1:])
			each(l[1:])
		case len(run.notes) < 5000:
			run.notes = append(run.notes, l)
		}
	}
	io.Copy(io.Discard, out)
	err = s.Wait()
	if len(stderr.b) > 0 {
		logf("script: %s", stderr.b)
	}
	if run.ended {
		return run, nil
	}
	if err != nil {
		logf("script: %v", err)
	}
	if ctx.Err() == nil && len(run.results) == 0 && len(run.notes) > 0 {
		return run, errors.New(strings.Join(run.notes, " "))
	}
	return run, fmt.Errorf("Połączenie z serwerem przerwało się po %d parach. Zdjęcia są bezpieczne, każda para jest zmieniana osobno. Możesz zacząć jeszcze raz.", len(run.results))
}

// limited keeps the beginning of what is written to it.
type limited struct{ b []byte }

func (l *limited) Write(p []byte) (int, error) {
	l.b = append(l.b, p[:min(len(p), 4000-len(l.b))]...)
	return len(p), nil
}
