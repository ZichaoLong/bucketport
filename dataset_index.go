package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

func hiddenDatasetPath(p string) bool {
	for _, part := range strings.Split(p, "/") {
		if part == datasetMarker || part == datasetObjects || part == orderMarker || part == ".bucketport-work" {
			return true
		}
	}
	return false
}

const datasetMarker = ".bucketport-dataset.json"
const datasetObjects = ".bucketport-data"
const legacyDatasetFormat = "bucketport-dataset-1"
const jsonDatasetFormat = "bucketport-bundle-2"
const datasetFormat = "bucketport-bundle-3"
const datasetPageRows = 768
const datasetBranch = 128
const datasetPageMax = 8 << 20

type dsObject struct {
	Logical string `json:"logical,omitempty"`
	Layout  string `json:"layout,omitempty"`
	Owner   string `json:"owner,omitempty"`
	Hash    string `json:"sha256"`
	ETag    string `json:"etag"`
	Version string `json:"version,omitempty"`
	Bytes   int64  `json:"bytes"`
}

func (o dsObject) info() Info {
	return Info{SHA: o.Hash, ETag: o.ETag, Version: o.Version, Size: o.Bytes}
}
func (o dsObject) valid() bool {
	return (o.Owner == "" || validDigest(o.Owner, 16)) && validDigest(o.Hash, 32) && (etagRE.MatchString(o.ETag) || o.ETag == "" && o.Version == "" && o.Owner == "") && o.Bytes >= 0
}

type dsExtent struct {
	Object dsObject `json:"object"`
	At     int64    `json:"at,omitempty"`
	Bytes  int64    `json:"bytes"`
}
type dsFile struct {
	Mtime    string     `json:"mtime,omitempty"`
	Totals   *duCount   `json:"totals,omitempty"`
	Number   uint64     `json:"number,omitempty"`
	Mode     *uint32    `json:"mode,omitempty"`
	SourceID string     `json:"source_id,omitempty"`
	Path     string     `json:"path"`
	Dir      bool       `json:"directory,omitempty"`
	Bytes    int64      `json:"bytes,omitempty"`
	Hash     string     `json:"sha256,omitempty"`
	Sample   string     `json:"sample,omitempty"`
	Extents  []dsExtent `json:"extents,omitempty"`
}

func (f dsFile) validate() error {
	if canonicalTime(f.Mtime) != f.Mtime || !safeRelative(f.Path) || len(f.Path) > 4096 || f.Bytes < 0 || (f.Sample != "" && !safeRelative(f.Sample)) {
		return fail("invalid bundle member")
	}
	if f.Dir {
		if f.Bytes != 0 || len(f.Extents) != 0 {
			return fail("invalid directory entry")
		}
		return nil
	}
	var n int64
	for _, x := range f.Extents {
		if !x.Object.valid() || x.Bytes <= 0 || x.At < 0 || x.Bytes > x.Object.Bytes || x.At > x.Object.Bytes-x.Bytes || x.Bytes > f.Bytes-n {
			return fail("invalid bundle extent for %q", f.Path)
		}
		n += x.Bytes
	}
	if n != f.Bytes || !validDigest(f.Hash, 32) {
		return fail("invalid size or digest for %q", f.Path)
	}
	return nil
}
func dsKey(p string) string {
	parent := path.Dir(p)
	if parent == "." {
		parent = ""
	}
	return parent + "\x00" + path.Base(p)
}

type dsEdge struct {
	First  string   `json:"first"`
	Object dsObject `json:"object"`
}
type dsPage struct {
	Rows     []dsFile `json:"files,omitempty"`
	Children []dsEdge `json:"children,omitempty"`
}
type dsManifest struct {
	Instance    string     `json:"instance,omitempty"`
	Parents     []string   `json:"parents,omitempty"`
	Statistics  *dsObject  `json:"statistics,omitempty"`
	Generation  string     `json:"generation,omitempty"`
	Revision    int64      `json:"revision,omitempty"`
	Format      string     `json:"format"`
	Version     string     `json:"data_version"`
	Root        dsObject   `json:"index"`
	Files       int64      `json:"files"`
	Dirs        int64      `json:"directories"`
	Bytes       int64      `json:"bytes"`
	Shards      int        `json:"shards"`
	Samples     int64      `json:"samples"`
	SamplePages []dsObject `json:"sample_pages"`
	ShardMiB    int        `json:"shard_mib"`
}

func dsBlobPath(root, kind, hash string) string { return path.Join(root, datasetObjects, kind, hash) }
func dsHash(data []byte) string                 { x := sha256.Sum256(data); return hex.EncodeToString(x[:]) }

// Identical immutable writes can be adopted after an interrupted or concurrent build.
func (c *Client) dsPut(key string, data []byte) (dsObject, error) {
	return c.dsPutHash(key, data, dsHash(data), false)
}
func (c *Client) dsPutHash(key string, data []byte, hash string, shard bool) (dsObject, error) {
	obj := dsObject{Hash: hash, Bytes: int64(len(data))}
	id, e := c.stat(key)
	reused := e == nil
	if isCode(e, "not_found") {
		if c.immutableDataset != "" && within(key, c.immutableDataset) {
			return obj, fault("conflict", "published bundle differs; choose a fresh destination")
		}
		_, putErr := c.send(Request{Op: "put", Path: key, SHA: hash, MD5: md5String(data)}, bytes.NewReader(data), int64(len(data)))
		id, e = c.stat(key)
		if e != nil && putErr != nil {
			return obj, putErr
		}
	}
	if e != nil {
		return obj, e
	}
	if !verified(id, hash, obj.Bytes) {
		return obj, fault("conflict", "different content already published at "+key)
	}
	if shard {
		c.progress.shard(obj.Bytes, reused)
	}
	obj.ETag = id.ETag
	obj.Version = id.Version
	return obj, nil
}
func (c *Client) dsPutBlob(root, kind string, data []byte) (dsObject, error) {
	hash := dsHash(data)
	return c.dsPutHash(dsBlobPath(root, kind, hash), data, hash, kind == "shards")
}

type dsRead struct {
	bulk    bool
	reorder bool
	demand  bool
	root    string
	m       dsManifest
	client  *Client
	cache   *dsCache
	pages   *dsPageCache
	scope   string
}

func dsBytes(c *Client, key string, i Info, limit int64) ([]byte, error) {
	if i.Size < 0 || i.Size > limit {
		return nil, fail("bundle metadata exceeds limit")
	}
	var b bytes.Buffer
	b.Grow(int(i.Size))
	if e := c.readObject(key, i, &b); e != nil {
		return nil, e
	}
	if !validDigest(i.SHA, 32) || dsHash(b.Bytes()) != i.SHA {
		return nil, fail("bundle metadata digest mismatch")
	}
	return b.Bytes(), nil
}
func openDataset(c *Client, root string, cache *dsCache, pages *dsPageCache) (*dsRead, error) {
	m, e := latestPublication(c, root)
	if e != nil {
		return nil, e
	}
	scope := c.h.Realm
	if c.h.Site && strings.HasPrefix(root, "/public/") {
		scope = "site-public"
	}
	return &dsRead{root: root, m: m, client: c, cache: cache, pages: pages, scope: scope}, nil
}

type dsPageItem struct {
	page   *dsPage
	weight int
	used   time.Time
}
type pageFlight struct {
	ready chan struct{}
	page  *dsPage
	err   error
}
type dsPageCache struct {
	pending      map[string]*pageFlight
	mu           sync.Mutex
	items        map[string]dsPageItem
	bytes, limit int
}

func newPageCache(limit int) *dsPageCache {
	return &dsPageCache{pending: map[string]*pageFlight{}, items: map[string]dsPageItem{}, limit: limit}
}
func (d *dsRead) page(o dsObject) (result *dsPage, err error) {
	if !o.valid() || o.Bytes > datasetPageMax {
		return nil, fail("invalid index page")
	}
	key := dsBlobPath(d.m.storage(d.root), "pages", o.Hash)
	cacheKey := d.scope + "\x00" + key + o.Logical + o.Layout
	pc := d.pages
	if pc != nil {
		pc.mu.Lock()
		item, ok := pc.items[cacheKey]
		if ok {
			item.used = time.Now()
			pc.items[cacheKey] = item
			pc.mu.Unlock()
			return item.page, nil
		}
		if other := pc.pending[cacheKey]; other != nil {
			pc.mu.Unlock()
			<-other.ready
			return other.page, other.err
		}
		flight := &pageFlight{ready: make(chan struct{})}
		pc.pending[cacheKey] = flight
		pc.mu.Unlock()
		defer func() {
			pc.mu.Lock()
			delete(pc.pending, cacheKey)
			flight.page, flight.err = result, err
			close(flight.ready)
			pc.mu.Unlock()
		}()
	}
	data, e := dsBytes(d.client, key, o.info(), datasetPageMax)
	if e != nil {
		return nil, e
	}
	data, e = decodeIndexPage(data)
	if e != nil {
		return nil, e
	}
	var p dsPage
	if e = json.Unmarshal(data, &p); e != nil {
		return nil, e
	}
	if len(p.Rows) > datasetPageRows || len(p.Children) > 257 || len(p.Rows) > 0 && len(p.Children) > 0 {
		return nil, fail("invalid index page structure")
	}
	if d.m.Format == portableFormat {
		if err := validateRadix(o, &p); err != nil {
			return nil, err
		}
	}
	prev := ""
	for _, f := range p.Rows {
		k := dsKey(f.Path)
		if k <= prev {
			return nil, fail("unsorted index entries")
		}
		prev = k
		for _, x := range f.Extents {
			if x.Object.Owner != "" && !slices.Contains(d.m.Parents, x.Object.Owner) {
				return nil, fail("unlisted shard generation")
			}
		}
		if e = f.validate(); e != nil {
			return nil, e
		}
	}
	prev = ""
	for _, edge := range p.Children {
		if edge.First <= prev || !edge.Object.valid() {
			return nil, fail("invalid index branch")
		}
		prev = edge.First
	}
	if pc != nil {
		pc.mu.Lock()
		// Account conservatively for decoded Go objects and allocator overhead.
		weight := len(data)*4 + 1024
		if _, ok := pc.items[cacheKey]; !ok && weight <= pc.limit {
			for pc.bytes+weight > pc.limit {
				var old string
				var t time.Time
				for k, v := range pc.items {
					if old == "" || v.used.Before(t) {
						old, t = k, v.used
					}
				}
				pc.bytes -= pc.items[old].weight
				delete(pc.items, old)
			}
			pc.items[cacheKey] = dsPageItem{&p, weight, time.Now()}
			pc.bytes += weight
		}
		pc.mu.Unlock()
	}
	return &p, nil
}

// Walk a half-open range. Child separators let lookup and readdir skip unrelated leaves.
func (d *dsRead) walk(low, high string, visit func(dsFile) error) error {
	var descend func(dsObject, int) error
	descend = func(obj dsObject, level int) error {
		if level > 96 {
			return fail("bundle index too deep")
		}
		p, e := d.page(obj)
		if e != nil {
			return e
		}
		for j, edge := range p.Children {
			if high != "" && edge.First >= high {
				break
			}
			if j+1 < len(p.Children) && p.Children[j+1].First <= low {
				continue
			}
			if e := descend(edge.Object, level+1); e != nil {
				return e
			}
		}
		first := sort.Search(len(p.Rows), func(i int) bool { return dsKey(p.Rows[i].Path) >= low })
		for _, f := range p.Rows[first:] {
			if high != "" && dsKey(f.Path) >= high {
				break
			}
			if e := visit(f); e != nil {
				return e
			}
		}
		return nil
	}
	return descend(d.m.Root, 0)
}
func (d *dsRead) lookup(rel string) (dsFile, error) {
	if rel == "" || rel == "." {
		return dsFile{Dir: true}, nil
	}
	var out dsFile
	k := dsKey(rel)
	err := d.walk(k, k+"\x00", func(f dsFile) error { out = f; return io.EOF })
	if err != nil && !errors.Is(err, io.EOF) {
		return out, err
	}
	if out.Path != rel {
		return out, fault("not_found", "bundle 内没有该路径")
	}
	return out, nil
}
func (d *dsRead) directory(rel string, visit func(dsFile) error) error {
	if rel == "." {
		rel = ""
	}
	return d.walk(rel+"\x00", rel+"\x01", visit)
}

// Keep hints, demand reads and sequential lookahead in the same versioned cache.
func storedRange(c *Client, cache *dsCache, scope, key string, obj Info, lo, hi, start, end int64) ([]byte, error) {
	return ranged(c, cache, scope, key, obj, lo, hi, start, end, false)
}
func rangeIdentity(scope, key string, obj Info) string {
	return scope + "\x00" + key + "\x00" + obj.ETag + "\x00" + obj.Version
}
func ranged(c *Client, cache *dsCache, scope, key string, obj Info, lo, hi, start, end int64, speculative bool) ([]byte, error) {
	id := rangeIdentity(scope, key, obj)
	checked := false
	result, err := cache.window(id, lo, hi, start, end, speculative, func(a, b int64) ([]byte, error) {
		data := make([]byte, b-a)
		if len(data) > 0 {
			if err := c.readBlockInto(key, obj, a, data, nil); err != nil {
				return nil, err
			}
		}
		checked = a == 0 && b == obj.Size && obj.SHA != ""
		if checked && dsHash(data) != obj.SHA {
			return nil, fail("object checksum differs")
		}
		return data, nil
	})
	if err == nil && !checked && lo == 0 && hi == obj.Size && obj.SHA != "" && dsHash(result) != obj.SHA {
		return nil, fail("object checksum differs")
	}
	return result, err
}
func (d *dsRead) span(x dsExtent, off, n int64) ([]byte, error) {
	key := shardKey(d.m.storage(d.root), x.Object)
	lo, hi := x.At+off, x.At+off+n
	if d.bulk {
		// One verified request per normal shard. Larger custom shards use capped windows.
		const window = 128 << 20
		start := lo / window * window
		end := min(x.Object.Bytes, max(hi, start+window))
		return storedRange(d.client, d.cache, d.scope, key, x.Object.info(), lo, hi, start, end)
	}
	if d.reorder && n < block {
		start := lo / (2 << 20) * (2 << 20)
		end := min((hi+(2<<20)-1)/(2<<20)*(2<<20), x.Object.Bytes)
		return storedRange(d.client, d.cache, d.scope, key, x.Object.info(), lo, hi, start, end)
	}
	return storedRange(d.client, d.cache, d.scope, key, x.Object.info(), lo, hi, lo, hi)
}
func (d *dsRead) readAt(f dsFile, out []byte, off int64) (int, error) {
	if off < 0 || off > f.Bytes {
		return 0, io.EOF
	}
	want := min(int64(len(out)), f.Bytes-off)
	done := 0
	for _, x := range f.Extents {
		if off >= x.Bytes {
			off -= x.Bytes
			continue
		}
		for off < x.Bytes && int64(done) < want {
			n := min(x.Bytes-off, want-int64(done), int64(block))
			var data []byte
			var e error
			if d.demand && x.Bytes <= 1<<20 && n >= 32<<10 && n < x.Bytes {
				data, e = d.span(x, 0, x.Bytes)
				if e == nil {
					data = data[off : off+n]
				}
			} else {
				data, e = d.span(x, off, n)
			}
			if e != nil {
				return done, e
			}
			done += copy(out[done:], data)
			off += n
		}
		off = 0
		if int64(done) == want {
			break
		}
	}
	if done < len(out) {
		return done, io.EOF
	}
	return done, nil
}
func (d *dsRead) copyFile(f dsFile, w io.Writer) error {
	h := sha256.New()
	out := io.MultiWriter(w, h)
	for _, x := range f.Extents {
		for pos := int64(0); pos < x.Bytes; {
			n := min(int64(block), x.Bytes-pos)
			b, e := d.span(x, pos, n)
			if e != nil {
				return e
			}
			if _, e = out.Write(b); e != nil {
				return e
			}
			pos += n
		}
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != f.Hash {
		return fail("member digest changed: %s", f.Path)
	}
	return nil
}
