package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"

	bolt "go.etcd.io/bbolt"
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
	var remove [][]byte
	flush := func() error {
		if len(remove) == 0 {
			return nil
		}
		e := b.db.Update(func(tx *bolt.Tx) error {
			for _, k := range remove {
				if e := tx.Bucket(dsInputs).Delete(k); e != nil {
					return e
				}
			}
			return nil
		})
		remove = nil
		return e
	}
	e := scanBolt(b.db, dsInputs, func(k, v []byte) error {
		var in dsInput
		if e := json.Unmarshal(v, &in); e != nil {
			return e
		}
		f := in.File
		b.progress.advance(1)
		old, e := b.base.lookup(f.Path)
		if isCode(e, "not_found") {
			return nil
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
		remove = append(remove, k)
		if len(remove) == 1024 {
			return flush()
		}
		return nil
	})
	if e != nil {
		return e
	}
	return flush()
}

// Merge a stream of old leaves with the new batch on disk. Check the original
// logical digest before publishing the replacement index.
func (b *dsBuild) merged(visit func(dsFile) error) error {
	return b.db.View(func(tx *bolt.Tx) error {
		cur := tx.Bucket(dsInputs).Cursor()
		k, v := cur.First()
		drain := func(before string) error {
			for k != nil && (before == "" || string(k) < before) {
				var in dsInput
				if e := json.Unmarshal(v, &in); e != nil {
					return e
				}
				f := in.File
				if !f.Dir {
					var r struct {
						Spans []buildSpan
						Hash  string
					}
					if e := json.Unmarshal(tx.Bucket(dsResults).Get(k), &r); e != nil {
						return e
					}
					spans, e := b.packed.extents(r.Spans)
					if e != nil {
						return e
					}
					f.Extents, f.Hash = spans, r.Hash
				}
				if e := visit(f); e != nil {
					return e
				}
				k, v = cur.Next()
			}
			return nil
		}
		if b.base != nil {
			h := sha256.New()
			enc := json.NewEncoder(h)
			var files, dirs, size int64
			e := b.base.walk("", "", func(f dsFile) error {
				key := dsKey(f.Path)
				if e := drain(key); e != nil {
					return e
				}
				if string(k) == key {
					return fail("duplicate append path %q", f.Path)
				}
				if e := enc.Encode([]any{f.Path, f.Dir, f.Bytes, f.Hash}); e != nil {
					return e
				}
				if f.Dir {
					dirs++
				} else {
					files++
					size += f.Bytes
				}
				f.Extents = append([]dsExtent(nil), f.Extents...)
				for i, x := range f.Extents {
					if x.Object.Owner == "" {
						f.Extents[i].Object.Owner = b.base.m.Generation
					}
				}
				return visit(f)
			})
			if e != nil {
				return e
			}
			m := b.base.m
			if hex.EncodeToString(h.Sum(nil)) != m.Version || files != m.Files || dirs != m.Dirs || size != m.Bytes {
				return fail("original bundle index differs from descriptor")
			}
		}
		return drain("")
	})
}
