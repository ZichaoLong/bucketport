package main

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"
)

func TestMountMetadataScopeAndFlight(t *testing.T) {
	c := &Client{h: Hello{Site: true, Realm: "alice", Home: "/home/alice"}}
	other := &Client{h: Hello{Site: true, Realm: "bob", Home: "/home/bob"}}
	m := dsMount{cache: newDatasetCache(16)}
	if _, err := m.object(other, "/home/alice/data"); !isCode(err, "denied") {
		t.Fatal(err)
	}
	if _, err := m.object(c, "/public/"+datasetMarker); !isCode(err, "denied") {
		t.Fatal(err)
	}
	if metadataKey(c, "/public/f") != metadataKey(other, "/public/f") || metadataKey(c, "/home/alice/f") == metadataKey(other, "/home/alice/f") {
		t.Fatal("metadata namespace")
	}
	var calls atomic.Int32
	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			v, err := m.heads.lookup("object", 4, time.Minute, m.cache, func() (Info, error) { calls.Add(1); time.Sleep(time.Millisecond); return Info{Size: 27}, nil })
			if v.Size != 27 || err != nil {
				t.Error(v, err)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 || m.cache.stats().MetadataCalls != 1 {
		t.Fatal(calls.Load())
	}
	for i := range 10 {
		m.heads.lookup(fmt.Sprint(i), 4, time.Minute, m.cache, func() (Info, error) { return Info{}, nil })
	}
	if len(m.heads.items) > 4 {
		t.Fatal("metadata cache grew")
	}
	for range 2 {
		_, err := m.heads.lookup("bad", 4, time.Minute, m.cache, func() (Info, error) { calls.Add(1); return Info{}, fail("try again") })
		if err == nil {
			t.Fatal("failed lookup became successful")
		}
	}
	if calls.Load() != 3 {
		t.Fatal("transient error cached")
	}
}
func TestSustainedLookaheadResets(t *testing.T) {
	var s sequentialReads
	const total = 256 << 20
	var span int64
	for off := int64(0); off < 16<<20; off += 128 << 10 {
		a, b, p := s.windows(off, off+(128<<10), total)
		if a > off || b < off+128<<10 || p > total || p-b > 48<<20 {
			t.Fatal(a, b, p)
		}
		span = max(span, p-b)
	}
	if span < 16<<20 {
		t.Fatal("stream never reached parallel windows", span)
	}
	lo, hi, p := s.windows(total-65536, total, total)
	if p != hi || hi-lo != 65536 {
		t.Fatal(lo, hi, p)
	}
}

func TestRollingPredictions(t *testing.T) {
	var s sequentialReads
	var last int64
	for off := int64(0); off < 96<<20; off += 128 << 10 {
		_, stop, end := s.windows(off, off+(128<<10), 128<<20)
		if end == stop {
			continue
		}
		free := 1
		s.reserve(stop, end, func(lo, hi int64) bool {
			if free == 0 {
				return false
			}
			free--
			if lo < last || hi-lo > block || hi <= lo || hi > stop+6*block {
				t.Fatal(last, lo, hi, stop)
			}
			last = hi
			return true
		})
	}
	if last != 128<<20 {
		t.Fatal("prediction frontier", last)
	}
}

func TestMountExpiryAndLRU(t *testing.T) {
	var m metaCache[Info]
	counts := newDatasetCache(16)
	get := func(key string) {
		_, _ = m.lookup(key, 3, time.Minute, counts, func() (Info, error) {
			if key == "missing" {
				return Info{}, fault("not_found", "absent")
			}
			return Info{Key: key}, nil
		})
	}
	get("a")
	get("missing")
	get("b")
	deadline := m.items["a"].expires
	if delay := time.Until(m.items["missing"].expires); delay > time.Second || delay <= 0 {
		t.Fatal(delay)
	}
	get("a")
	if !m.items["a"].expires.Equal(deadline) {
		t.Fatal("hit extended TTL")
	}
	get("missing")
	m.items["missing"].expires = time.Now().Add(-time.Second)
	get("c")
	if m.items["missing"] != nil || m.items["b"] == nil || m.negative.Len() != 0 {
		t.Fatal("expired MRU kept")
	}
	get("d")
	if m.items["b"] != nil || m.items["a"] == nil || m.lru.Len() != 3 || m.positive.Len() != 3 {
		t.Fatal("wrong LRU")
	}
	m.items["a"].expires = time.Now().Add(-time.Second)
	get("a")
	if counts.stats().MetadataCalls != 6 || counts.stats().MetadataHits != 2 {
		t.Fatal(counts.stats())
	}
}

func TestMountTimeAndRevalidation(t *testing.T) {
	m := dsMount{cache: newDatasetCache(16)}
	info := Info{Size: 5, Modified: sampleModified, Mtime: sampleOriginal, Version: "v1", ETag: "abc"}
	c := &Client{h: Hello{Site: true, Realm: "alice", Home: "/home/alice"}, s: packIntercept{call: func(r Request) (Answer, error) {
		if r.Op != "stat" {
			return Answer{}, fail("unexpected operation")
		}
		return Answer{Info: &info}, nil
	}}}
	m.timeMode = "original"
	n := mountNode{m: &m}
	check := func(expected string) {
		t.Helper()
		v, err := m.object(c, "/public/f")
		if err != nil {
			t.Fatal(err)
		}
		var a fuse.Attr
		n.attr(&a, v)
		if stamp(a.ModTime()) != expected {
			t.Fatal(a.ModTime(), expected)
		}
	}
	check(sampleOriginal)
	old := info
	info.Mtime = ""
	info.Version = "v2"
	check(sampleOriginal)
	m.observeListing(c, "/public", []Info{{Key: "f", Size: 5, ETag: "abc", Modified: sampleModified, Version: "v2"}})
	check(sampleModified)
	if m.cache.stats().HeadRequests != 2 {
		t.Fatal(m.cache.stats())
	}
	m.invalidateRead(c, "/public/f", old)
	check(sampleModified)
	if m.cache.stats().HeadRequests != 2 {
		t.Fatal("evicted newer identity")
	}
	m.invalidateRead(c, "/public/f", info)
	check(sampleModified)
	if m.cache.stats().HeadRequests != 3 {
		t.Fatal("retained failed identity")
	}
	n.manifest = &dsManifest{}
	n.file = dsFile{Bytes: 3, Mtime: sampleOriginal}
	check(sampleOriginal)
	info = old
	info.Mtime = sampleModified
	if sameMountObject(old, info) {
		t.Fatal("reused old mtime")
	}
}

func TestMountSharedTimeIsolation(t *testing.T) {
	m := dsMount{cache: newDatasetCache(16)}
	var calls atomic.Int32
	clientFor := func(name string, gid uint32) *Client {
		return &Client{h: Hello{Site: true, Realm: name, Home: "/home/" + name, Shares: map[string]shareGrant{"/group": {GID: gid}}}, s: packIntercept{call: func(r Request) (Answer, error) {
			calls.Add(1)
			time.Sleep(time.Millisecond)
			return Answer{Info: &Info{Mtime: sampleOriginal}}, nil
		}}}
	}
	alice, bob := clientFor("alice", 100), clientFor("bob", 100)
	var wg sync.WaitGroup
	for _, c := range []*Client{alice, bob} {
		for _, p := range []string{"/public/a", "/group/a", c.h.Home + "/a"} {
			for range 4 {
				wg.Go(func() {
					if v, err := m.object(c, p); err != nil || v.Mtime != sampleOriginal {
						t.Error(err, v)
					}
				})
			}
		}
	}
	wg.Wait()
	if calls.Load() != 4 {
		t.Fatal("duplicate requests", calls.Load())
	}
	bob.h.Shares = nil
	for _, p := range []string{"/group/a", "/home/alice/a"} {
		if _, err := m.object(bob, p); !isCode(err, "denied") {
			t.Fatal("accepted denied hit", err)
		}
	}
	if _, err := m.object(clientFor("other", 101), "/group/a"); err != nil || calls.Load() != 5 {
		t.Fatal(err, calls.Load())
	}
}

func TestMountMetadataCapacity(t *testing.T) {
	var cache metaCache[Info]
	counts := newDatasetCache(16)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for n := range 2 * mountHeadLimit {
		key := fmt.Sprintf("site-public\x00/public/frames/sample-%07d.bin", n)
		_, err := cache.lookup(key, mountHeadLimit, time.Minute, counts, func() (Info, error) {
			return Info{ETag: fmt.Sprintf("%032x", n), SHA: fmt.Sprintf("%064x", n), Mtime: strings.Clone(sampleOriginal), Modified: strings.Clone(sampleModified), Size: int64(n)}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	if len(cache.items) != mountHeadLimit || cache.lru.Len() != mountHeadLimit || cache.positive.Len() != mountHeadLimit || cache.negative.Len() != 0 {
		t.Fatal(len(cache.items))
	}
	t.Logf("synthetic paths, %d HEAD entries, heap delta %.2f MiB", len(cache.items), float64(int64(after.HeapAlloc)-int64(before.HeapAlloc))/(1<<20))
	runtime.KeepAlive(&cache)
}

func TestMountListAttributesAndOpen(t *testing.T) {
	const dir = "/public/samples"
	const file = dir + "/f"
	raw := Info{Key: "f", Size: 9, ETag: strings.Repeat("a", 32), Modified: sampleModified}
	head := raw
	head.Mtime, head.Version = sampleOriginal, "v1"
	c := &Client{h: Hello{Site: true, Realm: "test", Home: "/home/test"}, s: packIntercept{call: func(r Request) (Answer, error) {
		switch r.Op {
		case "ls":
			rows := []Info{{Key: "a", Dir: true}}
			if r.Marker == "next" {
				rows = []Info{{Key: "z", Dir: true}, raw, {Key: "b", Size: -1}}
			}
			return Answer{Page: &Page{Entries: rows}}, nil
		case "stat":
			if r.Path != file {
				return Answer{}, fault("not_found", "absent")
			}
			return Answer{Info: &head}, nil
		}
		return Answer{}, fail("unexpected operation")
	}}}
	ctx := fuse.NewContext(context.Background(), &fuse.Caller{Owner: fuse.Owner{Uid: uint32(os.Getuid())}})
	for _, mode := range []string{"obs", "original"} {
		m := &dsMount{session: c, personal: &mountRecord{Root: dir}, timeMode: mode, cache: newDatasetCache(16)}
		if _, e := m.listing(c, dir, ""); e != nil {
			t.Fatal(e)
		}
		if _, e := m.listing(c, dir, "next"); e != nil {
			t.Fatal(e)
		}
		i, listed, e := m.attributes(c, file)
		if e != nil || listed != (mode == "obs") || (m.cache.stats().HeadRequests == 0) != listed {
			t.Fatal(mode, i, listed, e, m.cache.stats())
		}
		n := &mountNode{m: m, p: file, raw: i, listed: listed}
		expected := sampleModified
		if mode == "original" {
			expected = sampleOriginal
		}
		var attr fuse.AttrOut
		if ec := n.Getattr(ctx, nil, &attr); ec != 0 || stamp(attr.ModTime()) != expected {
			t.Fatal(mode, ec, attr.ModTime())
		}
		fh, _, ec := n.Open(ctx, syscall.O_RDONLY)
		if ec != 0 || fh.(*mountHandle).raw.Version != "v1" || m.cache.stats().HeadRequests != 1 {
			t.Fatal(mode, ec, m.cache.stats())
		}
		var opened fuse.AttrOut
		if ec := n.Getattr(ctx, fh, &opened); ec != 0 || stamp(opened.ModTime()) != expected {
			t.Fatal(mode, ec, opened.ModTime())
		}
		if _, _, ec := n.Open(ctx, syscall.O_WRONLY); ec != syscall.EROFS {
			t.Fatal(ec)
		}
		if _, row, e := m.attributes(c, dir+"/b"); row || !isCode(e, "not_found") {
			t.Fatal("invalid LIST entry reused", row, e)
		}
		if _, row, e := m.attributes(c, dir+"/a"); row || !isCode(e, "not_found") {
			t.Fatal("directory treated as a file", row, e)
		}
		m.invalidateRead(c, file, head)
		head.ETag = strings.Repeat("b", 32)
		if _, _, ec := n.Open(ctx, 0); ec != syscall.ESTALE {
			t.Fatal("opened replacement", ec)
		}
		newInfo, fromPage, err := m.attributes(c, file)
		if err != nil || fromPage || newInfo.ETag != head.ETag {
			t.Fatal("failed read left stale LIST data", newInfo, fromPage, err)
		}
		head.ETag = raw.ETag
	}
}

func TestMountListCacheScopesAndExpiration(t *testing.T) {
	const dir = "/group/set"
	raw := Info{Key: "f", Size: 2, Modified: sampleModified, ETag: strings.Repeat("d", 32)}
	client := func(gid uint32) *Client {
		return &Client{h: Hello{Site: true, Realm: fmt.Sprint(gid), Home: "/home/test", Shares: map[string]shareGrant{"/group": {GID: gid}}}, s: packIntercept{call: func(r Request) (Answer, error) {
			if r.Op == "ls" {
				return Answer{Page: &Page{Entries: []Info{raw}}}, nil
			}
			fresh := raw
			fresh.Size++
			return Answer{Info: &fresh}, nil
		}}}
	}
	a, b := client(1), client(2)
	m := dsMount{cache: newDatasetCache(16)}
	if _, err := m.listing(a, dir, ""); err != nil {
		t.Fatal(err)
	}
	key := metadataKey(a, dir) + "\x00"
	entry := m.dirs.items[key]
	until := entry.expires
	for _, c := range []*Client{a, client(1), b} {
		_, listed, err := m.attributes(c, dir+"/f")
		if err != nil || listed != (c != b) {
			t.Fatal(c.h.Realm, listed, err)
		}
	}
	if entry.expires != until {
		t.Fatal("LIST hit renewed TTL")
	}
	a.h.Shares = nil
	if _, _, err := m.attributes(a, dir+"/f"); !isCode(err, "denied") {
		t.Fatal("revoked group access", err)
	}
	a = client(1)
	if _, err := m.object(a, dir+"/f"); err != nil || m.dirs.items[key] != nil {
		t.Fatal("conflicting HEAD did not evict directory page", err)
	}
	if _, err := m.listing(a, dir, ""); err != nil {
		t.Fatal(err)
	}
	m.dirs.items[key].expires = time.Now().Add(-time.Second)
	if i, listed, err := m.attributes(a, dir+"/f"); err != nil || listed || i.Size != 3 {
		t.Fatal("expired LIST entry", i, listed, err)
	}
}
