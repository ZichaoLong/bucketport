package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"
	"sync/atomic"
)

type imagePart struct {
	Kind  string
	Hash  string
	Bytes int64
}

func (b imagePart) key(storage string) string { return dsBlobPath(storage, b.Kind, b.Hash) }
func (b imagePart) valid() bool {
	return (b.Kind == "pages" || b.Kind == "samples" || b.Kind == "shards") && validDigest(b.Hash, 32) && b.Bytes > 0 && b.Bytes <= 512<<20
}

// Follow references from a pinned root. Never LIST old versions or include
// stale objects, pending writes, sidecars or a site-specific physical path.
func (d *dsRead) imageParts() ([]imagePart, error) {
	if d.m.Format != portableFormat {
		return nil, fail("旧格式请先用 bundle repack 制作可迁移副本")
	}
	blobs := map[string]imagePart{}
	add := func(kind string, o dsObject) error {
		v := imagePart{kind, o.Hash, o.Bytes}
		k := kind + o.Hash
		if !v.valid() || o != o.portable() {
			return fail("invalid portable object")
		}
		if earlier, ok := blobs[k]; ok && earlier != v {
			return fail("ambiguous object size")
		}
		blobs[k] = v
		return nil
	}
	var page func(dsObject, int) error
	page = func(o dsObject, n int) error {
		if n > 96 {
			return fail("index depth limit")
		}
		if _, ok := blobs["pages"+o.Hash]; ok {
			return nil
		}
		if err := add("pages", o); err != nil {
			return err
		}
		p, err := d.page(o)
		if err != nil {
			return err
		}
		for _, e := range p.Children {
			if err = page(e.Object, n+1); err != nil {
				return err
			}
		}
		for _, f := range p.Rows {
			for _, x := range f.Extents {
				if err = add("shards", x.Object); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := page(d.m.Root, 0); err != nil {
		return nil, err
	}
	if err := page(*d.m.Statistics, 0); err != nil {
		return nil, err
	}
	for _, o := range d.m.SamplePages {
		if err := add("samples", o); err != nil {
			return nil, err
		}
	}
	var parts []imagePart
	for _, k := range slices.Sorted(maps.Keys(blobs)) {
		parts = append(parts, blobs[k])
	}
	return parts, nil
}

func (d *dsRead) stillPublished() error {
	now, e := latestPublication(d.client, d.root)
	if e != nil {
		return e
	}
	if now.id() != d.m.id() || now.Root != d.m.Root || now.Instance != d.m.Instance {
		return fault("conflict", "源 bundle 在传输期间已更改")
	}
	return nil
}

func (d *dsRead) checkSubset(old *dsRead, del bool) error {
	if old.m.Format != portableFormat {
		return fail("旧格式请先迁移到新路径")
	}
	if del && d.m.Files+d.m.Dirs == 0 && old.m.Files+old.m.Dirs > 0 {
		return fail("源 bundle 为空，拒绝清空目标")
	}
	if old.m.Version == d.m.Version {
		return nil
	}
	return old.walk("", "", func(f dsFile) error {
		x, e := d.lookup(f.Path)
		if isCode(e, "not_found") {
			if del {
				return nil
			}
			return fault("conflict", fmt.Sprintf("目标 bundle 有独有项 %q，确认删除后加 --delete", f.Path))
		}
		if e != nil {
			return e
		}
		if f.Dir != x.Dir {
			return fault("conflict", "文件和目录类型冲突 "+f.Path)
		}
		return nil
	})
}

func (c *Client) publishImage(root string, m dsManifest) error {
	pinned := dsRead{root: root, m: m, client: c, pages: newPageCache(32 << 20)}
	if _, err := pinned.verify(false); err != nil {
		return err
	}
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	c.progress.phase("发布 bundle", "", 0)
	if _, err = c.dsPut(publicationKey(root, m.Revision), body); err == nil {
		clear(c.pages)
	}
	return err
}
func (p *syncPlan) mirrorImage(d *dsRead, o options, exists bool) (any, error) {
	c, target := p.to.c, p.to.root
	var old *dsRead
	var err error
	if exists {
		old, err = openDataset(c, target, nil, newPageCache(32<<20))
		if isCode(err, "not_found") {
			pg, e := c.readPage(target, "", 2)
			if e != nil {
				return nil, e
			}
			if pg.MarkerObject || len(pg.Entries) != 1 || pg.Entries[0].Key != datasetObjects || !pg.Entries[0].Dir {
				return nil, fault("conflict", "目标是普通目录，请用新路径或 --expand")
			}
		} else if err != nil {
			return nil, err
		}
	}
	if old != nil {
		if p.op != "sync" {
			return nil, fault("exists", "目标 bundle 已存在，不能合并或覆盖")
		}
		if err = d.checkSubset(old, p.mirror); err != nil {
			return nil, err
		}
		if d.m.Root == old.m.Root && d.m.layoutDigest() == old.m.layoutDigest() {
			if p.checksum {
				if _, err = d.verify(true); err != nil {
					return nil, err
				}
				if _, err = old.verify(true); err != nil {
					return nil, err
				}
			}
			r := datasetReport(target, old.m)
			r["unchanged"] = true
			r["transferred_bytes"] = int64(0)
			return r, nil
		}
	}
	if p.op == "mv" && d.m.Format == portableFormat && d.client.h.Registry && c.h.Registry && d.client.h.Station == c.h.Station && d.client.h.Realm == c.h.Realm && !exists {
		if !p.dry {
			_, err = d.client.s.Call(Request{Op: "bundle-move", Path: d.root, To: target, ID: d.m.Instance, SHA: d.m.Root.Hash})
			if err != nil {
				return nil, err
			}
			clear(d.client.pages)
			clear(c.pages)
		}
		v := datasetReport(target, d.m)
		v["dry_run"] = p.dry
		v["route"] = "metadata"
		v["transferred_bytes"] = int64(0)
		return v, nil
	}
	if d.m.Format != portableFormat {
		return nil, fail("旧格式请先用 bundle repack，或 cp -r --expand 展开")
	}
	c.progress.phase("读取源索引", "", 0)
	parts, err := d.imageParts()
	if err != nil {
		return nil, err
	}
	m := d.m
	var finish func(bool) error
	var j buildJournal
	if old != nil {
		m.Instance = old.m.Instance
	}
	if !p.dry {
		o.v["build-kind"] = "copy-" + d.m.id()
		o.b["overwrite"] = old != nil
		j, finish, err = c.beginBuild(target, "obs:"+d.root, o)
		defer finish(false)
		if err != nil {
			return nil, err
		}
		if old == nil && j.Revision != 0 || old != nil && (old.m.Revision+1 != j.Revision || old.m.Instance != j.Instance) {
			return nil, fail("目标已变化")
		}
		m.Generation = j.ID
		m.Revision = j.Revision
		m.Instance = j.Instance
		probe := hexID()
		if err = c.probeCreateOnly(path.Join(target, datasetObjects, "probes", probe), probe); err != nil {
			return nil, err
		}
	}
	var sent, reused atomic.Int64
	from, to := d.m.storage(d.root), m.storage(target)
	c.progress.phase("复制 bundle", "对象", int64(len(parts)))
	pool := *c
	if p.relay {
		pool.jobs = min(max(1, c.jobs), 3)
	}
	err = parallelParts(&pool, len(parts), func(worker *Client, index int) error {
		part := parts[index]
		c.progress.advance(1)
		sp, dp := part.key(from), part.key(to)
		if old != nil || !p.dry {
			dest, e := worker.stat(dp)
			if e == nil {
				if !verified(dest, part.Hash, part.Bytes) {
					return fail("目标对象内容不符")
				}
				reused.Add(part.Bytes)
				return nil
			}
			if !isCode(e, "not_found") {
				return e
			}
		}
		sent.Add(part.Bytes)
		if p.dry {
			return nil
		}
		origin, e := d.client.stat(sp)
		if e != nil {
			return e
		}
		if !verified(origin, part.Hash, part.Bytes) {
			return fail("源对象内容不符")
		}
		if e = p.transferObject(d.client, sp, worker, dp, origin, false); e != nil {
			return e
		}
		t, e := worker.stat(dp)
		if e != nil {
			return e
		}
		if !verified(t, part.Hash, part.Bytes) {
			return fail("复制结果不符")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !p.dry {
		if err = d.stillPublished(); err != nil {
			return nil, err
		}
		if old != nil {
			if err = old.stillPublished(); err != nil {
				return nil, err
			}
		}
		if p.checksum {
			v := dsRead{root: target, client: c, m: m, pages: newPageCache(32 << 20)}
			if _, err = v.verify(true); err != nil {
				return nil, err
			}
		}
		if err = c.publishImage(target, m); err != nil {
			return nil, err
		}
		if err = finish(true); err != nil {
			return nil, err
		}
		if p.op == "mv" {
			if _, err = d.removeMovedBundle(); err != nil {
				return nil, err
			}
		}
	}
	r := datasetReport(target, m)
	r["transferred_bytes"] = sent.Load()
	r["reused_bytes"] = reused.Load()
	r["dry_run"] = p.dry
	r["route"] = p.routeName()
	return r, nil
}

func (p *syncPlan) routeName() string {
	if p.relay {
		return "client-relay"
	}
	return "cloud-copy"
}
func (p *syncPlan) checkRoute(a, b placement) error {
	if a.Region == b.Region && (sameControl(p.from.c, p.to.c) || !p.opts.b["allow-relay"] && !p.from.c.h.Site && !p.to.c.h.Site) {
		return nil
	}
	p.relay = true
	if p.dry || p.opts.b["allow-relay"] {
		return nil
	}
	if p.interactive {
		s, err := p.owner.ask(fmt.Sprintf("将经本设备下载再上传 %s → %s，不保存完整副本。继续 [y/N] ", a.Region, b.Region))
		if err != nil {
			return err
		}
		if strings.EqualFold(s, "y") {
			return nil
		}
	}
	return fault("route", "跨入口传输需要本设备中转，先用 --dry-run 检查，再加 --allow-relay")
}

type relayReader struct {
	c   *Client
	key string
	i   Info
}

func (r relayReader) ReadAt(b []byte, off int64) (int, error) {
	if off < 0 || off >= r.i.Size {
		return 0, io.EOF
	}
	n := min(int64(len(b)), r.i.Size-off)
	for k := int64(0); k < n; {
		end := min(k+block, n)
		if err := r.c.readBlockInto(r.key, r.i, off+k, b[k:end], nil); err != nil {
			return int(k), err
		}
		k = end
	}
	if int64(len(b)) != n {
		return int(n), io.EOF
	}
	return int(n), nil
}
func (p *syncPlan) transferObject(src *Client, sp string, dst *Client, dp string, i Info, overwrite bool) error {
	if !p.relay {
		return nativeCopy(src, sp, dst, dp, i, overwrite)
	}
	r := relayReader{src, sp, i}
	if i.Size <= block {
		buf := make([]byte, i.Size)
		if _, err := io.ReadFull(io.NewSectionReader(r, 0, i.Size), buf); err != nil {
			return err
		}
		hash := dsHash(buf)
		if i.SHA != "" && i.SHA != hash {
			return fail("源文件校验失败")
		}
		_, err := dst.send(Request{Op: "put", Path: dp, SHA: hash, MD5: md5String(buf), Mtime: i.fileTime(), Overwrite: overwrite}, bytes.NewReader(buf), i.Size)
		return err
	}
	if i.SHA == "" {
		sha, err := (syncEnd{src, sp}).readProof("", fileProof{Info: i})
		if err != nil {
			return err
		}
		i.SHA = sha
	}
	return dst.uploadMulti(r, "relay:"+digestID(src.h.Realm, sp, i.ETag, i.Version), dp, i.SHA, i.Size, overwrite, nil, nil, nil)
}
