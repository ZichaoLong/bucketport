package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/zstd"
	bolt "go.etcd.io/bbolt"
)

// Only complete pages are folded. Individual receipts and the replacement
// page are swapped in one transaction. Incomplete pages (including skipped
// conflicts) retain all their individual receipts.
var sealed = []byte("verified-pages-v1")

const (
	frozen byte = iota + 1
	deleting
	removed
	destOffset = 1 + sha256.Size
	pageHeader = destOffset + sha256.Size
)

type proofPage struct {
	names []string
	pairs []filePair
	slots map[string]int
	key   [sha256.Size]byte
	raw   []byte
}

func pageID(names []string) [sha256.Size]byte {
	return sha256.Sum256([]byte(strings.Join(names, "\x00")))
}
func (p *proofPage) replay() bool { return p != nil && p.raw != nil }
func (j *transferJournal) page(parent string, list []Info) (*proofPage, error) {
	p := &proofPage{names: make([]string, len(list))}
	for i, v := range list {
		p.names[i] = path.Join(parent, v.Key)
	}
	p.key = pageID(p.names)
	if j.resuming {
		e := j.db.View(func(tx *bolt.Tx) error {
			p.raw = bytes.Clone(tx.Bucket(sealed).Get(p.key[:]))
			return nil
		})
		if e != nil {
			return nil, e
		}
		if p.replay() {
			if len(p.raw) < pageHeader || p.raw[0] != frozen {
				return nil, fail("已完成批次状态异常")
			}
			p.pairs = make([]filePair, len(list))
			p.slots = make(map[string]int, len(list))
			for i, n := range p.names {
				p.slots[n] = i
			}
			if len(p.slots) != len(list) {
				return nil, fail("重复的批次路径")
			}
		}
	}
	return p, nil
}

// Encode the same stable fields used by syncEnd.matches. Each value has a
// length or a fixed width. The page key binds the ordered paths.
func proofHash(pairs []filePair, source bool) []byte {
	h := sha256.New()
	buf := make([]byte, 0, 320)
	for i := range pairs {
		f := &pairs[i].Destination
		if source {
			f = &pairs[i].Source
		}
		buf = binary.LittleEndian.AppendUint64(buf[:0], uint64(f.Info.Size))
		for _, v := range []string{f.Info.ETag, f.Info.Version, f.Info.Modified, f.Info.SHA, f.Info.Mtime} {
			buf = binary.AppendUvarint(buf, uint64(len(v)))
			buf = append(buf, v...)
		}
		if m := f.Mark; m != nil {
			buf = append(buf, 1)
			for _, n := range []uint64{uint64(m.Size), uint64(m.ModTime), uint64(m.Ctime), m.Device, m.Inode} {
				buf = binary.LittleEndian.AppendUint64(buf, n)
			}
		} else {
			buf = append(buf, 0)
		}
		h.Write(buf)
	}
	return h.Sum(nil)
}
func (p *proofPage) check(source bool) error {
	if len(p.raw) < pageHeader || !bytes.Equal(p.raw[destOffset:pageHeader], proofHash(p.pairs, false)) ||
		source && !bytes.Equal(p.raw[1:destOffset], proofHash(p.pairs, true)) {
		return fault("conflict", "已复制批次的源或目标发生变化，保留断点，请先核对 "+p.names[0])
	}
	return nil
}
func (j *transferJournal) packPage(p *proofPage) ([]byte, error) {
	raw := append([]byte{frozen}, proofHash(p.pairs, true)...)
	raw = append(raw, proofHash(p.pairs, false)...)
	if j.state.Op == "mv" {
		// A move needs the exact names after deletion has started.
		if j.encoder == nil {
			var err error
			j.encoder, err = zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithEncoderLevel(zstd.SpeedFastest))
			if err != nil {
				return nil, err
			}
		}
		raw = j.encoder.EncodeAll([]byte(strings.Join(p.names, "\x00")), raw)
	}
	return raw, nil
}
func (j *transferJournal) finishPage(p *proofPage) error {
	return j.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(copied)
		p.pairs = make([]filePair, len(p.names))
		for n, k := range p.names {
			v := b.Get([]byte("0" + k))
			if v == nil {
				return nil
			}
			if e := json.Unmarshal(v, &p.pairs[n]); e != nil {
				return e
			}
			if p.pairs[n].Relative != k {
				return fail("断点路径不符")
			}
		}
		raw, e := j.packPage(p)
		if e != nil {
			return e
		}
		if e = tx.Bucket(intents).Delete(p.key[:]); e != nil {
			return e
		}
		if e = tx.Bucket(sealed).Put(p.key[:], raw); e != nil {
			return e
		}
		for _, k := range p.names {
			if e = b.Delete([]byte("0" + k)); e != nil {
				return e
			}
		}
		return nil
	})
}

// Before any deletion verify the entire transfer. Before deleting a page,
// persist its exact proofs so even a lost DELETE reply is recoverable. A
// completed page keeps the destination digest and cannot delete new sources.
func (p *syncPlan) movePages(clean bool) error {
	j := p.journal
	decoder, e := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(16<<20))
	if e != nil {
		return e
	}
	defer decoder.Close()
	return scanBolt(j.db, sealed, func(k, raw []byte) error {
		if len(raw) <= pageHeader || raw[0] < frozen || raw[0] > removed || raw[0] != frozen && !j.state.Cleaning {
			return fail("移动批次状态无效")
		}
		stage := raw[0]
		page := proofPage{raw: raw}
		if stage == deleting {
			if e := json.Unmarshal(raw[pageHeader:], &page.pairs); e != nil {
				return e
			}
			for i := range page.pairs {
				page.names = append(page.names, page.pairs[i].Relative)
			}
		} else {
			data, e := decoder.DecodeAll(raw[pageHeader:], nil)
			if e != nil {
				return e
			}
			page.names = strings.Split(string(data), "\x00")
			page.pairs = make([]filePair, len(page.names))
		}
		page.key = pageID(page.names)
		if !bytes.Equal(k, page.key[:]) || len(page.names) == 0 || len(page.names) > 1000 {
			return fail("移动批次路径不符")
		}
		err := parallelParts(p.owner, len(page.names), func(_ *Client, i int) error {
			name := page.names[i]
			if !safeRelative(name) {
				return fail("移动批次路径无效")
			}
			entry := &page.pairs[i]
			entry.Relative = name
			dest, err := p.to.proof(name)
			if err != nil {
				return err
			}
			entry.Destination = dest
			if stage == frozen {
				entry.Source, err = p.from.proof(name)
			} else if stage == deleting {
				err = p.from.matches(name, entry.Source)
				if absent(err) {
					err = nil
				}
			}
			if err == nil && !clean {
				p.owner.progress.advance(1)
			}
			return err
		})
		if err != nil {
			return err
		}
		if err := page.check(stage != removed); err != nil {
			return err
		}
		if !clean || stage == removed {
			return nil
		}
		put := func(v []byte) error {
			return j.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(sealed).Put(k, v) })
		}
		if stage == frozen {
			active, err := json.Marshal(page.pairs)
			if err != nil {
				return err
			}
			v := append(bytes.Clone(raw[:pageHeader]), active...)
			v[0] = deleting
			if err = put(v); err != nil {
				return err
			}
		}
		for _, pair := range page.pairs {
			if err := p.to.matches(pair.Relative, pair.Destination); err != nil {
				return err
			}
			err := p.from.removePinned(pair.Relative, pair.Source, false)
			if stage == deleting && absent(err) {
				continue
			}
			if err != nil {
				return err
			}
			p.owner.progress.advance(1)
			p.result.Deleted++
			p.result.DeletedBytes += pair.Source.Info.Size
		}
		summary, err := j.packPage(&page)
		if err != nil {
			return err
		}
		summary[0] = removed
		return put(summary)
	})
}

// A process can die between successful publication and saving a receipt.
// Only a batch whose target was known to be absent is eligible for recovery.
// An existing destination with no such intent retains normal conflict rules.
var intents = []byte("empty-target-v1")

func (j *transferJournal) beginPage(p *proofPage, items []Info, missing bool) (bool, error) {
	// Leave room for individual receipts, copy-on-write pages and finalization.
	// Quotas can change while a batch runs. Always propagate write failures too.
	need := uint64(128<<10) + uint64(len(items))*3072
	if free, _, e := availableBytes(filepath.Dir(j.index)); e == nil && free < need {
		return false, fail("断点目录 %q 可用 %s，本批建议至少 %s。用 pending 核对任务，释放空间后重试。分批导入可用 sync", filepath.Dir(j.index), readableSize(int64(free)), readableSize(int64(need)))
	}
	if !missing && !j.resuming {
		return false, nil
	}
	raw, e := json.Marshal(items)
	if e != nil {
		return false, e
	}
	id := sha256.Sum256(raw)
	if missing {
		return false, j.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(intents).Put(p.key[:], id[:]) })
	}
	var match bool
	e = j.db.View(func(tx *bolt.Tx) error {
		match = bytes.Equal(tx.Bucket(intents).Get(p.key[:]), id[:])
		return nil
	})
	return match, e
}
func (s syncEnd) readProof(rel string, proof fileProof) (string, error) {
	if s.c == nil {
		d, leaf, e := s.parent(rel, false)
		if e != nil {
			return "", e
		}
		defer d.Close()
		f, e := openRegularAt(d, leaf, os.O_RDONLY)
		if e != nil {
			return "", e
		}
		defer f.Close()
		sha, _, _, e := checksum(f)
		return sha, e
	}
	c := s.c
	hash := sha256.New()
	var got checksumReceipt
	var e error
	i := proof.Info
	if i.Size == 0 {
		e = c.readIdentifiedRange(s.name(rel), i, 0, -1, hash, &got)
	} else {
		e = c.readIntervalIdentity(s.name(rel), i, 0, i.Size, hash, &got)
	}
	if e != nil {
		return "", e
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	if i.SHA != "" && i.SHA != digest {
		return "", fail("OBS 摘要与内容不符")
	}
	return digest, nil
}
func (j *transferJournal) recoverWrite(from, to syncEnd, rel string, listed Info) error {
	src, e := from.proof(rel)
	if e != nil {
		return e
	}
	var local *os.Root
	var leaf string
	if to.c == nil && from.c != nil {
		local, leaf, e = to.parent(rel, false)
		if e != nil {
			return e
		}
		defer local.Close()
		// The prior process may have published the file but not yet
		// retired the per-target lock or its download locator.
		unlock, err := downloadLock(local, leaf)
		if err != nil {
			return err
		}
		defer unlock()
	}
	dst, e := to.proof(rel)
	if e != nil {
		return e
	}
	if src.Info.Size != dst.Info.Size || src.Info.Size != listed.Size ||
		(from.c == nil && src.Info.Mtime != listed.Mtime) ||
		(from.c != nil && (src.Info.ETag != listed.ETag || src.Info.Modified != listed.Modified)) {
		return fault("conflict", "未确认写入的源或目标已变化，保留两端")
	}
	a, e := from.readProof(rel, src)
	if e != nil {
		return e
	}
	b, e := to.readProof(rel, dst)
	if e != nil {
		return e
	}
	if a != b {
		return fault("conflict", "未确认写入的两端内容不同，保留两端")
	}
	if e = from.matches(rel, src); e != nil {
		return e
	}
	if e = to.matches(rel, dst); e != nil {
		return e
	}
	if local != nil {
		if e = from.finishRecoveredDownload(local, leaf, rel, src.Info, a); e != nil {
			return e
		}
	}
	return j.save(filePair{Relative: rel, Source: src, Destination: dst, SHA: a, Action: "recovered"})
}

// Called under the destination lock after re-reading both sides. A full-size
// download may also have an identity-bound locator and a sidecar to retire.
func (s syncEnd) finishRecoveredDownload(dir *os.Root, leaf, rel string, i Info, sum string) error {
	target := filepath.Join(dir.Name(), leaf)
	journal := s.c.state("downloads", s.name(rel), target, i.ETag, i.Version, i.Modified)
	part := ".bucketport-" + filepath.Base(journal) + ".part"
	var index downloadState
	if e := readJSON(journal, &index); errors.Is(e, os.ErrNotExist) {
		return nil
	} else if e != nil {
		return e
	}
	expected := digestID(filepath.Base(journal), fmt.Sprint(i.Size), i.SHA)
	if index.ObjectID != expected || index.Target != target || index.Partial != filepath.Join(dir.Name(), part) || partialIdentity(dir, leaf, index) != nil {
		return fail("下载断点与目标身份不符，保留记录")
	}
	cp, e := readDownloadAt(dir, part+".resume")
	if errors.Is(e, os.ErrNotExist) {
		return safeRemove(journal)
	}
	if e != nil {
		return e
	}
	if cp.ObjectID != expected || cp.Target != target || cp.Partial != index.Partial || cp.Size != i.Size || cp.PrefixSHA != sum || partialIdentity(dir, leaf, cp) != nil {
		return fail("下载记录不符，保留记录")
	}
	if e = partialIdentity(dir, part, cp); e == nil {
		if e = dir.Remove(part); e != nil {
			return e
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	return finishDownload(dir, part+".resume", journal)
}
