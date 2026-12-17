package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type mirrorFixture struct {
	*Backend
	mu                   sync.Mutex
	data                 map[string][]byte
	url                  string
	reads, writes        int
	noHash               bool
	times                map[string]string
	failCopy, failDelete string
}

func (m *mirrorFixture) metadata(k string, b []byte) Info {
	tag := md5Hex(md5String(b))
	i := Info{Key: path.Base(k), ETag: tag, Size: int64(len(b)), Mtime: m.times[k], Modified: "2025-01-02T03:04:05Z", SHA: dsHash(b)}
	if m.noHash {
		i.SHA = ""
	}
	return i
}
func (m *mirrorFixture) Call(r Request) (Answer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch r.Op {
	case "stat":
		b, ok := m.data[r.Path]
		if !ok {
			return Answer{}, fault("not_found", "missing")
		}
		i := m.metadata(r.Path, b)
		return Answer{Info: &i}, nil
	case "ls":
		pg := Page{}
		prefix := r.Path + "/"
		seen := map[string]bool{}
		for k, b := range m.data {
			if !strings.HasPrefix(k, prefix) {
				continue
			}
			rel := strings.TrimPrefix(k, prefix)
			if rel == "" {
				pg.MarkerObject = true
				continue
			}
			if name, _, ok := strings.Cut(rel, "/"); ok {
				if !seen[name] {
					pg.Entries = append(pg.Entries, Info{Key: name, Dir: true})
				}
				seen[name] = true
				continue
			}
			pg.Entries = append(pg.Entries, m.metadata(k, b))
		}
		return Answer{Page: &pg}, nil
	case "get", "put":
		if _, ok := m.data[r.Path]; r.Op == "put" && ok && !r.Overwrite {
			return Answer{}, fault("exists", "collision")
		}
		return Answer{Ticket: &Ticket{URL: m.url, Headers: map[string]string{"X-Object": r.Path, "X-Mtime": r.Mtime}}}, nil
	case "delete":
		if r.Path == m.failDelete {
			return Answer{}, fail("interrupted cleanup")
		}
		if b, found := m.data[r.Path]; !found || r.Expected != nil && !m.metadata(r.Path, b).same(*r.Expected) {
			return Answer{}, fault("conflict", "changed")
		}
		delete(m.data, r.Path)
		return Answer{}, nil
	case "copy":
		if r.Path == m.failCopy {
			return Answer{}, fail("interrupted copy")
		}
		if m.times == nil {
			m.times = map[string]string{}
		}
		m.times[r.To] = m.metadata(r.Path, m.data[r.Path]).fileTime()
		if _, ok := m.data[r.To]; ok && !r.Overwrite {
			return Answer{}, fault("exists", "collision")
		}
		m.data[r.To] = m.data[r.Path]
		m.writes++
		return Answer{}, nil
	}
	return m.Backend.Call(r)
}
func (m *mirrorFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := r.Header.Get("X-Object")
	if r.Method == "PUT" {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(400)
			return
		}
		m.data[k] = b
		if m.times == nil {
			m.times = map[string]string{}
		}
		m.times[k] = r.Header.Get("X-Mtime")
		m.writes++
		w.Header().Set("ETag", m.metadata(k, b).ETag)
		return
	}
	b := m.data[k]
	m.reads++
	w.Header().Set("ETag", m.metadata(k, b).ETag)
	if len(b) > 0 {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(b)-1, len(b)))
		w.WriteHeader(http.StatusPartialContent)
	}
	w.Write(b)
}
func TestSyncEndToEnd(t *testing.T) {
	isolated(t)
	f := &mirrorFixture{Backend: testBackend(), data: map[string][]byte{}}
	h := httptest.NewTLSServer(f)
	defer h.Close()
	old := directHTTP
	directHTTP = h.Client()
	defer func() { directHTTP = old }()
	f.url = h.URL
	c, e := client(f, entry{Profile: "test"})
	if e != nil {
		t.Fatal(e)
	}
	dir := t.TempDir()
	src, dst := "local:"+dir+"/", "obs:dst/"
	mk := func(k, b string) {
		t.Helper()
		if e := os.WriteFile(filepath.Join(dir, k), []byte(b), 0600); e != nil {
			t.Fatal(e)
		}
	}
	if e = os.MkdirAll(filepath.Join(dir, "empty"), 0700); e != nil {
		t.Fatal(e)
	}
	mk("a", "xyz")
	mk("zero", "")
	run := func(a, b string, flags ...string) (syncResult, error) {
		t.Helper()
		o, cmd, e := parse(append([]string{"sync", a, b}, flags...))
		if e != nil {
			t.Fatal(e)
		}
		r, e := c.cmd(cmd, o)
		if r == nil {
			return syncResult{}, e
		}
		return r.(syncResult), e
	}
	chk := func(a, b string, flags ...string) syncResult {
		t.Helper()
		v, e := run(a, b, flags...)
		if e != nil {
			t.Fatalf("%v %#v", e, v)
		}
		return v
	}
	if v := chk(src, dst, "--dry-run"); v.Created != 2 || len(v.Preview) != 2 || v.Bytes != 3 || f.writes != 0 {
		t.Fatal(v)
	}
	if v := chk(src, dst); v.Created != 2 || f.writes != 3 {
		t.Fatal(v, f.writes)
	}
	if v := chk(src, dst); v.Skipped != 2 || f.writes != 3 || f.reads != 0 {
		t.Fatal(v)
	}
	f.data["/home/alice/dst/keep"] = []byte("keep")
	mk("a", "zyx")
	tm := time.Now().Add(time.Hour)
	if e := os.Chtimes(filepath.Join(dir, "a"), tm, tm); e != nil {
		t.Fatal(e)
	}
	if v, e := run(src, dst, "--ignore-existing"); e != nil || v.Ignored != 2 || f.writes != 3 {
		t.Fatal(v, e)
	}
	if v := chk(src, dst, "--size-only"); v.Skipped != 2 || v.Updated != 0 {
		t.Fatal(v)
	}
	if v := chk(src, dst, "--dry-run"); v.Updated != 1 || f.writes != 3 {
		t.Fatal(v)
	}
	if v := chk(src, dst); v.Updated != 1 || f.writes != 4 {
		t.Fatal(v)
	}
	f.noHash = true
	if v := chk(src, dst); v.Skipped != 2 || v.Readback != 0 || f.reads != 0 {
		t.Fatal(v, f.reads)
	}
	f.noHash = false
	root := filepath.Join(t.TempDir(), "target")
	local := "local:" + root
	if v := chk(dst, local, "--dry-run"); v.Created != 3 || present(root) {
		t.Fatal(v)
	}
	if v := chk(dst, local); v.Created != 3 || !present(filepath.Join(root, "empty")) {
		t.Fatal(v)
	}
	if got, e := os.ReadFile(filepath.Join(root, "a")); e != nil || string(got) != "zyx" {
		t.Fatal(e)
	}
	if v := chk(dst, local); v.Skipped != 3 {
		t.Fatal(v)
	}
	if v := chk(dst, "obs:other"); v.Created != 3 {
		t.Fatal(v)
	}
	for _, args := range [][2]string{{src, src}, {"./missing", dst}, {src, "obs:/public"}, {dst, "obs:dst/sub"}, {dst, dst}, {"obs:does-not-exist", local}, {src, "obs:dst/" + datasetObjects}} {
		if v, e := run(args[0], args[1], "--dry-run"); e == nil {
			t.Fatal(args, v)
		}
	}
	if err := os.Symlink(dir, filepath.Join(root, "link")); err == nil {
		if v, e := run(local+"/", dst); e == nil || v.Conflicts == 0 {
			t.Fatal(v, e)
		}
	}
}
func TestUploadBoundaries(t *testing.T) {
	data := bytes.Repeat([]byte{0x41}, int(block*2)+77)
	h := sha256.New()
	n, parts, e := planUpload(h, bytes.NewReader(data), int64(len(data)), uploadStep(int64(len(data))))
	if n != int64(len(data)) || e != nil || fmt.Sprintf("%x", h.Sum(nil)) != dsHash(data) {
		t.Fatal(n, e)
	}
	if len(parts) == 0 {
		return
	}
	step := int(uploadStep(n))
	for j := len(parts) - 1; j >= 0; j-- {
		p := parts[j]
		b := data[j*step : min(len(data), (j+1)*step)]
		if j == 0 {
			b[0]++
		}
		p.start.Write(b)
		if bytes.Equal(p.start.Sum(nil), p.end) == (j == 0) {
			t.Fatal("wrong prefix verification", j)
		}
	}
	if _, _, e = planUpload(sha256.New(), bytes.NewReader(data[:500]), n, uploadStep(n)); e == nil {
		t.Fatal("short hash")
	}
}
func TestTransferLimitsAndHints(t *testing.T) {
	c := &Client{jobs: 4}
	var active, peak atomic.Int32
	n, e := c.transferTree(func(yield func(treeFile) error) error {
		for i := range 100 {
			if e := yield(treeFile{local: fmt.Sprint(i), size: 101}); e != nil {
				return e
			}
		}
		return nil
	}, func(w *Client, task treeFile) (bool, error) {
		_, release, e := w.permit()
		if e != nil {
			return false, e
		}
		n := active.Add(1)
		for p := peak.Load(); n > p; p = peak.Load() {
			if peak.CompareAndSwap(p, n) {
				break
			}
		}
		active.Add(-1)
		release()
		return false, nil
	})
	if n != 100 || e != nil || peak.Load() > 4 {
		t.Fatal(n, e, peak.Load())
	}
	cache := newDatasetCache(10)
	load := func(lo, hi int64) ([]byte, error) { return make([]byte, hi-lo), nil }
	if _, e := cache.read("x", 5, 15, load); e != nil {
		t.Fatal(e)
	}
	cache.explicitRange("x", 5, 15, true)
	if !cache.explicitRange("x", 1, 7, false) || cache.explicitRange("x", 15, 16, false) || cache.explicitRange("y", 5, 10, false) {
		t.Fatal("hint scope")
	}
	cache.read("y", 0, 10, load)
	if cache.explicitRange("x", 5, 9, false) {
		t.Fatal("stale hint")
	}
	if retryData(fault("data_http", "404")) || !retryData(fault("data_http", "429")) {
		t.Fatal("unexpected retry policy")
	}
}

func TestMultipartUpgradeBoundaries(t *testing.T) {
	for _, v := range []struct{ n, step int64 }{{24 << 20, 8 << 20}, {256 << 20, 16 << 20}, {2 << 30, 32 << 20}, {24 << 30, 32 << 20}, {500 << 30, 56 << 20}} {
		if uploadStep(v.n) != v.step {
			t.Fatal(v)
		}
		for _, state := range []uploadState{{Size: v.n}, {Size: v.n, Step: v.step}} {
			want := state.Step
			if want == 0 {
				want = partSize(v.n)
			}
			if step, err := state.layout(v.n); step != want || err != nil {
				t.Fatal(step, err)
			}
		}
		if _, err := (uploadState{Step: 1}).layout(v.n); err == nil {
			t.Fatal("accepted unsafe step")
		}
	}
}
