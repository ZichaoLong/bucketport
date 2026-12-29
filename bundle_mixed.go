package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"strings"
)

func (p *syncPlan) nested(rel string, missing bool) (bool, error) {
	if p.from.c == nil || p.from.c.virtual != nil {
		return false, nil
	}
	d, e := openDataset(p.from.c, p.from.name(rel), nil, newPageCache(32<<20))
	if isCode(e, "not_found") {
		return false, nil
	}
	if e != nil {
		return true, e
	}
	if p.record != nil {
		return true, fail("--record 仅适用于普通文件，目录中含 bundle %q", rel)
	}
	if p.op == "mv" && d.m.Format != portableFormat {
		return true, fail("旧格式请先 repack，保留源目录")
	}
	p.embedded[rel] = d.m.id()
	q := &syncPlan{excludeBase: rel, owner: p.owner, op: p.op, from: syncEnd{d.client, d.root}, to: syncEnd{p.to.c, p.to.name(rel)}, opts: p.opts, checksum: p.checksum, ignore: p.ignore, sizeOnly: p.sizeOnly, interactive: p.interactive, overwrite: p.overwrite, dry: p.dry, relay: p.relay, mirror: p.mirror, embedded: map[string]string{}}
	if q.op == "mv" {
		q.op = "cp"
	}
	o := p.opts
	o.v = maps.Clone(o.v)
	o.b = maps.Clone(o.b)
	if o.v == nil {
		o.v = map[string]string{}
	}
	if o.b == nil {
		o.b = map[string]bool{}
	}
	if p.journal != nil {
		p.journal.started = true
		if p.journal.resuming && p.to.c != nil && !missing && !o.b["expand"] {
			current, err := latestPublication(p.to.c, q.to.root)
			if err == nil && imagePlan(current) == imagePlan(d.m) {
				p.result.Resumed += d.m.Files
				return true, p.saveNested(rel, d)
			}
		}
	}
	if p.op == "sync" && (q.to.c == nil || o.b["expand"]) {
		q.from.c = memberClient(d)
		if q.to.c != nil {
			if err := q.to.c.writable(q.to.root); err != nil {
				return true, err
			}
		}
		if q.mirror {
			if err := q.checkRoots(true); err != nil {
				return true, err
			}
		}
		if e = q.directory("", missing); e == nil && q.mirror && q.result.Failed == 0 && q.result.Conflicts == 0 {
			e = q.prune()
		}
		if e == nil && q.result.Failed+q.result.Conflicts > 0 {
			e = fail("bundle 同步未完成 %q", rel)
		}
		p.result.Bytes += q.result.Bytes
		p.result.Created += q.result.Created
		p.result.Updated += q.result.Updated
		p.result.Skipped += q.result.Skipped
		p.result.Unchanged += q.result.Unchanged
	} else {
		v, err := q.bundleTransfer(d, "", dsFile{Dir: true}, o, !missing)
		if err != nil {
			return true, err
		}
		if q.result.Ignored > 0 {
			return true, fail("bundle 未完整复制，保留源")
		}
		n := d.m.Bytes
		if r, ok := v.(map[string]any); ok {
			if x, ok := r["transferred_bytes"].(int64); ok {
				n = x
			}
			if r["unchanged"] == true {
				p.result.Unchanged += d.m.Files
				p.result.Skipped += d.m.Files
			} else {
				p.result.Created += d.m.Files
			}
		} else {
			p.result.Created += d.m.Files
		}
		p.result.Bytes += n
	}
	if e != nil {
		return true, e
	}
	p.result.Scanned += d.m.Files
	if p.dry {
		return true, nil
	}
	p.result.Verified += d.m.Files
	return true, p.saveNested(rel, d)
}
func (p *syncPlan) saveNested(rel string, d *dsRead) error {
	if p.op != "mv" || p.journal == nil {
		return nil
	}
	return p.journal.save(filePair{Relative: rel, Action: "bundle", SHA: imagePlan(d.m), Source: fileProof{Info: Info{Bundle: d.m.id()}}})
}
func (p *syncPlan) checkNested(pair filePair, resume, remove bool) error {
	k := pair.Relative
	d, e := openDataset(p.from.c, p.from.name(k), nil, newPageCache(32<<20))
	if resume && isCode(e, "not_found") {
		return nil
	}
	if e != nil {
		return e
	}
	if d.m.id() != pair.Source.Info.Bundle || imagePlan(d.m) != pair.SHA {
		return fail("源 bundle 已改变")
	}
	if p.to.c != nil {
		target, e := openDataset(p.to.c, p.to.name(k), nil, newPageCache(32<<20))
		if e != nil {
			return e
		}
		if imagePlan(target.m) != pair.SHA {
			return fail("目标 bundle 已改变")
		}
		if _, e = target.verify(false); e != nil {
			return e
		}
	} else {
		if e = d.walk("", "", func(f dsFile) error {
			rel := path.Join(k, f.Path)
			if f.Dir {
				i, ok, e := p.to.item(rel)
				if e != nil || !ok || !i.Dir {
					return fail("本地目录缺失 %q", rel)
				}
				return nil
			}
			dir, leaf, e := p.to.parent(rel, false)
			if e != nil {
				return e
			}
			defer dir.Close()
			ok, e := localMatchesAt(dir, leaf, Info{SHA: f.Hash, Size: f.Bytes})
			if e != nil {
				return e
			}
			if !ok {
				return fail("本地副本已变化 %q", rel)
			}
			return nil
		}); e != nil {
			return e
		}
	}
	if remove {
		_, e = d.removeMovedBundle()
	}
	return e
}

// A flat LIST locates nested bundles without opening every ordinary directory.
// The individual bundle descriptors are pinned only after the scan.
func (c *Client) nestedBundles(root string) (map[string]*dsRead, error) {
	result := map[string]*dsRead{}
	cache := newDatasetCache(128 << 20)
	cursor := ""
	for {
		a, e := c.s.Call(Request{Op: "pack-list", Path: root, Marker: cursor, Limit: 1000})
		if e != nil {
			return nil, e
		}
		if a.Page == nil {
			return nil, fail("missing directory listing")
		}
		for _, item := range a.Page.Entries {
			if strings.HasSuffix(item.Key, "/"+datasetMarker) {
				k := path.Dir(item.Key)
				if !safeRelative(k) || hiddenDatasetPath(k) {
					return nil, fail("invalid nested bundle")
				}
				d, e := openDataset(c, path.Join(root, k), nil, newPageCache(8<<20))
				if e != nil {
					return nil, e
				}
				d.cache, d.reorder = cache, true
				result[k] = d
			}
		}
		if a.Page.Next == "" {
			break
		}
		if cursor == a.Page.Next {
			return nil, fail("repeated listing")
		}
		cursor = a.Page.Next
	}
	return result, nil
}
func (c *Client) mixedRemoval(root string, all map[string]*dsRead, dry bool) (any, error) {
	r := removalPlan{Dry: dry, Recursive: true, Target: "obs:" + root}
	var walk func(string) error
	walk = func(rel string) error {
		dir := path.Join(root, rel)
		cursor := ""
		for {
			p, e := c.readPage(dir, cursor, 1000)
			if e != nil {
				return e
			}
			for _, i := range p.Entries {
				if !ordinaryName(i.Key) {
					return fail("受保护的目录项 %q", i.Key)
				}
				child := path.Join(rel, i.Key)
				if d := all[child]; d != nil {
					if !i.Dir || d.m.Format != portableFormat {
						return fail("目录含旧格式或冲突的 bundle，请单独处理")
					}
					r.Files += d.m.Files
					r.Directories += d.m.Dirs + 1
					r.Bytes += d.m.Bytes
				} else if i.Dir {
					r.Directories++
					if e = walk(child); e != nil {
						return e
					}
				} else {
					if e = c.ordinaryObject(path.Join(root, child)); e != nil {
						return e
					}
					r.Files++
					r.Bytes += i.Size
				}
			}
			if p.Next == "" {
				return nil
			}
			cursor = p.Next
		}
	}
	if err := walk(""); err != nil || dry {
		return r, err
	}
	for _, d := range all {
		if e := d.stillPublished(); e != nil {
			return nil, e
		}
	}
	for _, d := range all {
		if _, e := c.removePublication(d); e != nil {
			return nil, e
		}
	}
	if _, e := c.remove(root, true); e != nil {
		return nil, e
	}
	return removalResult{r.Files}, nil
}

func (j packJob) mixedInventory(build bool, yield func(Info, []byte) error) (packSummary, error) {
	s := packSummary{TarBytes: 1024, Pages: 1}
	h := sha256.New()
	enc := json.NewEncoder(h)
	add := func(i Info) error {
		if err := enc.Encode(i); err != nil {
			return err
		}
		head, e := j.memberHeader(i)
		if e != nil {
			return e
		}
		s.TarBytes += int64(len(head)) + i.Size + packPadding(i.Size)
		if s.TarBytes < 1024 || j.Target != "" && s.TarBytes > maxPackSize {
			return fail("tar size limit")
		}
		if !strings.HasSuffix(i.Key, "/") {
			s.Files++
			s.Bytes += i.Size
			if build {
				j.progress.discover(i.Size)
			}
		}
		if yield != nil {
			return yield(i, head)
		}
		return nil
	}
	var visit func(string) error
	visit = func(rel string) error {
		cursor := ""
		for {
			pg, e := j.readPage(path.Join(j.Source, rel), cursor, 1000)
			if e != nil {
				return e
			}
			if e = j.pinTarEntries(path.Join(j.Source, rel), pg.Entries); e != nil {
				return e
			}
			for _, i := range pg.Entries {
				if !ordinaryName(i.Key) {
					return fail("目录含内部路径 %q", i.Key)
				}
				i.Key = path.Join(rel, i.Key)
				if !i.Dir {
					if e = add(i); e != nil {
						return e
					}
					continue
				}
				key := i.Key
				i.Key += "/"
				i.ETag = dsHash([]byte(i.Key))
				i.Bundle = "directory"
				if e = add(i); e != nil {
					return e
				}
				d := j.tarBundles[key]
				if d == nil {
					if e = visit(key); e != nil {
						return e
					}
					continue
				}
				if e = d.stillPublished(); e != nil {
					return e
				}
				e = d.walk("", "", func(f dsFile) error {
					x := Info{Key: path.Join(key, f.Path), Size: f.Bytes, Mtime: f.Mtime, SHA: f.Hash, ETag: d.m.Root.Hash, Bundle: key}
					if f.Dir {
						x.Key += "/"
					}
					return add(x)
				})
				if e != nil {
					return e
				}
			}
			if pg.Next == "" {
				return nil
			}
			cursor = pg.Next
		}
	}
	e := visit("")
	s.Digest = fmt.Sprintf("%x", h.Sum(nil))
	return s, e
}
