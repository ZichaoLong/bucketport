package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"slices"
	"sync"
)

const portableFormat = "bucketport-bundle-5"

// Store transport-neutral references. Only the serving endpoint knows
// the current ETag and version. Conditional GET is still mandatory.
func (o dsObject) portable() dsObject { o.ETag = ""; o.Version = ""; o.Owner = ""; return o }

var identities = struct {
	sync.Mutex
	v map[string]Info
}{v: make(map[string]Info)}

func (c *Client) blobIdentity(k string, i Info) (Info, error) {
	if path.Base(k) != i.SHA || !hiddenDatasetPath(k) {
		return Info{}, fail("invalid content address")
	}
	key := c.h.Realm + "\x00" + k
	identities.Lock()
	v, ok := identities.v[key]
	identities.Unlock()
	if !ok {
		var err error
		v, err = c.stat(k)
		if err != nil {
			return v, err
		}
		if !verified(v, i.SHA, i.Size) {
			return v, fail("object digest or length changed")
		}
		identities.Lock()
		if len(identities.v) >= 32768 {
			clear(identities.v)
		}
		identities.v[key] = v
		identities.Unlock()
	}
	if !verified(v, i.SHA, i.Size) {
		return v, fail("inconsistent blob reference")
	}
	return v, nil
}

func (m dsManifest) layoutDigest() string {
	if m.Format != portableFormat {
		return m.Root.Hash
	}
	b, _ := json.Marshal([]any{m.Root.Layout, m.SamplePages, m.ShardMiB})
	return dsHash(b)
}

// A compressed radix branch splits at the first differing byte of
// parent/NUL/name. The end-of-key symbol sorts before all bytes. Split
// decisions depend only on path and row count, never insertion order.
func commonKey(a, b string) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}
func symbol(s string, i int) int {
	if i >= len(s) {
		return -1
	}
	return int(s[i])
}
func branchByte(es []dsEdge) int { return commonKey(es[0].First, es[len(es)-1].First) }
func radixDigests(p *dsPage) (string, string) {
	a, b := sha256.New(), sha256.New()
	logical, layout := json.NewEncoder(a), json.NewEncoder(b)
	for _, f := range p.Rows {
		logical.Encode([]any{"file", f.Path, f.Dir, f.Bytes, f.Hash})
		layout.Encode([]any{"file", f.Path, f.Dir, f.Extents})
	}
	for _, e := range p.Children {
		logical.Encode([]any{"child", e.First, e.Object.Logical})
		layout.Encode([]any{"child", e.First, e.Object.Layout})
	}
	return fmt.Sprintf("%x", a.Sum(nil)), fmt.Sprintf("%x", b.Sum(nil))
}
func validateRadix(o dsObject, p *dsPage) error {
	a, b := radixDigests(p)
	if a != o.Logical || b != o.Layout || len(p.Children) == 1 {
		return fail("invalid bundle subtree digest")
	}
	if len(p.Children) > 1 {
		n := branchByte(p.Children)
		prev := -2
		for _, e := range p.Children {
			k := symbol(e.First, n)
			if k <= prev || !validDigest(e.Object.Logical, 32) || !validDigest(e.Object.Layout, 32) {
				return fail("invalid radix edge")
			}
			prev = k
		}
	}
	return nil
}

type radixWriter struct {
	load func(dsObject) (*dsPage, error)
	save func(dsPage) (dsObject, error)
}

func (w radixWriter) write(p dsPage) (dsEdge, error) {
	obj, err := w.save(p)
	if err != nil {
		return dsEdge{}, err
	}
	obj = obj.portable()
	obj.Logical, obj.Layout = radixDigests(&p)
	first := "\x00"
	if len(p.Rows) > 0 {
		first = dsKey(p.Rows[0].Path)
	} else if len(p.Children) > 0 {
		first = p.Children[0].First
	}
	return dsEdge{first, obj}, nil
}

// Only the intersecting child is read. An insertion before the common
// prefix wraps the original subtree in a new branch without renumbering.
func (w radixWriter) update(old dsEdge, rows []dsFile, depth int) (dsEdge, error) {
	if depth > 96 {
		return dsEdge{}, fail("bundle radix depth exceeds limit")
	}
	if len(rows) == 0 && old.Object.Hash != "" {
		return old, nil
	}
	var edges []dsEdge
	if old.Object.Hash != "" {
		p, e := w.load(old.Object)
		if e != nil {
			return dsEdge{}, e
		}
		if len(p.Children) > 0 {
			edges = p.Children
			old.First = edges[0].First
		} else if len(p.Rows) > 0 {
			v := make([]dsFile, 0, len(p.Rows)+len(rows))
			i := 0
			for _, f := range p.Rows {
				k := dsKey(f.Path)
				for i < len(rows) && dsKey(rows[i].Path) < k {
					v = append(v, rows[i])
					i++
				}
				if i == len(rows) || dsKey(rows[i].Path) != k {
					v = append(v, f)
				} else if f.Totals == nil || rows[i].Totals == nil {
					return dsEdge{}, fail("duplicate bundle member %q", f.Path)
				}
			}
			rows = append(v, rows[i:]...)
		}
	}
	if len(edges) == 0 && len(rows) <= datasetPageRows {
		return w.write(dsPage{Rows: rows})
	}
	low, high := dsKey(rows[0].Path), dsKey(rows[len(rows)-1].Path)
	if len(edges) > 0 {
		low = min(low, edges[0].First)
		high = max(high, edges[len(edges)-1].First)
		if commonKey(low, high) < branchByte(edges) {
			edges = []dsEdge{old}
		}
	}
	n := commonKey(low, high)
	var out []dsEdge
	for len(rows) > 0 || len(edges) > 0 {
		a, b := 256, 256
		if len(rows) > 0 {
			a = symbol(dsKey(rows[0].Path), n)
		}
		if len(edges) > 0 {
			b = symbol(edges[0].First, n)
		}
		if b < a {
			out = append(out, edges[0])
			edges = edges[1:]
			continue
		}
		var base dsEdge
		if a == b {
			base = edges[0]
			edges = edges[1:]
		}
		i := 1
		for i < len(rows) && symbol(dsKey(rows[i].Path), n) == a {
			i++
		}
		e, err := w.update(base, rows[:i], depth+1)
		if err != nil {
			return dsEdge{}, err
		}
		out = append(out, e)
		rows = rows[i:]
	}
	return w.write(dsPage{Children: out})
}

func (b *dsBuild) makeIndex(shardMiB int) (dsManifest, error) {
	m := dsManifest{Format: portableFormat, Files: b.files, Dirs: b.dirs, Bytes: b.bytes, Shards: len(b.packed.objects), ShardMiB: shardMiB}
	reader := &dsRead{root: b.root, client: b.c, m: dsManifest{Format: datasetFormat}, pages: newPageCache(32 << 20), scope: b.c.h.Realm}
	var tree, dirs dsEdge
	var previous *dsRead
	var err error
	if b.base != nil {
		old := b.base.m
		if old.Format != portableFormat {
			return m, fail("旧格式请先 repack")
		}
		m.Files += old.Files
		m.Bytes += old.Bytes
		m.Dirs += old.Dirs
		m.Shards += old.Shards
		tree.Object = old.Root
		dirs.Object = *old.Statistics
		reader = b.base
		previous, err = b.base.statistics()
		if err != nil {
			return m, err
		}
	}
	store := pageBuilder{client: b.c, root: b.root}
	w := radixWriter{load: func(o dsObject) (*dsPage, error) {
		p, e := reader.page(o)
		if e == nil {
			e = validateRadix(o, p)
		}
		return p, e
	}, save: store.page}
	stats := folderTotals{}
	var batch []dsFile
	flush := func() error { var e error; tree, e = w.update(tree, batch, 0); batch = nil; return e }
	b.progress.phase("构建增量索引", "项", b.files+b.dirs)
	err = b.batchRows(func(f dsFile) error {
		b.progress.advance(1)
		f.Number = 0
		f.Sample = ""
		for j := range f.Extents {
			f.Extents[j].Object = f.Extents[j].Object.portable()
		}
		if err := f.validate(); err != nil {
			return err
		}
		if err := stats.addFile(f); err != nil {
			return err
		}
		batch = append(batch, f)
		if len(batch) >= 32768 {
			return flush()
		}
		return nil
	})
	if err != nil {
		return m, err
	}
	if err = flush(); err != nil {
		return m, err
	}
	m.Root = tree.Object
	m.Version = m.Root.Logical
	b.progress.phase("更新目录统计", "目录", int64(len(stats)))
	names := slices.SortedFunc(maps.Keys(stats), func(a, b string) int { return compareKeys(dsKey(a), dsKey(b)) })
	for _, s := range names {
		v := stats[s]
		if previous != nil {
			f, e := previous.lookup(s)
			if e == nil {
				if f.Totals == nil {
					return m, fail("missing totals")
				}
				if e = v.add(*f.Totals); e != nil {
					return m, e
				}
			} else if !isCode(e, "not_found") {
				return m, e
			}
		}
		batch = append(batch, dsFile{Path: s, Dir: true, Totals: &v})
		b.progress.advance(1)
		if len(batch) >= 32768 {
			dirs, err = w.update(dirs, batch, 0)
			if err != nil {
				return m, err
			}
			batch = nil
		}
	}
	dirs, err = w.update(dirs, batch, 0)
	if err != nil {
		return m, err
	}
	m.Statistics = &dirs.Object
	if b.samples {
		if err = b.makeSamples(&m); err != nil {
			return m, err
		}
		for i := range m.SamplePages {
			m.SamplePages[i] = m.SamplePages[i].portable()
		}
	}
	return m, nil
}
func (d *dsRead) portableShards(cursor string, limit int) (Page, error) {
	objects := map[string]dsObject{}
	if err := d.walk("", "", func(f dsFile) error {
		for _, x := range f.Extents {
			objects[x.Object.Hash] = x.Object
		}
		return nil
	}); err != nil {
		return Page{}, err
	}
	var page Page
	for _, h := range slices.Sorted(maps.Keys(objects)) {
		if h <= cursor {
			continue
		}
		if len(page.Entries) >= limit {
			page.Next = page.Entries[len(page.Entries)-1].Key
			break
		}
		i := objects[h].info()
		i.Key = h
		page.Entries = append(page.Entries, i)
	}
	return page, nil
}
