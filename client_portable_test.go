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
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestCompletionScopeAndArguments(t *testing.T) {
	isolated(t)
	c, err := client(testBackend(), entry{Profile: "site"})
	if err != nil {
		t.Fatal(err)
	}
	o, _, _ := parse(nil)
	for _, cmd := range [][]string{{"put", "missing-local", "/public/x"}, {"archive", "missing-local", "/public/x"}, {"rm", "/public/x"}, {"mv", "/public/x", "own"}, {"cd", "/home/someone"}} {
		_, err = c.cmd(cmd, o)
		if !isCode(err, "denied") || !strings.Contains(err.Error(), c.h.Home) {
			t.Fatalf("%v: %v", cmd, err)
		}
	}
	for _, p := range []string{"/home/other", "/home/unregistered"} {
		_, e := c.s.Call(Request{Op: "ls", Path: p})
		if !isCode(e, "denied") || strings.Contains(e.Error(), p) {
			t.Fatal(e)
		}
	}
	checks := []struct {
		before []string
		word   string
		want   []string
	}{
		{[]string{"cd"}, "/", []string{"/home/", "/public/"}},
		{[]string{"get"}, "/home/", []string{"/home/alice/"}},
		{[]string{"get"}, "/home/other/", nil},
		{[]string{"put", "local"}, "/home/", []string{"/home/alice/"}},
		{[]string{"archive"}, "--shard", []string{"--shard-mib"}},
	}
	for _, tc := range checks {
		if got := completions(c, tc.before, tc.word); !slices.Equal(got, tc.want) {
			t.Fatalf("%v %q => %v", tc.before, tc.word, got)
		}
	}
	local := filepath.Join(t.TempDir(), "数据 a'b")
	if err = os.WriteFile(local, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"put"}, {"get", "remote"}} {
		if got := completions(c, args, strings.TrimSuffix(local, " a'b")); !slices.Equal(got, []string{local}) {
			t.Fatal(got)
		}
	}
	fn := c.tabComplete(nil)
	line := "put " + quoteWord(strings.TrimSuffix(local, " a'b"))
	got, at, ok := fn(line, len(line), '\t')
	parsed, e := words(got)
	if !ok || at != len(got) || e != nil || !slices.Equal(parsed, []string{"put", local}) {
		t.Fatal(parsed, at, ok, e)
	}
	if err = editConfig(func(cfg *Config) error { cfg.Profiles["east"] = testBackend().cloud.profile; return nil }); err != nil {
		t.Fatal(err)
	}
	if got := completions(nil, []string{"--profile"}, "ea"); !slices.Equal(got, []string{"east"}) {
		t.Fatal(got)
	}
	if runtime.GOOS == "windows" {
		v, e := words(`put "C:\用户 目录\file" remote`)
		if e != nil || v[1] != `C:\用户 目录\file` {
			t.Fatal(v, e)
		}
		for _, p := range []string{"a/NUL", "a/data:b", "A./x"} {
			if e := checkLocalTree([]string{p}); e == nil {
				t.Fatal(p)
			}
		}
	}
}

type transferFixture struct {
	*Backend
	url    string
	data   []byte
	info   Info
	ranges int
	pause  bool
}

func (s *transferFixture) Call(r Request) (Answer, error) {
	switch r.Op {
	case "get", "put":
		if r.Op == "get" {
			s.ranges++
			if s.pause && s.ranges == 2 {
				return Answer{}, fail("simulated disconnect")
			}
		}
		return Answer{Ticket: &Ticket{URL: s.url, Headers: map[string]string{"x-test-sha": r.SHA}}}, nil
	case "stat":
		return Answer{Info: &s.info}, nil
	}
	return s.Backend.Call(r)
}
func TestNativeHTTPSAndResume(t *testing.T) {
	isolated(t)
	s := &transferFixture{Backend: testBackend()}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" {
			b, e := io.ReadAll(r.Body)
			if e != nil {
				t.Error(e)
				return
			}
			s.data = b
			s.info = Info{Size: int64(len(b)), ETag: "abc123", SHA: r.Header.Get("x-test-sha")}
			return
		}
		var from, to int
		if _, e := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &from, &to); e != nil || from < 0 || to >= len(s.data) {
			http.Error(w, "invalid range", 400)
			return
		}
		w.Header().Set("ETag", s.info.ETag)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, len(s.data)))
		w.Header().Set("Content-Length", strconv.Itoa(to-from+1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(s.data[from : to+1])
	}))
	defer server.Close()
	s.url = server.URL
	old := directHTTP
	directHTTP = server.Client()
	defer func() { directHTTP = old }()
	c, e := client(s, entry{Profile: "fixture"})
	if e != nil {
		t.Fatal(e)
	}
	dir := t.TempDir()
	data := bytes.Repeat([]byte{0x61, 0xe7, 0x33}, int(block)/3+13)
	src := filepath.Join(dir, "输入 data")
	if e = os.WriteFile(src, data, 0600); e != nil {
		t.Fatal(e)
	}
	if _, e = c.put(src, "/home/alice/file", false, true); e != nil || present(src) {
		t.Fatal("put", e)
	}
	dst := filepath.Join(dir, "子目录", "download")
	s.pause = true
	if _, e = c.get("/home/alice/file", dst, false); e == nil || present(dst) {
		t.Fatal("interruption", e)
	}
	s.pause = false
	if _, e = c.get("/home/alice/file", dst, false); e != nil || s.ranges != 3 {
		t.Fatal("resume", s.ranges, e)
	}
	got, e := os.ReadFile(dst)
	if e != nil || !bytes.Equal(got, data) {
		t.Fatal("round-trip mismatch", e)
	}
	if _, e = c.get("/home/alice/file", dst, false); !isCode(e, "exists") {
		t.Fatal(e)
	}
	if _, e = c.get("/home/alice/file", dst, true); e != nil {
		t.Fatal("overwrite", e)
	}
}
func TestNativeArchive(t *testing.T) {
	isolated(t)
	src := t.TempDir()
	dst := t.TempDir()
	if err := os.Mkdir(filepath.Join(src, "子 dir"), 0700); err != nil {
		t.Fatal(err)
	}
	filename := "子 dir/test.txt"
	if err := os.WriteFile(filepath.Join(src, filename), []byte("body"), 0644); err != nil {
		t.Fatal(err)
	}
	m, marks, err := inventory(src, 1<<20)
	if err != nil || len(m.Files) != 1 || m.Files[0].Name != filename {
		t.Fatal(m.Files, err)
	}
	var buf bytes.Buffer
	if err = writeTar(&buf, src, m.Files, marks); err != nil {
		t.Fatal(err)
	}
	if _, err = extractShard(bytes.NewReader(buf.Bytes()), dst, hashString(buf.Bytes()), map[string]archiveMember{filename: m.Files[0]}, false); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, filename)); err != nil || string(b) != "body" {
		t.Fatal(err)
	}
	n, _, err := availableBytes(dst)
	if err != nil || n == 0 {
		t.Fatal(n, err)
	}
}

// An installation may add and remove its own line in an existing user profile.
func TestCompletionOwnership(t *testing.T) {
	p := filepath.Join(t.TempDir(), "profile")
	original := []byte("# existing user line\r\n")
	if err := os.WriteFile(p, original, 0600); err != nil {
		t.Fatal(err)
	}
	h := profileHook{Line: "# test hook"}
	for _, add := range []bool{true, true, false, false} {
		if err := editProfile(p, h, add); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(p)
	if err != nil || !bytes.Equal(b, original) {
		t.Fatal(string(b), err)
	}
	if _, err = installedFiles("", "", installRecord{}, installRecord{Completions: map[string]string{p: hashString(original)}}); err == nil {
		t.Fatal("unmanaged file accepted")
	}
	r := installRecord{Completions: map[string]string{p: hashString(original)}}
	if _, err = installedFiles("", "", r, r); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(p, []byte("user edit"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = installedFiles("", "", r, r); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}
