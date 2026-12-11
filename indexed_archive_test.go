package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

type indexedFixture struct {
	*Backend
	items map[string]Info
	url   string
}

func (s *indexedFixture) Call(r Request) (Answer, error) {
	if r.Op == "stat" {
		v, ok := s.items[r.Path]
		if !ok {
			return Answer{}, fault("not_found", "absent")
		}
		return Answer{Info: &v}, nil
	}
	if r.Op == "get" {
		return Answer{Ticket: &Ticket{URL: s.url + r.Path}}, nil
	}
	return s.Backend.Call(r)
}
func TestIndexedRangesAndReadOnlyPreview(t *testing.T) {
	isolated(t)
	source := t.TempDir()
	long := "nested/" + strings.Repeat("x", 115) + "·.txt"
	for name, val := range map[string][]byte{long: []byte("selected"), "bulk.bin": bytes.Repeat([]byte{7}, 2<<20), "skipdir/file": {1}} {
		dst := filepath.Join(source, name)
		os.MkdirAll(filepath.Dir(dst), 0700)
		if e := os.WriteFile(dst, val, 0600); e != nil {
			t.Fatal(e)
		}
	}
	m, marks, e := inventory(source, 8<<20)
	if e != nil {
		t.Fatal(e)
	}
	var tar bytes.Buffer
	if e = writeTar(&tar, source, m.Files, marks); e != nil {
		t.Fatal(e)
	}
	m.Generation = hexID()
	sh := ".bucketport-archives/" + m.Generation + "/000001.tar"
	m.Shards = []shard{{Name: sh, Size: int64(tar.Len()), ETag: "abc123", SHA: hashString(tar.Bytes())}}
	if e = m.validate(); e != nil {
		t.Fatal(e)
	}
	var transferred atomic.Int64
	site := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var from, to int
		fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &from, &to)
		if from < 0 || to < from || to >= tar.Len() {
			t.Error("bad range")
			w.WriteHeader(400)
			return
		}
		w.Header().Set("ETag", "abc123")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, tar.Len()))
		w.WriteHeader(206)
		w.Write(tar.Bytes()[from : to+1])
		transferred.Add(int64(to - from + 1))
	}))
	defer site.Close()
	old := directHTTP
	directHTTP = site.Client()
	defer func() { directHTTP = old }()
	prefix := "/home/alice/runs"
	fix := &indexedFixture{testBackend(), map[string]Info{prefix + "/" + sh: {Size: int64(tar.Len()), ETag: "abc123"}}, site.URL}
	c, e := client(fix, entry{Profile: "test"})
	if e != nil {
		t.Fatal(e)
	}
	dest := filepath.Join(t.TempDir(), "new", "out")
	o, _, _ := parse([]string{"--path", "nested", "--dry-run"})
	v, e := c.restoreFrom(m, prefix, dest, o, "", "")
	if e != nil {
		t.Fatal(e)
	}
	plan := v.(restorePlan)
	if plan.Files != 1 || plan.Cloud != 8 || plan.Logical != 8 || present(dest) || transferred.Load() != 0 {
		t.Fatal("preview", plan, transferred.Load())
	}
	delete(o.b, "dry-run")
	_, e = c.restoreFrom(m, prefix, dest, o, "", "")
	if e != nil {
		t.Fatal(e)
	}
	b, e := os.ReadFile(filepath.Join(dest, long))
	if e != nil || string(b) != "selected" || transferred.Load() != 8 || present(filepath.Join(dest, "skipdir")) {
		t.Fatal("selective restore", e, transferred.Load())
	}
	// Reading the same member to a renamed destination from the logical view.
	c.filesView = &m
	c.archiveRoot = prefix
	c.cwd = prefix
	out := filepath.Join(t.TempDir(), "renamed")
	opts, _, _ := parse(nil)
	if _, _, e = c.logicalCommand([]string{"get", long, out}, opts); e != nil {
		t.Fatal(e)
	}
	b, e = os.ReadFile(out)
	sha := sha256.Sum256(b)
	if e != nil || hex.EncodeToString(sha[:]) != hashString([]byte("selected")) {
		t.Fatal(e)
	}
	if _, _, e = c.logicalCommand([]string{"rm", long}, opts); e == nil {
		t.Fatal("writable file view")
	}
	_, e = c.switchView([]string{"shards"})
	if e != nil || c.filesView != nil || c.cwd != prefix {
		t.Fatal(e)
	}
	o.b["dry-run"] = true
	v, e = c.restoreFrom(m, prefix, dest, o, "", "")
	if e != nil || v.(restorePlan).Cloud != 0 {
		t.Fatal(e, v)
	}
	raw, _ := json.Marshal(m)
	if !bytes.Contains(raw, []byte("offset")) {
		t.Fatal("missing offset")
	}
}

type retiringFixture struct {
	*indexedFixture
	deletes     int
	changeAfter string
	live        string
}

func (s *retiringFixture) Call(r Request) (Answer, error) {
	if r.Op == "ls" {
		return Answer{Page: &Page{}}, nil
	}
	if r.Op == "delete" {
		if got, ok := s.items[r.Path]; !ok || r.Expected == nil || !got.same(*r.Expected) {
			return Answer{}, fail("object changed")
		}
		delete(s.items, r.Path)
		s.deletes++
		if r.Path == s.changeAfter {
			v := s.items[s.live]
			v.ETag = "next"
			s.items[s.live] = v
		}
		return Answer{}, nil
	}
	return s.indexedFixture.Call(r)
}

func TestRetireStopsOnPublicationAndResumes(t *testing.T) {
	isolated(t)
	root := "/home/alice/archive"
	old := manifest{Version: archiveVersion, Generation: hexID()}
	for j := 1; j <= 2; j++ {
		old.Shards = append(old.Shards, shard{Name: fmt.Sprintf(".bucketport-archives/%s/%06d.tar", old.Generation, j), ETag: "12345", Size: 1024, SHA: hashString([]byte{byte(j)})})
	}
	current := manifest{Version: archiveVersion, Generation: hexID()}
	base := &indexedFixture{Backend: testBackend(), items: map[string]Info{}}
	fix := &retiringFixture{indexedFixture: base, live: root + "/manifest.json", changeAfter: root + "/" + old.Shards[0].Name}
	receipt := root + "/.bucketport-archives/" + old.Generation + "/retired.json"
	wire, _ := json.Marshal(old)
	live, _ := json.Marshal(current)
	base.items[fix.live] = Info{Size: int64(len(live)), ETag: "live", SHA: hashString(live), Archive: true}
	base.items[receipt] = Info{Size: int64(len(wire)), ETag: "receipt", SHA: hashString(wire)}
	for _, part := range old.Shards {
		base.items[root+"/"+part.Name] = Info{Size: part.Size, ETag: part.ETag}
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != receipt {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("ETag", "receipt")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(wire)-1, len(wire)))
		w.WriteHeader(206)
		w.Write(wire)
	}))
	defer server.Close()
	base.url = server.URL
	previous := directHTTP
	directHTTP = server.Client()
	defer func() { directHTTP = previous }()
	c, e := client(fix, entry{Profile: "fixture"})
	if e != nil {
		t.Fatal(e)
	}
	o, _, _ := parse([]string{"--generation", old.Generation})
	if _, e = c.retireGeneration(root, publishedArchive{manifest: current, slot: fix.live, identity: base.items[fix.live]}, o); !isCode(e, "conflict") || fix.deletes != 1 {
		t.Fatal("interrupted retirement", fix.deletes, e)
	}
	if _, ok := base.items[receipt]; !ok {
		t.Fatal("lost retirement receipt")
	}
	if _, e = c.retireGeneration(root, publishedArchive{manifest: current, slot: fix.live, identity: base.items[fix.live]}, o); e != nil || fix.deletes != 3 {
		t.Fatal("retry", fix.deletes, e)
	}
	if _, ok := base.items[fix.live]; !ok {
		t.Fatal("removed live manifest")
	}
	o.v["generation"] = current.Generation
	if _, e = c.retireGeneration(root, publishedArchive{manifest: current, slot: fix.live, identity: base.items[fix.live]}, o); e == nil {
		t.Fatal("accepted live generation")
	}

	for _, key := range []string{fix.live, root + "/.bucketport-archives/example.tar"} {
		if e = c.ordinaryObject(key); e == nil {
			t.Fatal("allowed ordinary mutation", key)
		}
	}
	if e = c.ordinaryObject("/home/alice/project/manifest.json"); e != nil {
		t.Fatal(e)
	}
}

func TestRestoreBelowLinkedHome(t *testing.T) {
	isolated(t)
	base := t.TempDir()
	realHome := filepath.Join(base, "private")
	if err := os.Mkdir(realHome, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "home")
	if err := os.Symlink(realHome, link); err != nil {
		t.Fatal(err)
	}
	realHome, err := filepath.EvalSymlinks(realHome)
	if err != nil {
		t.Fatal(err)
	}
	opt, _, _ := parse([]string{"--path", "sub", "--dry-run"})
	m := manifest{Directories: []string{"sub"}}
	for _, suffix := range []string{"", "new/out"} {
		dest := filepath.Join(link, suffix)
		plan, err := makePlan(m, dest, opt, "", "")
		if err != nil || plan.root != filepath.Join(realHome, filepath.FromSlash(suffix)) {
			t.Fatal(dest, plan.root, err)
		}
		if present(filepath.Join(dest, "sub")) {
			t.Fatal("preview created output")
		}
	}
	outside := t.TempDir()
	if err = os.Symlink(outside, filepath.Join(realHome, "sub")); err != nil {
		t.Fatal(err)
	}
	if _, err = makePlan(m, link, opt, "", ""); err == nil {
		t.Fatal("followed a link below the selected root")
	}
}
