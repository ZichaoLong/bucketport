package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
)

type dsSample struct {
	ID    string          `json:"id"`
	Paths []string        `json:"paths"`
	Meta  json.RawMessage `json:"meta,omitempty"`
}

func (s dsSample) validate() error {
	if !safeRelative(s.ID) || len(s.ID) > 4096 || len(s.Paths) == 0 || len(s.Paths) > 8192 || len(s.Meta) > 1<<20 {
		return fail("invalid sample")
	}
	for _, p := range s.Paths {
		if !safeRelative(p) || len(p) > 4096 {
			return fail("invalid sample path")
		}
	}
	return nil
}

type dsOrder struct {
	Format  string     `json:"format"`
	Source  string     `json:"source"`
	Version string     `json:"data_version"`
	Count   int64      `json:"samples"`
	Pages   []dsObject `json:"pages,omitempty"`
}

const orderMarker = ".bucketport-order.json"
const orderFormat = "bucketport-order-1"

type dsSampleWriter struct {
	c     *Client
	root  string
	buf   bytes.Buffer
	rows  int
	pages []dsObject
	count int64
}

func (w *dsSampleWriter) flush() error {
	if w.rows == 0 {
		return nil
	}
	o, e := w.c.dsPutBlob(w.root, "samples", w.buf.Bytes())
	if e != nil {
		return e
	}
	w.pages = append(w.pages, o)
	w.buf.Reset()
	w.rows = 0
	return nil
}
func (w *dsSampleWriter) add(s dsSample) error {
	if e := s.validate(); e != nil {
		return e
	}
	b, e := json.Marshal(s)
	if e != nil {
		return e
	}
	if len(b) > datasetPageMax/2 {
		return fail("sample description too large")
	}
	if w.rows >= 1024 || w.buf.Len()+len(b) > 1<<20 {
		if e = w.flush(); e != nil {
			return e
		}
	}
	w.buf.Write(b)
	w.buf.WriteByte('\n')
	w.count++
	w.rows++
	return nil
}
func (b *dsBuild) makeSamples(m *dsManifest) error {
	b.progress.phase("写入采样清单", "文件", b.files)
	w := dsSampleWriter{c: b.c, root: b.root}
	var row dsSample
	var last string
	flush := func() error {
		if len(row.Paths) == 0 {
			return nil
		}
		return w.add(row)
	}
	e := scanBolt(b.db, dsSort, func(key, k []byte) error {
		b.progress.advance(1)
		seq, _, _ := bytes.Cut(key, []byte{0})
		if seq[0] == 'Z' {
			return nil
		}
		if last != string(seq) {
			if e := flush(); e != nil {
				return e
			}
			last = string(seq)
			state, e := b.groupInfo(seq)
			if e != nil {
				return e
			}
			row = dsSample{ID: state.Label}
		}
		parent, name, _ := bytes.Cut(k, []byte{0})
		row.Paths = append(row.Paths, path.Join(string(parent), string(name)))
		if len(row.Paths) > 8192 {
			return fail("sample has more than 8192 paths")
		}
		return nil
	})
	if e != nil {
		return e
	}
	if e = flush(); e != nil {
		return e
	}
	if e = w.flush(); e != nil {
		return e
	}
	m.Samples = w.count
	m.SamplePages = w.pages
	return nil
}
func readSampleLines(r io.Reader, strict bool, visit func(dsSample) error) error {
	sc := scanner(r)
	for sc.Scan() {
		var s dsSample
		dec := json.NewDecoder(bytes.NewReader(sc.Bytes()))
		if strict {
			dec.DisallowUnknownFields()
		}
		if e := dec.Decode(&s); e != nil {
			return e
		}
		if dec.Decode(new(any)) != io.EOF {
			return fail("one sample per line required")
		}
		if e := s.validate(); e != nil {
			return e
		}
		if e := visit(s); e != nil {
			return e
		}
	}
	return sc.Err()
}
func readSamplePages(c *Client, root string, pages []dsObject, count int64, visit func(dsSample) error) error {
	var n int64
	for _, o := range pages {
		if !o.valid() {
			return fail("invalid sample page identity")
		}
		data, e := dsBytes(c, dsBlobPath(root, "samples", o.Hash), o.info(), datasetPageMax)
		if e != nil {
			return e
		}
		if e = readSampleLines(bytes.NewReader(data), false, func(s dsSample) error { n++; return visit(s) }); e != nil {
			return e
		}
	}
	if n != count {
		return fail("sample count differs from descriptor")
	}
	return nil
}
func openOrder(c *Client, file string) (string, dsOrder, error) {
	var o dsOrder
	root, e := c.path(file)
	if e != nil {
		return "", o, e
	}
	key := path.Join(root, orderMarker)
	i, e := c.stat(key)
	if e != nil {
		return "", o, e
	}
	raw, e := dsBytes(c, key, i, 16<<20)
	if e == nil {
		e = json.Unmarshal(raw, &o)
	}
	if e == nil && (o.Format != orderFormat || !validDigest(o.Version, 32) || o.Count < 0) {
		e = fail("invalid sampling order")
	}
	return root, o, e
}
func loadDatasetOrder(c *Client, file string, visit func(int, dsSample) error) (string, error) {
	root, o, e := openOrder(c, file)
	if e != nil {
		return "", e
	}
	var i int
	e = readSamplePages(c, root, o.Pages, o.Count, func(s dsSample) error { i++; return visit(i, s) })
	return o.Version, e
}
func datasetReport(root string, m dsManifest) map[string]any {
	return map[string]any{"instance": m.Instance, "storage_format": m.Format, "type": "bundle", "generation": m.id(), "revision": m.Revision, "path": root, "data_version": m.Version, "files": m.Files, "directories": m.Dirs, "bytes": m.Bytes, "samples": m.Samples, "shards": m.Shards, "shard_mib": m.ShardMiB, "layout_sha256": m.layoutDigest()}
}
func (c *Client) datasetSamples(src string, dest string, o options) (any, error) {
	root, e := c.path(src)
	if e != nil {
		return nil, e
	}
	d, e := openDataset(c, root, nil, newPageCache(32<<20))
	if e != nil {
		return nil, e
	}
	source := dsOrder{Format: orderFormat, Source: root, Version: d.m.Version, Pages: d.m.SamplePages, Count: d.m.Samples}
	readRoot := d.m.storage(root)
	if order := o.v["order"]; order != "" {
		readRoot, source, e = openOrder(c, order)
		if e != nil {
			return nil, e
		}
		if source.Version != d.m.Version {
			return nil, fail("order belongs to another data version")
		}
	}
	if dest == "" {
		if source.Count == 0 {
			return nil, fail("此 bundle 没有采样清单。可按路径直接读取，或用 bundle save-order --from 创建清单")
		}
		enc := json.NewEncoder(os.Stdout)
		if e = enc.Encode(map[string]string{"format": orderFormat, "data_version": d.m.Version}); e != nil {
			return nil, e
		}
		c.progress.phase("读取采样清单", "条", source.Count)
		return streamedOutput{}, readSamplePages(c, readRoot, source.Pages, source.Count, func(s dsSample) error { c.progress.advance(1); return enc.Encode(s) })
	}
	target, e := c.path(dest)
	if e != nil {
		return nil, e
	}
	if hiddenDatasetPath(target) || within(root, target) || within(target, root) {
		return nil, fail("source and order destination overlap")
	}
	if e = c.writable(target); e != nil {
		return nil, e
	}
	w := dsSampleWriter{c: c, root: target}
	read := func(emit func(dsSample) error) error {
		file := o.v["from"]
		if file == "" {
			return readSamplePages(c, readRoot, source.Pages, source.Count, emit)
		}
		f, err := os.Open(file)
		if err != nil {
			return err
		}
		defer f.Close()
		input := bufio.NewReader(f)
		header, err := input.ReadSlice('\n')
		if err != nil {
			return fail("order header required")
		}
		var h dsOrder
		if json.Unmarshal(header, &h) != nil || h.Format != orderFormat || h.Version != d.m.Version {
			return fail("order header needs this bundle version")
		}
		return readSampleLines(input, true, func(s dsSample) error {
			for _, p := range s.Paths {
				f, e := d.lookup(p)
				if e != nil {
					return e
				}
				if f.Dir {
					return fail("sample path is a directory: %s", p)
				}
			}
			return emit(s)
		})
	}
	c.progress.phase("生成采样清单", "条", 0)
	save := func(s dsSample) error { c.progress.advance(1); return w.add(s) }
	if seed, randomize := o.v["seed"]; randomize {
		e = c.shuffleDatasetOrder(seed, read, save)
	} else {
		e = read(save)
	}
	if e != nil {
		return nil, e
	}
	if e = w.flush(); e != nil {
		return nil, e
	}
	if w.count == 0 {
		return nil, fail("没有采样清单。请用 --from 提供 id 和 paths，或在制作时显式启用 --samples")
	}
	result := dsOrder{orderFormat, root, d.m.Version, w.count, w.pages}
	body, e := json.Marshal(result)
	if e != nil {
		return nil, e
	}
	_, e = c.dsPut(path.Join(target, orderMarker), body)
	return map[string]any{"path": target, "source": root, "data_version": d.m.Version, "samples": w.count, "order_sha256": dsHash(body)}, e
}

type streamedOutput struct{}

func datasetRelative(root, p string) string {
	return strings.TrimPrefix(strings.TrimPrefix(p, root), "/")
}
func dsCursor(s string) error {
	if s != "" && !safeName(s) {
		return fmt.Errorf("invalid member cursor")
	}
	return nil
}
