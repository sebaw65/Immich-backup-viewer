package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Row gives access to one COPY row by column name. Missing columns and NULLs are "".
type Row struct {
	cols map[string]int
	vals [][]byte
	null []bool
}

func (r *Row) Has(col string) bool { _, ok := r.cols[col]; return ok }

// First existing column wins, so one importer can read several schema versions.
func (r *Row) idx(names []string) int {
	for _, n := range names {
		if i, ok := r.cols[n]; ok && i < len(r.vals) {
			return i
		}
	}
	return -1
}
func (r *Row) Str(names ...string) string {
	i := r.idx(names)
	if i < 0 || r.null[i] {
		return ""
	}
	return string(r.vals[i])
}
func (r *Row) Null(names ...string) bool { i := r.idx(names); return i < 0 || r.null[i] }
func (r *Row) Bool(name string, def bool) bool {
	if r.Null(name) {
		return def
	}
	return r.Str(name) == "t"
}
func (r *Row) Int(names ...string) int64 {
	v, _ := strconv.ParseInt(r.Str(names...), 10, 64)
	return v
}

// Num is an optional number. A pointer would lose the value 0 in the index file (gob drops it).
type Num struct {
	V  float64
	OK bool
}

func (r *Row) Float(name string) Num {
	v, err := strconv.ParseFloat(r.Str(name), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) { // JSON cannot carry NaN
		return Num{}
	}
	return Num{v, true}
}

// Time returns milliseconds since the epoch, 0 when NULL or unreadable.
func (r *Row) Time(names ...string) int64 {
	s := r.Str(names...)
	if s == "" {
		return 0
	}
	for _, l := range []string{"2006-01-02 15:04:05.999999999-07", "2006-01-02 15:04:05.999999999-07:00", "2006-01-02 15:04:05.999999999-07:00:00", "2006-01-02 15:04:05.999999999", "2006-01-02"} {
		if t, err := time.Parse(l, s); err == nil {
			return t.UnixMilli()
		}
	}
	return 0
}

type countReader struct {
	r io.Reader
	n *atomic.Int64
}

func (c countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

var errNoCopy = errors.New("W zrzucie nie ma danych Immicha (brak tabeli zdjęć). Czy to na pewno zrzut SQL z Immicha?")

// ParseDump streams a plain-text pg_dump / pg_dumpall file (optionally gzipped) and calls the
// handler registered for each table. Tables without a handler are skipped without decoding.
func ParseDump(path string, read *atomic.Int64, handlers map[string]func(*Row)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var src io.Reader = bufio.NewReaderSize(countReader{f, read}, 1<<20)
	head, _ := src.(*bufio.Reader).Peek(5)
	if len(head) >= 2 && head[0] == 0x1f && head[1] == 0x8b {
		gz, err := gzip.NewReader(src)
		if err != nil {
			return err
		}
		src = gz
	} else if string(head) == "PGDMP" {
		return errors.New("To zrzut w binarnym formacie pg_dump (-Fc). Obsługiwany jest zwykły SQL (.sql lub .sql.gz), taki jaki robi Immich.")
	}
	br := bufio.NewReaderSize(src, 1<<20)

	var long []byte
	// line returns the next line without the newline; skip avoids collecting very long lines
	line := func(skip bool) ([]byte, error) {
		b, err := br.ReadSlice('\n')
		if err != bufio.ErrBufferFull {
			return bytes.TrimSuffix(bytes.TrimSuffix(b, []byte("\n")), []byte("\r")), err
		}
		long = append(long[:0], b...)
		for err == bufio.ErrBufferFull {
			b, err = br.ReadSlice('\n')
			if !skip {
				long = append(long, b...)
			}
		}
		return bytes.TrimSuffix(long, []byte("\n")), err
	}

	found := false
	for {
		l, err := line(true)
		if bytes.HasPrefix(l, []byte("COPY ")) && bytes.HasSuffix(l, []byte("FROM stdin;")) {
			table, cols := parseCopy(string(l))
			h := handlers[table]
			if h != nil {
				found = true
			}
			row := &Row{cols: cols}
			for {
				d, err := line(h == nil)
				if len(d) == 2 && d[0] == '\\' && d[1] == '.' {
					break
				}
				if err != nil {
					return fmt.Errorf("Zrzut bazy jest ucięty w tabeli %q: %w", table, noEOF(err))
				}
				if h == nil {
					continue
				}
				row.vals, row.null = splitCopy(d, row.vals[:0], row.null[:0])
				h(row)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("Nie udało się odczytać zrzutu: %w", noEOF(err))
		}
	}
	if !found {
		return errNoCopy
	}
	return nil
}

func noEOF(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

func parseCopy(l string) (string, map[string]int) {
	l = strings.TrimSuffix(strings.TrimPrefix(l, "COPY "), " FROM stdin;")
	name, list, _ := strings.Cut(l, " (")
	if i := strings.LastIndex(name, "."); i >= 0 {
		name = name[i+1:]
	}
	cols := map[string]int{}
	for i, c := range strings.Split(strings.TrimSuffix(list, ")"), ", ") {
		cols[strings.Trim(c, `"`)] = i
	}
	return strings.Trim(name, `"`), cols
}

func splitCopy(d []byte, vals [][]byte, null []bool) ([][]byte, []bool) {
	for {
		i := bytes.IndexByte(d, '\t')
		f := d
		if i >= 0 {
			f = d[:i]
		}
		if len(f) == 2 && f[0] == '\\' && f[1] == 'N' {
			vals, null = append(vals, nil), append(null, true)
		} else {
			vals, null = append(vals, unescapeCopy(f)), append(null, false)
		}
		if i < 0 {
			return vals, null
		}
		d = d[i+1:]
	}
}

func unescapeCopy(f []byte) []byte {
	if bytes.IndexByte(f, '\\') < 0 {
		return f
	}
	out := make([]byte, 0, len(f))
	for i := 0; i < len(f); i++ {
		if f[i] != '\\' || i+1 == len(f) {
			out = append(out, f[i])
			continue
		}
		i++
		switch c := f[i]; c {
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'v':
			out = append(out, '\v')
		default:
			out = append(out, c)
		}
	}
	return out
}
