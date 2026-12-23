package main

import (
	"bytes"
	"container/heap"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// Bounded, stable external merge sort. Blocks carry their encoded size and
// their decoded size. No row, key, file descriptor or mmap per source file
// is retained for the duration of a build.
const mergeWidth = 24

type scratchRow struct {
	key  string
	data []byte
}
type scratchRun struct {
	f     *os.File
	dir   string
	size  int64
	level int
}

func (r *scratchRun) close() {
	if r.f != nil {
		r.f.Close()
		r.f = nil
		closeScratch(r.dir, "run")
	}
}

type scratchSort struct {
	client *Client
	rows   []scratchRow
	used   int
	runs   []*scratchRun
	peak   int64
}

func (s *scratchSort) close() {
	for _, r := range s.runs {
		r.close()
	}
	s.rows = nil
	s.runs = nil
	s.used = 0
}
func (s *scratchSort) size() int64 {
	var n int64
	for _, r := range s.runs {
		n += r.size
	}
	return n
}
func (s *scratchSort) add(key string, data []byte) error {
	if len(data)+len(key)+32 > datasetPageMax {
		return fail("bundle index entry too large")
	}
	s.rows = append(s.rows, scratchRow{key, data})
	s.used += len(key) + len(data) + 48
	if s.used >= 12<<20 || len(s.rows) >= 32768 {
		return s.flush()
	}
	return nil
}
func (s *scratchSort) save(level int, scan func(func(scratchRow) error) error) (run *scratchRun, err error) {
	dir, e := s.client.datasetTemp("bucketport-sort-")
	if e != nil {
		return nil, e
	}
	f, e := os.OpenFile(filepath.Join(dir, "run"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if e != nil {
		if runtime.GOOS == "windows" {
			closeScratch(dir, "run")
		} else {
			_ = os.Remove(dir)
		}
		return nil, fileSpaceError(indexSpace, dir, e)
	}
	r := &scratchRun{f: f, dir: dir, level: level}
	defer func() {
		if err != nil {
			r.close()
		}
	}()
	if e = detachIndex(dir, f.Name()); e != nil {
		return nil, e
	}
	var buf []byte
	flush := func() error {
		if len(buf) == 0 {
			return nil
		}
		raw, e := encodeIndexPage(buf)
		if e != nil {
			return e
		}
		var h [8]byte
		binary.LittleEndian.PutUint32(h[:4], uint32(len(raw)))
		binary.LittleEndian.PutUint32(h[4:], uint32(len(buf)))
		if _, e = f.Write(h[:]); e != nil {
			return fileSpaceError(indexSpace, dir, e)
		}
		if _, e = f.Write(raw); e != nil {
			return fileSpaceError(indexSpace, dir, e)
		}
		r.size += int64(len(raw) + 8)
		buf = buf[:0]
		return nil
	}
	err = scan(func(v scratchRow) error {
		if len(buf)+len(v.key)+len(v.data)+8 > 256<<10 {
			if e := flush(); e != nil {
				return e
			}
		}
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(v.key)))
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(v.data)))
		buf = append(buf, v.key...)
		buf = append(buf, v.data...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err = flush(); err != nil {
		return nil, err
	}
	s.peak = max(s.peak, r.size+s.size())
	return r, nil
}
func (s *scratchSort) flush() error {
	if len(s.rows) == 0 {
		return nil
	}
	slices.SortStableFunc(s.rows, func(a, b scratchRow) int { return strings.Compare(a.key, b.key) })
	r, e := s.save(0, func(emit func(scratchRow) error) error {
		for _, v := range s.rows {
			if e := emit(v); e != nil {
				return e
			}
		}
		return nil
	})
	if e != nil {
		return e
	}
	s.rows = nil
	s.used = 0
	s.runs = append(s.runs, r)
	for len(s.runs) >= mergeWidth {
		n := len(s.runs) - mergeWidth
		if s.runs[n].level != r.level {
			break
		}
		if e = s.merge(n, len(s.runs), r.level+1); e != nil {
			return e
		}
		r = s.runs[n]
	}
	return nil
}
func (s *scratchSort) merge(a, b, level int) error {
	runs := s.runs[a:b]
	r, e := s.save(level, func(emit func(scratchRow) error) error { return readRuns(runs, emit) })
	if e != nil {
		return e
	}
	for _, old := range runs {
		old.close()
	}
	s.runs = slices.Replace(s.runs, a, b, r)
	return nil
}

type scratchCursor struct {
	r     *io.SectionReader
	buf   []byte
	row   scratchRow
	index int
}

func (c *scratchCursor) next() (bool, error) {
	if len(c.buf) == 0 {
		var h [8]byte
		if _, e := io.ReadFull(c.r, h[:]); e == io.EOF {
			return false, nil
		} else if e != nil {
			return false, e
		}
		n, m := binary.LittleEndian.Uint32(h[:4]), binary.LittleEndian.Uint32(h[4:])
		if n == 0 || n > m || m > datasetPageMax {
			return false, fail("invalid temporary block size")
		}
		buf := make([]byte, n)
		if _, e := io.ReadFull(c.r, buf); e != nil {
			return false, e
		}
		if n < m {
			var e error
			buf, e = decodeIndexPage(buf)
			if e != nil {
				return false, e
			}
		}
		if len(buf) != int(m) {
			return false, fail("incomplete temporary block")
		}
		c.buf = buf
	}
	if len(c.buf) < 8 {
		return false, io.ErrUnexpectedEOF
	}
	n, m := int(binary.LittleEndian.Uint32(c.buf[:4])), int(binary.LittleEndian.Uint32(c.buf[4:8]))
	c.buf = c.buf[8:]
	if n+m > len(c.buf) {
		return false, io.ErrUnexpectedEOF
	}
	c.row = scratchRow{string(c.buf[:n]), bytes.Clone(c.buf[n : n+m])}
	c.buf = c.buf[n+m:]
	return true, nil
}

type runHeap []*scratchCursor

func (h runHeap) Len() int { return len(h) }
func (h runHeap) Less(i, j int) bool {
	return h[i].row.key < h[j].row.key || h[i].row.key == h[j].row.key && h[i].index < h[j].index
}
func (h runHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *runHeap) Push(v any)   { *h = append(*h, v.(*scratchCursor)) }
func (h *runHeap) Pop() any     { a := *h; v := a[len(a)-1]; *h = a[:len(a)-1]; return v }
func readRuns(runs []*scratchRun, emit func(scratchRow) error) error {
	var q runHeap
	for i, r := range runs {
		c := &scratchCursor{index: i, r: io.NewSectionReader(r.f, 0, r.size)}
		if ok, e := c.next(); e != nil {
			return e
		} else if ok {
			heap.Push(&q, c)
		}
	}
	for len(q) != 0 {
		c := q[0]
		if e := emit(c.row); e != nil {
			return e
		}
		if ok, e := c.next(); e != nil {
			return e
		} else if ok {
			heap.Fix(&q, 0)
		} else {
			heap.Pop(&q)
		}
	}
	return nil
}
func (s *scratchSort) scan(emit func(scratchRow) error) error {
	if e := s.flush(); e != nil {
		return e
	}
	for len(s.runs) > mergeWidth {
		n := len(s.runs)
		if e := s.merge(n-mergeWidth, n, s.runs[n-mergeWidth].level+1); e != nil {
			return e
		}
	}
	return readRuns(s.runs, emit)
}
