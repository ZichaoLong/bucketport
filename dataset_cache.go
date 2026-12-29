package main

import (
	"container/list"
	"sort"
	"sync"
	"time"
)

type dsBlock struct {
	key                  string
	lo, hi               int64
	data                 []byte
	err                  error
	ready                chan struct{}
	item                 *list.Element
	prefetched, consumed bool
	explicit             bool
}
type dsCacheCounters struct {
	Demand        int64 `json:"demand_bytes"`
	Reused        int64 `json:"resident_read_bytes"`
	JoinedBytes   int64 `json:"joined_bytes"`
	Prefetched    int64 `json:"prefetched_bytes"`
	Useful        int64 `json:"prefetch_used_blocks"`
	Unused        int64 `json:"prefetch_unused_evicted_bytes"`
	Failures      int64 `json:"data_errors"`
	HeadRequests  int64 `json:"head_requests"`
	ListRequests  int64 `json:"list_requests"`
	MetadataHits  int64 `json:"metadata_hits"`
	MetadataCalls int64 `json:"metadata_requests"`
	MetadataJoins int64 `json:"metadata_joined"`
	Budget        int64 `json:"budget_bytes"`
	Resident      int64 `json:"resident_bytes"`
	Hits          int64 `json:"hits"`
	Joined        int64 `json:"joined_inflight"`
	Requests      int64 `json:"data_gets"`
	Download      int64 `json:"downloaded_bytes"`
}
type dsCache struct {
	mu      sync.Mutex
	cond    *sync.Cond
	objects map[string][]*dsBlock
	lru     list.List
	dsCacheCounters
	loading            int64
	flightLimit        int64
	millis, bytesPerMs float64
}

func newDatasetCache(budget int64) *dsCache {
	c := &dsCache{objects: map[string][]*dsBlock{}, dsCacheCounters: dsCacheCounters{Budget: budget}, flightLimit: max(16<<20, budget/8), millis: 7, bytesPerMs: 96 * 1024}
	c.cond = sync.NewCond(&c.mu)
	return c
}
func (c *dsCache) stats() dsCacheCounters { c.mu.Lock(); defer c.mu.Unlock(); return c.dsCacheCounters }
func (c *dsCache) forget(b *dsBlock) {
	spans := c.objects[b.key]
	pos := sort.Search(len(spans), func(i int) bool { return spans[i].lo >= b.lo })
	copy(spans[pos:], spans[pos+1:])
	spans[len(spans)-1] = nil
	if len(spans) == 1 {
		delete(c.objects, b.key)
	} else {
		c.objects[b.key] = spans[:len(spans)-1]
	}
	if b.item != nil {
		if b.prefetched && !b.consumed {
			c.Unused += b.hi - b.lo
		}
		c.Resident -= b.hi - b.lo
		c.lru.Remove(b.item)
	}
}
func (c *dsCache) read(key string, lo, hi int64, load func(int64, int64) ([]byte, error)) ([]byte, error) {
	return c.readWindow(key, lo, hi, lo, hi, load)
}

func (c *dsCache) readWindow(key string, needLo, needHi, lo, hi int64, load func(int64, int64) ([]byte, error)) ([]byte, error) {
	return c.window(key, needLo, needHi, lo, hi, false, load)
}

// Windows can cross any number of cached or in-flight spans. Only one hole
// is reserved at a time: no reader waits while holding a second reservation.
func (c *dsCache) window(key string, needLo, needHi, lo, hi int64, speculative bool, load func(int64, int64) ([]byte, error)) ([]byte, error) {
	if lo < 0 || lo > needLo || needHi < needLo || needHi > hi {
		return nil, fail("invalid cache window")
	}
	if c == nil || needHi == needLo {
		return load(needLo, needHi)
	}
	var out []byte
	for at := needLo; at < needHi; {
		b, err := c.cover(key, at, needHi, lo, hi, speculative, load)
		if err != nil {
			return nil, err
		}
		end := min(needHi, b.hi)
		data := b.data[at-b.lo : end-b.lo]
		if at == needLo && end == needHi {
			return data, nil
		}
		if out == nil {
			out = make([]byte, needHi-needLo)
		}
		copy(out[at-needLo:], data)
		at = end
	}
	return out, nil
}

func (c *dsCache) cover(key string, at, until, left, right int64, speculative bool, load func(int64, int64) ([]byte, error)) (*dsBlock, error) {
	c.mu.Lock()
	var lo, hi int64
	var b *dsBlock
	for {
		spans := c.objects[key]
		j := sort.Search(len(spans), func(i int) bool { return spans[i].hi > at })
		if j < len(spans) && spans[j].lo <= at {
			b = spans[j]
			used := min(until, b.hi) - at
			if !speculative {
				c.Demand += used
			}
			if b.item != nil {
				c.lru.MoveToFront(b.item)
				c.Hits++
				if !speculative {
					c.Reused += used
				}
			} else {
				c.Joined++
				if !speculative {
					c.JoinedBytes += used
				}
			}
			if !speculative && b.prefetched && !b.consumed {
				b.consumed = true
				c.Useful++
			}
			c.mu.Unlock()
			<-b.ready
			return b, b.err
		}
		lo, hi = left, right
		if j > 0 {
			lo = max(lo, spans[j-1].hi)
		}
		if j < len(spans) {
			hi = min(hi, spans[j].lo)
		}
		if c.loading > 0 && c.loading+hi-lo > c.flightLimit {
			c.cond.Wait()
			continue
		}
		b = &dsBlock{key: key, lo: lo, hi: hi, ready: make(chan struct{}), prefetched: speculative}
		spans = append(spans, nil)
		copy(spans[j+1:], spans[j:])
		spans[j] = b
		c.objects[key] = spans
		if !speculative {
			c.Demand += min(until, hi) - at
		}
		c.loading += hi - lo
		c.Requests++
		break
	}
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
		if speculative {
			c.Prefetched += hi - lo
		}
		if ms > 0 && hi-lo >= 1<<20 {
			c.bytesPerMs = .875*c.bytesPerMs + .125*float64(hi-lo)/ms
		}
		if ms > 0 && hi-lo <= 128<<10 {
			c.millis = .875*c.millis + .125*min(ms, 100)
		}
	}
	if err != nil {
		c.Failures++
	}
	close(b.ready)
	c.cond.Broadcast()
	c.mu.Unlock()
	return b, err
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
	key              string
	object           dsObject
	start, end, used int64
}

func appendReadRange(spans []dsPlanned, key string, object dsObject, at, length int64) []dsPlanned {
	for length > 0 {
		size := min(length, 8<<20)
		spans = append(spans, dsPlanned{key: key, object: object, start: at, end: at + size, used: size})
		length -= size
		at += size
	}
	return spans
}
func appendMemberRange(spans []dsPlanned, root string, file dsFile, offset, length int64) []dsPlanned {
	for _, extent := range file.Extents {
		if length == 0 {
			break
		}
		if offset >= extent.Bytes {
			offset -= extent.Bytes
			continue
		}
		size := min(length, extent.Bytes-offset)
		spans = appendReadRange(spans, shardKey(root, extent.Object), extent.Object, extent.At+offset, size)
		length -= size
		offset = 0
	}
	return spans
}
func mergeReadPlan(spans []dsPlanned, gap int64) []dsPlanned {
	sort.Slice(spans, func(i, j int) bool {
		a, b := spans[i], spans[j]
		if a.key == b.key {
			return a.start < b.start
		}
		return a.key < b.key
	})
	out := spans[:0]
	for _, s := range spans {
		if len(out) > 0 {
			last := &out[len(out)-1]
			newEnd := max(last.end, s.end)
			newBytes := last.used + max(0, s.end-max(s.start, last.end))
			if last.key == s.key && last.object == s.object && s.start-last.end <= gap && newEnd-last.start <= 16<<20 && newEnd-last.start <= max(4096, newBytes*2) {
				last.end = newEnd
				last.used = newBytes
				continue
			}
		}
		out = append(out, s)
	}
	return out
}

// Promote dense multi-range reads only when this replaces requests. Never
// enlarge a sparse read just because the object happens to be small.
func planHints(spans []dsPlanned, gap, budget int64) []dsPlanned {
	p := mergeReadPlan(spans, gap)
	var total int64
	for _, s := range p {
		total += s.end - s.start
	}
	out := p[:0]
	for i := 0; i < len(p); {
		j := i
		var useful, scheduled int64
		end := int64(0)
		for j < len(p) && p[j].key == p[i].key && p[j].object == p[i].object {
			s := p[j]
			useful += max(0, s.used-max(0, end-s.start))
			end = max(end, s.end)
			scheduled += s.end - s.start
			j++
		}
		obj := p[i].object
		if obj.Bytes > 0 && obj.Bytes <= 512<<20 && useful*5 >= obj.Bytes*4 && total-scheduled+obj.Bytes <= budget && int64(j-i) > (obj.Bytes+(16<<20)-1)/(16<<20) {
			total += obj.Bytes - scheduled
			key := p[i].key
			for lo := int64(0); lo < obj.Bytes; lo += 16 << 20 {
				hi := min(obj.Bytes, lo+(16<<20))
				out = append(out, dsPlanned{key, obj, lo, hi, hi - lo})
			}
		} else {
			out = append(out, p[i:j]...)
		}
		i = j
	}
	return out
}

// A range hint describes sparse access. Keep the indication on the cached
// spans themselves so replacement or eviction discards it automatically.
func (c *dsCache) explicitRange(id string, lo, hi int64, mark bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	blocks := c.objects[id]
	i := sort.Search(len(blocks), func(i int) bool { return blocks[i].hi > lo })
	for ; i < len(blocks) && blocks[i].lo < hi; i++ {
		if mark {
			blocks[i].explicit = true
		} else if blocks[i].explicit {
			return true
		}
	}
	return false
}
