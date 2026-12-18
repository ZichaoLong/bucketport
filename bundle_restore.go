package main

import (
	"errors"
	"io"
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

func (d *dsRead) restoreWith(rel, local string, f dsFile, o options, planOp *syncPlan) (any, error) {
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
	prog := d.client.progress
	prog.phase("检查本地空间", "文件", 0)
	var names []string
	e = visit(func(name string, v dsFile) error {
		if !v.Dir {
			prog.found(v.Bytes)
		}
		if runtime.GOOS != "linux" {
			n := name
			if v.Dir {
				n += "/"
			}
			names = append(names, n)
		}
		if planOp.dry && !v.Dir && !planOp.overwrite {
			if _, e := os.Lstat(filepath.Join(plan.Destination, filepath.FromSlash(name))); e == nil {
				return fault("exists", "已有文件，覆盖请加 --overwrite")
			}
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
	if f.Dir && planOp.journal != nil {
		planOp.journal.started = true
	}
	if e = os.MkdirAll(root, 0700); e != nil {
		return nil, e
	}
	d.cache = newDatasetCache(256 << 20)
	d.cache.flightLimit = 64 << 20
	d.reorder = true
	if f.Dir {
		prog.phase("恢复文件", "文件", plan.Files)
	} else {
		prog.phase("恢复文件", byteUnit, f.Bytes)
	}
	write := func(name string, v dsFile) (result error) {
		if f.Dir && !v.Dir {
			defer func() {
				if result == nil {
					prog.advance(1)
				}
			}()
		}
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
		ow := false
		if st, err := dir.Lstat(path.Base(name)); err == nil {
			if !st.Mode().IsRegular() {
				return fail("目标类型冲突")
			}
			if planOp.journal != nil && planOp.journal.resuming {
				match, e := localMatchesAt(dir, path.Base(name), Info{Size: v.Bytes, SHA: v.Hash})
				if e != nil || match {
					return e
				}
			}
			ow = planOp.overwrite
			if !ow {
				allow, e := planOp.conflict(name)
				if e != nil {
					return e
				}
				if !allow {
					planOp.mu.Lock()
					planOp.result.Ignored++
					planOp.result.Skipped++
					planOp.mu.Unlock()
					return nil
				}
				ow = true
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		planOp.gate.RLock()
		defer planOp.gate.RUnlock()
		if planOp.policy == "stop" {
			return fail("操作已停止")
		}
		var input io.Reader = &dsMemberReader{d: d, f: v}
		if !f.Dir && prog != nil {
			input = observedReader{input, prog.advance}
		}
		if err := publishMember(dir, path.Base(name), member, input, ow, d.client.checkpointBase()); err != nil {
			return err
		}
		return applyStamp(dir, path.Base(name), Info{Mtime: v.Mtime})
	}
	if f.Dir && rel == "" {
		e = d.inShardOrder(visit, write)
	} else {
		e = visit(write)
	}
	if e != nil {
		return nil, e
	}
	if planOp.result.Ignored > 0 {
		planOp.result.Scanned = plan.Files
		planOp.result.Verified = plan.Files - planOp.result.Ignored
		return planOp.result, nil
	}
	if o.b["move-out"] {
		prog.phase("核验本地文件", "文件", plan.Files)
		if e = visit(func(name string, v dsFile) error {
			if v.Dir {
				return nil
			}
			dir, err := openUnderMode(root, path.Dir(name), false)
			if err != nil {
				return err
			}
			defer dir.Close()
			ok, err := localMatchesAt(dir, path.Base(name), Info{Size: v.Bytes, SHA: v.Hash})
			if err != nil {
				return err
			}
			if !ok {
				return fail("本地文件发生变化，保留 bundle")
			}
			prog.advance(1)
			return nil
		}); e != nil {
			return nil, e
		}
		// Never remove a different generation, or silently discard retained versions.
		m, err := latestPublication(d.client, d.root)
		if err != nil {
			return nil, err
		}
		if m.id() != d.m.id() {
			return nil, fail("已下载，源已经改变，保留 OBS 源")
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
