package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"github.com/klauspost/compress/zstd"
	"io"
	"os"
	"strings"
)

// A reindex can cache the expensive full export for repeated sampler starts.
// Address all blobs within this generation, exactly like the directory tree.
type exportedMap struct {
	Layout string     `json:"layout_sha256"`
	Data   string     `json:"data_version"`
	Rows   int64      `json:"rows"`
	Blocks []dsObject `json:"blocks"`
}

func (d *dsRead) mapKey() string {
	return dsBlobPath(d.m.storage(d.root), "summary", dsHash([]byte("export-v2/"+d.m.Root.Hash)))
}
func (d *dsRead) cachedMap() (*exportedMap, error) {
	k := d.mapKey()
	i, e := d.client.stat(k)
	if isCode(e, "not_found") {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	raw, e := dsBytes(d.client, k, i, datasetPageMax)
	if e != nil {
		return nil, e
	}
	var m exportedMap
	if json.Unmarshal(raw, &m) != nil || m.Layout != d.m.Root.Hash || m.Data != d.m.Version || m.Rows != d.m.Files {
		return nil, fail("stale index export")
	}
	return &m, nil
}
func (d *dsRead) streamMap(m *exportedMap, w io.Writer) error {
	d.client.progress.phase("读取文件清单", "文件", m.Rows)
	z, e := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(32<<20), zstd.WithDecodeAllCapLimit(true))
	if e != nil {
		return e
	}
	defer z.Close()
	var count int64
	buf := make([]byte, 0, 16<<20)
	for _, o := range m.Blocks {
		if !o.valid() {
			return fail("invalid export identity")
		}
		raw, e := dsBytes(d.client, dsBlobPath(d.m.storage(d.root), "pages", o.Hash), o.info(), 16<<20)
		if e != nil {
			return e
		}
		buf, e = z.DecodeAll(raw, buf[:0])
		if e != nil {
			return e
		}
		if _, e = w.Write(buf); e != nil {
			return e
		}
		n := int64(bytes.Count(buf, []byte{'\n'}))
		d.client.progress.advance(n)
		count += n
	}
	if count != m.Rows {
		return fail("incomplete index export")
	}
	return nil
}
func exportRow(enc *json.Encoder, f dsFile, n uint64) error {
	ext := make([][]any, 0, len(f.Extents))
	for _, x := range f.Extents {
		ext = append(ext, []any{x.Object.Hash, x.At, x.Bytes, x.Object.Bytes})
	}
	return enc.Encode(map[string]any{"id": n, "path": f.Path, "extents": ext, "bytes": f.Bytes})
}

type mapBuilder struct {
	d      *dsRead
	raw    bytes.Buffer
	writer *zstd.Encoder
	meta   exportedMap
}

func (b *mapBuilder) add(f dsFile) error {
	if f.Dir {
		return nil
	}
	b.meta.Rows++
	if e := exportRow(json.NewEncoder(&b.raw), f, uint64(b.meta.Rows)); e != nil {
		return e
	}
	if b.raw.Len() >= 4<<20 {
		return b.flush()
	}
	return nil
}
func (b *mapBuilder) flush() error {
	if b.raw.Len() == 0 {
		return nil
	}
	data := b.writer.EncodeAll(b.raw.Bytes(), nil)
	b.raw.Reset()
	o, e := b.d.client.dsPutBlob(b.d.m.storage(b.d.root), "pages", data)
	if e != nil {
		return e
	}
	b.meta.Blocks = append(b.meta.Blocks, o)
	return nil
}
func (b *mapBuilder) save() error {
	if e := b.flush(); e != nil {
		return e
	}
	b.meta.Layout = b.d.m.Root.Hash
	b.meta.Data = b.d.m.Version
	if e := b.d.streamMap(&b.meta, io.Discard); e != nil {
		return e
	}
	data, e := json.Marshal(b.meta)
	if e != nil {
		return e
	}
	if len(data) > datasetPageMax {
		return fail("index export too big")
	}
	_, e = b.d.client.dsPut(b.d.mapKey(), data)
	return e
}
func (d *dsRead) newMapBuilder() (*mapBuilder, error) {
	z, e := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if e != nil {
		return nil, e
	}
	return &mapBuilder{d: d, writer: z}, nil
}

// Export a simulated packing for offline trace comparison. Physical names bind
// only to this preview, never to the live reader. Writes only to a new file.
func (b *dsBuild) exportPreview(file string) (err error) {
	defer func() { err = fileSpaceError(destinationSpace, file, err) }()
	f, e := os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if e != nil {
		return e
	}
	defer func() {
		if e := f.Close(); err == nil {
			err = e
		}
		if err != nil {
			os.Remove(file)
		}
	}()
	var dst io.Writer = f
	if strings.HasSuffix(file, ".gz") {
		z := gzip.NewWriter(f)
		dst = z
		defer func() {
			if e := z.Close(); err == nil {
				err = e
			}
		}()
	}
	enc := json.NewEncoder(dst)
	if err = enc.Encode(map[string]any{"format": "bucketport-index-2", "preview": true, "files": b.files, "layout_sha256": "preview", "data_version": "preview"}); err != nil {
		return err
	}
	return b.simulate(func(name string, size int64, spans []buildSpan) error {
		ext := make([][]any, 0, len(spans))
		for _, x := range spans {
			ext = append(ext, []any{x.N, x.At, x.Size, b.simulatedSizes[x.N]})
		}
		return enc.Encode(map[string]any{"path": name, "bytes": size, "extents": ext})
	})
}
