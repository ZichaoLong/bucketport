package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// A paginated metadata service; no disk objects, credentials, or network.
type pageModel struct {
	*Backend
	count, pages int
}

func (s *pageModel) Call(r Request) (Answer, error) {
	switch r.Op {
	case "ls":
		start := 0
		if r.Marker != "" {
			v, e := strconv.Atoi(r.Marker)
			if e != nil {
				return Answer{}, e
			}
			start = v
		}
		pg := Page{}
		s.pages++
		root := r.Path == "/public/src"
		n := 1000
		if root {
			n = s.count / 1000
		}
		end := min(start+min(r.Limit, 400), n)
		for i := start; i < end; i++ {
			pg.Entries = append(pg.Entries, Info{Key: fmt.Sprintf("f%04d", i), Dir: root, Size: 4096})
		}
		if end < n {
			pg.Next = strconv.Itoa(end)
		}
		return Answer{Page: &pg}, nil
	case "stat":
		if path.Dir(path.Dir(r.Path)) == "/public/src" && !hiddenDatasetPath(r.Path) {
			return Answer{Info: &Info{Key: path.Base(r.Path), Size: 4096}}, nil
		}
		return Answer{}, fault("not_found", "absent")
	}
	return s.Backend.Call(r)
}
func TestPagedInventory(t *testing.T) {
	count := 10_000
	if os.Getenv("BUCKETPORT_TEST_MILLION") == "1" {
		count = 1_000_000
	}
	isolated(t)
	sim := &pageModel{Backend: testBackend(), count: count}
	c, e := client(sim, entry{Profile: "test"})
	if e != nil {
		t.Fatal(e)
	}
	c.jobs = 8
	for _, op := range []string{"walk", "preview"} {
		t.Run(op, func(t *testing.T) {
			runtime.GC()
			var m runtime.MemStats
			sim.pages = 0
			start := time.Now()
			k := 0
			if op == "walk" {
				e = c.walkEntries("/public/src", func(p string, v Info) error {
					if v.Size != 4096 || v.Dir || p != fmt.Sprintf("/public/src/f%04d/f%04d", k/1000, k%1000) {
						return fmt.Errorf("entry %q at %d", p, k)
					}
					k++
					return nil
				})
			} else {
				dir := t.TempDir()
				var v any
				v, e = c.syncCommand([]string{"sync", "obs:/public/src", "local:" + dir + "/dst"}, options{b: map[string]bool{"dry-run": true}})
				if e == nil {
					x := v.(syncResult)
					k = int(x.Created)
					if len(x.Preview) != 20 || x.Bytes != int64(count)*4096 || x.Scanned != x.Created || present(dir+"/dst") {
						t.Fatal(x)
					}
				}
			}
			if e != nil || k != count || len(c.pages) != 0 || sim.pages != 3*count/1000+(count/1000+399)/400+map[string]int{"preview": 1}[op] {
				t.Fatalf("%d files %d pages %v", k, sim.pages, e)
			}
			runtime.ReadMemStats(&m)
			t.Logf("operation=%s count=%d pages=%d seconds=%.5f heap_end_MiB=%.2f", op, count, sim.pages, time.Since(start).Seconds(), float64(m.HeapAlloc)/(1<<20))
		})
	}
}
func TestDelayedAndInterruptedPUT(t *testing.T) {
	isolated(t)
	payload := bytes.Repeat([]byte{22}, 65536)
	for _, status := range []int{429, 503, 403, 412} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			f := &mirrorFixture{Backend: testBackend(), data: map[string][]byte{}}
			var attempts atomic.Int32
			h := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(8 * time.Millisecond)
				b, err := io.ReadAll(r.Body)
				if err != nil || !bytes.Equal(b, payload) {
					t.Errorf("unexpected body on attempt %d", attempts.Load()+1)
				}
				if attempts.Add(1) == 1 {
					w.WriteHeader(status)
					return
				}
				w.Header().Set("ETag", md5Hex(md5String(payload)))
			}))
			defer h.Close()
			old := directHTTP
			directHTTP = h.Client()
			defer func() { directHTTP = old }()
			f.url = h.URL
			c, e := client(f, entry{Profile: "test"})
			if e != nil {
				t.Fatal(e)
			}
			_, e = c.send(Request{Op: "put", Path: "/home/test/dst", Overwrite: true}, bytes.NewReader(payload), int64(len(payload)))
			retry := status == 429 || status == 503
			if (retry && (e != nil || attempts.Load() != 2)) || (!retry && (e == nil || attempts.Load() != 1)) {
				t.Fatal(e, attempts.Load())
			}
		})
	}
}
