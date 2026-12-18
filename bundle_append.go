package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
)

// Older readers must reject an inherited tree, especially before retiring a
// generation. Owners always name siblings inside one bundle, never arbitrary keys.
const appendFormat = "bucketport-bundle-4"

func (m dsManifest) validateParents() error {
	if (m.Format == appendFormat) != (len(m.Parents) > 0) || int64(len(m.Parents)) > m.Revision {
		return fail("invalid bundle ancestry")
	}
	seen := map[string]bool{m.Generation: true}
	for _, id := range m.Parents {
		if !validDigest(id, 16) || seen[id] {
			return fail("invalid inherited generation")
		}
		seen[id] = true
	}
	return nil
}
func shardKey(storage string, o dsObject) string {
	if o.Owner != "" {
		storage = path.Join(path.Dir(storage), o.Owner)
	}
	return dsBlobPath(storage, "shards", o.Hash)
}
func (d *dsRead) listShards(cursor string, limit int) (Page, error) {
	if d.m.Format == portableFormat {
		return d.portableShards(cursor, limit)
	}
	gens := append([]string{d.m.Generation}, d.m.Parents...)
	offset := 0
	if len(gens) > 1 && cursor != "" {
		head, tail, ok := strings.Cut(cursor, ":")
		n, e := strconv.Atoi(head)
		if e != nil || !ok || n < 0 || n >= len(gens) {
			return Page{}, fail("invalid shard cursor")
		}
		offset, cursor = n, tail
	}
	for ; offset < len(gens); offset++ {
		root := (dsManifest{Generation: gens[offset]}).storage(d.root)
		pg, e := d.client.list(path.Join(root, datasetObjects, "shards"), cursor, limit, true)
		if e != nil || len(gens) == 1 {
			return pg, e
		}
		if pg.Next != "" {
			pg.Next = fmt.Sprintf("%d:%s", offset, pg.Next)
		} else if offset+1 < len(gens) {
			pg.Next = fmt.Sprintf("%d:", offset+1)
		}
		if len(pg.Entries) > 0 || pg.Next == "" {
			return pg, nil
		}
		cursor = ""
	}
	return Page{}, nil
}

func (d *dsRead) subtree(dir string, visit func(dsFile) error) error {
	if dir == "" || dir == "." {
		return d.walk("", "", visit)
	}
	if e := d.directory(dir, visit); e != nil {
		return e
	}
	return d.walk(dir+"/", dir+"0", visit)
}

// Probe new paths in sorted order. Only overlapping files require hashing
// their input again. All existing bodies remain in their original generation.
func (b *dsBuild) filterAppend() error {
	b.progress.phase("核对追加内容", "项", b.files+b.dirs)
	keep := scratchSort{client: b.c}
	defer func() {
		if keep.runs != nil {
			keep.close()
		}
	}()
	e := b.eachInput(func(k []byte, in dsInput, data []byte) error {
		f := in.File
		b.progress.advance(1)
		old, e := b.base.lookup(f.Path)
		if isCode(e, "not_found") {
			return keep.add(string(k), data)
		}
		if e != nil {
			return e
		}
		conflict := func() error {
			return fault("conflict", fmt.Sprintf("追加路径与原内容冲突，保留原版本 %q", f.Path))
		}
		if old.Dir != f.Dir || old.Bytes != f.Bytes {
			return conflict()
		}
		if f.Dir {
			b.dirs--
		} else {
			h := sha256.New()
			if b.local != nil {
				e = b.localMember(in, func(r io.Reader) error { _, err := io.Copy(h, r); return err })
			} else {
				e = b.c.readObject(path.Join(b.remote, f.Path), *in.OBS, h)
			}
			if e != nil {
				return e
			}
			if hex.EncodeToString(h.Sum(nil)) != old.Hash {
				return conflict()
			}
			b.files--
			b.bytes -= f.Bytes
			b.skipped++
		}
		return nil
	})
	if e != nil {
		return e
	}
	b.inputs.close()
	b.inputs = keep
	keep = scratchSort{}
	return nil
}
