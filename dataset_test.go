package main

import (
	"archive/tar"
	"bytes"
	"github.com/klauspost/compress/zstd"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDatasetCacheAndSparsePlanner(t *testing.T) {
	c := newDatasetCache(20)
	start := make(chan struct{})
	finish := make(chan struct{})
	go func() {
		c.read("scope1", 0, 16, func(a, b int64) ([]byte, error) { close(start); <-finish; return make([]byte, b-a), nil })
	}()
	<-start
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, e := c.read("scope1", 4, 10, func(int64, int64) ([]byte, error) { t.Error("duplicate GET"); return nil, io.EOF })
		if e != nil {
			t.Error(e)
		}
	}()
	until := time.Now().Add(time.Second)
	for c.stats().Joined == 0 && time.Now().Before(until) {
		time.Sleep(time.Millisecond)
	}
	close(finish)
	wg.Wait()
	load := func(a, b int64) ([]byte, error) { return make([]byte, b-a), nil }
	c.read("scope2", 4, 10, load)
	if s := c.stats(); s.Joined != 1 || s.Requests != 2 || s.Resident > 20 {
		t.Fatal(s)
	}
	o := dsObject{Hash: strings.Repeat("a", 64), Bytes: 1 << 25}
	files := []dsFile{{Extents: []dsExtent{{o, 4, 50}, {o, 60, 50}, {o, 1 << 23, 128}}}}
	r := planDatasetReads(files, 1024)
	if len(r) != 2 || r[0].start != 4 || r[0].end != 110 || r[1].start != 1<<23 {
		t.Fatal(r)
	}
}
func TestLiveDatasetPublication(t *testing.T) {
	profile := os.Getenv("BUCKETPORT_LIVE_DATASET_PROFILE")
	if profile == "" {
		t.Skip("requires an OBS test profile")
	}
	c, e := openClient(entry{Profile: profile})
	if e != nil {
		t.Fatal(e)
	}
	defer c.s.Close()
	root := path.Join(c.h.Home, "bucketport-layout-test-"+hexID())
	defer func() {
		if _, e := c.remove(root, true); e != nil {
			t.Error(e)
		}
	}()
	dir := t.TempDir()
	src := filepath.Join(dir, "input")
	os.MkdirAll(filepath.Join(src, "empty-dir"), 0700)
	payload := bytes.Repeat([]byte("checkpoint"), 220000)
	for name, data := range map[string][]byte{"a.bin": payload, "empty": nil} {
		if e := os.WriteFile(filepath.Join(src, name), data, 0600); e != nil {
			t.Fatal(e)
		}
	}
	opts, _, _ := parse([]string{"--shard-mib", "1"})
	original := c.s
	c.s = packIntercept{original, func(r Request) (Answer, error) {
		if r.Op == "put" && strings.Contains(r.Path, "/pages/") {
			return Answer{}, fail("interrupted index")
		}
		return original.Call(r)
	}}
	dst := root + "/local"
	if _, e = c.buildDataset(src, dst, opts, false); e == nil {
		t.Fatal("injected failure ignored")
	}
	if _, e = c.stat(dst + "/" + datasetMarker); !isCode(e, "not_found") {
		t.Fatal("partial publication", e)
	}
	c.s = original
	if _, e = c.buildDataset(src, dst, opts, false); e != nil {
		t.Fatal(e)
	}
	d, e := openDataset(c, dst, newDatasetCache(8<<20), newPageCache(2<<20))
	if e != nil {
		t.Fatal(e)
	}
	f, e := d.lookup("a.bin")
	if e != nil || len(f.Extents) < 2 {
		t.Fatal(f, e)
	}
	var b bytes.Buffer
	if e = d.copyFile(f, &b); e != nil || !bytes.Equal(b.Bytes(), payload) {
		t.Fatal(e)
	}
	if _, e = d.verify(true); e != nil {
		t.Fatal(e)
	}
	zfile := filepath.Join(dir, "in.tar.zst")
	fout, e := os.Create(zfile)
	if e != nil {
		t.Fatal(e)
	}
	z, _ := zstd.NewWriter(fout)
	tw := tar.NewWriter(z)
	for _, f := range []struct {
		name string
		data []byte
		kind byte
	}{{"empty-dir/", nil, tar.TypeDir}, {"empty", nil, tar.TypeReg}, {"a.bin", payload, tar.TypeReg}} {
		if e = tw.WriteHeader(&tar.Header{Name: f.name, Typeflag: f.kind, Mode: 0644, Size: int64(len(f.data))}); e != nil {
			t.Fatal(e)
		}
		if _, e = tw.Write(f.data); e != nil {
			t.Fatal(e)
		}
	}
	if e = tw.Close(); e != nil {
		t.Fatal(e)
	}
	if e = z.Close(); e != nil {
		t.Fatal(e)
	}
	fout.Close()
	if _, e = c.buildDataset(zfile, root+"/tar", opts, false); e != nil {
		t.Fatal(e)
	}
	second, e := openDataset(c, root+"/tar", nil, nil)
	if e != nil || second.m.Version != d.m.Version {
		t.Fatal("tar data version", e)
	}
	if _, e = c.buildDataset(src, dst, opts, false); e != nil {
		t.Fatal("idempotent retry", e)
	}
	if e = os.WriteFile(filepath.Join(src, "empty"), []byte("change"), 0600); e != nil {
		t.Fatal(e)
	}
	if _, e = c.buildDataset(src, dst, opts, false); !isCode(e, "conflict") {
		t.Fatal("published version overwritten", e)
	}
}
