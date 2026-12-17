package main

import (
	"bytes"
	"encoding/json"
	"io"
	"path"
	"strings"
)

func (r *dsMemberReader) ReadAt(buf []byte, off int64) (int, error) { return r.d.readAt(r.f, buf, off) }
func (c *Client) transferOBS(a []string, o options) (any, bool, error) {
	src, sp, closeSrc, e := c.endpoint(a[1])
	if e != nil {
		return nil, true, e
	}
	defer closeSrc()
	dst, dp, closeDst, e := c.endpoint(a[2])
	if e != nil {
		return nil, true, e
	}
	defer closeDst()
	move := a[0] == "mv"
	if move {
		if sp == src.h.Home || sp == "/public" || sp == "/home" || sp == "/" {
			return nil, true, fail("不能移动空间根目录")
		}
		if _, e = src.s.Call(Request{Op: "allow-write", Path: sp}); e != nil {
			return nil, true, e
		}
	}
	if strings.HasSuffix(a[2], "/") {
		dp = path.Join(dp, path.Base(sp))
	}
	if e = dst.writable(dp); e != nil {
		return nil, true, e
	}
	d, rel, e := src.findDataset(sp)
	if e != nil {
		return nil, true, e
	}
	if d != nil && move && rel != "" {
		return nil, true, bundleReadOnly(d.root)
	}
	if o.b["dry-run"] {
		return map[string]any{"dry_run": true, "source": sp, "target": dp, "remove_source": move, "bundle": d != nil}, true, nil
	}
	if d == nil {
		return nil, false, nil
	}
	f, e := d.lookup(rel)
	if e != nil {
		return nil, true, e
	}
	if f.Dir {
		if rel != "" {
			return nil, true, fail("复制整个 bundle 请指定其根目录，取回子目录请用 get -r")
		}
		if !o.b["recursive"] {
			return nil, true, fail("整个 bundle 请加 -r")
		}
		if src.h.Realm == dst.h.Realm && (within(sp, dp) || within(dp, sp)) {
			return nil, true, fail("源和目标不能重叠")
		}
		if move && d.m.Revision != 0 {
			return nil, true, fail("源有多个版本，先 cp -r 复制当前版本，检查后再删除")
		}
		v, e := dst.cloneBundle(d, dp, o)
		if e == nil && move {
			current, err := latestPublication(src, sp)
			if err != nil {
				return nil, true, err
			}
			if current.id() != d.m.id() {
				return nil, true, fail("源版本已变化，保留源")
			}
			_, e = d.removeMovedBundle()
		}
		clear(c.pages)
		return v, true, e
	}
	if o.b["recursive"] {
		return nil, true, fail("单个文件不需要 -r")
	}
	reader := &dsMemberReader{d: d, f: f}
	d.cache = newDatasetCache(128 << 20)
	if f.Bytes <= 2*block {
		buf, err := io.ReadAll(reader)
		if err != nil {
			return nil, true, err
		}
		if dsHash(buf) != f.Hash {
			return nil, true, fail("bundle 内容校验失败")
		}
		_, e = dst.send(Request{Op: "put", Path: dp, SHA: f.Hash, MD5: md5String(buf), Overwrite: o.b["overwrite"]}, bytes.NewReader(buf), f.Bytes)
	} else {
		e = dst.uploadMulti(reader, "bundle:"+sp, dp, f.Hash, f.Bytes, o.b["overwrite"], nil, nil)
	}
	if e != nil {
		return nil, true, e
	}
	i, e := dst.stat(dp)
	if e != nil {
		return nil, true, e
	}
	if !verified(i, f.Hash, f.Bytes) {
		return nil, true, fail("复制后校验失败")
	}
	clear(c.pages)
	return receipt{Path: dp, Size: f.Bytes, SHA: f.Hash, Route: "bundle-to-obs"}, true, nil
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
	if _, err = c.dsPut(publicationKey(target, m.Revision), body); err != nil {
		return nil, err
	}
	return datasetReport(target, m), finish(true)
}

// Move only the active generation. Never remove unrelated objects that share
// its prefix, such as a staged replacement. Stop if publication has changed.
func (d *dsRead) removeMovedBundle() (any, error) {
	c := d.client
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
