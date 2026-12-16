package main

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMountMetadataScopeAndFlight(t *testing.T) {
	c := &Client{h: Hello{Site: true, Realm: "alice", Home: "/home/alice"}}
	other := &Client{h: Hello{Site: true, Realm: "bob", Home: "/home/bob"}}
	m := dsMount{cache: newDatasetCache(16)}
	if _, err := m.object(other, "/home/alice/data", true); !isCode(err, "denied") {
		t.Fatal(err)
	}
	if _, err := m.object(c, "/public/"+datasetMarker, true); !isCode(err, "denied") {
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
