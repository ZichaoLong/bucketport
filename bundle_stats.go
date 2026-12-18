package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
	"os"
	"path"
	"slices"
)

// Both trees use parent/name order. The small second tree contains only
// directories, so a depth-one query never has to scan a million file names.
type pageBuilder struct {
	client *Client
	root   string
	rows   []dsFile
	size   int
	edges  []dsEdge
}

func (b *pageBuilder) page(p dsPage) (dsObject, error) {
	data, e := json.Marshal(p)
	if e != nil {
		return dsObject{}, e
	}
	if len(data) > datasetPageMax {
		return dsObject{}, fail("index page too large")
	}
	data, e = encodeIndexPage(data)
	if e != nil {
		return dsObject{}, e
	}
	return b.client.dsPutBlob(b.root, "pages", data)
}
func (b *pageBuilder) flush() error {
	obj, e := b.page(dsPage{Rows: b.rows})
	if e != nil {
		return e
	}
	first := "\x00"
	if len(b.rows) > 0 {
		first = dsKey(b.rows[0].Path)
	}
	b.edges = append(b.edges, dsEdge{first, obj})
	b.rows = nil
	b.size = 0
	return nil
}
func (b *pageBuilder) add(f dsFile) error {
	estimate := len(f.Path) + len(f.Sample) + len(f.Extents)*256 + 210
	if len(b.rows) >= datasetPageRows || len(b.rows) > 0 && b.size+estimate > 1<<20 {
		if e := b.flush(); e != nil {
			return e
		}
	}
	b.rows = append(b.rows, f)
	b.size += estimate
	return nil
}
func (b *pageBuilder) finish() (dsObject, error) {
	if len(b.rows) > 0 || len(b.edges) == 0 {
		if e := b.flush(); e != nil {
			return dsObject{}, e
		}
	}
	for len(b.edges) > 1 {
		var next []dsEdge
		for i := 0; i < len(b.edges); i += datasetBranch {
			chunk := b.edges[i:min(i+datasetBranch, len(b.edges))]
			obj, e := b.page(dsPage{Children: chunk})
			if e != nil {
				return dsObject{}, e
			}
			next = append(next, dsEdge{chunk[0].First, obj})
		}
		b.edges = next
	}
	return b.edges[0].Object, nil
}

type folderTotals map[string]duCount

func (s folderTotals) addFile(f dsFile) error {
	if f.Dir {
		if _, ok := s[f.Path]; !ok {
			s[f.Path] = duCount{}
		}
		return nil
	}
	for parent := path.Dir(f.Path); parent != "."; parent = path.Dir(parent) {
		v := s[parent]
		if e := v.add(duCount{Objects: 1, Bytes: f.Bytes}); e != nil {
			return e
		}
		s[parent] = v
	}
	return nil
}
func (s folderTotals) store(c *Client, root string) (*dsObject, error) {
	b := pageBuilder{client: c, root: root}
	names := slices.SortedFunc(maps.Keys(s), func(a, b string) int { return compareKeys(dsKey(a), dsKey(b)) })
	for _, p := range names {
		v := s[p]
		if e := b.add(dsFile{Path: p, Dir: true, Totals: &v}); e != nil {
			return nil, e
		}
	}
	o, e := b.finish()
	return &o, e
}
func compareKeys(a, b string) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

type folderSidecar struct {
	Version string   `json:"data_version"`
	Layout  string   `json:"layout_sha256"`
	Index   dsObject `json:"index"`
}

func (d *dsRead) summaryKey() string {
	return dsBlobPath(d.m.storage(d.root), "summary", d.m.Root.Hash)
}
func (d *dsRead) statistics() (*dsRead, error) {
	t := *d
	if d.m.Statistics != nil {
		t.m.Root = *d.m.Statistics
		return &t, nil
	}
	if d.m.Format != legacyDatasetFormat {
		return nil, fail("missing directory index")
	}
	k := d.summaryKey()
	i, e := d.client.stat(k)
	if isCode(e, "not_found") {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	raw, e := dsBytes(d.client, k, i, 8192)
	if e != nil {
		return nil, e
	}
	var v folderSidecar
	if json.Unmarshal(raw, &v) != nil || v.Version != d.m.Version || v.Layout != d.m.Root.Hash || !v.Index.valid() {
		return nil, fail("invalid directory summary")
	}
	t.m.Root = v.Index
	return &t, nil
}
func (d *dsRead) fastUsage(rel, p string, depth int) (duReport, bool, error) {
	r := duReport{Logical: true, duRow: duRow{Path: p, duCount: duCount{Bytes: d.m.Bytes, Objects: d.m.Files}}}
	if rel == "" && depth == 0 {
		return r, true, nil
	}
	t, e := d.statistics()
	if e != nil || t == nil {
		return r, false, e
	}
	if rel != "" {
		f, e := t.lookup(rel)
		if isCode(e, "not_found") {
			member, err := d.lookup(rel)
			if err != nil {
				return r, true, err
			}
			if member.Dir {
				return r, true, fail("directory missing from summary")
			}
			r.Bytes = member.Bytes
			r.Objects = 1
			return r, true, nil
		}
		if e != nil {
			return r, true, e
		}
		if f.Totals == nil {
			return r, true, fail("missing directory totals")
		}
		r.duCount = *f.Totals
	}
	if depth == 1 {
		e = t.directory(rel, func(f dsFile) error {
			if f.Totals == nil {
				return fail("invalid directory statistics")
			}
			r.Directories = append(r.Directories, duRow{path.Join(p, path.Base(f.Path)), *f.Totals})
			return nil
		})
	}
	r.sort()
	return r, true, e
}
func (d *dsRead) checkTotals(s folderTotals) error {
	t, e := d.statistics()
	if e != nil || t == nil {
		return e
	}
	if e = t.walk("", "", func(f dsFile) error {
		v, ok := s[f.Path]
		if !ok || !f.Dir || f.Totals == nil || *f.Totals != v {
			return fail("wrong totals for %q", f.Path)
		}
		delete(s, f.Path)
		return nil
	}); e != nil {
		return e
	}
	if len(s) != 0 {
		return fail("incomplete directory index")
	}
	return nil
}

// Attach metadata to the SAME generation. No cross-generation references,
// descriptor replacement, or changes to the immutable payload.
func (d *dsRead) reindex(dry bool) (any, error) {
	c := d.client
	c.progress.phase("重建索引", "项", d.m.Files+d.m.Dirs)
	if _, e := c.s.Call(Request{Op: "allow-write", Path: d.root}); e != nil {
		return nil, e
	}
	var completed bool
	if !dry && c.h.Tasks && d.m.Format == portableFormat {
		_, finish, err := c.acquireJob(d.root, taskRef{Kind: "reindex", ID: hexID(), Instance: d.m.Instance, Group: c.taskGroup, Revision: d.m.Revision + 1})
		if err != nil {
			return nil, err
		}
		defer func() { _ = finish(completed) }()
	}
	cached, e := d.cachedMap()
	if e != nil {
		return nil, e
	}
	var builder *mapBuilder
	if !dry && cached == nil {
		builder, e = d.newMapBuilder()
		if e != nil {
			return nil, e
		}
		defer builder.writer.Close()
	}
	stats := folderTotals{}
	hash := sha256.New()
	enc := json.NewEncoder(hash)
	var size, n int64
	if e := d.walk("", "", func(f dsFile) error {
		c.progress.advance(1)
		if !f.Dir {
			size += f.Bytes
			n++
		}
		if e := enc.Encode([]any{f.Path, f.Dir, f.Bytes, f.Hash}); e != nil {
			return e
		}
		if builder != nil {
			if err := builder.add(f); err != nil {
				return err
			}
		}
		return stats.addFile(f)
	}); e != nil {
		return nil, e
	}
	if n != d.m.Files || size != d.m.Bytes || int64(len(stats)) != d.m.Dirs || d.m.Format != portableFormat && hex.EncodeToString(hash.Sum(nil)) != d.m.Version {
		return nil, fail("content index does not match descriptor")
	}
	old, e := d.statistics()
	if e != nil {
		return nil, e
	}
	if old == nil && !dry {
		idx, e := stats.store(c, d.m.storage(d.root))
		if e != nil {
			return nil, e
		}
		raw, e := json.Marshal(folderSidecar{d.m.Version, d.m.Root.Hash, *idx})
		if e != nil {
			return nil, e
		}
		m, e := latestPublication(c, d.root)
		if e != nil {
			return nil, e
		}
		if m.id() != d.m.id() {
			return nil, fail("bundle changed during reindex")
		}
		if _, e = c.dsPut(d.summaryKey(), raw); e != nil {
			return nil, e
		}
	}
	if builder != nil {
		if e = builder.save(); e != nil {
			return nil, e
		}
	} else if cached != nil {
		if e = d.streamMap(cached, io.Discard); e != nil {
			return nil, e
		}
	}
	if old != nil || !dry {
		if e = d.checkTotals(stats); e != nil {
			return nil, e
		}
	}
	completed = true
	return map[string]any{"generation": d.m.id(), "files": n, "directories": d.m.Dirs, "bytes": size, "existing": old != nil, "dry_run": dry}, nil
}

// Stream physical spans, not the contents or a signed URL. Content hashes
// identify actual objects even when two identical shards were deduplicated.
func (d *dsRead) exportIndex(o options) (any, error) {
	enc := json.NewEncoder(os.Stdout)
	h := datasetReport(d.root, d.m)
	h["format"] = "bucketport-index-2"
	if e := enc.Encode(h); e != nil {
		return nil, e
	}
	total := d.m.Files
	if len(o.paths) > 0 {
		total = int64(len(o.paths))
	}
	d.client.progress.phase("导出索引", "文件", total)
	var n uint64
	emit := func(f dsFile) error {
		if f.Dir {
			return nil
		}
		n++
		d.client.progress.advance(1)
		id := f.Number
		if id == 0 && len(o.paths) == 0 {
			id = n
		}
		return exportRow(enc, f, id)
	}
	if len(o.paths) > 0 {
		for _, p := range o.paths {
			if !safeRelative(p) {
				return nil, fail("expected relative file")
			}
			f, e := d.lookup(p)
			if e != nil {
				return nil, e
			}
			if f.Dir {
				return nil, fail("expected file")
			}
			if e = emit(f); e != nil {
				return nil, e
			}
		}
		return streamedOutput{}, nil
	}
	m, e := d.cachedMap()
	if e != nil {
		return nil, e
	}
	if m != nil {
		return streamedOutput{}, d.streamMap(m, os.Stdout)
	}
	return streamedOutput{}, d.walk("", "", emit)
}
