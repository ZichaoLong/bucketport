package main

import (
	"cmp"
	"container/list"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
)

// Each cache has one positive TTL and one shorter negative TTL. Completion
// order gives two expiry queues. Touch only the LRU on a hit, never the TTL.
// In-flight entries are joinable but not eligible for eviction.
type metaEntry[T any] struct {
	key            string
	value          T
	err            error
	expires        time.Time
	ready          chan struct{}
	recent, expiry *list.Element
}
type metaCache[T any] struct {
	mu                      sync.Mutex
	items                   map[string]*metaEntry[T]
	lru, positive, negative list.List
}

func (m *metaCache[T]) queue(v *metaEntry[T]) *list.List {
	if v.err != nil {
		return &m.negative
	}
	return &m.positive
}

func (m *metaCache[T]) remove(v *metaEntry[T]) {
	delete(m.items, v.key)
	m.lru.Remove(v.recent)
	m.queue(v).Remove(v.expiry)
}

func (m *metaCache[T]) lookup(key string, maxEntries int, ttl time.Duration, counts *dsCache, load func() (T, error)) (T, error) {
	m.mu.Lock()
	now := time.Now()
	for _, q := range []*list.List{&m.positive, &m.negative} {
		for q.Len() > 0 {
			oldest := q.Front().Value.(*metaEntry[T])
			if now.Before(oldest.expires) {
				break
			}
			m.remove(oldest)
		}
	}
	if current := m.items[key]; current != nil {
		joined := current.recent == nil
		if !joined {
			m.lru.MoveToFront(current.recent)
		}
		m.mu.Unlock()
		counts.mu.Lock()
		if joined {
			counts.MetadataJoins++
		} else {
			counts.MetadataHits++
		}
		counts.mu.Unlock()
		<-current.ready
		return current.value, current.err
	}
	if m.items == nil {
		m.items = make(map[string]*metaEntry[T])
	}
	if len(m.items) >= maxEntries && m.lru.Len() > 0 {
		m.remove(m.lru.Back().Value.(*metaEntry[T]))
	}
	current := &metaEntry[T]{key: key, ready: make(chan struct{})}
	if len(m.items) < maxEntries {
		m.items[key] = current
	}
	m.mu.Unlock()
	counts.mu.Lock()
	counts.MetadataCalls++
	counts.mu.Unlock()

	value, err := load()
	m.mu.Lock()
	current.value, current.err = value, err
	if m.items[key] == current {
		if err != nil && !isCode(err, "not_found") {
			delete(m.items, key)
		} else {
			if err != nil {
				ttl = time.Second
			}
			current.expires = time.Now().Add(ttl)
			current.recent = m.lru.PushFront(current)
			current.expiry = m.queue(current).PushBack(current)
		}
	}
	close(current.ready)
	m.mu.Unlock()
	return value, err
}

func metadataKey(c *Client, p string) string { return mountScope(c, p) + "\x00" + p }

const mountHeadLimit = 16384

// readPage sorts each page. Search only the existing 64-page cache, without
// retaining a second pathname index or extending the lifetime of a LIST row.
// The caller holds dirs.mu. A LIST row is never a pinned read identity.
func (m *dsMount) listedLocked(c *Client, p string) (*metaEntry[Page], Info) {
	prefix := metadataKey(c, path.Dir(p)) + "\x00"
	name, now := path.Base(p), time.Now()
	for e := m.dirs.lru.Front(); e != nil; e = e.Next() {
		page := e.Value.(*metaEntry[Page])
		if !now.Before(page.expires) || !strings.HasPrefix(page.key, prefix) {
			continue
		}
		rows := page.value.Entries
		idx, ok := slices.BinarySearchFunc(rows, name, func(row Info, key string) int { return cmp.Compare(row.Key, key) })
		if !ok {
			continue
		}
		row := rows[idx]
		if row.Dir || row.Size < 0 || !etagRE.MatchString(row.ETag) || canonicalTime(row.Modified) == "" ||
			idx+1 < len(rows) && rows[idx+1].Key == name {
			break
		}
		return page, row
	}
	return nil, Info{}
}

func (m *dsMount) attributes(c *Client, p string) (Info, bool, error) {
	if m.timeMode != "original" && mountAllowed(c, p) && !hiddenDatasetPath(p) && safeName(path.Base(p)) {
		m.dirs.mu.Lock()
		page, row := m.listedLocked(c, p)
		if page != nil {
			m.dirs.lru.MoveToFront(page.recent)
		}
		m.dirs.mu.Unlock()
		if page != nil {
			m.cache.mu.Lock()
			m.cache.MetadataHits++
			m.cache.mu.Unlock()
			return row, true, nil
		}
	}
	i, err := m.object(c, p)
	return i, false, err
}

// Evict the whole stale page so a new readdir can refresh it as well.
func (m *dsMount) discardListing(c *Client, p string, stale func(Info) bool) {
	if m.timeMode == "original" {
		return
	}
	m.dirs.mu.Lock()
	defer m.dirs.mu.Unlock()
	if page, row := m.listedLocked(c, p); page != nil && stale(row) {
		m.dirs.remove(page)
	}
}

func (m *dsMount) object(c *Client, p string) (Info, error) {
	if !mountAllowed(c, p) || hiddenDatasetPath(p) {
		return Info{}, fault("denied", "access denied")
	}
	return m.heads.lookup(metadataKey(c, p), mountHeadLimit, 2*time.Second, m.cache, func() (Info, error) {
		m.cache.mu.Lock()
		m.cache.HeadRequests++
		m.cache.mu.Unlock()
		i, err := c.stat(p)
		m.discardListing(c, p, func(row Info) bool { return err != nil || !matchesListing(row, i) })
		return i, err
	})
}

// A failed conditional read can indicate a replacement. Do not evict
// a more recent identity that another reader has already obtained.
func (m *dsMount) invalidateRead(c *Client, p string, i Info) {
	m.discardListing(c, p, func(row Info) bool { return matchesListing(row, i) })
	m.heads.mu.Lock()
	defer m.heads.mu.Unlock()
	v := m.heads.items[metadataKey(c, p)]
	if v != nil && v.recent != nil && v.err == nil && sameMountObject(v.value, i) {
		m.heads.remove(v)
	}
}

// LIST has neither the original time nor a reliable version ID. It can
// invalidate a contrary HEAD, but must never populate the HEAD cache.
func (m *dsMount) observeListing(c *Client, p string, rows []Info) {
	m.heads.mu.Lock()
	defer m.heads.mu.Unlock()
	if len(m.heads.items) == 0 {
		return
	}
	for _, row := range rows {
		if !safeName(row.Key) || hiddenComponent(row.Key) {
			continue
		}
		entry := m.heads.items[metadataKey(c, path.Join(p, row.Key))]
		if entry == nil || entry.recent == nil {
			continue
		}
		old := entry.value
		if row.Dir && entry.err == nil || !row.Dir && (entry.err != nil || !matchesListing(row, old)) {
			m.heads.remove(entry)
		}
	}
}

func (m *dsMount) listing(c *Client, p, cursor string) (Page, error) {
	if !mountAllowed(c, p) || hiddenDatasetPath(p) {
		return Page{}, fault("denied", "access denied")
	}
	load := func() (Page, error) {
		m.cache.mu.Lock()
		m.cache.ListRequests++
		m.cache.mu.Unlock()
		page, err := c.readPage(p, cursor, 1000)
		if err != nil {
			return Page{}, err
		}
		m.observeListing(c, p, page.Entries)
		return page, nil
	}
	if p == "/" || p == "/home" {
		return load()
	}
	return m.dirs.lookup(metadataKey(c, p)+"\x00"+cursor, 64, 2*time.Second, m.cache, load)
}
func (m *dsMount) dataset(c *Client, root string) (*dsRead, error) {
	if !mountAllowed(c, root) || hiddenDatasetPath(root) {
		return nil, fault("denied", "access denied")
	}
	v, err := m.bundles.lookup(metadataKey(c, root), 512, 10*time.Second, m.cache, func() (dsManifest, error) {
		d, e := openDataset(c, root, m.cache, m.pages)
		if e != nil {
			return dsManifest{}, e
		}
		d.m.SamplePages = nil
		return d.m, nil
	})
	if err != nil {
		return nil, err
	}
	return &dsRead{root: root, m: v, client: c, scope: mountScope(c, root), cache: m.cache, pages: m.pages}, nil
}
