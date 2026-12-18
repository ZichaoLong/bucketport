package main

import (
	"bytes"
	"io"
	"path"
)

func (r *dsMemberReader) ReadAt(buf []byte, off int64) (int, error) { return r.d.readAt(r.f, buf, off) }
func (p *syncPlan) bundleTransfer(d *dsRead, rel string, f dsFile, o options, exists bool) (any, error) {
	move := p.op == "mv"
	if move && (rel != "" || d.m.Format != portableFormat) {
		return nil, fail("bundle 成员及旧格式只读，请复制到新路径")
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
	if f.Dir && rel == "" && !o.b["expand"] {
		if len(o.excludes) != 0 || p.ignore || p.sizeOnly || o.v["record"] != "" {
			return nil, fail("整包同步保持原样，筛选文件请用 --expand")
		}
		return p.mirrorImage(d, o, exists)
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
		_, e = dst.send(Request{Op: "put", Path: dp, Mtime: f.Mtime, SHA: f.Hash, MD5: md5String(buf), Overwrite: overwrite}, bytes.NewReader(buf), f.Bytes)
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

func (d *dsRead) removeMovedBundle() (any, error) {
	if d.m.Format != portableFormat {
		return nil, fail("旧格式只读，保留源")
	}
	if err := d.stillPublished(); err != nil {
		return nil, err
	}
	return d.client.removePublication(d)
}
