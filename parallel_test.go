package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPumpBoundAndOrder(t *testing.T) {
	var active, peak atomic.Int32
	c := &Client{jobs: 4}
	produce := func(yield func(treeFile) error) error {
		for i := range 18 {
			if err := yield(treeFile{local: strconv.Itoa(i)}); err != nil {
				return err
			}
		}
		return nil
	}
	count, err := c.transferTree(produce, func(w *Client, f treeFile) (bool, error) {
		next := 0
		send := func(_ *Client, i int, x *int) error {
			n := active.Add(1)
			defer active.Add(-1)
			for v := peak.Load(); v < n; v = peak.Load() {
				if peak.CompareAndSwap(v, n) {
					break
				}
			}
			time.Sleep(time.Duration(5-i%5) * time.Millisecond)
			*x = i
			return nil
		}
		commit := func(i int, x *int) error {
			if i != next || *x != i {
				return errors.New("unordered commit")
			}
			next++
			return nil
		}
		return false, pump(w, 7, nil, send, commit)
	})
	if err != nil || count != 18 || active.Load() != 0 || peak.Load() > 4 || peak.Load() < 2 {
		t.Fatal(err, count, peak.Load(), active.Load())
	}
	got := 0
	err = pump(c, 18, nil, func(_ *Client, j int, _ *int) error {
		if j == 3 {
			return io.ErrUnexpectedEOF
		}
		return nil
	}, func(_ int, _ *int) error { got++; return nil })
	if got != 3 || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(got, err)
	}
}

type parallelSite struct {
	*Backend
	url      string
	info     Info
	mu       sync.Mutex
	pieces   map[int]Piece
	fail     atomic.Bool
	finished int
}

func (s *parallelSite) Call(r Request) (Answer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.Op {
	case "start":
		return Answer{ID: "upload"}, nil
	case "parts":
		var out Answer
		for _, part := range s.pieces {
			out.Pieces = append(out.Pieces, part)
		}
		return out, nil
	case "part", "get":
		return Answer{Ticket: &Ticket{URL: s.url, Headers: map[string]string{"X-Part": strconv.Itoa(r.Number), "Content-MD5": r.MD5}}}, nil
	case "finish":
		for j, part := range r.Pieces {
			if part.Number != j+1 || part != s.pieces[j+1] {
				return Answer{}, errors.New("mismatched multipart receipt")
			}
		}
		s.finished++
		return Answer{}, nil
	case "stat":
		if s.finished == 0 {
			return Answer{}, fault("not_found", "not committed")
		}
		i := s.info
		return Answer{Info: &i}, nil
	}
	return s.Backend.Call(r)
}
func TestParallelMultipartAndResume(t *testing.T) {
	isolated(t)
	data := bytes.Repeat([]byte{0xab, 0xcd, 0xef}, int(block)+7)
	p := "/home/alice/parallel"
	s := &parallelSite{Backend: testBackend(), info: Info{SHA: dsHash(data), ETag: "abc123", Size: int64(len(data)), Version: "version42"}, pieces: map[int]Piece{}}
	var first atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" {
			n, _ := strconv.Atoi(r.Header.Get("X-Part"))
			body, err := io.ReadAll(r.Body)
			md := md5String(body)
			if err != nil || md != r.Header.Get("Content-MD5") {
				t.Error("wrong part digest")
			}
			if n == 2 && s.fail.Load() {
				http.Error(w, "unavailable", 503)
				return
			}
			s.mu.Lock()
			if _, exists := s.pieces[n]; exists {
				t.Error("sent a confirmed part twice")
			}
			s.pieces[n] = Piece{n, md5Hex(md), int64(len(body))}
			s.mu.Unlock()
			w.Header().Set("ETag", md5Hex(md))
			return
		}
		var lo, hi int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &lo, &hi); err != nil {
			t.Error(err)
			return
		}
		if lo == 0 {
			first.Add(1)
		}
		if lo == int(block) && s.fail.Load() {
			http.Error(w, "retry", 503)
			return
		}
		w.Header().Set("ETag", "abc123")
		w.Header().Set("x-obs-version-id", "version42")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", lo, hi, len(data)))
		w.WriteHeader(206)
		_, _ = w.Write(data[lo : hi+1])
	}))
	defer server.Close()
	s.url = server.URL
	old := directHTTP
	directHTTP = server.Client()
	defer func() { directHTTP = old }()
	c, err := client(s, entry{Profile: "test"})
	if err != nil {
		t.Fatal(err)
	}
	c.jobs = 4
	src := filepath.Join(t.TempDir(), "input")
	if err := os.WriteFile(src, data, 0600); err != nil {
		t.Fatal(err)
	}
	s.fail.Store(true)
	if _, err := c.put(src, p, false, true); err == nil || s.finished != 0 || !present(src) {
		t.Fatal("failed upload published or source lost", err)
	}
	s.fail.Store(false)
	if _, err := c.put(src, p, false, false); err != nil || s.finished != 1 || len(s.pieces) != 4 {
		t.Fatal(err, s.finished)
	}
	dst := filepath.Join(t.TempDir(), "out")
	s.fail.Store(true)
	if _, err := c.get(p, dst, false); err == nil || present(dst) {
		t.Fatal("visible before success", err)
	}
	s.fail.Store(false)
	if _, err := c.get(p, dst, false); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(got, data) || first.Load() != 1 {
		t.Fatal(err, first.Load())
	}
}
func TestAdjacentAndPartialCacheHits(t *testing.T) {
	c := newDatasetCache(64)
	load := func(lo, hi int64) ([]byte, error) {
		data := make([]byte, hi-lo)
		for i := range data {
			data[i] = byte(int64(i) + lo)
		}
		return data, nil
	}
	for _, span := range [][2]int64{{3, 7}, {9, 11}, {11, 14}} {
		if _, err := c.window("file", span[0], span[1], span[0], span[1], true, load); err != nil {
			t.Fatal(err)
		}
	}
	got, err := c.read("file", 1, 16, load)
	want, _ := load(1, 16)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal(err, got)
	}
	if _, err = c.read("file", 1, 16, load); err != nil {
		t.Fatal(err)
	}
	stats := c.stats()
	if stats.Download != 15 || stats.Requests != 6 || stats.Useful != 3 || stats.Reused != 24 {
		t.Fatalf("%+v", stats)
	}
	if _, err = c.read("new version", 1, 16, load); err != nil || c.stats().Download != 30 {
		t.Fatal(err, c.stats())
	}
}
func TestOverlappingRangesShareInflight(t *testing.T) {
	c := newDatasetCache(32)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	load := func(a, b int64) ([]byte, error) {
		once.Do(func() { close(started); <-release })
		return make([]byte, b-a), nil
	}
	var wg sync.WaitGroup
	for _, lo := range []int64{0, 6, 9, 15, 12} {
		wg.Go(func() {
			if _, err := c.read("x", lo, lo+12, load); err != nil {
				t.Error(err)
			}
		})
		<-started
	}
	close(release)
	wg.Wait()
	if s := c.stats(); s.Download != 27 || s.Resident != 27 {
		t.Fatal(s)
	}
}
