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

func isDir(p string) bool { st, err := os.Stat(p); return err == nil && st.IsDir() }

// MediaRoot returns the folder that really holds upload, thumbs and so on, or "". Immich's example
// setup keeps all of them inside a folder called "library", which looks like the "library" subfolder.
func MediaRoot(dir string) string {
	for _, d := range []string{dir, filepath.Join(dir, "library")} {
		for _, sub := range []string{"upload", "thumbs", "encoded-video"} {
			if isDir(filepath.Join(d, sub)) {
				return d
			}
		}
	}
	if isDir(filepath.Join(dir, "library")) {
		return dir
	}
	return ""
}

// Sample counts how many of some assets, spread over the library, have a file in the backup.
func (r *Resolver) Sample(l *Library) int {
	const want = 60
	n := 0
	for i := 0; i < len(l.Assets); i += max(1, len(l.Assets)/want) {
		a := l.Assets[i]
		ok := r.Find(a.Path) != ""
		for _, f := range a.Files {
			ok = ok || r.Find(f.Path) != ""
		}
		if ok {
			n++
		}
	}
	return n
}

func isDump(name string) bool {
	n := strings.ToLower(name)
	return strings.HasSuffix(n, ".sql.gz") || strings.HasSuffix(n, ".sql")
}

// Discover lists the dumps, newest first, and the possible media folders around the program.
func Discover(exeDir string) (dumps, medias []string) {
	type found struct {
		path, key string
		time      int64
	}
	var all []found
	inMedia, seen := map[string]bool{}, map[string]bool{}
	for _, d := range mediaDirs {
		inMedia[d] = true
	}
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		if seen[dir] {
			return
		}
		seen[dir] = true
		ents, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		root := MediaRoot(dir) == dir
		if root {
			medias = append(medias, dir)
		}
		for _, e := range ents {
			n := e.Name()
			if strings.HasPrefix(n, ".") || strings.HasPrefix(n, "$") { // system folders and "._" files from a Mac
				continue
			}
			if e.IsDir() {
				if depth > 0 && n != dataDirName && !(root && inMedia[n]) {
					walk(filepath.Join(dir, n), depth-1)
				}
			} else if isDump(n) {
				if info, err := e.Info(); err == nil && info.Size() > 0 {
					// copying can reset file times, so the date in Immich's own file names goes first
					_, key, _ := strings.Cut(n, "immich-db-backup-")
					all = append(all, found{filepath.Join(dir, n), key, info.ModTime().UnixNano()})
				}
			}
		}
	}
	walk(exeDir, 3)
	if len(all) == 0 || len(medias) == 0 {
		if parent := filepath.Dir(exeDir); parent != exeDir {
			walk(parent, 2)
		}
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].key != all[j].key {
			return all[i].key > all[j].key
		}
		return all[i].time > all[j].time
	})
	for _, f := range all {
		dumps = append(dumps, f.path)
	}
	// the folder that the newest dump belongs to goes first
	if len(dumps) > 0 {
		sort.SliceStable(medias, func(i, j int) bool {
			in := func(m string) bool {
				return strings.HasPrefix(dumps[0], strings.TrimSuffix(m, string(filepath.Separator))+string(filepath.Separator))
			}
			return in(medias[i]) && !in(medias[j])
		})
	}
	return
}
