package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

func (c *Client) writable(p string) error {
	if hiddenDatasetPath(p) {
		return fail("bundle 管理路径受保护")
	}
	if _, err := c.s.Call(Request{Op: "allow-write", Path: p}); err != nil {
		return err
	}
	d, _, e := c.findDataset(p)
	if e != nil {
		return e
	}
	if d != nil {
		return bundleReadOnly(d.root)
	}
	return nil
}
func (c *Client) directoryCommand(op, p string) (any, error) {
	if p == "/" || p == "/public" || p == c.h.Home || p == "/home" {
		return nil, fail("请选择具体目录")
	}
	if err := c.writable(p); err != nil {
		return nil, err
	}
	pg, err := c.list(p, "", 2, true)
	if err != nil {
		return nil, err
	}
	if len(pg.Entries) != 0 || pg.Next != "" {
		return nil, fail("目录非空")
	}
	k := p + "/"
	if op == "mkdir" {
		if _, err = c.stat(p); err == nil {
			return nil, fail("同名文件已存在")
		} else if !isCode(err, "not_found") {
			return nil, err
		}
		_, err = c.send(Request{Op: "put", Path: k, MD5: md5String(nil), SHA: dsHash(nil)}, bytes.NewReader(nil), 0)
	} else {
		i, e := c.stat(k)
		if e != nil {
			return nil, e
		}
		if i.Size != 0 {
			return nil, fail("目录标记包含数据，已保留")
		}
		_, err = c.s.Call(Request{Op: "delete", Path: k, Expected: &i})
	}
	clear(c.pages)
	return "obs:" + p, err
}

func (c *Client) ordinaryPage(p string, o options) (Page, error) {
	limit, e := intOpt(o, "limit", 500, 1, 1000)
	if e != nil {
		return Page{}, e
	}
	pg, e := c.list(p, o.v["cursor"], limit, o.b["refresh"])
	if e != nil || p == "/" || p == "/home" {
		return pg, e
	}
	pg.Entries = slices.Clone(pg.Entries)
	pg.Entries = slices.DeleteFunc(pg.Entries, func(i Info) bool { return hiddenDatasetPath(i.Key) || i.Key == packSpace })
	// A bounded set of concurrent metadata reads, with no shard downloads.
	tasks := make(chan *Info, len(pg.Entries))
	for i := range pg.Entries {
		v := &pg.Entries[i]
		if v.Dir {
			tasks <- v
		}
	}
	close(tasks)
	var wg sync.WaitGroup
	var first error
	var once sync.Once
	for range min(8, len(tasks)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for v := range tasks {
				full := path.Join(p, v.Key)
				m, e := latestPublication(c, full)
				if isCode(e, "not_found") {
					continue
				}
				if e != nil {
					once.Do(func() { first = e })
					continue
				}
				v.Bundle = full
				v.Size = m.Bytes
			}
		}()
	}
	wg.Wait()
	if first != nil {
		return Page{}, first
	}
	if len(pg.Entries) == 0 && pg.Next == "" && o.v["cursor"] == "" && !pg.MarkerObject && p != "/public" && p != c.h.Home {
		if i, err := c.stat(p); err == nil {
			i.Key = path.Base(p)
			pg.Entries = []Info{i}
		}
	}
	return pg, nil
}

// A short command over SSH can otherwise pay a network round trip for
// each path component before it even asks about the object. Only speculate
// on metadata. Resolve the closest enclosing bundle first, just as on the
// sequential path. Never retain negative results between commands.
func (c *Client) readLocation(p string) (*dsRead, string, Info, error) {
	var file Info
	var objectErr error
	cur := p
	for first := true; ; first = false {
		var group sync.WaitGroup
		if first {
			group.Go(func() { file, objectErr = c.stat(p) })
		}
		var roots [3]string
		var errs [3]error
		for j := range roots {
			if cur == "/" || cur == "/home" || cur == "/public" || cur == c.h.Home {
				break
			}
			roots[j] = cur
			cur = path.Dir(cur)
			group.Go(func() { _, errs[j] = c.stat(publicationKey(roots[j], 0)) })
		}
		group.Wait()
		for j, root := range roots {
			if root == "" {
				return nil, "", file, objectErr
			}
			if errs[j] == nil {
				d, e := openDataset(c, root, nil, newPageCache(32<<20))
				if e != nil {
					return nil, "", Info{}, e
				}
				return d, datasetRelative(root, p), Info{}, nil
			}
			if !isCode(errs[j], "not_found") && !isCode(errs[j], "path") {
				return nil, "", Info{}, errs[j]
			}
		}
	}
}

func (c *Client) files(a []string, o options) (any, bool, error) {
	op := a[0]
	if op == "view" {
		if len(a) != 2 || a[1] != "files" && a[1] != "shards" || c.bundleRoot == "" {
			return nil, true, fail("请先 cd 进入 bundle，再执行 view files 或 view shards")
		}
		c.cwd = c.bundleRoot
		c.shardView = a[1] == "shards"
		return "obs:" + c.cwd, true, nil
	}
	if op == "cp" || op == "mv" {
		if len(a) != 3 {
			return nil, true, fail("use %s SOURCE TARGET", op)
		}
		return c.transferOBS(a, o)
	}
	p := c.cwd
	index := 1
	if op == "put" || op == "abort-put" {
		index = 2
	}
	if op == "cd" && len(a) == 1 {
		p = c.h.Home
	}
	if len(a) > index {
		var e error
		p, e = c.path(a[index])
		if e != nil {
			return nil, true, e
		}
	}
	if op == "mkdir" || op == "rmdir" {
		if len(a) != 2 {
			return nil, true, fail("use %s obs:DIR", op)
		}
		v, e := c.directoryCommand(op, p)
		return v, true, e
	}
	if op == "abort-put" {
		return nil, false, nil
	}
	if op == "put" && len(a) != 3 {
		return nil, true, fail("use put LOCAL OBS")
	}
	if op == "put" {
		if strings.HasSuffix(a[2], "/") {
			p = path.Join(p, filepath.Base(filepath.Clean(a[1])))
		}
		if e := c.writable(p); e != nil {
			return nil, true, e
		}
		if o.b["dry-run"] {
			st, e := os.Stat(a[1])
			if e != nil {
				return nil, true, e
			}
			var files, n int64
			if st.IsDir() != o.b["recursive"] {
				return nil, true, fail("目录请加 -r")
			}
			e = filepath.WalkDir(a[1], func(_ string, f os.DirEntry, e error) error {
				if e != nil {
					return e
				}
				i, e := f.Info()
				if e == nil && i.Mode().IsRegular() {
					n += i.Size()
					files++
				}
				return e
			})
			return map[string]any{"dry_run": true, "files": files, "bytes": n, "destination": "obs:" + p, "remove_source": o.b["remove-source"]}, true, e
		}
		return nil, false, nil
	}
	if op == "rm" || o.b["move-out"] {
		if _, e := c.s.Call(Request{Op: "allow-write", Path: p}); e != nil {
			return nil, true, e
		}
	}
	if op == "rm" && len(a) != 2 || op == "get" && len(a) != 3 || op == "pack" && len(a) != 3 || len(a) > 2 && op != "get" && op != "pack" {
		return nil, true, fail("use help %s", op)
	}
	if op == "pack" {
		target, e := c.path(a[2])
		if e != nil {
			return nil, true, e
		}
		if e = c.writable(target); e != nil {
			return nil, true, e
		}
	}
	if !slices.Contains([]string{"stat", "cd", "ls", "rm", "du", "cat", "less", "head", "tail", "link", "get", "checksum", "pack"}, op) {
		return nil, false, nil
	}
	if len(a) < 2 && op != "ls" && op != "cd" && op != "du" {
		return nil, true, fail("use help %s", op)
	}
	if op == "link" && (!c.h.DownloadLinks || strings.HasSuffix(a[1], "/")) {
		v, e := c.execute(a, o)
		if !isCode(e, "not_found") {
			return v, true, e
		}
	}
	var d *dsRead
	var rel string
	var one Info
	var e error
	if op == "stat" || op == "get" && !o.b["recursive"] {
		d, rel, one, e = c.readLocation(p)
		if op == "stat" && d == nil {
			if isCode(e, "not_found") || isCode(e, "path") {
				pg, er := c.list(p, "", 1, true)
				if er == nil && (pg.MarkerObject || len(pg.Entries) > 0 || pg.Next != "" || p == c.h.Home || p == "/public") {
					return Info{Dir: true, Key: p}, true, nil
				}
			}
			return one, true, e
		}
	} else {
		d, rel, e = c.findDataset(p)
	}
	if e != nil {
		return nil, true, e
	}
	if op == "cat" || op == "less" || op == "head" || op == "tail" {
		v, e := c.readText(op, p, d, rel, o)
		return v, true, e
	}
	if op == "pack" {
		c.tarSource, c.tarRelative = d, rel
		defer func() { c.tarSource = nil; c.tarRelative = "" }()
		v, e := c.execute(a, o)
		return v, true, e
	}
	if d != nil {
		if op == "rm" || o.b["move-out"] {
			if rel != "" {
				return nil, true, bundleReadOnly(d.root)
			}
			if !o.b["recursive"] {
				return nil, true, fail("请使用 -r 操作整个 bundle")
			}
		}
		if op != "rm" {
			v, e := c.bundleFile(d, rel, p, a, o)
			return v, true, e
		}
	}
	if op == "ls" {
		v, e := c.ordinaryPage(p, o)
		return v, true, e
	}
	if op == "cd" {
		v, e := c.execute(a, o)
		if e == nil {
			c.bundleRoot = ""
			c.shardView = false
		}
		return v, true, e
	}
	if op == "rm" {
		if p == "/" || p == "/home" || p == c.h.Home || p == "/public" {
			return nil, true, fail("不能删除空间根目录")
		}
		if o.b["dry-run"] {
			return map[string]any{"dry_run": true, "remove": "obs:" + p, "recursive": o.b["recursive"], "bundle": d != nil}, true, nil
		}
		if d != nil {
			v, e := c.removePublication(d)
			return v, true, e
		}
	}
	if op == "get" {
		v, e := c.downloadOrdinary(p, a[2], o, one)
		return v, true, e
	}
	return nil, false, nil
}

func (c *Client) bundleFile(d *dsRead, rel, p string, a []string, o options) (any, error) {
	if a[0] == "du" {
		depth, err := intOpt(o, "max-depth", 0, 0, 1)
		if err != nil {
			return nil, err
		}
		if r, ok, err := d.fastUsage(rel, p, depth); ok || err != nil {
			return r, err
		}
	}
	f, e := d.lookup(rel)
	if e != nil {
		return nil, e
	}
	switch a[0] {
	case "cd":
		if !f.Dir {
			return nil, fail("需要目录")
		}
		c.cwd = p
		c.bundleRoot = d.root
		c.shardView = false
		return "obs:" + p + " [bundle · 只读]", nil
	case "ls":
		limit, e := intOpt(o, "limit", 500, 1, 1000)
		if e != nil {
			return nil, e
		}
		if o.b["shards"] || c.shardView && p == c.bundleRoot {
			return c.list(path.Join(d.m.storage(d.root), datasetObjects, "shards"), o.v["cursor"], limit, true)
		}
		if !f.Dir {
			return Page{Entries: []Info{{Key: path.Base(rel), Size: f.Bytes, SHA: f.Hash}}}, nil
		}
		return d.ls(rel, o.v["cursor"], limit)
	case "stat":
		if rel == "" {
			return datasetSummary(datasetReport(d.root, d.m)), nil
		}
		return Info{Key: p, Dir: f.Dir, Size: f.Bytes, SHA: f.Hash, Bundle: d.root}, nil
	case "checksum":
		if f.Dir || o.v["etag"] != "" || o.v["version-id"] != "" {
			return nil, fail("bundle 内文件使用逻辑 SHA-256。对象版本请用 object checksum")
		}
		if e := d.copyFile(f, io.Discard); e != nil {
			return nil, e
		}
		return checksumReceipt{Path: p, Bytes: f.Bytes, SHA: f.Hash}, nil
	case "link":
		if f.Dir {
			return nil, fail("bundle 目录不能生成链接。先执行 tar %s obs:export.tar，再执行 link obs:export.tar", quoteWord("obs:"+p))
		}
		return nil, fail("该文件属于 bundle，无法直接生成 OBS 下载链接。可先复制为普通 OBS 文件。\n  cp %s %s\n  link %s", quoteWord("obs:"+p), quoteWord("obs:"+path.Join(c.h.Home, path.Base(p))), quoteWord("obs:"+path.Join(c.h.Home, path.Base(p))))
	case "get":
		return d.restore(rel, a[2], f, o)
	case "du":
		depth, e := intOpt(o, "max-depth", 0, 0, 1)
		if e != nil {
			return nil, e
		}
		r := duReport{Logical: true, duRow: duRow{Path: p}}
		if rel == "" && depth == 0 {
			r.Bytes = d.m.Bytes
			r.Objects = d.m.Files
			return r, nil
		}
		groups := map[string]duCount{}
		e = d.walk("", "", func(file dsFile) error {
			if file.Dir || rel != "" && !within(file.Path, rel) {
				return nil
			}
			r.Bytes += file.Bytes
			r.Objects++
			if k, _, ok := strings.Cut(datasetRelative(rel, file.Path), "/"); ok && depth == 1 {
				v := groups[k]
				v.Bytes += file.Bytes
				v.Objects++
				groups[k] = v
			}
			return nil
		})
		for k, v := range groups {
			r.Directories = append(r.Directories, duRow{path.Join(p, k), v})
		}
		r.sort()
		return r, e
	}
	return nil, fmt.Errorf("unsupported bundle operation %q", a[0])
}

// A regular leaf may otherwise mask a bundle with exactly the same name.
func (c *Client) checkLeaf(p string) error {
	_, err := c.stat(path.Join(p, datasetMarker))
	if isCode(err, "not_found") {
		return nil
	}
	if err != nil {
		return err
	}
	return bundleReadOnly(p)
}
