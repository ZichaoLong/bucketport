package main

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

type downloadPlan struct {
	Destination string  `json:"destination"`
	Files       int64   `json:"files"`
	Bytes       int64   `json:"bytes"`
	Disk        uint64  `json:"estimated_disk_bytes"`
	Available   uint64  `json:"available_bytes"`
	Quota       bool    `json:"quota_checked"`
	Inodes      uint64  `json:"estimated_new_inodes"`
	Free        *uint64 `json:"available_inodes,omitempty"`
	unit        uint64
}

func newDownloadPlan(root string) (downloadPlan, error) {
	var plan downloadPlan
	base, ancestor, e := resolveLocalRoot(root)
	if e != nil {
		return plan, e
	}
	plan.Destination = base
	plan.Available, plan.Quota, e = availableBytes(ancestor)
	plan.unit, plan.Free = allocationInfo(ancestor)
	for p := base; p != ancestor; p = filepath.Dir(p) {
		plan.Inodes++
		plan.Disk += plan.unit
	}
	return plan, e
}
func (p *downloadPlan) add(name string, n int64, dir bool) error {
	if !dir {
		p.Files++
		p.Bytes += n
	}
	target := filepath.Join(p.Destination, filepath.FromSlash(name))
	st, e := os.Lstat(target)
	if errors.Is(e, os.ErrNotExist) {
		p.Inodes++
	} else if e != nil {
		return e
	} else if st.IsDir() != dir || !dir && !st.Mode().IsRegular() {
		return fail("目标类型冲突 %s", target)
	} else if dir || st.Size() == n {
		return nil
	}
	if dir {
		p.Disk += p.unit
	} else {
		p.Disk += (uint64(n) + p.unit - 1) / p.unit * p.unit
	}
	return nil
}
func (p downloadPlan) fits() error {
	if p.Disk > p.Available || p.Free != nil && p.Inodes > *p.Free {
		return fail("目标空间、配额或 inode 不足。预计需要 %d 字节、%d 个 inode，可用 %d 字节", p.Disk, p.Inodes, p.Available)
	}
	return nil
}

func (d *dsRead) restore(rel, local string, f dsFile, o options) (any, error) {
	if f.Dir != o.b["recursive"] {
		return nil, fail("下载目录请加 -r，单文件无需 -r")
	}
	root := local
	if !f.Dir {
		if st, e := os.Stat(local); e == nil && st.IsDir() {
			local = filepath.Join(local, path.Base(rel))
		}
		root = filepath.Dir(local)
	}
	plan, e := newDownloadPlan(root)
	if e != nil {
		return nil, e
	}
	visit := func(yield func(string, dsFile) error) error {
		if !f.Dir {
			return yield(filepath.Base(local), f)
		}
		return d.subtree(rel, func(v dsFile) error {
			if rel != "" && !strings.HasPrefix(v.Path, rel+"/") {
				return nil
			}
			return yield(datasetRelative(rel, v.Path), v)
		})
	}
	var names []string
	e = visit(func(name string, v dsFile) error {
		if runtime.GOOS != "linux" {
			n := name
			if v.Dir {
				n += "/"
			}
			names = append(names, n)
		}
		return plan.add(name, v.Bytes, v.Dir)
	})
	if e != nil {
		return nil, e
	}
	if e = checkLocalTree(names); e != nil {
		return nil, e
	}
	if o.b["dry-run"] {
		return plan, nil
	}
	if e = plan.fits(); e != nil {
		return nil, e
	}
	root = plan.Destination
	if e = os.MkdirAll(root, 0700); e != nil {
		return nil, e
	}
	d.cache = newDatasetCache(256 << 20)
	d.cache.flightLimit = 64 << 20
	d.reorder = true
	write := func(name string, v dsFile) error {
		if v.Dir {
			dir, err := openUnder(root, name)
			if err != nil {
				return err
			}
			return dir.Close()
		}
		mode := int64(0644)
		if v.Mode != nil {
			mode = int64(*v.Mode)
		}
		member := restoreMember{Size: v.Bytes, SHA: v.Hash, Mode: mode}
		dir, err := openUnder(root, path.Dir(name))
		if err != nil {
			return err
		}
		defer dir.Close()
		ok, err := restoreExisting(dir, path.Base(name), member, o.b["overwrite"])
		if err != nil || ok {
			return err
		}
		return publishMember(dir, path.Base(name), member, &dsMemberReader{d: d, f: v}, o.b["overwrite"], d.client.checkpointBase())
	}
	if f.Dir && rel == "" {
		e = d.inShardOrder(visit, write)
	} else {
		e = visit(write)
	}
	if e != nil {
		return nil, e
	}
	if o.b["move-out"] {
		// Never remove a different generation, or silently discard retained versions.
		m, err := latestPublication(d.client, d.root)
		if err != nil {
			return nil, err
		}
		if m.id() != d.m.id() || m.Revision != 0 {
			return nil, fail("已下载，源有多个版本或已经改变，保留 OBS 源")
		}
		if _, e = d.removeMovedBundle(); e != nil {
			return nil, e
		}
	}
	if !f.Dir {
		return receipt{Path: local, Size: f.Bytes, SHA: f.Hash, Route: "bundle-to-client"}, nil
	}
	return map[string]any{"local": root, "files": plan.Files, "bytes": plan.Bytes}, nil
}

func (c *Client) downloadOrdinary(p, local string, o options, known Info) (any, error) {
	recursive := o.b["recursive"]
	move := o.b["move-out"]
	if move && (p == c.h.Home || p == "/public" || p == "/home" || p == "/") {
		return nil, fail("不能移动空间根目录")
	}
	root := local
	if !recursive {
		if st, e := os.Stat(local); e == nil && st.IsDir() {
			local = filepath.Join(local, path.Base(p))
		}
		root = filepath.Dir(local)
	}
	plan, e := newDownloadPlan(root)
	if e != nil {
		return nil, e
	}
	type item struct {
		k, name string
		i       Info
	}
	var files []item
	var downloads treePlan
	var one Info
	add := func(k string, i Info) error {
		if hiddenDatasetPath(k) {
			return fail("目录中含 bundle，请单独对该 bundle 使用 get -r 或 cp -r")
		}
		name := datasetRelative(p, k)
		if !recursive {
			name = filepath.Base(local)
			one = i
		}
		if move {
			var err error
			i, err = c.stat(k)
			if err != nil {
				return err
			}
			if strings.HasSuffix(k, "/") {
				i.Dir = true
			}
			files = append(files, item{k, name, i})
		}
		if recursive && !o.b["dry-run"] {
			if e := downloads.add(p, k, i); e != nil {
				return e
			}
		}
		return plan.add(name, i.Size, i.Dir)
	}
	if recursive {
		e = c.walkEntries(p, add)
	} else {
		e = add(p, known)
	}
	if e != nil {
		return nil, e
	}
	if o.b["dry-run"] {
		return plan, nil
	}
	if e = plan.fits(); e != nil {
		return nil, e
	}
	var v any
	if recursive {
		v, e = c.downloadTree(downloads, local, o.b["overwrite"])
	} else {
		v, e = c.getKnown(p, local, one, o.b["overwrite"])
	}
	if !move {
		return v, e
	}
	if e != nil {
		return nil, e
	}
	for _, f := range files {
		if !f.i.Dir {
			dir, err := openUnderMode(plan.Destination, path.Dir(f.name), false)
			if err != nil {
				return nil, err
			}
			expected := f.i
			if expected.SHA == "" && !validDigest(expected.ETag, 16) {
				check, err := c.objectChecksum(f.k, options{v: map[string]string{"etag": f.i.ETag}})
				if err != nil {
					dir.Close()
					return nil, err
				}
				expected.SHA = check.SHA
			}
			ok, err := localMatchesAt(dir, path.Base(f.name), expected)
			dir.Close()
			if err != nil || !ok {
				return nil, fmt.Errorf("目标未通过校验，保留 obs:%s", f.k)
			}
		}
		if _, e = c.s.Call(Request{Op: "delete", Path: f.k, Expected: &f.i}); e != nil {
			return nil, e
		}
	}
	clear(c.pages)
	return map[string]any{"moved": len(files), "local": local}, nil
}
