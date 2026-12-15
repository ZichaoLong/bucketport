package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A control session and two HTTPS data paths. No cloud configuration, even
// for the optional large-transfer exercise.
type fetchSite struct {
	*Backend
	url                                    string
	info                                   *Info
	parts                                  []Piece
	startSHA                               string
	size                                   int64
	stopAt, starts, finishes, aborts, gets int
	loseFinish, loseVerify                 bool
	active                                 bool
	uploaded                               atomic.Int64
	puts                                   atomic.Int64
	corrupt                                atomic.Bool
	failOnce                               atomic.Bool
	limit                                  int64
}

func (s *fetchSite) Call(r Request) (Answer, error) {
	b, _ := json.Marshal(r)
	if bytes.Contains(b, []byte("topsecret")) {
		panic("source leaked to control session")
	}
	switch r.Op {
	case "hello", "allow-write":
		return s.Backend.Call(r)
	case "ls":
		return Answer{Page: &Page{}}, nil
	case "stat":
		if s.info == nil || r.Path != "/home/alice/dst" {
			return Answer{}, fault("not_found", "absent")
		}
		i := *s.info
		return Answer{Info: &i}, nil
	case "start":
		s.starts++
		s.startSHA = r.SHA
		s.active = true
		s.parts = nil
		return Answer{ID: "test-upload"}, nil
	case "parts":
		if !s.active {
			return Answer{}, fault("not_found", "gone")
		}
		return Answer{Pieces: slices.Clone(s.parts)}, nil
	case "put", "part":
		if r.Op == "put" {
			s.info = &Info{Size: 0, SHA: r.SHA, ETag: md5Hex(r.MD5)}
		} else {
			if !s.active || r.ID != "test-upload" {
				return Answer{}, fail("missing multipart")
			}
			if r.Number == s.stopAt {
				s.stopAt = 0
				return Answer{}, fail("connection dropped")
			}
			s.parts = append(s.parts, Piece{Number: r.Number, ETag: md5Hex(r.MD5), Size: min(block, s.size-int64(r.Number-1)*block)})
		}
		return Answer{Ticket: &Ticket{URL: s.url + "/obs", Headers: map[string]string{"Content-MD5": r.MD5}}}, nil
	case "finish":
		if s.info != nil && !r.Overwrite {
			return Answer{}, fault("exists", "won by another writer")
		}
		var n int64
		for k, p := range r.Pieces {
			if p.Number != k+1 || p.ETag != s.parts[k].ETag {
				return Answer{}, fail("invalid parts")
			}
			n += p.Size
		}
		if n != s.size {
			return Answer{}, fail("invalid object length")
		}
		s.info = &Info{Size: n, SHA: s.startSHA, ETag: "0123456789abcdef-3", Version: "v1"}
		s.active = false
		s.finishes++
		if s.loseFinish {
			s.loseFinish = false
			return Answer{}, fail("lost response")
		}
		return Answer{}, nil
	case "get":
		s.gets++
		if r.Expected == nil || !r.Expected.same(*s.info) {
			return Answer{}, fail("unpinned read")
		}
		if s.loseVerify {
			s.loseVerify = false
			return Answer{}, fail("verify disconnected")
		}
		return Answer{Ticket: &Ticket{URL: s.url + "/obs"}}, nil
	case "abort":
		s.aborts++
		s.active = false
		return Answer{}, nil
	}
	return Answer{}, fail("unexpected operation %s", r.Op)
}
func (s *fetchSite) serveOBS(w http.ResponseWriter, r *http.Request) {
	if r.Method == "PUT" {
		h := md5.New()
		n, e := io.Copy(h, r.Body)
		if e != nil || n != r.ContentLength || base64.StdEncoding.EncodeToString(h.Sum(nil)) != r.Header.Get("Content-MD5") {
			w.WriteHeader(400)
			return
		}
		if s.failOnce.Swap(false) {
			w.WriteHeader(503)
			return
		}
		s.puts.Add(1)
		s.uploaded.Add(n)
		if s.limit > 0 {
			time.Sleep(time.Duration(n) * time.Second / time.Duration(s.limit))
		}
		if s.corrupt.Load() {
			w.Header().Set("ETag", "ffffffffffffffffffffffffffffffff")
		} else {
			w.Header().Set("ETag", fmt.Sprintf("\"%x\"", h.Sum(nil)))
		}
		return
	}
	if s.size == 0 {
		w.Header().Set("ETag", md5Hex(md5String(nil)))
		return
	}
	var a, b int64
	if _, e := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &a, &b); e != nil {
		w.WriteHeader(416)
		return
	}
	w.Header().Set("ETag", "0123456789abcdef-3")
	w.Header().Set("x-obs-version-id", "v1")
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", a, b, s.size))
	w.Header().Set("Content-Length", fmt.Sprint(b-a+1))
	w.WriteHeader(206)
	io.CopyN(w, zeroFetchReader{}, b-a+1)
}

type zeroFetchReader struct{}

func (zeroFetchReader) Read(b []byte) (int, error) { clear(b); return len(b), nil }
func fetchZeros(n int64) string {
	h := sha256.New()
	io.CopyN(h, zeroFetchReader{}, n)
	return fmt.Sprintf("%x", h.Sum(nil))
}
func fetchFixture(t *testing.T, size, limit int64, source http.HandlerFunc) (*Client, *fetchSite) {
	t.Helper()
	isolated(t)
	s := &fetchSite{Backend: testBackend(), size: size, limit: limit}
	handler := http.NewServeMux()
	handler.HandleFunc("/obs", s.serveOBS)
	handler.HandleFunc("/", source)
	h := httptest.NewTLSServer(handler)
	oldHTTP, oldSource := directHTTP, sourceTransport
	directHTTP = h.Client()
	sourceTransport = h.Client().Transport
	t.Cleanup(func() { h.Close(); directHTTP = oldHTTP; sourceTransport = oldSource })
	s.url = h.URL
	c, e := client(s, entry{Profile: "test"})
	if e != nil {
		t.Fatal(e)
	}
	return c, s
}
func fetchCmd(c *Client, args ...string) (any, error) {
	o, a, e := parse(append([]string{"fetch", "--json"}, args...))
	if e != nil {
		return nil, e
	}
	return c.cmd(a, o)
}
func zeroSource(n int64) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"strong"`)
		http.ServeContent(w, r, "file.bin", time.Time{}, io.NewSectionReader(zeroAt{}, 0, n))
	}
}

type zeroAt struct{}

func (zeroAt) ReadAt(b []byte, _ int64) (int, error) { clear(b); return len(b), nil }

// Run in a fresh test process to measure combined peak RSS for both TLS
// servers and the client. No payload file is created.
func TestFetchLarge(t *testing.T) {
	mib, _ := strconv.ParseInt(os.Getenv("BUCKETPORT_FETCH_BENCH_MIB"), 10, 64)
	if mib <= 0 {
		t.Skip("opt-in large HTTPS transfer")
	}
	size := mib << 20
	rate, _ := strconv.ParseInt(os.Getenv("BUCKETPORT_FETCH_BENCH_RATE"), 10, 64)
	rate <<= 20
	digest := make(chan string, 1)
	c, s := fetchFixture(t, size, rate, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(size))
		h := sha256.New()
		buf := make([]byte, 128<<10)
		start := time.Now()
		for i := int64(0); i < size; i += int64(len(buf)) {
			buf[0], buf[1], buf[2] = byte(i>>17), byte(i>>25), byte(i>>33)
			chunk := buf[:min(int64(len(buf)), size-i)]
			h.Write(chunk)
			if _, e := w.Write(chunk); e != nil {
				return
			}
			if rate > 0 {
				time.Sleep(time.Duration(float64(i+int64(len(chunk)))/float64(rate)*1e9) - time.Since(start))
			}
		}
		digest <- fmt.Sprintf("%x", h.Sum(nil))
	})
	start := time.Now()
	v, err := fetchCmd(c, s.url+"/input", "obs:dst")
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	if v.(fetchReceipt).SHA != <-digest || s.uploaded.Load() != size || s.finishes != 1 {
		t.Fatal("stream mismatch")
	}
	t.Logf("%d MiB, %d segments, %.2f MiB/s", mib, s.puts.Load(), float64(mib)/elapsed.Seconds())
}

func TestFetchResume(t *testing.T) {
	size := 2*block + 123
	for _, mode := range []string{"range", "ignore", "weak", "renew", "signed-sha", "changed", "changed-data", "bad-range", "wrong-size", "wrong-part", "lost-receipt", "abort"} {
		t.Run(mode, func(t *testing.T) {
			var requests, rangeCalls atomic.Int64
			var resuming atomic.Bool
			c, s := fetchFixture(t, size, 0, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.Method != "GET" || r.Header.Get("Accept-Encoding") != "identity" {
					t.Error("wrong request")
				}
				if r.Header.Get("Range") != "" {
					rangeCalls.Add(1)
					if r.Header.Get("Range") != fmt.Sprintf("bytes=%d-", block) {
						t.Error("bad resume")
					}
				}
				if mode == "weak" || mode == "changed-data" || mode == "ignore" && resuming.Load() {
					if mode == "ignore" {
						w.Header().Set("ETag", `"strong"`)
					} else {
						w.Header().Set("ETag", `W/"weak"`)
					}
					w.Header().Set("Content-Length", fmt.Sprint(size))
					n := size
					if mode == "changed-data" && resuming.Load() {
						w.Write([]byte{1})
						n--
					}
					io.CopyN(w, zeroFetchReader{}, n)
					return
				}
				if resuming.Load() {
					switch mode {
					case "changed", "bad-range", "wrong-size":
						w.Header().Set("ETag", `"strong"`)
						start, sz := block, size
						if mode == "changed" {
							w.Header().Set("ETag", `"new"`)
						}
						if mode == "bad-range" {
							start++
						}
						if mode == "wrong-size" {
							sz++
						}
						w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, sz-1, sz))
						w.Header().Set("Content-Length", fmt.Sprint(sz-start))
						w.WriteHeader(206)
						return
					}
				}
				zeroSource(size)(w, r)
			})
			args := []string{s.url + "/data?token=topsecret", "obs:dst", "--verify"}
			if mode == "signed-sha" {
				args = append(args, "--sha256", fetchZeros(size))
			}
			s.stopAt = 2
			if _, err := fetchCmd(c, args...); err == nil {
				t.Fatal("did not interrupt")
			}
			journal := c.state("fetches", "/home/alice/dst")
			b, e := os.ReadFile(journal)
			if e != nil || len(b) > 4096 || bytes.Contains(b, []byte("topsecret")) || bytes.Contains(b, []byte("strong")) {
				t.Fatal("unsafe or missing checkpoint")
			}
			if matches, _ := filepath.Glob(filepath.Join(filepath.Dir(journal), "*.json")); len(matches) != 1 {
				t.Fatal(matches)
			}
			if _, err := purgeCommand(false, true, false); err == nil {
				t.Fatal("lost remote parts")
			}
			if mode == "abort" {
				_, e := fetchCmd(c, "--abort", "obs:dst")
				if e != nil || s.aborts != 1 || present(journal) {
					t.Fatal(e)
				}
				if _, e = purgeCommand(false, true, false); e != nil {
					t.Fatal(e)
				}
				return
			}
			if mode == "renew" || mode == "signed-sha" {
				args[0] += "2"
			}
			if mode == "wrong-part" {
				s.parts[0].ETag = strings.Repeat("c", 32)
			}
			if mode == "lost-receipt" {
				s.parts = append(s.parts, Piece{2, s.parts[0].ETag, block})
			}
			resuming.Store(true)
			v, err := fetchCmd(c, args...)
			switch mode {
			case "wrong-part", "changed", "changed-data", "bad-range", "wrong-size":
				if err == nil || s.finishes != 0 || s.puts.Load() != 1 || !present(journal) {
					t.Fatal("unsafe publication", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := v.(fetchReceipt)
			reuse, down := block, size-block
			if mode == "lost-receipt" {
				reuse = 2 * block
			}
			if mode == "renew" || mode == "ignore" || mode == "weak" {
				down = size
			}
			if !got.Verified || got.Reused != reuse || got.Downloaded != down || got.Uploaded != size-reuse || got.SHA != fetchZeros(size) || s.starts != 1 || s.finishes != 1 || present(journal) {
				t.Fatalf("%+v requests=%d", got, requests.Load())
			}
			if (mode == "weak") != (rangeCalls.Load() == 0) {
				t.Fatal("range policy", rangeCalls.Load())
			}
		})
	}
}

func TestFetchPublishAndVerify(t *testing.T) {
	n := int64(69999)
	for _, mode := range []string{"empty", "unknown", "bad-sha", "bad-etag", "retry", "lost-finish", "lost-verify", "published-changed", "verify-abort", "overwrite"} {
		t.Run(mode, func(t *testing.T) {
			size := n
			if mode == "empty" {
				size = 0
			}
			var calls atomic.Int64
			c, s := fetchFixture(t, size, 0, func(w http.ResponseWriter, r *http.Request) {
				index := calls.Add(1)
				if mode == "retry" && index <= 2 {
					w.WriteHeader([]int{0, 429, 503}[index])
					return
				}
				if mode == "unknown" {
					w.(http.Flusher).Flush()
					io.CopyN(w, zeroFetchReader{}, size)
					return
				}
				zeroSource(size)(w, r)
			})
			args := []string{s.url + "/file", "obs:dst", "--verify"}
			switch mode {
			case "overwrite":
				s.info = &Info{Size: 5}
				if _, err := fetchCmd(c, args...); !isCode(err, "exists") || calls.Load() != 0 {
					t.Fatal(err)
				}
				args = append(args, "--overwrite")
			case "bad-sha":
				args = append(args, "--sha256", fetchZeros(1))
			case "bad-etag":
				s.corrupt.Store(true)
			case "retry":
				s.failOnce.Store(true)
			case "lost-finish":
				s.loseFinish = true
				args = args[:2]
			case "lost-verify", "published-changed", "verify-abort":
				s.loseVerify = true
			}
			v, err := fetchCmd(c, args...)
			switch mode {
			case "bad-sha", "bad-etag":
				if err == nil || s.finishes > 0 {
					t.Fatal("unexpected publish")
				}
				return
			case "lost-finish", "lost-verify", "published-changed", "verify-abort":
				if err == nil || s.info == nil {
					t.Fatal("expected interrupted confirmation")
				}
				if mode == "verify-abort" {
					_, e := fetchCmd(c, "--abort", "obs:dst")
					if e != nil || s.info == nil || s.aborts != 0 {
						t.Fatal(e)
					}
					return
				}
				if mode == "published-changed" {
					s.info.Version = "v2"
				}
				v, err = fetchCmd(c, args...)
				if s.finishes != 1 || calls.Load() != 1 {
					t.Fatal("repeated download or publish")
				}
				if mode == "published-changed" {
					if !isCode(err, "conflict") {
						t.Fatal(err)
					}
					return
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			got := v.(fetchReceipt)
			if !got.Verified || got.Bytes != size || got.SHA != fetchZeros(size) || s.gets < 1 {
				t.Fatal(got)
			}
		})
	}
}
func TestFetchProbeAndInput(t *testing.T) {
	var calls atomic.Int64
	c, s := fetchFixture(t, 5000, 0, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Referer() != "" {
			t.Error("leaked referrer")
		}
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/ok", 302)
		case "/downgrade":
			http.Redirect(w, r, "http://example.invalid/", 302)
		case "/expired":
			w.WriteHeader(403)
		case "/login":
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte("login"))
		case "/encoded":
			w.Header().Set("Content-Encoding", "gzip")
		default:
			zeroSource(5000)(w, r)
		}
	})
	c.shellScanner = bufio.NewScanner(strings.NewReader(s.url + "/start?sig=topsecret\npwd\n"))
	v, e := fetchCmd(c, "--url-stdin", "obs:dst", "--dry-run")
	if e != nil {
		t.Fatal(e)
	}
	plan := v.(fetchPlan)
	if plan.Bytes != 5000 || !plan.Range || !plan.StrongETag || !c.shellScanner.Scan() || c.shellScanner.Text() != "pwd" || s.starts != 0 || present(c.state("fetches", "/home/alice/dst")) {
		t.Fatal(plan)
	}
	for _, url := range []string{"http://example.invalid", "https://u:p@example.invalid", "https://%zz", s.url + "/downgrade", s.url + "/expired", s.url + "/login", s.url + "/encoded"} {
		if _, err := fetchCmd(c, url+"?topsecret", "obs:dst", "--dry-run"); err == nil || strings.Contains(err.Error(), "topsecret") {
			t.Fatalf("invalid source %v", err)
		}
	}
	before := calls.Load()
	for _, dst := range []string{"obs:dst/", "obs:.", "dst", "local:file", "obs:/public/blocked", "obs:/home/bob/blocked", "obs://bucket/key", "obs:dst/.bucketport-archives/no"} {
		if _, e := fetchCmd(c, s.url, dst); e == nil {
			t.Fatal(dst)
		}
	}
	if calls.Load() != before || s.starts != 0 {
		t.Fatal("contacted source before validation")
	}
	for _, args := range [][]string{{"fetch", "--url-stdin"}, {"fetch", "--abort"}, {"fetch", "https://example.invalid/a"}} {
		if !slices.Contains(completions(nil, args, "o"), "obs:") {
			t.Fatal(args)
		}
	}
}
func TestFetchBoundsAndTruncation(t *testing.T) {
	for gib, want := range map[int64]int64{1: 8, 100: 16, 200: 24, 500: 56, 625: 64} {
		s := fetchState{Size: gib << 30}
		if s.step(1) != want<<20 || s.Size > s.step(1)*10000 {
			t.Fatal(gib)
		}
	}
	for _, n := range []int64{35, block} {
		empty := make(chan []byte, 2)
		empty <- nil
		empty <- nil
		chunks := make(chan fetchChunk, 2)
		readFetchChunks(context.Background(), io.MultiReader(io.LimitReader(zeroFetchReader{}, n), brokenChunk{}), fetchState{Size: -1}, -1, empty, chunks)
		piece := <-chunks
		if !isCode(piece.err, "source_retry") || piece.last {
			t.Fatal("accepted a truncated chunked stream")
		}
	}
}

type brokenChunk struct{}

func (brokenChunk) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestFetchUnreliableSource(t *testing.T) {
	const size = block + 20
	for _, mode := range []string{"412", "416", "short", "stall", "redirect-limit"} {
		t.Run(mode, func(t *testing.T) {
			var requests atomic.Int64
			c, s := fetchFixture(t, size, 0, func(w http.ResponseWriter, r *http.Request) {
				seq := requests.Add(1)
				if mode == "redirect-limit" {
					http.Redirect(w, r, "/again", 302)
					return
				}
				if mode == "stall" {
					w.WriteHeader(200)
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				}
				if seq == 1 {
					w.Header().Set("ETag", `"strong"`)
					w.Header().Set("Content-Length", fmt.Sprint(size))
					io.CopyN(w, zeroFetchReader{}, block+1)
					return
				}
				if r.Header.Get("Range") != "" && mode != "short" {
					status, _ := strconv.Atoi(mode)
					w.WriteHeader(status)
					return
				}
				zeroSource(size)(w, r)
			})
			if mode == "stall" {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				src, e := openSourceHTTP(ctx, s.url, &fetchState{}, false)
				if e != nil {
					t.Fatal(e)
				}
				defer src.body.Close()
				_, e = fetchReader{src.body, cancel, &fetchMeter{}, 30 * time.Millisecond}.Read(make([]byte, 1))
				if e == nil || ctx.Err() != context.Canceled {
					t.Fatal("idle guard", e, ctx.Err())
				}
				return
			}
			v, e := fetchCmd(c, s.url, "obs:dst")
			if mode == "redirect-limit" {
				if !isCode(e, "source_http") || requests.Load() > 10 || s.starts != 0 {
					t.Fatal(e)
				}
				return
			}
			if e != nil {
				t.Fatal(e)
			}
			got := v.(fetchReceipt)
			if got.Uploaded != size || s.puts.Load() != 2 || got.SHA != fetchZeros(size) {
				t.Fatal(got)
			}
			if mode == "short" && requests.Load() != 2 || mode != "short" && requests.Load() != 3 {
				t.Fatal(requests.Load())
			}
		})
	}
}

func TestFetchLockAndCheckpointDamage(t *testing.T) {
	c, s := fetchFixture(t, block+1, 0, zeroSource(block+1))
	journal := c.state("fetches", "/home/alice/dst")
	unlock, e := checkpointLock(journal)
	if e != nil {
		t.Fatal(e)
	}
	_, e = fetchCmd(c, s.url, "obs:dst")
	unlock()
	if e == nil || s.starts != 0 {
		t.Fatal("concurrent writers")
	}
	s.stopAt = 2
	if _, e = fetchCmd(c, s.url, "obs:dst"); e == nil {
		t.Fatal("expected interruption")
	}
	var state fetchState
	if e = readJSON(journal, &state); e != nil {
		t.Fatal(e)
	}
	state.HashState[10] ^= 1
	if e = writeJSON(journal, state); e != nil {
		t.Fatal(e)
	}
	if _, e = fetchCmd(c, s.url, "obs:dst"); e == nil || s.finishes != 0 {
		t.Fatal("accepted a damaged checkpoint")
	}
}
