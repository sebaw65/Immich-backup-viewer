package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/gen2brain/heic"
	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
)

// Own table: the types registered in Windows are not reliable.
var mimeTypes = map[string]string{
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".jpe": "image/jpeg", ".insp": "image/jpeg", ".png": "image/png", ".gif": "image/gif",
	".webp": "image/webp", ".avif": "image/avif", ".heic": "image/heic", ".heif": "image/heif", ".hif": "image/hif",
	".bmp": "image/bmp", ".tif": "image/tiff", ".tiff": "image/tiff", ".svg": "image/svg", ".jxl": "image/jxl", ".jp2": "image/jp2",
	".dng": "image/dng", ".cr2": "image/cr2", ".cr3": "image/cr3", ".nef": "image/nef", ".arw": "image/arw", ".raf": "image/raf",
	".orf": "image/orf", ".rw2": "image/rw2", ".pef": "image/pef", ".srw": "image/srw",
	".mp4": "video/mp4", ".m4v": "video/x-m4v", ".mov": "video/quicktime", ".webm": "video/webm", ".mkv": "video/x-matroska",
	".avi": "video/x-msvideo", ".3gp": "video/3gpp", ".3gpp": "video/3gpp", ".mpg": "video/mpeg", ".mpeg": "video/mpeg", ".mpe": "video/mpeg",
	".mts": "video/mp2t", ".m2ts": "video/mp2t", ".m2t": "video/mp2t", ".wmv": "video/x-ms-wmv", ".flv": "video/x-flv", ".insv": "video/mp4", ".mxf": "application/mxf",
}

func mimeOf(name string) string {
	if t := mimeTypes[strings.ToLower(filepath.Ext(name))]; t != "" {
		return t
	}
	return "application/octet-stream"
}

func browserImage(name string) bool {
	switch mimeOf(name) {
	case "image/jpeg", "image/png", "image/gif", "image/webp", "image/avif", "image/bmp":
		return true
	}
	return false
}

func sendFile(w http.ResponseWriter, r *http.Request, path, name, contentType string) {
	f, err := os.Open(path)
	if err != nil {
		fail(w, 404, "Nie ma tego pliku w backupie")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		fail(w, 404, "Nie ma tego pliku w backupie")
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	if name != "" {
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	}
	http.ServeContent(w, r, "", st.ModTime(), f)
}

func (s *View) assetFile(a *Asset, kind string, edited bool) string {
	for _, want := range []bool{true, false} {
		if want && !(edited && a.Edited) {
			continue
		}
		for _, f := range a.Files {
			if f.Type == kind && f.Edited == want {
				if p := s.paths.Find(f.Path); p != "" {
					return p
				}
			}
		}
	}
	return ""
}

// source finds the original. A file that was only recognised by its last folders and name, like
// those of external libraries, can be a different photo, so its size has to agree.
func (s *View) source(a *Asset) string {
	p := s.paths.Find(a.Path)
	if p != "" && a.Exif.Size > 0 && (a.Library != "" || !sameMediaPath(a.Path, p)) {
		if st, err := os.Stat(p); err != nil || st.Size() != a.Exif.Size {
			return ""
		}
	}
	return p
}

// sameMediaPath tells whether the paths agree from Immich's own folder (upload, library) on.
func sameMediaPath(server, local string) bool {
	segs := strings.Split(strings.ReplaceAll(server, `\`, "/"), "/")
	for i, s := range segs {
		if s == "upload" || s == "library" {
			if strings.HasSuffix(filepath.ToSlash(local), "/"+strings.Join(segs[i:], "/")) {
				return true
			}
		}
	}
	return false
}

// original returns the file to download and its name, the edited version when asked for.
func (s *View) original(a *Asset, edited bool) (path, name string) {
	if edited && a.Edited {
		for _, f := range a.Files {
			if f.Type == "fullsize" && f.Edited {
				if p := s.paths.Find(f.Path); p != "" {
					return p, strings.TrimSuffix(a.Name, filepath.Ext(a.Name)) + filepath.Ext(p)
				}
			}
		}
	}
	return s.source(a), a.Name
}

func (s *View) thumbnail(w http.ResponseWriter, r *http.Request, a *Asset) {
	size, edited := r.URL.Query().Get("size"), r.URL.Query().Get("edited") != "false"
	order := []string{"thumbnail", "preview", "fullsize"}
	switch size {
	case "preview":
		order = []string{"preview", "fullsize"}
	case "fullsize", "original":
		order = []string{"fullsize"}
		if a.Type == "IMAGE" && !(edited && a.Edited) && browserImage(a.Name) {
			if p := s.source(a); p != "" {
				sendFile(w, r, p, "", mimeOf(a.Name))
				return
			}
		}
		order = append(order, "preview")
	}
	for _, k := range order {
		if p := s.assetFile(a, k, edited); p != "" {
			sendFile(w, r, p, "", mimeOf(p))
			return
		}
	}
	px := 1440
	if size == "" || size == "thumbnail" {
		px = 400
	}
	if a.Type == "IMAGE" {
		p, err := s.generate(r.Context(), a, px)
		if err == nil {
			sendFile(w, r, p, "", "image/jpeg")
			return
		}
		if r.Context().Err() != nil {
			return
		}
		logf("thumbnail %s (%s): %v", a.ID, a.Name, err)
	}
	// anything is better than an empty tile
	if p := s.assetFile(a, "thumbnail", edited); p != "" {
		sendFile(w, r, p, "", mimeOf(p))
		return
	}
	fail(w, 404, "Brak miniatury w backupie")
}

// keyLock lets one request work on a key while others wait, unless they are cancelled.
type keyLock struct {
	mu sync.Mutex
	m  map[string]chan struct{}
}

func (k *keyLock) lock(ctx context.Context, key string) (func(), error) {
	for {
		k.mu.Lock()
		busy := k.m[key]
		if busy == nil {
			done := make(chan struct{})
			if k.m == nil {
				k.m = map[string]chan struct{}{}
			}
			k.m[key] = done
			k.mu.Unlock()
			return func() {
				k.mu.Lock()
				delete(k.m, key)
				k.mu.Unlock()
				close(done)
			}, nil
		}
		k.mu.Unlock()
		select {
		case <-busy:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// generate makes a missing thumbnail once and keeps it in the data folder next to the program.
func (s *View) generate(ctx context.Context, a *Asset, px int) (string, error) {
	return s.cached(ctx, strconv.Itoa(px), a.ID, func() (image.Image, error) {
		src := s.source(a)
		if src == "" {
			return nil, os.ErrNotExist
		}
		img, err := decodeImage(src)
		if err != nil {
			return nil, err
		}
		return fit(img, px), nil
	})
}

func (s *View) cached(ctx context.Context, kind, id string, render func() (image.Image, error)) (string, error) {
	if len(id) < 4 || strings.ContainsAny(id, `/\.`) {
		return "", errors.New("bad id")
	}
	out := filepath.Join(s.dataDir, "thumbs", kind, id[:2], id+".jpg")
	if isFile(out) {
		return out, nil
	}
	unlock, err := s.genKeys.lock(ctx, kind+id)
	if err != nil {
		return "", err
	}
	defer unlock()
	if isFile(out) {
		return out, nil
	}
	// the interface cancels requests for photos that were scrolled away
	select {
	case s.genSlots <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if ctx.Err() != nil {
		<-s.genSlots
		return "", ctx.Err()
	}
	defer func() { <-s.genSlots }()
	img, err := render()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 82}); err != nil {
		return "", err
	}
	if err := os.WriteFile(out+".tmp", buf.Bytes(), 0o644); err != nil {
		return "", err
	}
	return out, os.Rename(out+".tmp", out)
}

const maxPixels = 200_000_000

func decodeImage(path string) (image.Image, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	cfg, format, err := image.DecodeConfig(f)
	if err != nil {
		return nil, err
	}
	if cfg.Width*cfg.Height > maxPixels {
		return nil, errors.New("image too large")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	orientation := 1
	if format == "jpeg" {
		head := make([]byte, 256<<10)
		n, _ := io.ReadFull(f, head)
		orientation = jpegOrientation(head[:n])
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
	}
	img, _, err := image.Decode(f)
	if err != nil {
		return nil, err
	}
	return oriented{img, orientation}, nil
}

// oriented shows an image the way its EXIF orientation asks for, without copying it.
type oriented struct {
	image.Image
	o int
}

func (i oriented) Bounds() image.Rectangle {
	b := i.Image.Bounds()
	if i.o >= 5 {
		return image.Rect(0, 0, b.Dy(), b.Dx())
	}
	return image.Rect(0, 0, b.Dx(), b.Dy())
}

func (i oriented) At(x, y int) color.Color {
	b := i.Image.Bounds()
	w, h := b.Dx()-1, b.Dy()-1
	switch i.o {
	case 2:
		x = w - x
	case 3:
		x, y = w-x, h-y
	case 4:
		y = h - y
	case 5:
		x, y = y, x
	case 6:
		x, y = y, h-x
	case 7:
		x, y = w-y, h-x
	case 8:
		x, y = w-y, x
	}
	return i.Image.At(b.Min.X+x, b.Min.Y+y)
}

// fit scales so that the shorter side is at most px (as Immich does), on a white background.
func fit(img image.Image, px int) image.Image {
	o, _ := img.(oriented)
	src := img
	if o.Image != nil {
		src = o.Image // scale first with the fast path, rotate the small result
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if m := min(w, h); m > px {
		w, h = max(1, w*px/m), max(1, h*px/m)
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
	draw.ApproxBiLinear.Scale(halve(dst, src, w, h))
	if o.Image == nil || o.o <= 1 {
		return dst
	}
	turned := oriented{dst, o.o}
	out := image.NewRGBA(turned.Bounds())
	draw.Draw(out, out.Bounds(), turned, image.Point{}, draw.Src)
	return out
}

func halve(dst *image.RGBA, src image.Image, w, h int) (draw.Image, image.Rectangle, image.Image, image.Rectangle, draw.Op, *draw.Options) {
	b := src.Bounds()
	// bilinear sampling aliases badly above 2x, so go through a 2x intermediate with nearest-area averaging
	if b.Dx() > 2*w {
		mid := image.NewRGBA(image.Rect(0, 0, 2*w, 2*h))
		draw.Draw(mid, mid.Bounds(), image.White, image.Point{}, draw.Src)
		draw.BiLinear.Scale(mid, mid.Bounds(), src, b, draw.Over, nil)
		src, b = mid, mid.Bounds()
	}
	return dst, dst.Bounds(), src, b, draw.Over, nil
}

func jpegOrientation(d []byte) int {
	for i := 2; i+4 <= len(d) && d[i] == 0xff; {
		n := int(binary.BigEndian.Uint16(d[i+2:]))
		if d[i+1] == 0xe1 && i+2+n <= len(d) && n > 16 && bytes.HasPrefix(d[i+4:], []byte("Exif\x00\x00")) {
			t := d[i+10 : i+2+n]
			var bo binary.ByteOrder = binary.LittleEndian
			if t[0] == 'M' {
				bo = binary.BigEndian
			}
			off := int64(bo.Uint32(t[4:]))
			if off+2 > int64(len(t)) {
				return 1
			}
			for e, c := off+2, int64(bo.Uint16(t[off:])); c > 0 && e+12 <= int64(len(t)); c, e = c-1, e+12 {
				if bo.Uint16(t[e:]) == 0x112 {
					if o := int(bo.Uint16(t[e+8:])); o >= 1 && o <= 8 {
						return o
					}
					return 1
				}
			}
			return 1
		}
		if d[i+1] == 0xda {
			break
		}
		i += 2 + n
	}
	return 1
}

func (s *View) personThumb(w http.ResponseWriter, r *http.Request, p *Person) {
	if p.Thumb != "" {
		if f := s.paths.Find(p.Thumb); f != "" {
			sendFile(w, r, f, "", mimeOf(f))
			return
		}
	}
	// no saved face crop: cut it out of the preview
	l := s.lib()
	var face *Face
	for i := range l.Faces {
		f := &l.Faces[i]
		if f.Person == p.ID && (face == nil || f.ID == p.FaceID) && l.byID[f.Asset] != nil && l.byID[f.Asset].Visibility != "locked" && f.X2 > f.X1 && f.W > 0 && f.H > 0 {
			face = f
			if f.ID == p.FaceID {
				break
			}
		}
	}
	if face == nil {
		fail(w, 404, "Brak miniatury osoby")
		return
	}
	a := l.byID[face.Asset]
	out, err := s.cached(r.Context(), "face", p.ID, func() (image.Image, error) {
		src := s.assetFile(a, "preview", false)
		if src == "" {
			src = s.source(a)
		}
		if src == "" || a.Type != "IMAGE" && src == s.source(a) {
			return nil, os.ErrNotExist
		}
		img, err := decodeImage(src)
		if err != nil {
			return nil, err
		}
		b := img.Bounds()
		fx, fy := float64(b.Dx())/float64(face.W), float64(b.Dy())/float64(face.H)
		cx, cy := float64(face.X1+face.X2)/2*fx, float64(face.Y1+face.Y2)/2*fy
		half := max(float64(face.X2-face.X1)*fx, float64(face.Y2-face.Y1)*fy) * 0.7
		crop := image.Rect(int(cx-half), int(cy-half), int(cx+half), int(cy+half)).Intersect(b)
		if crop.Empty() {
			return nil, errors.New("face outside of the image")
		}
		dst := image.NewRGBA(image.Rect(0, 0, 250, 250*crop.Dy()/crop.Dx()))
		draw.BiLinear.Scale(dst, dst.Bounds(), img, crop, draw.Src, nil)
		return dst, nil
	})
	if err != nil {
		fail(w, 404, "Brak miniatury osoby")
		return
	}
	sendFile(w, r, out, "", "image/jpeg")
}

func (s *View) playback(w http.ResponseWriter, r *http.Request, a *Asset) {
	if p := s.assetFile(a, "encoded_video", false); p != "" {
		sendFile(w, r, p, "", "video/mp4")
		return
	}
	p := s.source(a)
	if p == "" {
		fail(w, 404, "Nie ma tego filmu w backupie")
		return
	}
	t := mimeOf(p)
	if t == "video/quicktime" {
		t = "video/mp4" // same container family; the browser refuses to try "quicktime"
	}
	sendFile(w, r, p, "", t)
}

// readErr remembers a failed read, to tell a damaged file from a cancelled download.
type readErr struct {
	io.Reader
	err error
}

func (r *readErr) Read(b []byte) (int, error) {
	n, err := r.Reader.Read(b)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

var openFile = func(p string) (io.ReadCloser, error) { return os.Open(p) } // replaced in tests

var reservedName = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])(\.|$)`)

// safeName changes what Windows does not allow in file names.
func safeName(name string) string {
	name = strings.Map(func(r rune) rune {
		if r < ' ' || strings.ContainsRune(`<>:"/\|?*`, r) {
			return '_'
		}
		return r
	}, name)
	if name = strings.TrimRight(name, ". "); name == "" || reservedName.MatchString(name) {
		name = "_" + name
	}
	return name
}

func (s *View) archive(w http.ResponseWriter, r *http.Request, ids []string, name string, edited bool) {
	if name == "" {
		name = "immich"
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name + ".zip"}))
	z := zip.NewWriter(w)
	defer z.Close()
	used := map[string]bool{}
	missing := []string{}
	for _, id := range ids {
		a := s.asset(r, id)
		if a == nil {
			continue
		}
		p, fileName := s.original(a, edited)
		if p == "" {
			missing = append(missing, a.Name)
			continue
		}
		n := safeName(fileName)
		ext := filepath.Ext(n)
		base := strings.TrimSuffix(n, ext)
		for c := 1; used[strings.ToLower(n)]; c++ { // Windows does not tell a.jpg from A.JPG
			n = base + "+" + strconv.Itoa(c) + ext
		}
		used[strings.ToLower(n)] = true
		f, err := openFile(p)
		if err != nil {
			missing = append(missing, a.Name)
			continue
		}
		out, err := z.CreateHeader(&zip.FileHeader{Name: n, Method: zip.Store, Modified: time.UnixMilli(a.FileCreated)})
		if err != nil {
			f.Close()
			return
		}
		in := &readErr{Reader: f}
		_, err = io.Copy(out, in)
		f.Close()
		if in.err != nil {
			logf("archive: %s: %v", a.Name, in.err)
			missing = append(missing, a.Name+" (plik uszkodzony, w archiwum jest tylko początek)")
		} else if err != nil {
			logf("archive: %v", err)
			return
		}
	}
	if len(missing) > 0 {
		if out, err := z.Create("BRAKUJACE_PLIKI.txt"); err == nil {
			io.WriteString(out, "Tych plików nie ma w backupie albo nie dało się ich odczytać:\r\n"+strings.Join(missing, "\r\n")+"\r\n")
		}
	}
}
