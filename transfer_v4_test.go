package main

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testTransfers(t *testing.T) (*mirrorFixture, *Client) {
	t.Helper()
	isolated(t)
	m := &mirrorFixture{Backend: testBackend(), data: map[string][]byte{}}
	h := httptest.NewTLSServer(m)
	old := directHTTP
	directHTTP = h.Client()
	m.url = h.URL
	t.Cleanup(func() { h.Close(); directHTTP = old })
	c, e := client(m, entry{Profile: "test"})
	if e != nil {
		t.Fatal(e)
	}
	return m, c
}
func v4run(c *Client, args ...string) (syncResult, error) {
	o, a, e := parse(args)
	if e != nil {
		return syncResult{}, e
	}
	v, e := c.cmd(a, o)
	r, _ := v.(syncResult)
	return r, e
}

func TestMoveBarriersAndResume(t *testing.T) {
	m, c := testTransfers(t)
	const prefix = "/home/alice/"
	for _, k := range []string{"a", "b", "z"} {
		m.data[prefix+"src/"+k] = []byte(k)
	}
	m.failCopy = prefix + "src/z"
	args := []string{"mv", "obs:src", "obs:dst", "--jobs", "1"}
	if _, e := v4run(c, args...); e == nil {
		t.Fatal("ignored copy failure")
	}
	for _, k := range []string{"a", "b", "z"} {
		if m.data[prefix+"src/"+k] == nil {
			t.Fatal("premature deletion")
		}
	}
	if m.writes != 2 {
		t.Fatal(m.writes)
	}
	m.failCopy = ""
	m.failDelete = prefix + "src/b"
	if v, e := v4run(c, args...); e == nil || v.Resumed != 2 || m.writes != 3 {
		t.Fatal(v, e, m.writes)
	}
	if m.data[prefix+"src/a"] != nil || m.data[prefix+"src/b"] == nil {
		t.Fatal("wrong cleanup boundary")
	}
	m.failDelete = ""
	m.data[prefix+"dst/z"] = []byte("changed")
	if _, e := v4run(c, args...); e == nil || m.data[prefix+"src/b"] == nil {
		t.Fatal("failed to protect source after destination changed")
	}
	m.data[prefix+"dst/z"] = []byte("z")
	if v, e := v4run(c, args...); e != nil || m.writes != 3 {
		t.Fatal(v, e, m.writes)
	}
	for k := range m.data {
		if !strings.HasPrefix(k, prefix+"dst/") || strings.Contains(k, "dst/src") {
			t.Fatal(k)
		}
	}
	if len(m.data) != 3 {
		t.Fatal("unexpected objects")
	}
}
func TestSyncPruneAndRecords(t *testing.T) {
	m, c := testTransfers(t)
	src := t.TempDir()
	save := func(name, value string) {
		if e := os.WriteFile(filepath.Join(src, name), []byte(value), 0600); e != nil {
			t.Fatal(e)
		}
	}
	save("data", "value")
	file := filepath.Join(t.TempDir(), "receipt")
	const prefix = "/home/alice/archive/"
	m.data[prefix+"other/one"] = []byte("data")
	m.data[prefix+"other/two"] = []byte("data")
	run := func(options ...string) (syncResult, error) {
		return v4run(c, append([]string{"sync", "local:" + src + "/", "obs:archive/"}, options...)...)
	}
	if v, e := run("--delete", "--dry-run"); e != nil || v.Deleted != 2 || v.DeletedDirs != 1 || v.Created != 1 || len(m.data) != 2 {
		t.Fatal(v, e)
	}
	if v, e := run("--delete", "--record", "local:"+file); e != nil || v.Deleted != 2 || len(m.data) != 1 {
		t.Fatal(v, e)
	}
	if v, e := run("--check-record", "local:"+file); e != nil || v.Verified != 1 {
		t.Fatal(v, e)
	}
	m.data[prefix+"data"] = []byte("other")
	if _, e := run("--check-record", "local:"+file); e == nil {
		t.Fatal("accepted changed destination")
	}
	if e := os.Truncate(file, 40); e != nil {
		t.Fatal(e)
	}
	if _, e := run("--check-record", "local:"+file); e == nil {
		t.Fatal("accepted partial record")
	}
	if e := os.Remove(filepath.Join(src, "data")); e != nil {
		t.Fatal(e)
	}
	if _, e := run("--delete"); e == nil || len(m.data) != 1 {
		t.Fatal("empty source deleted target")
	}
	save("other", "bad")
	m.data[prefix+"other/one"] = []byte("type mismatch")
	if _, e := run("--delete"); e == nil || len(m.data) != 2 {
		t.Fatal("type conflict did not cancel delete")
	}
}
func TestTransferNamesAndRefusal(t *testing.T) {
	m, c := testTransfers(t)
	root := t.TempDir()
	src := filepath.Join(root, "images")
	if e := os.MkdirAll(filepath.Join(src, "empty"), 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(src, "file"), []byte("ok"), 0600); e != nil {
		t.Fatal(e)
	}
	for _, a := range [][]string{{"sync", "local:" + src, "obs:one"}, {"sync", "local:" + src + "/", "obs:two"}, {"cp", "-r", "local:" + src, "obs:three"}, {"cp", "-r", "local:" + src, "obs:four"}, {"cp", "-r", "local:" + src + "/.", "obs:five"}} {
		if a[len(a)-1] == "obs:four" || a[len(a)-1] == "obs:five" {
			m.data["/home/alice/"+strings.TrimPrefix(a[len(a)-1], "obs:")+"/"] = nil
		}
		if v, e := v4run(c, a...); e != nil {
			t.Fatal(a, v, e)
		}
	}
	for _, dst := range []string{"one/images", "two", "three", "four/images", "five"} {
		prefix := "/home/alice/" + dst + "/"
		if _, ok := m.data[prefix+"empty/"]; !ok || string(m.data[prefix+"file"]) != "ok" {
			t.Fatalf("bad destination %s", dst)
		}
	}
	for _, a := range [][]string{{"cp", "local:" + src, "obs:none", "--dry-run"}, {"cp", "obs:missing", "local:" + src, "--dry-run"}, {"cp", "local:" + src + "/file", "obs:two/file"}, {"mv", "obs:two", "obs:two/sub"}, {"cp", "obs:two/file", "obs:two/file"}, {"cp", "local:x", "other"}, {"sync", "local:" + src, "obs:dataset", "--overwrite"}, {"bundle", "create", "local:" + src, "obs:two", "--append"}, {"put", "x", "y"}, {"get", "x", "y"}} {
		if _, e := v4run(c, a...); e == nil {
			t.Errorf("accepted %v", a)
		}
	}
	if m.reads != 0 {
		t.Fatal("read an object body for comparison")
	}
}
func TestWindowedBatch(t *testing.T) {
	m, c := testTransfers(t)
	src := t.TempDir()
	for i := range 31 {
		file := fmt.Sprintf("%05d", i)
		if e := os.WriteFile(filepath.Join(src, file), []byte("ok"), 0600); e != nil {
			t.Fatal(e)
		}
		m.data["/home/alice/new/"+file] = []byte("old")
	}
	if v, e := v4run(c, "sync", "local:"+src+"/", "obs:new/", "--ignore-existing"); e != nil || v.Ignored != 31 || m.reads != 0 || m.writes != 0 {
		t.Fatal(v, e)
	}
	if v, e := v4run(c, "sync", "local:"+src+"/", "obs:new/"); e != nil || v.Updated != 31 || m.reads != 0 {
		t.Fatal(v, e)
	}
}
func TestJournalModeCannotLeak(t *testing.T) {
	_, c := testTransfers(t)
	opts := options{v: map[string]string{"build-kind": "replace"}, b: map[string]bool{"overwrite": true}}
	work, e := c.useCheckpoints()
	if e != nil {
		t.Fatal(e)
	}
	defer work()
	journal := c.state("bundle-builds", "/home/alice/dst", "src", "")
	if e = writeJSON(journal, buildJournal{Revision: 1, ID: hexID()}); e != nil {
		t.Fatal(e)
	}
	for _, mode := range []string{"create", "replace", "append"} {
		opts.v["build-kind"] = mode
		opts.b["overwrite"] = mode == "replace"
		opts.b["append"] = mode == "append"
		_, done, e := c.beginBuild("/home/alice/dst", "src", opts)
		done(false)
		if e == nil {
			t.Fatal("unknown prior intent accepted", mode)
		}
	}
}

func TestDeleteRechecksSource(t *testing.T) {
	m, c := testTransfers(t)
	src := t.TempDir()
	path := filepath.Join(src, "original")
	if e := os.WriteFile(path, []byte("one"), 0600); e != nil {
		t.Fatal(e)
	}
	m.data["/home/alice/dst/disposable"] = []byte("must remain")
	p := &syncPlan{owner: c, op: "sync", from: syncEnd{nil, src}, to: syncEnd{c, "/home/alice/dst"}, mirror: true}
	if e := p.checkRoots(true); e != nil {
		t.Fatal(e)
	}
	if e := p.directory("", false); e != nil {
		t.Fatal(e)
	}
	if e := os.Rename(path, filepath.Join(src, "changed")); e != nil {
		t.Fatal(e)
	}
	if err := p.prune(); err == nil || p.result.Deleted != 0 || len(m.data) != 2 {
		t.Fatal(err, p.result)
	}
}

func TestRecordIsReadOnly(t *testing.T) {
	m, c := testTransfers(t)
	src := filepath.Join(t.TempDir(), "batch")
	if e := os.Mkdir(src, 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(src, "one"), []byte("a"), 0600); e != nil {
		t.Fatal(e)
	}
	run := func(flags ...string) (syncResult, error) {
		return v4run(c, append([]string{"sync", "local:" + src, "obs:dst/"}, flags...)...)
	}
	record := "local:" + filepath.Join(t.TempDir(), "batch.jsonl")
	for _, flag := range []string{"--check-record=", "--record="} {
		if _, e := run(flag); e == nil || m.writes != 0 {
			t.Fatal(flag, e, m.writes)
		}
	}
	if v, e := run("--record", record); e != nil || v.Verified != 1 {
		t.Fatal(v, e)
	}
	if e := os.Rename(src, src+"-gone"); e != nil {
		t.Fatal(e)
	}
	if v, e := run("--check-record", record); e != nil || v.Verified != 1 || m.writes != 1 || m.reads != 0 {
		t.Fatal(v, e)
	}
	if _, e := run("--check-record", record, "--delete"); e == nil {
		t.Fatal("accepted conflicting operation")
	}
}

func TestDryRunReportsAllCollisions(t *testing.T) {
	m, c := testTransfers(t)
	for _, k := range []string{"a", "b", "c"} {
		m.data["/home/alice/src/"+k] = []byte("value")
		if k != "b" {
			m.data["/home/alice/dst/"+k] = []byte("original")
		}
	}
	v, e := v4run(c, "cp", "-r", "obs:src/.", "obs:dst/", "--dry-run")
	if e == nil || v.Conflicts != 2 || v.Created != 1 || m.writes != 0 || m.reads != 0 {
		t.Fatal(v, e)
	}
}
