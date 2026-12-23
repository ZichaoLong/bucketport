package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// A portable, append-only report, intentionally outside the data tree. The
// trailer distinguishes a completed run from a partial/truncated file.
type batchLog struct {
	mu   sync.Mutex
	file *os.File
	enc  *json.Encoder
	hash hash.Hash
	n    int64
}
type recordLine struct {
	Batch string    `json:"batch,omitempty"`
	File  *filePair `json:"file,omitempty"`
	Count int64     `json:"count,omitempty"`
	End   string    `json:"end,omitempty"`
}

func (p *syncPlan) recordKey() string {
	return digestID("sync-v4", p.from.realm(), p.from.root, p.to.realm(), p.to.root)
}
func (p *syncPlan) recordPath(name string) (string, error) {
	kind, raw := location(name)
	if kind != "local" || raw == "" {
		return "", fail("请指定同步范围外的 local:记录文件")
	}
	file, e := filepath.Abs(p.owner.localPath(raw))
	if e != nil {
		return "", e
	}
	dir, _, e := resolveLocalRoot(filepath.Dir(file))
	if e != nil {
		return "", e
	}
	file = filepath.Join(dir, filepath.Base(file))
	for _, end := range []syncEnd{p.from, p.to} {
		if end.c != nil {
			continue
		}
		rel, e := filepath.Rel(end.root, file)
		if e == nil && (rel == "." || filepath.IsLocal(rel)) {
			return "", fail("请将记录文件放在同步范围外")
		}
	}
	return file, nil
}
func (p *syncPlan) openRecord(name string) error {
	file, e := p.recordPath(name)
	if e != nil {
		return e
	}
	f, e := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return fileSpaceError(recordSpace, file, e)
	}
	h := sha256.New()
	p.record = &batchLog{file: f, enc: json.NewEncoder(io.MultiWriter(f, h)), hash: h}
	e = p.record.enc.Encode(recordLine{Batch: p.recordKey()})
	if e != nil {
		f.Close()
	}
	return fileSpaceError(recordSpace, file, e)
}
func (b *batchLog) add(pair filePair) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.n++
	return fileSpaceError(recordSpace, b.file.Name(), b.enc.Encode(recordLine{File: &pair}))
}
func (b *batchLog) skip(rel, why string) error {
	if b == nil {
		return nil
	}
	return b.add(filePair{Relative: rel, Action: why})
}
func (b *batchLog) close(done bool) error {
	if done {
		if err := b.enc.Encode(recordLine{Count: b.n, End: hex.EncodeToString(b.hash.Sum(nil))}); err != nil {
			b.file.Close()
			return fileSpaceError(recordSpace, b.file.Name(), err)
		}
	}
	if e := b.file.Sync(); e != nil {
		b.file.Close()
		return fileSpaceError(recordSpace, b.file.Name(), e)
	}
	return fileSpaceError(recordSpace, b.file.Name(), b.file.Close())
}
func (p *syncPlan) checkRecord(name string) (any, error) {
	file, e := p.recordPath(name)
	if e != nil {
		return nil, e
	}
	f, e := openSource(file)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	h := sha256.New()
	r := bufio.NewReader(f)
	p.result.Operation = "核对本批目标"
	p.owner.progress.phase("复核记录", "项", 0)
	var n int64
	for {
		raw, e := r.ReadBytes('\n')
		if e != nil {
			return nil, fail("记录未完成或已截断")
		}
		var v recordLine
		if e = json.Unmarshal(raw, &v); e != nil {
			return nil, e
		}
		if n == 0 {
			if v.Batch != p.recordKey() {
				return nil, fail("记录与入口、源或目标不匹配")
			}
		} else if v.End != "" {
			if _, e = r.ReadByte(); e != io.EOF || v.Count != n-1 || v.End != hex.EncodeToString(h.Sum(nil)) {
				return nil, fail("记录完整性检查失败")
			}
			if p.result.Failed > 0 {
				return p.result, fail("目标身份核对失败")
			}
			return p.result, nil
		} else {
			pair := v.File
			if pair == nil || !safeRelative(pair.Relative) || strings.Contains(pair.Relative, "\\") && filepath.Separator == '\\' {
				return nil, fail("无效记录路径")
			}
			p.result.Scanned++
			switch pair.Action {
			case "ignored":
				p.result.Skipped++
				p.result.Ignored++
			case "size", "time", "checksum":
				p.result.Skipped++
				p.result.Unchanged++
			case "新增", "更新":
				if err := p.to.matches(pair.Relative, pair.Destination); err != nil {
					p.problem(pair.Relative, err, false)
				} else {
					p.result.Verified++
				}
			default:
				return nil, fail("未知的传输记录")
			}
		}
		h.Write(raw)
		if n > 0 {
			p.owner.progress.advance(1)
		}
		n++
	}
}

// Enumerate removals only after a successful copy. A private disk queue
// separates discovery from deletion, even for millions of extra keys.
func (p *syncPlan) prune() error {
	if p.to.spaceRoot() {
		return fail("拒绝清理根目录")
	}
	i, ok, e := p.to.item("")
	if e != nil {
		return e
	}
	if !ok {
		return nil
	}
	if !i.Dir {
		return fail("目标目录已变化")
	}
	scratch, e := p.owner.datasetTemp("bucketport-delete-")
	if e != nil {
		return e
	}
	defer closeScratch(scratch, "queue")
	f, e := os.OpenFile(filepath.Join(scratch, "queue"), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		_ = os.Remove(filepath.Join(scratch, "queue"))
		_ = os.Remove(scratch)
		return fileSpaceError(indexSpace, scratch, e)
	}
	if e = detachIndex(scratch, f.Name()); e != nil {
		f.Close()
		return e
	}

	defer f.Close()
	enc := json.NewEncoder(f)
	var count int64
	p.owner.progress.phase("检查目标目录", "项", 0)
	var protected int64
	var visit func(string, bool) error
	visit = func(rel string, orphan bool) error {
		before := count
		e := p.to.batches(rel, func(batch []Info) error {
			for _, v := range batch {
				p.owner.progress.advance(1)
				key := v.Key
				if rel != "" {
					key = rel + "/" + key
				}
				if p.embedded[key] != "" || p.excluded(key) {
					protected++
					continue
				}
				var source Info
				var keep bool
				var er error
				if !orphan {
					source, keep, er = p.from.item(key)
					if er != nil {
						return er
					}
					if keep && source.Dir != v.Dir {
						return fail("类型已改变 %q", key)
					}
				}
				if v.Dir {
					prev := protected
					if er = visit(key, !keep); er != nil {
						return er
					}
					if prev != protected {
						continue
					}
				}
				if keep {
					continue
				}
				pair := filePair{Relative: key, Action: "file"}
				if v.Dir {
					pair.Action = "dir"
					if p.to.c != nil {
						m, err := p.to.c.stat(p.to.name(key) + "/")
						if err != nil && !isCode(err, "not_found") {
							return err
						}
						if m.Size != 0 {
							return fail("拒绝删除非空目录标记")
						}
						pair.Destination = fileProof{Info: m}
					}
				} else {
					pair.Destination, er = p.to.proof(key)
					if er != nil {
						return er
					}
					actual := pair.Destination.Info
					if actual.Size != v.Size || actual.Modified != v.Modified || v.ETag != "" && actual.ETag != v.ETag || p.to.c == nil && actual.fileTime() != v.fileTime() {
						return fail("目标文件已变化 %q", key)
					}
				}
				count++
				if er = enc.Encode(pair); er != nil {
					return fileSpaceError(indexSpace, scratch, er)
				}
			}
			return nil
		})
		if e != nil {
			return e
		}
		if !orphan && before < count {
			sub := syncEnd{p.from.c, p.from.name(rel)}
			empty, err := sub.empty()
			if err != nil {
				return err
			}
			if empty {
				return fail("源目录 %q 意外为空，已阻止删除，请检查挂载或单独清理目标", sub.root)
			}
		}
		return nil
	}
	if e = visit("", false); e != nil {
		return e
	}
	if count == 0 {
		return nil
	}
	if e = p.checkRoots(false); e != nil {
		return e
	}
	if e = p.unchangedTree(); e != nil {
		return e
	}
	if e = p.checkRoots(false); e != nil {
		return e
	}
	if _, e = f.Seek(0, 0); e != nil {
		return e
	}
	label := "清理目标"
	if p.dry {
		label = "预演清理"
	}
	p.owner.progress.phase(label, "项", count)
	dec := json.NewDecoder(f)
	for range count {
		var item filePair
		if e = dec.Decode(&item); e != nil {
			return e
		}
		if !safeRelative(item.Relative) {
			return fail("待删除路径无效")
		}
		if _, ok, e := p.from.item(item.Relative); e != nil {
			return e
		} else if ok {
			return fmt.Errorf("源中新增了 %q，停止清理", item.Relative)
		}
		dir := item.Action == "dir"
		if !p.dry {
			if e = p.to.removePinned(item.Relative, item.Destination, dir); e != nil {
				return e
			}
		}
		p.owner.progress.advance(1)
		if dir {
			p.result.DeletedDirs++
		} else {
			p.result.Deleted++
			p.result.DeletedBytes += item.Destination.Info.Size
		}
		p.sample("删除", p.to.name(item.Relative))
	}
	return nil
}
