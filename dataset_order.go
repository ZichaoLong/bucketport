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

	bolt "go.etcd.io/bbolt"
)

type dsSample struct {
	Shard  int      `json:"shard,omitempty"`
	ID     string   `json:"id"`
	Paths  []string `json:"paths,omitempty"`
	Scene  string   `json:"scene,omitempty"`
	Frames []int64  `json:"frame_ids,omitempty"`
}

func (s dsSample) validate() error {
	if !safeRelative(s.ID) || len(s.ID) > 4096 || len(s.Paths) > 8192 || len(s.Frames) > 8192 || len(s.Scene) > 4096 || badChars(s.Scene) {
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
	w := dsSampleWriter{c: b.c, root: b.root}
	e := scanBolt(b.db, dsSort, func(order, key []byte) error {
		var sample dsSample
		e := b.db.View(func(tx *bolt.Tx) error {
			var in dsInput
			if e := json.Unmarshal(tx.Bucket(dsInputs).Get(key), &in); e != nil {
				return e
			}
			id := in.File.Sample
			if !bytes.Equal(tx.Bucket(dsSampleKeys).Get([]byte(id)), order) {
				return nil
			}
			sample.ID = id
			var data struct{ Spans []buildSpan }
			if e := json.Unmarshal(tx.Bucket(dsResults).Get(key), &data); e != nil {
				return e
			}
			if len(data.Spans) > 0 {
				sample.Shard = data.Spans[0].N + 1
			}
			prefix := []byte(id + "\x00")
			cur := tx.Bucket(dsSamplePaths).Cursor()
			for k, _ := cur.Seek(prefix); bytes.HasPrefix(k, prefix); k, _ = cur.Next() {
				sample.Paths = append(sample.Paths, string(k[len(prefix):]))
				if len(sample.Paths) > 8192 {
					return fail("sample %q has more than 8192 members; choose a finer sample rule", id)
				}
			}
			return nil
		})
		if e != nil || sample.ID == "" {
			return e
		}
		return w.add(sample)
	})
	if e != nil {
		return e
	}
	if e = w.flush(); e != nil {
		return e
	}
	m.Samples = w.count
	m.SamplePages = w.pages
	return nil
}
func readSampleLines(r io.Reader, visit func(dsSample) error) error {
	sc := scanner(r)
	for sc.Scan() {
		var s dsSample
		if e := json.Unmarshal(sc.Bytes(), &s); e != nil {
			return e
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
		if e = readSampleLines(bytes.NewReader(data), func(s dsSample) error { n++; return visit(s) }); e != nil {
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
	return map[string]any{"type": "bundle", "generation": m.id(), "revision": m.Revision, "path": root, "data_version": m.Version, "files": m.Files, "directories": m.Dirs, "bytes": m.Bytes, "samples": m.Samples, "shards": m.Shards, "shard_mib": m.ShardMiB, "layout_sha256": m.Root.Hash}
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
		enc := json.NewEncoder(os.Stdout)
		if e = enc.Encode(map[string]string{"format": orderFormat, "data_version": d.m.Version}); e != nil {
			return nil, e
		}
		return streamedOutput{}, readSamplePages(c, readRoot, source.Pages, source.Count, func(s dsSample) error { return enc.Encode(s) })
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
		return readSampleLines(input, func(s dsSample) error {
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
	if seed, randomize := o.v["seed"]; randomize {
		e = c.shuffleDatasetOrder(seed, read, w.add)
	} else {
		e = read(w.add)
	}
	if e != nil {
		return nil, e
	}
	if e = w.flush(); e != nil {
		return nil, e
	}
	result := dsOrder{orderFormat, root, d.m.Version, w.count, w.pages}
	body, e := json.Marshal(result)
	if e != nil {
		return nil, e
	}
	_, e = c.dsPut(path.Join(target, orderMarker), body)
	return map[string]any{"path": target, "source": root, "data_version": d.m.Version, "samples": w.count}, e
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
