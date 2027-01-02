package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/unicode/norm"
)

// The copy page clones an Immich folder (photos and database dumps) into one or more places at once.
// It works in two steps: a check, which only reads and says what would happen, and then the copying
// itself. Without the check, folders are compared while the copying already runs. The source is only
// ever read. By default only missing files are added to a target; the user can also choose to replace
// changed files, and then to delete what the source no longer has.

//go:embed clone.html
var clonePage string

const (
	partSuffix   = ".backupviewer-part" // a file that is still being written
	cloneWorkers = 8                    // thumbnails are small, so waiting for one at a time would be slow
	sourceScans  = 16                   // folders read at once; over a network nearly all the time is waiting
	targetScans  = 4
	bigFile      = 64 << 20 // files from this size on are copied one at a time
	maxNotes     = 200      // problems listed on the page for each target
	maxFailures  = 20       // failures in a row that make a target unusable
)

type cloneFile struct {
	rel   string
	size  int64
	time  time.Time
	clash bool // another file differs only by case, which many disks cannot hold
}

type cloneTarget struct {
	path     string
	err      string // why nothing is (or no longer is) copied here
	files    int    // to copy
	bytes    int64
	same     int
	kept     int         // differ from the source, but must not be overwritten
	extra    []cloneFile // to delete
	parts    []string    // left by an interrupted run
	free     int64       // -1 when unknown
	done     int
	deleted  int
	problems int
	inRow    int
	notes    []string
	existing map[string]cloneFile
}

// cloneDest is a target that needs a file.
type cloneDest struct {
	*cloneTarget
	known bool // it has a file with exactly this name
}

type cloneWork struct {
	cloneFile
	targets []cloneDest
}

type cloneSettings struct {
	Source    string   `json:"source"`
	Targets   []string `json:"targets"`
	Overwrite bool     `json:"overwrite"` // replace changed files; without it nothing that exists is touched
	Mirror    bool     `json:"mirror"`    // delete what the source does not have, only together with Overwrite
	Check     bool     `json:"check"`     // the user wants to see the result of a check first
}

// Clone is the state of the copy page.
type Clone struct {
	mu       sync.Mutex
	big      sync.Mutex // held while a big file is copied
	loaded   bool
	settings cloneSettings
	phase    string // "", "checking", "ready", "copying", "done"
	id       int    // of the latest check, so that only what the user has seen can be started
	listing  bool   // copying has begun before all folders are read
	message  string
	warnings []string
	scanned  int
	targets  []*cloneTarget
	work     []cloneWork
	dirs     map[string]bool // folders in the source
	bytes    int64           // to read
	read     int64
	started  time.Time
	cancel   context.CancelFunc
}

func (s *Server) clonePath() string { return filepath.Join(s.dataDir, "copy.json") }

func (s *Server) lockClone() *Clone {
	c := &s.clone
	c.mu.Lock()
	if !c.loaded {
		c.loaded = true
		if b, err := os.ReadFile(s.clonePath()); err == nil {
			if err := json.Unmarshal(b, &c.settings); err != nil {
				logf("copy settings ignored: %v", err)
			}
		}
	}
	return c
}

// foldName makes names equal that some systems cannot tell apart.
func foldName(p string) string { return strings.ToLower(norm.NFC.String(p)) }

func topFolder(rel string) string {
	top, _, _ := strings.Cut(rel, string(filepath.Separator))
	return top
}

// skipInClone says what does not belong to a backup: this program, its data, and system folders of a disk.
func skipInClone(name string, root bool) bool {
	if name == dataDirName {
		return true
	}
	if !root {
		return false
	}
	switch name {
	case "BackupViewer", "BackupViewer.exe", "System Volume Information", "lost+found", ".fseventsd", ".Spotlight-V100", ".TemporaryItems":
		return true
	}
	return strings.HasPrefix(name, "$") || strings.HasPrefix(name, ".Trash")
}

type cloneScan struct {
	files    []cloneFile
	dirs     map[string]bool
	links    []string
	parts    []string
	problems []string
}

// listFolder reads one folder. Links are only reported, never followed.
func listFolder(root, rel string) *cloneScan {
	r := &cloneScan{dirs: map[string]bool{}}
	ents, err := os.ReadDir(filepath.Join(root, rel))
	if err != nil {
		r.problems = append(r.problems, err.Error())
	}
	for _, e := range ents {
		name := e.Name()
		if skipInClone(name, rel == "") {
			continue
		}
		p := filepath.Join(rel, name)
		switch {
		case e.IsDir():
			r.dirs[p] = true
		case !e.Type().IsRegular():
			r.links = append(r.links, p)
		case strings.HasSuffix(name, partSuffix):
			r.parts = append(r.parts, p)
		default:
			info, err := e.Info()
			if err != nil {
				r.problems = append(r.problems, err.Error())
				continue
			}
			r.files = append(r.files, cloneFile{rel: p, size: info.Size(), time: info.ModTime()})
		}
	}
	return r
}

// walkFolder reads a folder with everything below it, several folders at once. So visit runs in parallel too.
func walkFolder(ctx context.Context, root string, workers int, visit func(rel string, l *cloneScan)) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	changed := sync.NewCond(&mu)
	queue, busy := []string{""}, 0
	for range workers {
		wg.Go(func() {
			mu.Lock()
			defer mu.Unlock()
			for {
				for len(queue) == 0 && busy > 0 {
					changed.Wait()
				}
				if len(queue) == 0 || ctx.Err() != nil {
					return
				}
				rel := queue[len(queue)-1] // the last one, which keeps the queue short
				queue = queue[:len(queue)-1]
				busy++
				mu.Unlock()
				l := listFolder(root, rel)
				visit(rel, l)
				mu.Lock()
				busy--
				queue = slices.AppendSeq(queue, maps.Keys(l.dirs))
				changed.Broadcast()
			}
		})
	}
	wg.Wait()
}

func scanFolder(ctx context.Context, root string, workers int, found func(int)) *cloneScan {
	r := &cloneScan{dirs: map[string]bool{}}
	var mu sync.Mutex
	walkFolder(ctx, root, workers, func(_ string, l *cloneScan) {
		found(len(l.files))
		mu.Lock()
		defer mu.Unlock()
		r.files = append(r.files, l.files...)
		r.links = append(r.links, l.links...)
		r.parts = append(r.parts, l.parts...)
		r.problems = append(r.problems, l.problems...)
		maps.Copy(r.dirs, l.dirs)
	})
	slices.SortFunc(r.files, func(a, b cloneFile) int { return strings.Compare(a.rel, b.rel) })
	return r
}

// same compares like robocopy and rsync do. FAT disks keep times in steps of two seconds.
func (f cloneFile) same(o cloneFile) bool {
	return f.size == o.size && f.time.Sub(o.time).Abs() <= 2*time.Second
}

// realPath follows links in the part of a path that exists.
func realPath(p string) string {
	rest := ""
	for q := p; ; {
		if r, err := filepath.EvalSymlinks(q); err == nil {
			return filepath.Join(r, rest)
		}
		up := filepath.Dir(q)
		if up == q {
			return p
		}
		rest = filepath.Join(filepath.Base(q), rest)
		q = up
	}
}

func samePath(a, b string) bool {
	if a == b || runtime.GOOS != "linux" && strings.EqualFold(a, b) {
		return true
	}
	x, err := os.Stat(a)
	y, err2 := os.Stat(b)
	return err == nil && err2 == nil && os.SameFile(x, y) // for example a network drive and its address
}

// isInside reports whether a is the folder b or lies somewhere in it.
func isInside(a, b string) bool {
	b = realPath(b)
	for p := realPath(a); ; {
		if samePath(p, b) {
			return true
		}
		up := filepath.Dir(p)
		if up == p {
			return false
		}
		p = up
	}
}

func cleanFolder(p string) string {
	if p = strings.TrimSpace(strings.Trim(strings.TrimSpace(p), `"`)); p == "" {
		return ""
	}
	if runtime.GOOS == "windows" && len(p) == 2 && p[1] == ':' {
		p += `\` // "E:" alone means the current folder of that drive
	}
	return filepath.Clean(p)
}

func checkPlaces(in cloneSettings) (cloneSettings, error) {
	out := cloneSettings{Source: cleanFolder(in.Source), Overwrite: in.Overwrite, Mirror: in.Overwrite && in.Mirror, Check: in.Check}
	for _, t := range in.Targets {
		if t = cleanFolder(t); t != "" {
			out.Targets = append(out.Targets, t)
		}
	}
	if out.Source == "" {
		return out, errors.New("Wybierz folder źródłowy.")
	}
	if len(out.Targets) == 0 {
		return out, errors.New("Wybierz co najmniej jedno miejsce docelowe.")
	}
	for _, p := range append([]string{out.Source}, out.Targets...) {
		if !filepath.IsAbs(p) {
			return out, fmt.Errorf("Podaj pełną ścieżkę zamiast „%s”.", p)
		}
	}
	if !isDir(out.Source) {
		return out, fmt.Errorf("Nie mogę otworzyć folderu źródłowego %s. Sprawdź, czy dysk jest podłączony, a folder sieciowy dostępny.", out.Source)
	}
	for i, t := range out.Targets {
		if isInside(t, out.Source) || isInside(out.Source, t) {
			return out, fmt.Errorf("Miejsce docelowe %s i folder źródłowy nie mogą leżeć jedno w drugim.", t)
		}
		for _, o := range out.Targets[:i] {
			if isInside(t, o) || isInside(o, t) {
				return out, fmt.Errorf("Miejsca docelowe %s i %s nie mogą leżeć jedno w drugim.", o, t)
			}
		}
	}
	return out, nil
}

// beginClone takes over the settings for a check or for copying right away.
func (s *Server) beginClone(in cloneSettings, phase string) (*Clone, context.Context, context.CancelFunc, error) {
	set, err := checkPlaces(in)
	if err != nil {
		return nil, nil, nil, err
	}
	c := s.lockClone()
	defer c.mu.Unlock()
	if c.phase == "checking" || c.phase == "copying" {
		return nil, nil, nil, errors.New("Program jeszcze pracuje. Poczekaj albo przerwij.")
	}
	c.settings = set
	b, _ := json.MarshalIndent(set, "", "  ")
	if err := os.WriteFile(s.clonePath(), b, 0o644); err != nil {
		logf("copy settings not saved: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.id++
	c.phase, c.cancel, c.message, c.warnings, c.scanned, c.started = phase, cancel, "", nil, 0, time.Now()
	c.targets, c.work, c.bytes, c.read, c.listing = nil, nil, 0, 0, phase == "copying"
	for _, t := range set.Targets {
		c.targets = append(c.targets, &cloneTarget{path: t, free: -1})
	}
	return c, ctx, cancel, nil
}

// checkClone starts the first step, which changes nothing.
func (s *Server) checkClone(in cloneSettings) error {
	c, ctx, cancel, err := s.beginClone(in, "checking")
	if err != nil {
		return err
	}
	set := c.settings // does not change before this step ends
	go func() {
		defer cancel()
		c.plan(ctx, set)
	}()
	return nil
}

// copyAtOnce copies without the check: each folder is compared just before its files are copied.
func (s *Server) copyAtOnce(in cloneSettings) error {
	set, err := checkPlaces(in)
	if err != nil {
		return err
	}
	top := listFolder(set.Source, "")
	if len(top.problems) > 0 {
		return errors.New("Nie udało się przeczytać folderu źródłowego: " + top.problems[0])
	}
	// the check looks at all folders, this has to do with the upper two levels
	media := MediaRoot(set.Source) != ""
	for d := range top.dirs {
		media = media || MediaRoot(filepath.Join(set.Source, d)) != ""
	}
	if !media {
		return errors.New(noMedia)
	}
	for _, t := range set.Targets {
		if isDir(t) && otherLayout(top, listFolder(t, "")) {
			return errors.New(layoutWarning(t) + " Jeśli to miejsce jest dobre, zaznacz „Najpierw sprawdź”.")
		}
	}
	c, ctx, cancel, err := s.beginClone(in, "copying")
	if err != nil {
		return err
	}
	s.runClone(c, ctx, cancel, set.Source, c.compareWhileCopying)
	return nil
}

const noMedia = "W folderze źródłowym nie ma zdjęć Immicha. Wskaż folder, w którym leżą upload, library albo thumbs."
const noDump = "W folderze źródłowym nie ma zrzutu bazy (.sql.gz albo .sql). Skopiują się same pliki, bez albumów, osób i opisów. Immich zapisuje zrzuty w folderze backups."

// otherLayout finds a target that is probably a folder too high or too low: it has folders, but none of the source's.
func otherLayout(source, target *cloneScan) bool {
	names := map[string]bool{}
	for d := range source.dirs {
		names[foldName(topFolder(d))] = true
	}
	any := false
	for d := range target.dirs {
		if names[foldName(topFolder(d))] {
			return false
		}
		any = true
	}
	return any
}

func layoutWarning(path string) string {
	return "W miejscu docelowym " + path + " są inne foldery niż w źródle. Jeśli to wcześniejsza kopia, wskaż w niej folder z takimi samymi podfolderami jak w źródle. Inaczej wszystko skopiuje się od nowa."
}

// targetProblem says why a target cannot be used, and which existing folder it is or will be in.
func targetProblem(path string) (at, problem string) {
	if isDir(path) {
		return path, ""
	}
	// only the last folder is created, so that a missing disk is not taken for an empty one
	if at = filepath.Dir(path); !isDir(at) {
		return at, "Nie mogę otworzyć tego miejsca. Sprawdź, czy dysk jest podłączony i czy istnieje folder " + at + "."
	}
	return at, ""
}

func linkProblem(l string) string {
	return "Folder " + l + " jest tu skrótem (linkiem) do innego miejsca. Wybierz zwykły folder."
}

func sourceWarning(problems, links []string) string {
	all := slices.Clone(problems)
	for _, l := range links {
		all = append(all, l+" to skrót (link), a program kopiuje tylko zwykłe pliki i foldery")
	}
	return fmt.Sprintf("Części folderu źródłowego nie da się skopiować (%d): %s", len(all), strings.Join(all[:min(3, len(all))], "; "))
}

// compareWhileCopying reads the source and hands out the files that some target lacks.
func (c *Clone) compareWhileCopying(ctx context.Context, source string, jobs chan<- cloneWork) {
	dump, mirror, overwrite := false, c.settings.Mirror, c.settings.Overwrite
	var problems, links []string
	all := map[string]bool{} // folders in the source
	extraDirs := map[*cloneTarget][]string{}
	walkFolder(ctx, source, sourceScans, func(rel string, l *cloneScan) {
		folded := map[string]int{}
		for _, f := range l.files {
			folded[foldName(f.rel)]++
		}
		dirs := map[string]int{}
		for d := range l.dirs {
			dirs[foldName(d)]++
		}
		there := map[*cloneTarget]map[string]cloneFile{}
		for _, t := range c.targets {
			if !c.alive(t) {
				continue
			}
			files := map[string]cloneFile{}
			there[t] = files
			if !isDir(filepath.Join(t.path, rel)) {
				continue
			}
			have := listFolder(t.path, rel)
			for _, p := range have.parts {
				if !folderHas(l, strings.TrimSuffix(p, partSuffix)) { // the others are overwritten
					os.Remove(filepath.Join(t.path, p))
				}
			}
			for _, f := range have.files {
				files[f.rel] = f
			}
			for _, p := range have.problems {
				c.problem(t, p)
			}
			for _, d := range have.links {
				if dirs[foldName(d)] > 0 {
					c.giveUp(t, linkProblem(d))
				}
			}
			if mirror && rel != "" { // whatever else is beside the top folders is not ours
				c.mu.Lock()
				for _, f := range have.files {
					if folded[foldName(f.rel)] == 0 {
						t.extra = append(t.extra, f)
					}
				}
				for d := range have.dirs {
					if dirs[foldName(d)] == 0 {
						extraDirs[t] = append(extraDirs[t], d)
					}
				}
				c.mu.Unlock()
			}
		}
		for d, n := range dirs {
			if n > 1 { // the check can tell whether a disk holds both, this cannot
				for t := range there {
					c.problem(t, d+": nazwy folderów różnią się tylko wielkością liter, więc ich nie skopiowano. Zaznacz „Najpierw sprawdź”.")
				}
			}
		}
		maps.DeleteFunc(l.dirs, func(d string, _ bool) bool { return dirs[foldName(d)] > 1 })
		var work []cloneWork
		c.mu.Lock()
		c.scanned += len(l.files)
		problems = append(problems, l.problems...)
		links = append(links, l.links...)
		for d := range dirs {
			all[d] = true
		}
		for _, f := range l.files {
			dump = dump || f.size > 0 && isDump(filepath.Base(f.rel))
			f.clash = folded[foldName(f.rel)] > 1
			w := cloneWork{cloneFile: f}
			for _, t := range c.targets {
				files, ok := there[t]
				if !ok || t.err != "" {
					continue
				}
				old, known := files[f.rel]
				if known && old.same(f) {
					t.same++
					continue
				}
				if known && !overwrite {
					t.kept++
					continue
				}
				t.files++
				t.bytes += f.size
				w.targets = append(w.targets, cloneDest{t, known})
			}
			if len(w.targets) > 0 {
				c.bytes += f.size
				work = append(work, w)
			}
		}
		c.mu.Unlock()
		for _, w := range work {
			select {
			case jobs <- w:
			case <-ctx.Done():
				return
			}
		}
	})
	for t, dirs := range extraDirs {
		for _, d := range dirs {
			below := scanFolder(ctx, filepath.Join(t.path, d), targetScans, func(int) {})
			for _, p := range below.problems {
				c.problem(t, p)
			}
			c.mu.Lock()
			for _, f := range below.files {
				f.rel = filepath.Join(d, f.rel)
				t.extra = append(t.extra, f)
			}
			c.mu.Unlock()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.listing, c.dirs = false, all
	if ctx.Err() != nil {
		return
	}
	if !dump {
		c.warnings = append(c.warnings, noDump)
	}
	if len(problems)+len(links) > 0 {
		text := sourceWarning(problems, links)
		if mirror {
			text += nothingDeleted
			for _, t := range c.targets {
				t.extra = nil
			}
		}
		c.warnings = append(c.warnings, text)
	}
}

const nothingDeleted = ". Dlatego tym razem nic nie zostanie usunięte w miejscach docelowych."

func folderHas(l *cloneScan, rel string) bool {
	return slices.ContainsFunc(l.files, func(f cloneFile) bool { return f.rel == rel })
}

func (c *Clone) plan(ctx context.Context, set cloneSettings) {
	targets := c.targets // not replaced before this step ends
	scans := make([]*cloneScan, len(targets))
	var src *cloneScan
	var wg sync.WaitGroup
	wg.Go(func() {
		src = scanFolder(ctx, set.Source, sourceScans, func(n int) { c.mu.Lock(); c.scanned += n; c.mu.Unlock() })
	})
	frees := make([]int64, len(targets))
	errs := make([]string, len(targets))
	for i, t := range targets {
		wg.Go(func() {
			frees[i] = -1
			at, problem := targetProblem(t.path)
			if problem != "" {
				errs[i] = problem
				return
			}
			if at != t.path {
				scans[i] = &cloneScan{}
			} else if scans[i] = scanFolder(ctx, at, targetScans, func(int) {}); len(scans[i].problems) > 0 {
				errs[i] = "Nie udało się przeczytać całego folderu: " + scans[i].problems[0]
			}
			if n, err := freeSpace(at); err == nil {
				frees[i] = n
			}
		})
	}
	wg.Wait()

	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil {
		c.phase, c.targets, c.message = "", nil, "Sprawdzanie przerwane."
		return
	}
	media, dump := false, false
	folded := map[string]int{}
	for _, f := range src.files {
		for _, seg := range strings.Split(filepath.Dir(f.rel), string(filepath.Separator)) {
			media = media || seg == "upload" || seg == "library" || seg == "thumbs"
		}
		dump = dump || f.size > 0 && isDump(filepath.Base(f.rel))
		folded[foldName(f.rel)]++
	}
	if len(src.problems) > 0 && len(src.files) == 0 {
		c.phase, c.targets, c.message = "", nil, "Nie udało się przeczytać folderu źródłowego: "+src.problems[0]
		return
	}
	if !media { // also stops an empty folder, for example of a disk that is not mounted
		c.phase, c.targets, c.message = "", nil, noMedia
		return
	}
	if !dump {
		c.warnings = append(c.warnings, noDump)
	}
	complete := len(src.problems)+len(src.links) == 0
	if !complete {
		text := sourceWarning(src.problems, src.links)
		if set.Mirror {
			text += nothingDeleted
		}
		c.warnings = append(c.warnings, text)
	}
	dirs := map[string]bool{}
	for d := range src.dirs {
		dirs[foldName(d)] = true
	}
	c.dirs = dirs
	for i, t := range targets {
		t.free, t.err = frees[i], errs[i]
		if t.err != "" {
			continue
		}
		if otherLayout(src, scans[i]) {
			c.warnings = append(c.warnings, layoutWarning(t.path))
		}
		t.parts = scans[i].parts
		t.existing = make(map[string]cloneFile, len(scans[i].files))
		for _, f := range scans[i].files {
			t.existing[f.rel] = f
			// Only inside the top folders that the source has too: whatever else is on the disk is not ours.
			if set.Mirror && complete && folded[foldName(f.rel)] == 0 && dirs[foldName(topFolder(f.rel))] && topFolder(f.rel) != f.rel {
				t.extra = append(t.extra, f)
			}
		}
		for _, l := range scans[i].links {
			if dirs[foldName(l)] {
				t.err = linkProblem(l)
			}
		}
	}
	need := map[*cloneTarget]int64{}
	for _, f := range src.files {
		f.clash = folded[foldName(f.rel)] > 1
		w := cloneWork{cloneFile: f}
		for _, t := range targets {
			if t.err != "" {
				continue
			}
			old, ok := t.existing[f.rel]
			if ok && old.same(f) {
				t.same++
				continue
			}
			if ok && !set.Overwrite {
				t.kept++
				continue
			}
			t.files++
			t.bytes += f.size
			need[t] += f.size - old.size
			w.targets = append(w.targets, cloneDest{t, ok})
		}
		if len(w.targets) > 0 {
			c.work = append(c.work, w)
		}
	}
	for _, t := range targets {
		if t.err == "" && t.free >= 0 && need[t] > t.free {
			t.err = "Za mało wolnego miejsca."
		}
	}
	// a target without enough space gets nothing, the others still do
	c.work = slices.DeleteFunc(c.work, func(w cloneWork) bool {
		return !slices.ContainsFunc(w.targets, func(t cloneDest) bool { return t.err == "" })
	})
	for _, w := range c.work {
		c.bytes += w.size
	}
	c.phase = "ready"
}

// startClone begins the second step. The program stays open until it ends, even without its window.
func (s *Server) startClone(id int) error {
	c := s.lockClone()
	defer c.mu.Unlock()
	if c.phase != "ready" || id != c.id {
		return errors.New("Najpierw sprawdź, co zostanie skopiowane.")
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.phase, c.cancel, c.started = "copying", cancel, time.Now()
	s.runClone(c, ctx, cancel, c.settings.Source, func(ctx context.Context, _ string, jobs chan<- cloneWork) {
		for _, w := range c.work {
			select {
			case jobs <- w:
			case <-ctx.Done():
				return
			}
		}
	})
	return nil
}

// runClone copies in the background what list hands out.
func (s *Server) runClone(c *Clone, ctx context.Context, cancel context.CancelFunc, source string, list func(context.Context, string, chan<- cloneWork)) {
	s.active.Add(1)
	go func() {
		defer s.active.Add(-1)
		defer cancel()
		c.run(ctx, source, list)
		c.mu.Lock()
		defer c.mu.Unlock()
		c.phase = "done"
		c.work, c.dirs = nil, nil
		for _, t := range c.targets {
			t.existing = nil
			logf("copy to %s: %d of %d files, %d deleted, %d problems, %s", t.path, t.done, t.files, t.deleted, t.problems, t.err)
		}
	}()
}

func (c *Clone) giveUp(t *cloneTarget, why string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t.err == "" {
		t.err = why
	}
}

// problem notes that something went wrong in a target, and gives the target up when it is gone.
func (c *Clone) problem(t *cloneTarget, text string) {
	gone := !isDir(t.path)
	c.mu.Lock()
	defer c.mu.Unlock()
	t.problems++
	if len(t.notes) < maxNotes {
		t.notes = append(t.notes, text)
	}
	if t.inRow++; t.err == "" && (gone || t.inRow >= maxFailures) {
		t.err = "Kopiowanie przerwane, bo zapis przestał działać. Sprawdź, czy dysk jest podłączony i czy ma wolne miejsce, a potem uruchom kopię jeszcze raz."
	}
}

func (c *Clone) alive(t *cloneTarget) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return t.err == ""
}

func (c *Clone) run(ctx context.Context, source string, list func(context.Context, string, chan<- cloneWork)) {
	for _, t := range c.targets {
		if !c.alive(t) {
			continue
		}
		if _, problem := targetProblem(t.path); problem != "" {
			c.giveUp(t, problem)
			continue
		}
		if err := os.Mkdir(t.path, 0o755); err != nil && !isDir(t.path) {
			c.giveUp(t, err.Error())
			continue
		}
		for _, p := range t.parts {
			os.Remove(filepath.Join(t.path, p))
		}
	}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	jobs := make(chan cloneWork)
	var wg sync.WaitGroup
	for range cloneWorkers {
		wg.Go(func() {
			buf := make([]byte, 1<<20)
			for w := range jobs {
				if err := c.copyFile(ctx, source, w, buf); err != nil && ctx.Err() == nil {
					if !isDir(source) {
						stop(errors.New("Folder źródłowy przestał być dostępny. Uruchom kopię jeszcze raz, a program dokończy resztę."))
						continue
					}
					for _, t := range w.targets {
						if c.alive(t.cloneTarget) {
							c.problem(t.cloneTarget, w.rel+": "+err.Error())
						}
					}
				}
			}
		})
	}
	list(ctx, source, jobs)
	close(jobs)
	wg.Wait()
	if ctx.Err() != nil {
		c.mu.Lock()
		if c.message = "Kopiowanie przerwane. Skopiowane pliki zostały, a następnym razem program dokończy resztę."; context.Cause(ctx) != context.Canceled {
			c.message = context.Cause(ctx).Error()
		}
		c.mu.Unlock()
		return
	}
	for _, t := range c.targets {
		if t.err == "" && len(t.extra) > 0 {
			c.deleteExtra(ctx, source, t)
		}
	}
}

// copyFile reads a file once and writes it to all targets that need it. It returns what went wrong
// with the source; problems of a single target are noted there and do not stop the others.
func (c *Clone) copyFile(ctx context.Context, source string, w cloneWork, buf []byte) error {
	if w.clash || w.size >= bigFile {
		c.big.Lock()
		defer c.big.Unlock()
	}
	in, err := os.Open(filepath.Join(source, w.rel))
	if err != nil {
		return err
	}
	defer in.Close()
	before, err := in.Stat()
	if err != nil {
		return err
	}
	type output struct {
		t    *cloneTarget
		path string
		f    *os.File
		err  error
	}
	var outs []*output
	drop := func(o *output) {
		o.f.Close()
		os.Remove(o.path + partSuffix)
	}
	for _, d := range w.targets {
		t := d.cloneTarget
		if !c.alive(t) {
			continue
		}
		o := &output{t: t, path: filepath.Join(t.path, w.rel)}
		if !isDir(t.path) {
			c.problem(t, w.rel+": brak folderu docelowego")
			continue
		}
		if !c.settings.Overwrite {
			// asks the disk itself, which may not tell "A.jpg" from "a.jpg"; the file may also be new there
			if _, err := os.Lstat(o.path); err == nil {
				c.mu.Lock()
				t.files--
				t.kept++
				c.mu.Unlock()
				continue
			}
		}
		if w.clash && !d.known {
			if _, err := os.Lstat(o.path); err == nil {
				c.problem(t, w.rel+": ten dysk nie odróżnia wielkich liter, a jest tu już plik o takiej samej nazwie")
				continue
			}
		}
		if err := os.MkdirAll(filepath.Dir(o.path), 0o755); err == nil {
			o.f, err = os.OpenFile(o.path+partSuffix, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
			if err != nil {
				c.problem(t, err.Error())
				continue
			}
		} else {
			c.problem(t, err.Error())
			continue
		}
		outs = append(outs, o)
	}
	var total int64
	for err == nil && len(outs) > 0 {
		if err = ctx.Err(); err != nil {
			break
		}
		var n int
		n, err = in.Read(buf)
		total += int64(n)
		var wg sync.WaitGroup
		for _, o := range outs {
			wg.Go(func() { _, o.err = o.f.Write(buf[:n]) })
		}
		wg.Wait()
		outs = slices.DeleteFunc(outs, func(o *output) bool {
			if o.err != nil {
				drop(o)
				c.problem(o.t, o.err.Error())
			}
			return o.err != nil
		})
		c.mu.Lock()
		c.read += int64(n)
		c.mu.Unlock()
	}
	if err == io.EOF {
		err = nil
		after, err2 := in.Stat()
		if err2 != nil {
			err = err2
		} else if total != before.Size() || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
			err = errors.New("plik zmienił się w trakcie kopiowania")
		}
	}
	for _, o := range outs {
		if err != nil {
			drop(o)
			continue
		}
		if e := finishFile(o.f, o.path, before.ModTime()); e != nil {
			drop(o)
			c.problem(o.t, e.Error())
			continue
		}
		c.mu.Lock()
		o.t.done++
		o.t.inRow = 0
		c.mu.Unlock()
	}
	return err
}

// finishFile gives a completely written file its real name, so that a broken run leaves no half files.
func finishFile(f *os.File, path string, modified time.Time) error {
	if err := f.Close(); err != nil {
		return err
	}
	part := path + partSuffix
	if err := os.Chtimes(part, time.Time{}, modified); err != nil {
		logf("time of %s not set: %v", path, err)
	}
	err := os.Rename(part, path)
	if errors.Is(err, fs.ErrPermission) && isFile(path) {
		os.Chmod(path, 0o644) // Windows does not replace a read-only file
		err = os.Rename(part, path)
	}
	return err
}

// deleteExtra removes what the source no longer has. It runs last and only after everything was copied.
func (c *Clone) deleteExtra(ctx context.Context, source string, t *cloneTarget) {
	c.mu.Lock()
	if t.problems > 0 {
		t.notes = append(t.notes, "Nic nie usunięto, bo nie wszystkie pliki się skopiowały.")
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	for _, f := range t.extra {
		if ctx.Err() != nil {
			c.mu.Lock()
			c.message = "Usuwanie przerwane. Wszystkie pliki są skopiowane."
			c.mu.Unlock()
			return
		}
		if !c.alive(t) {
			return
		}
		// look again: a file may have appeared, and a lost connection also looks like a missing file
		_, err := os.Lstat(filepath.Join(source, f.rel))
		if !errors.Is(err, fs.ErrNotExist) || !isDir(filepath.Join(source, topFolder(f.rel))) {
			c.problem(t, f.rel+": nie usunięto, bo nie da się potwierdzić, że nie ma go w źródle")
			continue
		}
		if err := os.Remove(filepath.Join(t.path, f.rel)); err != nil {
			c.problem(t, err.Error())
			continue
		}
		// folders that are empty now; removing one that is not fails
		for d := filepath.Dir(f.rel); d != "." && !c.dirs[foldName(d)]; d = filepath.Dir(d) {
			if os.Remove(filepath.Join(t.path, d)) != nil {
				break
			}
		}
		c.mu.Lock()
		t.deleted++
		t.inRow = 0
		c.mu.Unlock()
	}
}

func (c *Clone) state() M {
	targets := []M{}
	for _, t := range c.targets {
		var extra int64
		for _, f := range t.extra {
			extra += f.size
		}
		targets = append(targets, M{"path": t.path, "error": t.err, "files": t.files, "bytes": t.bytes, "same": t.same, "kept": t.kept, "free": t.free,
			"extra": len(t.extra), "extraBytes": extra, "done": t.done, "deleted": t.deleted, "problems": t.problems, "notes": append([]string{}, t.notes...)})
	}
	m := M{"phase": c.phase, "id": c.id, "message": c.message, "warnings": append([]string{}, c.warnings...), "scanned": c.scanned,
		"listing": c.listing, "targets": targets, "bytes": c.bytes, "read": c.read, "settings": c.settings, "system": runtime.GOOS}
	if c.phase == "copying" {
		m["seconds"] = time.Since(c.started).Seconds()
	}
	return m
}

type folder struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Free int64  `json:"free,omitempty"`
}

// listFolders answers the folder picker. Without a path it lists the disks.
func listFolders(path string) (M, error) {
	if path = cleanFolder(path); path == "" {
		return M{"path": "", "folders": disks()}, nil
	}
	if !filepath.IsAbs(path) {
		return nil, errors.New("Podaj pełną ścieżkę folderu.")
	}
	ents, err := os.ReadDir(path)
	if err != nil {
		return nil, errors.New("Nie mogę otworzyć folderu " + path)
	}
	list := []folder{}
	for _, e := range ents {
		n, p := e.Name(), filepath.Join(path, e.Name())
		if strings.HasPrefix(n, ".") || strings.HasPrefix(n, "$") || !e.IsDir() && (e.Type().IsRegular() || !isDir(p)) {
			continue
		}
		list = append(list, folder{Name: n, Path: p})
	}
	slices.SortFunc(list, func(a, b folder) int { return strings.Compare(foldName(a.Name), foldName(b.Name)) })
	up := filepath.Dir(path)
	if up == path {
		up = ""
	}
	return M{"path": path, "up": up, "folders": list}, nil
}

func (s *Server) cloneAPI(w http.ResponseWriter, r *http.Request, action string) {
	w.Header().Set("Cache-Control", "no-store")
	var in struct {
		cloneSettings
		ID int
	}
	post := r.Method == http.MethodPost
	if post && json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in) != nil {
		fail(w, 400, "Nieprawidłowe dane")
		return
	}
	answer := func(err error) {
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		w.WriteHeader(204)
	}
	switch {
	case action == "state":
		s.mu.Lock()
		media := s.media
		s.mu.Unlock()
		c := s.lockClone()
		defer c.mu.Unlock()
		m := c.state()
		m["media"] = media
		send(w, m)
	case action == "folders":
		m, err := listFolders(r.URL.Query().Get("path"))
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		send(w, m)
	case action == "check" && post:
		answer(s.checkClone(in.cloneSettings))
	case action == "copy" && post:
		answer(s.copyAtOnce(in.cloneSettings))
	case action == "start" && post:
		answer(s.startClone(in.ID))
	case action == "stop" && post:
		c := s.lockClone()
		defer c.mu.Unlock()
		if c.cancel != nil {
			c.cancel()
		}
		w.WriteHeader(204)
	default:
		fail(w, 404, "Nie znaleziono")
	}
}
