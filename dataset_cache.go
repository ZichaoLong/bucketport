package main

import (
	"container/list"
	"sort"
	"sync"
	"time"
)

type dsBlock struct {
	key    string
	lo, hi int64
	data   []byte
	err    error
	ready  chan struct{}
	item   *list.Element
}
type dsCacheCounters struct {
	Budget   int64 `json:"budget_bytes"`
	Resident int64 `json:"resident_bytes"`
	Hits     int64 `json:"hits"`
	Joined   int64 `json:"joined_inflight"`
	Requests int64 `json:"data_gets"`
	Download int64 `json:"downloaded_bytes"`
}
type dsCache struct {
	mu      sync.Mutex
	cond    *sync.Cond
	objects map[string]map[*dsBlock]struct{}
	lru     list.List
	dsCacheCounters
	loading            int64
	flightLimit        int64
	millis, bytesPerMs float64
}

func newDatasetCache(budget int64) *dsCache {
	c := &dsCache{objects: map[string]map[*dsBlock]struct{}{}, dsCacheCounters: dsCacheCounters{Budget: budget}, flightLimit: max(16<<20, budget/8), millis: 7, bytesPerMs: 96 * 1024}
	c.cond = sync.NewCond(&c.mu)
	return c
}
func (c *dsCache) stats() dsCacheCounters { c.mu.Lock(); defer c.mu.Unlock(); return c.dsCacheCounters }
func (c *dsCache) forget(b *dsBlock) {
	delete(c.objects[b.key], b)
	if len(c.objects[b.key]) == 0 {
		delete(c.objects, b.key)
	}
	if b.item != nil {
		c.Resident -= b.hi - b.lo
		c.lru.Remove(b.item)
	}
}
func (c *dsCache) read(key string, lo, hi int64, load func(int64, int64) ([]byte, error)) ([]byte, error) {
	if c == nil || hi == lo {
		return load(lo, hi)
	}
	c.mu.Lock()
	for {
		for b := range c.objects[key] {
			if b.lo <= lo && b.hi >= hi {
				if b.item != nil {
					c.lru.MoveToFront(b.item)
					c.Hits++
				} else {
					c.Joined++
				}
				c.mu.Unlock()
				<-b.ready
				if b.err != nil {
					return nil, b.err
				}
				return b.data[lo-b.lo : hi-b.lo], nil
			}
		}
		if c.loading == 0 || c.loading+(hi-lo) <= c.flightLimit {
			break
		}
		c.cond.Wait()
	}
	b := &dsBlock{key: key, lo: lo, hi: hi, ready: make(chan struct{})}
	if c.objects[key] == nil {
		c.objects[key] = map[*dsBlock]struct{}{}
	}
	c.objects[key][b] = struct{}{}
	c.loading += hi - lo
	c.Requests++
	c.mu.Unlock()
	start := time.Now()
	data, err := load(lo, hi)
	ms := time.Since(start).Seconds() * 1000
	c.mu.Lock()
	c.loading -= hi - lo
	if err == nil && int64(len(data)) != hi-lo {
		err = fail("incomplete range read")
	}
	b.data, b.err = data, err
	if err != nil || hi-lo > c.Budget {
		c.forget(b)
	} else {
		for c.Resident+(hi-lo) > c.Budget || c.lru.Len() >= 262144 {
			c.forget(c.lru.Back().Value.(*dsBlock))
		}
		b.item = c.lru.PushFront(b)
		c.Resident += hi - lo
	}
	if err == nil {
		c.Download += hi - lo
		if ms > 0 && hi-lo >= 1<<20 {
			c.bytesPerMs = .875*c.bytesPerMs + .125*float64(hi-lo)/ms
		}
		if ms > 0 && hi-lo <= 128<<10 {
			c.millis = .875*c.millis + .125*min(ms, 100)
		}
	}
	close(b.ready)
	c.cond.Broadcast()
	c.mu.Unlock()
	return data, err
}
func (c *dsCache) mergeGap() int64 {
	if c == nil {
		return 128 << 10
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	gap := int64(c.millis * c.bytesPerMs)
	if c.loading > c.flightLimit/2 {
		gap /= 4
	}
	return max(4096, min(1<<20, gap))
}

type dsPlanned struct {
	object           dsObject
	start, end, used int64
}

func planDatasetReads(files []dsFile, gap int64) []dsPlanned {
	var spans []dsPlanned
	for _, f := range files {
		for _, x := range f.Extents {
			for at, end := x.At, x.At+x.Bytes; at < end; {
				stop := min(at+8<<20, end)
				spans = append(spans, dsPlanned{x.Object, at, stop, stop - at})
				at = stop
			}
		}
	}
	sort.Slice(spans, func(i, j int) bool {
		a, b := spans[i], spans[j]
		if a.object.Hash == b.object.Hash {
			return a.start < b.start
		}
		return a.object.Hash < b.object.Hash
	})
	out := spans[:0]
	for _, s := range spans {
		if len(out) > 0 {
			last := &out[len(out)-1]
			newEnd := max(last.end, s.end)
			newBytes := last.used + max(0, s.end-max(s.start, last.end))
			if last.object == s.object && s.start-last.end <= gap && newEnd-last.start <= 16<<20 && newEnd-last.start <= max(4096, newBytes*2) {
				last.end = newEnd
				last.used = newBytes
				continue
			}
		}
		out = append(out, s)
	}
	return out
}
