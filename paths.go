package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

var mediaDirs = []string{"library", "upload", "thumbs", "encoded-video", "profile"}

// Resolver turns paths stored by the server ("/data/upload/…", "/mnt/photos/…") into files
// that exist in the backup, wherever its drive is mounted now.
type Resolver struct {
	bases []string
	mu    sync.Mutex
	// server path prefix -> local folder, most recently useful first
	rules []rule
}

type rule struct{ from, to string }

func NewResolver(media, exeDir string) *Resolver {
	r := &Resolver{}
	seen := map[string]bool{}
	for _, b := range []string{media, filepath.Dir(media), exeDir} {
		if b = filepath.Clean(b); !seen[b] {
			seen[b] = true
			r.bases = append(r.bases, b)
		}
	}
	return r
}

func isFile(p string) bool { st, err := os.Stat(p); return err == nil && st.Mode().IsRegular() }

func (r *Resolver) Find(server string) string {
	server = strings.ReplaceAll(server, `\`, "/")
	segs := []string{}
	for _, s := range strings.Split(server, "/") {
		switch s {
		case "", ".":
		case "..":
			return ""
		default:
			segs = append(segs, s)
		}
	}
	if len(segs) == 0 {
		return ""
	}
	clean := strings.Join(segs, "/")

	r.mu.Lock()
	rules := append([]rule(nil), r.rules...)
	r.mu.Unlock()
	for _, u := range rules {
		if rest, ok := strings.CutPrefix(clean, u.from); ok {
			if p := filepath.Join(u.to, filepath.FromSlash(rest)); isFile(p) {
				return p
			}
		}
	}
	// Longest suffix first, so that ".../upload/upload/x" cannot match a shorter, wrong tail.
	// At least one folder has to match along with the file name.
	for i := 0; i < len(segs)-1; i++ {
		for _, b := range r.bases {
			p := filepath.Join(b, filepath.Join(segs[i:]...))
			if !isFile(p) {
				continue
			}
			from := strings.Join(segs[:i], "/")
			if from != "" {
				from += "/"
			}
			r.mu.Lock()
			r.rules = append([]rule{{from, b}}, r.rules...)
			if len(r.rules) > 16 {
				r.rules = r.rules[:16]
			}
			r.mu.Unlock()
			return p
		}
	}
	return ""
}

func hasMedia(dir string) bool {
	for _, d := range mediaDirs {
		if d == "profile" {
			continue
		}
		if st, err := os.Stat(filepath.Join(dir, d)); err == nil && st.IsDir() {
			return true
		}
	}
	return false
}

func isDump(name string) bool {
	n := strings.ToLower(name)
	return strings.HasSuffix(n, ".sql.gz") || strings.HasSuffix(n, ".sql")
}

// Discover looks for the newest dump and the media folder around the program.
func Discover(exeDir string) (dump, media string) {
	type found struct {
		path string
		time int64
	}
	var dumps []found
	var medias []string
	skip := map[string]bool{}
	for _, d := range mediaDirs {
		skip[d] = true
	}
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		ents, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		media := hasMedia(dir)
		if media {
			medias = append(medias, dir)
		}
		for _, e := range ents {
			n := e.Name()
			if e.IsDir() {
				if depth > 0 && !strings.HasPrefix(n, ".") && !strings.HasPrefix(n, "$") && n != dataDirName && !(media && skip[n]) {
					walk(filepath.Join(dir, n), depth-1)
				}
			} else if isDump(n) {
				if info, err := e.Info(); err == nil && info.Size() > 0 {
					dumps = append(dumps, found{filepath.Join(dir, n), info.ModTime().UnixNano()})
				}
			}
		}
	}
	walk(exeDir, 3)
	if len(dumps) == 0 || len(medias) == 0 {
		if parent := filepath.Dir(exeDir); parent != exeDir {
			walk(parent, 1)
		}
	}
	// copying can reset file times, so the date in Immich's own file names goes first
	key := func(f found) string {
		n := filepath.Base(f.path)
		if i := strings.Index(n, "immich-db-backup-"); i >= 0 {
			return n[i+len("immich-db-backup-"):]
		}
		return ""
	}
	sort.Slice(dumps, func(i, j int) bool {
		a, b := key(dumps[i]), key(dumps[j])
		if a != b {
			return a > b
		}
		return dumps[i].time > dumps[j].time
	})
	if len(dumps) > 0 {
		dump = dumps[0].path
	}
	if len(medias) > 0 {
		media = medias[0]
		// prefer the media folder that the chosen dump belongs to
		for _, m := range medias {
			if strings.HasPrefix(dump, m+string(filepath.Separator)) {
				media = m
			}
		}
	}
	return
}
