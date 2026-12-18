package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"path"
	"strings"
)

// LIST carries size, ETag and modification time. Condition every GET on
// that identity and repeat the inventory immediately before publication.
func (c *Client) directorySnapshot(root string, visit func(Info) error) (string, error) {
	return c.scanSnapshot(root, nil, visit)
}
func (c *Client) scanSnapshot(root string, guard func(*Page) error, visit func(Info) error) (string, error) {
	h := sha256.New()
	enc := json.NewEncoder(h)
	var order packOrder
	cursor := ""
	for {
		a, e := c.s.Call(Request{Op: "pack-list", Path: root, Limit: 1000, Marker: cursor})
		if e != nil {
			return "", e
		}
		p := a.Page
		if p == nil || len(p.Entries) > 1000 {
			return "", fail("invalid OBS listing")
		}
		if guard != nil {
			if e = guard(p); e != nil {
				return "", e
			}
		}
		if cursor == "" {
			if !p.MarkerObject && len(p.Entries) == 0 && p.Next == "" && !c.h.space(root) {
				return "", fault("not_found", "未找到 OBS 目录或归档 "+root)
			}
			if e = enc.Encode(p.MarkerObject); e != nil {
				return "", e
			}
		}
		for _, i := range p.Entries {
			if e = order.add(i.Key); e != nil {
				return "", e
			}
			if hiddenDatasetPath(i.Key) || within(path.Join(root, i.Key), path.Join(c.h.Home, packSpace)) {
				return "", fail("输入含 bundle 或保留路径 %q，请选择普通目录", i.Key)
			}
			if i.Size < 0 || !etagRE.MatchString(i.ETag) || strings.HasSuffix(i.Key, "/") && i.Size != 0 {
				return "", fail("invalid member %q", i.Key)
			}
			if e = enc.Encode(i); e != nil {
				return "", e
			}
			if visit != nil {
				if e = visit(i); e != nil {
					return "", e
				}
			}
		}
		if p.Next == "" {
			break
		}
		next, e := base64.RawURLEncoding.DecodeString(p.Next)
		prev, _ := base64.RawURLEncoding.DecodeString(cursor)
		if e != nil || bytes.Compare(next, prev) <= 0 {
			return "", fail("invalid OBS cursor")
		}
		cursor = p.Next
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
func (b *dsBuild) scanRemote(root string) error {
	b.remote = root
	digest, e := b.c.directorySnapshot(root, func(i Info) error {
		name := strings.TrimSuffix(i.Key, "/")
		return b.insert(dsInput{File: dsFile{Path: name, Dir: name != i.Key, Bytes: i.Size, Mtime: i.fileTime()}, OBS: &i}, true)
	})
	b.snapshot = digest
	return e
}
func (b *dsBuild) checkRemote() error {
	if b.remote == "" {
		return nil
	}
	b.progress.phase("复查 OBS 源", "对象", 0)
	id, e := b.c.directorySnapshot(b.remote, func(Info) error { b.progress.advance(1); return nil })
	if e != nil {
		return e
	}
	if id != b.snapshot {
		return fault("conflict", "OBS 源目录已变化，未发布。请检查源目录后重试")
	}
	return nil
}

// Large objects feed the packer directly. Their bodies are never staged on disk.
type objectReader struct {
	c    *Client
	name string
	info Info
	off  int64
}

func (r *objectReader) Read(buf []byte) (int, error) {
	if r.off == r.info.Size {
		return 0, io.EOF
	}
	n := min(int64(len(buf)), block, r.info.Size-r.off)
	if e := r.c.readBlockInto(r.name, r.info, r.off, buf[:n], nil); e != nil {
		return 0, e
	}
	r.off += n
	return int(n), nil
}

type buildItem struct {
	seq, key []byte
	in       dsInput
	data     []byte
}

// Only the ring's in-flight slots own buffers. Commit in layout order.
func (b *dsBuild) orderedInputs(commit func(buildItem) error) error {
	var batch []buildItem
	flush := func() error {
		e := pump(b.c, len(batch), func(i int, v *buildItem) error { *v = batch[i]; return nil },
			func(c *Client, _ int, v *buildItem) error {
				f := v.in.File
				if f.Bytes > block {
					info, e := c.stat(path.Join(b.remote, f.Path))
					if e != nil {
						return e
					}
					if info.Size != f.Bytes || info.ETag != v.in.OBS.ETag || info.Modified != v.in.OBS.Modified {
						return fail("large source changed")
					}
					v.in.File.Mtime = info.fileTime()
					return nil
				}
				name := path.Join(b.remote, f.Path)
				var receipt = checksumReceipt{listed: true}
				defer func() {
					if receipt.mtime != "" {
						v.in.File.Mtime = receipt.mtime
					}
				}()
				v.data = make([]byte, f.Bytes)
				if f.Bytes == 0 {
					return c.readIdentifiedRange(name, *v.in.OBS, 0, -1, io.Discard, &receipt)
				}
				return c.readBlockInto(name, *v.in.OBS, 0, v.data, &receipt)
			}, func(_ int, v *buildItem) error { return commit(*v) })
		batch = nil
		return e
	}
	e := scanBolt(b.db, dsSort, func(seq, key []byte) error {
		v := buildItem{seq: seq, key: key}
		if e := b.input(key, &v.in); e != nil {
			return e
		}
		if b.remote == "" {
			return commit(v)
		}
		batch = append(batch, v)
		if len(batch) == 256 {
			return flush()
		}
		return nil
	})
	if e != nil {
		return e
	}
	return flush()
}
