package main

import (
	"bytes"
	"encoding/json"
	"github.com/klauspost/compress/zstd"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPendingDownloadAndLocks(t *testing.T) {
	c, _ := fetchFixture(t, 1, 0, zeroSource(1))
	dir, e := os.OpenRoot(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer dir.Close()
	file := "dest.bin"
	dst := filepath.Join(dir.Name(), file)
	src := "/home/alice/sample"
	journal := c.state("downloads", src, dst, "tag", "v", "time")
	part := ".bucketport-" + filepath.Base(journal) + ".part"
	expected := downloadState{Pending: locator{Source: src, Tag: "tag", Version: "v", Modified: "time"}, ObjectID: digestID("sample"), Partial: filepath.Join(dir.Name(), part), Target: dst}
	if _, e = prepareDownload(dir, part, part+".resume", journal, expected); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(dst, []byte("existing"), 0600); e != nil {
		t.Fatal(e)
	}
	release, e := downloadLock(dir, file)
	if e != nil {
		t.Fatal(e)
	}
	rows, e := c.pending(nil)
	if e != nil || len(rows.(pendingList)) != 1 {
		t.Fatal(rows, e)
	}
	r := rows.(pendingList)[0]
	if !r.Busy {
		t.Fatal("did not detect active download")
	}
	if _, e = c.pending([]string{"discard", r.ID}); e == nil {
		t.Fatal("discarded live job")
	}
	release()
	if _, e = c.pending([]string{"discard", r.ID}); e != nil {
		t.Fatal(e)
	}
	if present(expected.Partial) || present(journal) || present(expected.Partial+".resume") {
		t.Fatal("partial retained")
	}
	b, e := os.ReadFile(dst)
	if e != nil || string(b) != "existing" {
		t.Fatal("changed published object")
	}
}
func TestPendingMoveGenerations(t *testing.T) {
	c, _ := fetchFixture(t, 1, 0, zeroSource(1))
	l := locator{Source: "/home/alice/src", Target: "/home/alice/dst", Realm: c.h.Realm}
	p := c.state("tree-moves", l.Source, l.Realm, l.Target)
	plan := movePlan{Pending: l, Generation: hexID(), Files: []string{l.Source + "/item"}}
	if e := writeJSON(p, plan); e != nil {
		t.Fatal(e)
	}
	r, e := c.inspectPending(p)
	if e != nil || r.ID == "" {
		t.Fatal(e)
	}
	plan.Generation = hexID()
	if e := writeJSON(p, plan); e != nil {
		t.Fatal(e)
	}
	if c.discardPending(r) == nil || !present(p) {
		t.Fatal("stale discard")
	}
}
func TestIndexPageCodecs(t *testing.T) {
	raw := bytes.Repeat([]byte("files and directories"), 5000)
	b, e := encodeIndexPage(raw)
	if e != nil || len(b) >= len(raw) {
		t.Fatal(e, len(b))
	}
	for _, data := range [][]byte{raw, b} {
		out, err := decodeIndexPage(data)
		if err != nil || !bytes.Equal(out, raw) {
			t.Fatal(err)
		}
	}
	damaged := slices.Clone(b)
	damaged[len(b)-1] ^= 1
	if _, e = decodeIndexPage(damaged); e == nil {
		t.Fatal("accepted bad checksum")
	}
	z, _ := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	defer z.Close()
	if _, e = decodeIndexPage(z.EncodeAll(make([]byte, datasetPageMax+1), nil)); e == nil {
		t.Fatal("accepted oversized page")
	}
}
func TestStreamProgressiveHelp(t *testing.T) {
	for _, topic := range []string{"all", "mount", "stream", "pending", "pending show", "pending discard"} {
		var b bytes.Buffer
		if e := printHelp(&b, strings.Fields(topic), false); e != nil || b.Len() == 0 || strings.Contains(b.String(), "abort-put") {
			t.Fatal(topic, e, b.String())
		}
	}
	if slices.Contains(completions(nil, nil, ""), "abort-put") {
		t.Fatal("legacy operation in top-level completion")
	}
	if v := completions(nil, []string{"put", "--exec"}, "o"); !slices.Contains(v, "obs:") {
		t.Fatal(v)
	}
	if v := completions(nil, []string{"put", "--exec", "obs:key", "--", "echo"}, "--"); len(v) > 0 {
		t.Fatal(v)
	}
	for _, x := range completions(&Client{}, []string{"put"}, "--") {
		if x == "--exec" || x == "--stdin" {
			t.Fatal(x)
		}
	}
	data, _ := json.Marshal(pendingItem{token: "do-not-show", file: "private", loc: locator{Source: "private"}})
	if bytes.Contains(data, []byte("private")) || bytes.Contains(data, []byte("do-not-show")) {
		t.Fatal("leaked internal metadata")
	}
}
