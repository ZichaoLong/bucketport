package main

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

func TestSiteUsage(t *testing.T) {
	f := filepath.Join(t.TempDir(), "usage.cache")
	m := newMeter(f, "team/")
	root := "team/users/a/"
	dst := "team/public/"
	m.cache.Roots[root] = usageRow{Calibrated: 1}
	m.cache.Roots[dst] = usageRow{Calibrated: 1}
	k := root + "file"
	obs := func(op string, n int64, overwrite bool) {
		m.observe(k, Request{Op: op, Overwrite: overwrite}, Answer{Info: &Info{Size: n}}, nil)
	}
	assert := func(root string, size, files int64) {
		t.Helper()
		v := m.cache.Roots[root]
		if v.Bytes != size || v.Files != files || v.Stale {
			t.Fatal(v, size, files)
		}
	}
	obs("put", 10, false)
	assert(root, 0, 0)
	obs("stat", 10, false)
	obs("stat", 10, false)
	assert(root, 10, 1)
	obs("put", 20, true)
	obs("stat", 20, false)
	assert(root, 20, 1)
	obs("finish", 50, true)
	obs("stat", 50, false)
	assert(root, 50, 1)
	obs("delete", 50, false)
	assert(root, 0, 0)
	obs("copy", 20, false)
	assert(root, 20, 1)
	a, b := dsManifest{Bytes: 30, Files: 2}, dsManifest{Bytes: 60, Files: 3}
	m.publish(root+"set/", dsManifest{}, a)
	m.publish(root+"set/", a, b)
	assert(root, 80, 4)
	m.move(root+"set/", dst+"demo/", b)
	assert(root, 20, 1)
	assert(dst, 60, 3)
	if err := m.flush(); err != nil {
		t.Fatal(err)
	}
	m = newMeter(f, "team/")
	assert(root, 20, 1)
	assert(dst, 60, 3)
	m.observe(dst+"demo/"+datasetMarker, Request{Op: "delete"}, Answer{}, nil)
	assert(dst, 0, 0)
	obs("put", 11, true)
	obs("stat", 11, false)
	if !m.cache.Roots[root].Stale {
		t.Fatal("unobserved overwrite")
	}
	for _, op := range []string{"site-usage", "site-usage-refresh"} {
		for _, backend := range []*Backend{{admin: true, site: true, meter: m}, {mountReadOnly: true, site: true, meter: m}, {}} {
			if _, err := backend.Call(Request{Op: op}); !isCode(err, "denied") {
				t.Fatal(op, err)
			}
		}
	}
}
func TestUsageConcurrentDeltas(t *testing.T) {
	m := newMeter(filepath.Join(t.TempDir(), "state"), "")
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range 100 {
				key := fmt.Sprintf("shares/g/%d/%d", i, n)
				m.observe(key, Request{Op: "put"}, Answer{}, nil)
				m.observe(key, Request{Op: "stat"}, Answer{Info: &Info{Size: 5}}, nil)
			}
			if err := m.flush(); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if v := m.cache.Roots["shares/g/"]; v.Bytes != 8000 || v.Files != 1600 || !v.Stale {
		t.Fatal(v)
	}
}
func BenchmarkUsageDelta(b *testing.B) {
	m := newMeter("", "")
	for i := 0; i < b.N; i++ {
		m.observe("users/1/a", Request{Op: "put"}, Answer{}, nil)
		m.observe("users/1/a", Request{Op: "stat"}, Answer{Info: &Info{Size: 1024}}, nil)
	}
}
