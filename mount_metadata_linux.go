package main

import (
	"path"
	"sync"
	"time"
)

// Cache independent of file contents. Keys include the already-authorized
// namespace. Directory rows supply attributes only, never a version for GET.
type metaEntry[T any] struct {
	value   T
	err     error
	expires time.Time
	ready   chan struct{}
}
type metaCache[T any] struct {
	mu    sync.Mutex
	items map[string]*metaEntry[T]
}

func (m *metaCache[T]) lookup(key string, maxEntries int, ttl time.Duration, counts *dsCache, load func() (T, error)) (T, error) {
	m.mu.Lock()
	current := m.items[key]
	if current != nil && (current.expires.IsZero() || time.Now().Before(current.expires)) {
		joined := current.expires.IsZero()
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
	if len(m.items) >= maxEntries {
		for k, v := range m.items {
			if !v.expires.IsZero() {
				delete(m.items, k)
				break
			}
		}
	}
	current = &metaEntry[T]{ready: make(chan struct{})}
	if len(m.items) < maxEntries {
		m.items[key] = current
	}
	m.mu.Unlock()
	counts.mu.Lock()
	counts.MetadataCalls++
	counts.mu.Unlock()
	current.value, current.err = load()
	m.mu.Lock()
	if current.err != nil {
		ttl = time.Second
		if !isCode(current.err, "not_found") && m.items[key] == current {
			delete(m.items, key)
		}
	}
	current.expires = time.Now().Add(ttl)
	close(current.ready)
	m.mu.Unlock()
	return current.value, current.err
}
func metadataKey(c *Client, p string) string { return mountScope(c, p) + "\x00" + p }

func (m *dsMount) object(c *Client, p string, attributesOnly bool) (Info, error) {
	if !mountAllowed(c, p) || hiddenDatasetPath(p) {
		return Info{}, fault("denied", "access denied")
	}
	key := metadataKey(c, p)
	if attributesOnly {
		m.rowsMu.Lock()
		row, ok := m.rows[key]
		m.rowsMu.Unlock()
		if ok && time.Now().Before(row.expires) {
			m.cache.mu.Lock()
			m.cache.MetadataHits++
			m.cache.mu.Unlock()
			return row.info, nil
		}
	}
	return m.heads.lookup(key, 16384, 2*time.Second, m.cache, func() (Info, error) { return c.stat(p) })
}

type listAttribute struct {
	info    Info
	expires time.Time
}

func (m *dsMount) listing(c *Client, p, cursor string) (Page, error) {
	if !mountAllowed(c, p) || hiddenDatasetPath(p) {
		return Page{}, fault("denied", "access denied")
	}
	if p == "/" || p == "/home" {
		return c.list(p, cursor, 1000, true)
	}
	return m.dirs.lookup(metadataKey(c, p)+"\x00"+cursor, 64, 2*time.Second, m.cache, func() (Page, error) {
		worker := *c
		worker.pages = make(map[string]cachedPage)
		page, err := worker.list(p, cursor, 1000, true)
		if err != nil {
			return Page{}, err
		}
		m.rowsMu.Lock()
		defer m.rowsMu.Unlock()
		if m.rows == nil {
			m.rows = make(map[string]listAttribute)
		}
		until := time.Now().Add(2 * time.Second)
		for _, r := range page.Entries {
			if r.Dir || !safeName(r.Key) || hiddenComponent(r.Key) || !etagRE.MatchString(r.ETag) || r.Size < 0 {
				continue
			}
			if len(m.rows) >= 32768 {
				for k := range m.rows {
					delete(m.rows, k)
					break
				}
			}
			m.rows[metadataKey(c, path.Join(p, r.Key))] = listAttribute{r, until}
		}
		return page, nil
	})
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
