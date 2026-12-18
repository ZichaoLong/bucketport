package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
)

func (r *dsMemberReader) ReadAt(buf []byte, off int64) (int, error) { return r.d.readAt(r.f, buf, off) }
func (p *syncPlan) bundleTransfer(d *dsRead, rel string, f dsFile, o options, exists bool) (any, error) {
	move := p.op == "mv"
	if move && (rel != "" || d.m.Revision != 0) {
		return nil, fail("bundle 成员只读，多版本包请用 cp -r 复制当前版本，核对后单独清理旧包")
	}
	if p.to.c == nil {
		o.b["recursive"] = f.Dir
		o.b["move-out"] = move
		return d.restoreWith(rel, p.to.root, f, o, p)
	}
	dst := p.to.c
	if f.Dir && p.journal != nil && !exists {
		p.journal.started = true
	}
	if f.Dir && rel == "" {
		if exists {
			pg, e := dst.readPage(p.to.root, "", 2)
			if e != nil {
				return nil, e
			}
			if pg.MarkerObject || len(pg.Entries) != 1 || pg.Entries[0].Key != datasetObjects || !pg.Entries[0].Dir {
				return nil, fail("整包复制需要新目标，替换请用 bundle replace")
			}
		}
		if len(d.m.Parents) > 0 {
			if dst != d.client {
				return nil, fail("多代 bundle 请先用 bundle repack 在原空间创建独立副本")
			}
			if !o.b["json"] {
				fmt.Fprintln(os.Stderr, "多代 bundle 将通过客户机重新打包完整数据，预计读取", readableSize(d.m.Bytes))
			}
			o.v["build-kind"] = "repack"
			return dst.buildDataset(d.root, p.to.root, o, true)
		}
		if p.dry {
			return map[string]any{"dry_run": true, "bundle": true, "destination": p.to.root, "bytes": d.m.Bytes, "files": d.m.Files, "remove_source": move}, nil
		}
		o.v["build-kind"] = "clone-" + d.m.id()
		v, e := dst.cloneBundle(d, p.to.root, o)
		if e == nil && move {
			_, e = d.removeMovedBundle()
		}
		return v, e
	}
	d.cache = newDatasetCache(128 << 20)
	label := "导出文件"
	if p.dry {
		label = "预演导出"
	}
	p.owner.progress.phase(label, "文件", 0)
	write := func(v dsFile) error {
		name := p.to.root
		if f.Dir {
			name = p.to.name(datasetRelative(rel, v.Path))
		}
		if e := dst.writable(name); e != nil {
			return e
		}
		old, present, e := (syncEnd{dst, name}).item("")
		if e != nil {
			return e
		}
		if present && old.Dir != v.Dir {
			return fail("类型冲突 %q", name)
		}
		if v.Dir {
			if !present && !p.dry {
				_, e = dst.directoryCommand("mkdir", name)
			}
			return e
		}
		p.result.Scanned++
		p.owner.progress.found(v.Bytes)
		if present && p.journal != nil && p.journal.resuming && verified(old, v.Hash, v.Bytes) {
			p.result.Resumed++
			p.result.Skipped++
			return nil
		}
		if present && !p.overwrite {
			yes, e := p.conflict(name)
			if e != nil {
				return e
			}
			if !yes {
				p.result.Ignored++
				p.result.Skipped++
				return nil
			}
		}
		if !p.dry {
			if e := copyMember(d, v, dst, name, present); e != nil {
				return e
			}
			p.result.Verified++
		}
		if present {
			p.result.Updated++
		} else {
			p.result.Created++
		}
		p.result.Bytes += v.Bytes
		return nil
	}
	var e error
	if f.Dir {
		e = d.subtree(rel, write)
	} else {
		e = write(f)
	}
	return p.result, e
}
func copyMember(d *dsRead, f dsFile, dst *Client, dp string, overwrite bool) error {
	sp := path.Join(d.root, f.Path)
	var e error
	reader := &dsMemberReader{d: d, f: f}

	if f.Bytes <= 2*block {
		buf, err := io.ReadAll(reader)
		if err != nil {
			return err
		}
		if dsHash(buf) != f.Hash {
			return fail("bundle 内容校验失败")
		}
		_, e = dst.send(Request{Op: "put", Path: dp, SHA: f.Hash, MD5: md5String(buf), Overwrite: overwrite}, bytes.NewReader(buf), f.Bytes)
	} else {
		e = dst.uploadMulti(reader, "bundle:"+sp, dp, f.Hash, f.Bytes, overwrite, nil, nil, nil)
	}
	if e != nil {
		return e
	}
	i, e := dst.stat(dp)
	if e != nil {
		return e
	}
	if !verified(i, f.Hash, f.Bytes) {
		return fail("复制后校验失败")
	}
	return nil
}

// Sidecar names bind to the index. Their contents have a separate digest.
func (d *dsRead) objectDigest(key string, info Info) string {
	if path.Base(path.Dir(key)) == "summary" {
		if (key == d.mapKey() || (d.m.Format == legacyDatasetFormat && key == d.summaryKey())) && validDigest(info.SHA, 32) {
			return info.SHA
		}
		return ""
	}
	if path.Base(key) == info.SHA && validDigest(info.SHA, 32) {
		return info.SHA
	}
	return ""
}

// Copy only the pinned generation, with the destination descriptor published
// last. Cloud-side copies must preserve each referenced object identity.
func (c *Client) cloneBundle(d *dsRead, target string, o options) (any, error) {
	if len(d.m.Parents) > 0 {
		return nil, fail("该 bundle 跨多代分片，请用 bundle repack obs:%s obs:%s 创建独立副本", d.root, target)
	}
	j, finish, err := c.beginBuild(target, "obs:"+d.root, o)
	defer finish(false)
	if err != nil {
		return nil, err
	}
	probe := hexID()
	if err = c.probeCreateOnly(path.Join(target, datasetObjects, "generations", j.ID, datasetObjects, "probes", probe), probe); err != nil {
		return nil, err
	}
	m := d.m
	m.Generation = j.ID
	m.Revision = j.Revision
	from, to := d.m.storage(d.root), m.storage(target)
	c.progress.phase("云内复制 bundle", "对象", 0)
	for _, kind := range []string{"shards", "pages", "samples", "summary"} {
		dir := path.Join(from, datasetObjects, kind)
		err = d.client.walkEntries(dir, func(k string, i Info) error {
			hash := path.Base(k)
			if i.Dir || !validDigest(hash, 32) || path.Dir(k) != dir {
				return fail("invalid bundle object")
			}
			dst := dsBlobPath(to, kind, hash)
			origin, err := d.client.stat(k)
			if err != nil {
				return err
			}
			digest := d.objectDigest(k, origin)
			if digest == "" {
				return fail("源分片身份变化")
			}
			copy, err := c.stat(dst)
			if isCode(err, "not_found") {
				if err = nativeCopy(d.client, k, c, dst, origin, false); err != nil {
					return err
				}
				copy, err = c.stat(dst)
			}
			if err != nil {
				return err
			}
			if !verified(copy, digest, origin.Size) || copy.ETag != origin.ETag || objectVersion(copy.Version) != objectVersion(origin.Version) {
				return fail("目标云端对象身份已改变，请使用 bundle repack 重建索引")
			}
			c.progress.found(origin.Size)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	pinned := dsRead{root: target, m: m, client: c, pages: newPageCache(32 << 20)}
	if _, err = pinned.verify(false); err != nil {
		return nil, err
	}
	body, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	c.progress.phase("发布 bundle", "", 0)
	if _, err = c.dsPut(publicationKey(target, m.Revision), body); err != nil {
		return nil, err
	}
	return datasetReport(target, m), finish(true)
}

// Move only the active generation. Never remove unrelated objects that share
// its prefix, such as a staged replacement. Stop if publication has changed.
func (d *dsRead) removeMovedBundle() (any, error) {
	c := d.client
	c.progress.phase("清理源 bundle", "", 0)
	marker := publicationKey(d.root, 0)
	expected, err := c.stat(marker)
	if err != nil {
		return nil, err
	}
	current, err := latestPublication(c, d.root)
	if err != nil {
		return nil, err
	}
	if current.id() != d.m.id() || current.Revision != 0 {
		return nil, fail("源版本已变化，保留源")
	}
	base := path.Join(d.m.storage(d.root), datasetObjects)
	keys, err := c.walk(d.root)
	if err != nil {
		return nil, err
	}
	sidecars := map[string]Info{}
	for _, k := range keys {
		if k == marker {
			continue
		}
		dir := path.Dir(k)
		if path.Base(dir) == "summary" {
			i, err := c.stat(k)
			if err != nil {
				return nil, err
			}
			if d.objectDigest(k, i) == "" {
				return nil, fail("源有额外元数据，保留源")
			}
			sidecars[k] = i
		}
		kind := path.Base(dir)
		if path.Dir(dir) != base || (kind != "shards" && kind != "samples" && kind != "pages" && kind != "summary") || !validDigest(path.Base(k), 32) {
			return nil, fail("源目录中有额外对象或其他版本，保留源")
		}
	}
	if _, err = c.s.Call(Request{Op: "delete", Path: marker, Expected: &expected}); err != nil {
		return nil, err
	}
	clear(c.pages)
	for _, k := range keys {
		if k == marker {
			continue
		}
		i, err := c.stat(k)
		if err != nil {
			return nil, err
		}
		if old, ok := sidecars[k]; d.objectDigest(k, i) == "" || ok && old.SHA != i.SHA {
			return nil, fail("源对象已改变，停止清理")
		}
		if _, err = c.s.Call(Request{Op: "delete", Path: k, Expected: &i}); err != nil {
			return nil, err
		}
	}
	return len(keys), nil
}
