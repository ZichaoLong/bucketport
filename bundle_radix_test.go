package main

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"testing"
)

type radixFixture struct {
	pages                      map[string]dsPage
	root                       dsEdge
	reads, writes, rows, bytes int
}

func (x *radixFixture) merge(rows []dsFile) error {
	if x.pages == nil {
		x.pages = map[string]dsPage{}
	}
	w := radixWriter{
		load: func(o dsObject) (*dsPage, error) {
			p, ok := x.pages[o.Hash]
			if !ok {
				return nil, fail("missing page")
			}
			x.reads++
			return &p, nil
		},
		save: func(p dsPage) (dsObject, error) {
			data, e := json.Marshal(p)
			if e != nil {
				return dsObject{}, e
			}
			x.writes++
			x.rows += len(p.Rows)
			x.bytes += len(data)
			key := dsHash(data)
			x.pages[key] = p
			return dsObject{Hash: key, Bytes: int64(len(data))}, nil
		},
	}
	slices.SortFunc(rows, func(a, b dsFile) int { return compareKeys(dsKey(a.Path), dsKey(b.Path)) })
	var e error
	x.root, e = w.update(x.root, rows, 0)
	return e
}
func (r *radixFixture) prune() {
	keep := map[string]dsPage{}
	var visit func(dsObject)
	visit = func(o dsObject) {
		p := r.pages[o.Hash]
		keep[o.Hash] = p
		for _, edge := range p.Children {
			visit(edge.Object)
		}
	}
	visit(r.root.Object)
	r.pages = keep
}
func TestRadixIncremental(t *testing.T) {
	rows := make([]dsFile, 12000)
	for i := range rows {
		rows[i] = dsFile{Path: fmt.Sprintf("训练/%06d/f%04d", i/250, i), Hash: dsHash([]byte(strconv.Itoa(i)))}
	}
	var one, many radixFixture
	if e := one.merge(slices.Clone(rows)); e != nil {
		t.Fatal(e)
	}
	for i := len(rows); i > 0; i -= 250 {
		if e := many.merge(rows[i-250 : i]); e != nil {
			t.Fatal(e)
		}
	}
	if one.root != many.root || many.rows > len(rows)*8 {
		t.Fatal("history-dependent tree or excessive rewrites", many.rows)
	}
	r := rand.New(rand.NewPCG(4, 5))
	r.Shuffle(len(rows), func(i, j int) { rows[i], rows[j] = rows[j], rows[i] })
	var shuffled radixFixture
	for i := 0; i < len(rows); i += 600 {
		if e := shuffled.merge(rows[i : i+600]); e != nil {
			t.Fatal(e)
		}
	}
	if shuffled.root != one.root {
		t.Fatal("random insertion changed tree")
	}
	changed := slices.Clone(rows)
	changed[0].Mtime = "2026-01-01T00:00:00.123456789Z"
	var stamped radixFixture
	if e := stamped.merge(changed); e != nil {
		t.Fatal(e)
	}
	if stamped.root.Object.Hash == one.root.Object.Hash || stamped.root.Object.Logical != one.root.Object.Logical || stamped.root.Object.Layout != one.root.Object.Layout {
		t.Fatal("mtime should affect the transport manifest only")
	}
}
func TestRadixScale(t *testing.T) {
	if os.Getenv("BP_SCALE_INDEX") != "yes" {
		t.Skip("opt in to metadata scale test")
	}
	const total = 100000
	rows := make([]dsFile, total)
	for i := range rows {
		rows[i] = dsFile{Path: fmt.Sprintf("data/%05d/%04d", i/100, i%100), Hash: dsHash([]byte(strconv.Itoa(i)))}
	}
	var expect dsEdge
	for _, count := range []int{1, 10, 100, 1000} {
		var x radixFixture
		for i := total; i > 0; i -= total / count {
			if e := x.merge(rows[i-total/count : i]); e != nil {
				t.Fatal(e)
			}
			if count >= 100 && i%10000 == 0 {
				x.prune()
			}
		}
		if count == 1 {
			expect = x.root
		}
		if x.root != expect {
			t.Fatal("content differs")
		}
		t.Logf("batches=%d reads=%d writes=%d rows=%d bytes_raw=%d old_rows=%d", count, x.reads, x.writes, x.rows, x.bytes, total*(count+1)/2)
	}
}
func TestRadixScattered(t *testing.T) {
	if os.Getenv("BP_SCALE_INDEX") != "yes" {
		t.Skip("opt in to metadata scale test")
	}
	const dirs, batches = 1000, 100
	var x, baseline radixFixture
	all := make([]dsFile, 0, dirs*batches)
	for i := range batches {
		batch := make([]dsFile, dirs)
		for j := range dirs {
			batch[j] = dsFile{Path: fmt.Sprintf("data/%05d/%04d", j, i), Hash: dsHash([]byte(strconv.Itoa(j*batches + i)))}
		}
		all = append(all, batch...)
		if err := x.merge(batch); err != nil {
			t.Fatal(err)
		}
		if i%5 == 0 {
			x.prune()
		}
	}
	if err := baseline.merge(all); err != nil {
		t.Fatal(err)
	}
	if baseline.root != x.root {
		t.Fatal("different root after scattered appends")
	}
	t.Logf("scattered batches=%d reads=%d writes=%d rows=%d bytes_raw=%d", batches, x.reads, x.writes, x.rows, x.bytes)
}

func TestVolumeNumbers(t *testing.T) {
	a, e := volumeSelection("1-4,9,11-", 12)
	if e != nil || len(a) != 7 || a[10] || !a[12] {
		t.Fatal(a, e)
	}
	for _, s := range []string{"0", "-1", "4-2", "1-100", "1,,3", "1,0"} {
		if _, e := volumeSelection(s, 12); e == nil {
			t.Fatal(s)
		}
	}
	if ranges([]int{1, 2, 3, 7, 9, 10}) != "1-3,7,9-10" {
		t.Fatal("bad selection")
	}
	v := imagePart{Kind: "shards", Hash: dsHash([]byte("x")), Bytes: 512 << 20}
	hs, err := planVolumes(dsManifest{}, makeParts(v, 17), volumeSize-volumeHeaderLimit-44)
	if err != nil || len(hs) != 2 {
		t.Fatal(err)
	}
	for i, h := range hs {
		_, n, e := h.frame()
		if e != nil || n > volumeSize || h.Number != i+1 {
			t.Fatal("oversized", i, n, e)
		}
	}
}
func makeParts(v imagePart, n int) []imagePart {
	x := make([]imagePart, n)
	for i := range x {
		x[i] = v
	}
	return x
}
