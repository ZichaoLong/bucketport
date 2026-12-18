package main

import (
	"fmt"
	bolt "go.etcd.io/bbolt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestTemplatesAndNatural(t *testing.T) {
	l, e := parseLayout([]byte(`{"together":["{scene}/a/{frame}.jpg","b/{frame}/{scene}.png"]}`))
	if e != nil {
		t.Fatal(e)
	}
	a, e := l.match("s/a/9.jpg")
	if e != nil {
		t.Fatal(e)
	}
	b, e := l.match("b/9/s.png")
	if e != nil || a.key != b.key || a.mask|b.mask != a.want {
		t.Fatal(a, b, e)
	}
	if natural("x/10") <= natural("x/2") || natural("01") == natural("1") {
		t.Fatal("numeric order")
	}
	for _, bad := range []string{`{"together":["{i}.jpg","{j}.png"]}`, `{"together":["{a}{b}"]}`, `{"together":["{a}/{a}"]}`, `{"rules":[{"match":"x","sample":"a"}]}`} {
		if _, e = parseLayout([]byte(bad)); e == nil {
			t.Fatal(bad)
		}
	}
	l, e = parseLayout([]byte(`{"together":["{i}.jpg","{i}.jpg"]}`))
	if e != nil {
		t.Fatal(e)
	}
	if _, e = l.match("x.jpg"); e == nil {
		t.Fatal("ambiguous")
	}
}
func TestDenseOrSparse(t *testing.T) {
	o := dsObject{Bytes: 10 << 20}
	var p []dsPlanned
	for i := range 10 {
		p = appendReadRange(p, "x", o, int64(i)<<20, 900<<10)
	}
	if a := planHints(slices.Clone(p), 4096, 16<<20); len(a) != 1 || a[0].end != o.Bytes {
		t.Fatal(a)
	}
	if a := planHints(slices.Clone(p[:3]), 4096, 16<<20); len(a) != 3 {
		t.Fatal(a)
	}
	if a := planHints(slices.Clone(p), 4096, 9<<20); len(a) != 10 {
		t.Fatal(a)
	}
}
func TestDirectoryRollup(t *testing.T) {
	totals := folderTotals{}
	for _, f := range []dsFile{{Path: "aa/e", Dir: true}, {Path: "a/ab/1", Bytes: 7}, {Path: "a/2", Bytes: 5}, {Path: "b", Bytes: 12}, {Path: "aa/x", Bytes: 0}} {
		if err := totals.addFile(f); err != nil {
			t.Fatal(err)
		}
	}
	if totals["a"] != (duCount{12, 2}) || totals["aa"] != (duCount{0, 1}) || totals["aa/e"] != (duCount{}) {
		t.Fatal(totals)
	}
}
func TestLayoutScratch(t *testing.T) {
	for _, n := range []int{9, 7000} {
		dir := t.TempDir()
		db, e := bolt.Open(filepath.Join(dir, "x"), 0600, &bolt.Options{NoSync: true})
		if e != nil {
			t.Fatal(e)
		}
		l, e := parseLayout([]byte(`{"together":["a/{i}.png","b/{i}.png"]}`))
		if e != nil {
			t.Fatal(e)
		}
		b := dsBuild{db: db, layout: l, packed: dsPacker{target: 10}}
		defer b.closeRuns()
		for i := 0; i < n; i++ {
			for _, part := range []string{"a", "b"} {
				if i == n-1 && part == "b" {
					continue
				}
				if e = b.insert(dsInput{File: dsFile{Path: fmt.Sprintf("%s/%d.png", part, i), Bytes: 4}}, true); e != nil {
					t.Fatal(e)
				}
			}
		}
		if e = b.commit(); e != nil {
			t.Fatal(e)
		}
		if e = b.arrange(); e != nil {
			t.Fatal(e)
		}
		if b.report.Missing != 1 || b.report.Complete != int64(n-1) || b.report.Shards != int64(n) {
			t.Fatal(b.report)
		}
		if e = db.Close(); e != nil {
			t.Fatal(e)
		}
	}
}
func TestBinaryCorruption(t *testing.T) {
	name := filepath.Join(t.TempDir(), "x.bin")
	if e := os.WriteFile(name, []byte(strings.Repeat("x", 104)), 0600); e != nil {
		t.Fatal(e)
	}
	b := dsBuild{layout: dsLayout{manifest: name}}
	if e := b.loadBinary(); e == nil {
		t.Fatal("corrupt binary accepted")
	}
}

func TestOrderExtensions(t *testing.T) {
	visit := func(dsSample) error { return nil }
	old := `{"id":"x","paths":["a","b"],"shard":1}`
	if err := readSampleLines(strings.NewReader(old), false, visit); err != nil {
		t.Fatal(err)
	}
	if err := readSampleLines(strings.NewReader(old), true, visit); err == nil {
		t.Fatal("unexpected order field discarded")
	}
	if err := readSampleLines(strings.NewReader(`{"id":"x","paths":["a"],"meta":{"label":1}}`), true, visit); err != nil {
		t.Fatal(err)
	}
}
