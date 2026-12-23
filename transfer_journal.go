package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	bolt "go.etcd.io/bbolt"
)

// Physical identity, separate from the quick size/time comparison. An OBS
// modification timestamp is never replaced with an application-supplied one.
type fileProof struct {
	Info Info      `json:"info"`
	Mark *fileMark `json:"local,omitempty"`
}
type filePair struct {
	Relative    string    `json:"path"`
	Source      fileProof `json:"source"`
	Destination fileProof `json:"target"`
	SHA         string    `json:"sha256,omitempty"`
	Action      string    `json:"action"`
}

func (s syncEnd) proof(rel string) (fileProof, error) {
	if s.c != nil {
		i, e := s.c.stat(s.name(rel))
		if i.Archive {
			return fileProof{}, fail("受保护的对象")
		}
		return fileProof{Info: i}, e
	}
	d, leaf, e := s.parent(rel, false)
	if e != nil {
		return fileProof{}, e
	}
	defer d.Close()
	f, e := openRegularAt(d, leaf, os.O_RDONLY)
	if e != nil {
		return fileProof{}, e
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil {
		return fileProof{}, e
	}
	m, e := fileIdentity(f, st)
	return fileProof{localInfo(st), &m}, e
}
func (s syncEnd) matches(rel string, want fileProof) error {
	now, e := s.proof(rel)
	if e != nil {
		return e
	}
	if !now.Info.same(want.Info) || now.Info.Mtime != want.Info.Mtime || now.Info.SHA != want.Info.SHA || (now.Mark == nil) != (want.Mark == nil) || now.Mark != nil && *now.Mark != *want.Mark {
		return fault("conflict", fmt.Sprintf("%q 的身份已变化", s.name(rel)))
	}
	return nil
}
func (s syncEnd) removePinned(rel string, want fileProof, dir bool) error {
	if dir {
		if s.c != nil {
			pg, e := s.c.readPage(s.name(rel), "", 1)
			if e != nil {
				return e
			}
			if len(pg.Entries) > 0 || pg.Next != "" {
				return fail("目录出现新内容，保留 %q", s.name(rel))
			}
			if !pg.MarkerObject {
				return nil
			}
			if want.Info.ETag == "" || want.Info.Size != 0 {
				return fail("目录标记已变化")
			}
			_, e = s.c.s.Call(Request{Op: "delete", Path: s.name(rel) + "/", Expected: &want.Info})
			return e
		}
	} else {
		if e := s.matches(rel, want); e != nil {
			return e
		}
		if s.c != nil {
			_, e := s.c.s.Call(Request{Op: "delete", Path: s.name(rel), Expected: &want.Info})
			return e
		}
	}
	d, leaf, e := s.parent(rel, false)
	if e != nil {
		return e
	}
	defer d.Close()
	st, e := d.Lstat(leaf)
	if e != nil {
		return e
	}
	if st.IsDir() != dir || !dir && !st.Mode().IsRegular() {
		return fail("清理路径类型变化")
	}
	return d.Remove(leaf)
}

type copyState struct {
	Group                          string `json:",omitempty"`
	Key, ID, Op, Dest, BundleID    string
	FrozenPages                    int `json:",omitempty"`
	Directory, Cleaning, Overwrite bool
}
type transferJournal struct {
	state             copyState
	db                *bolt.DB
	path, index       string
	unlock            func()
	resuming, started bool
	unseen            int
	encoder           *zstd.Encoder
}

var copied = []byte("copied")
var indexOwner = []byte("transfer-owner-v1")

func (p *syncPlan) journalKey(dst syncEnd, contents, slash bool) string {
	return digestID(p.op, p.from.realm(), p.from.root, dst.realm(), dst.root, fmt.Sprint(contents, slash))
}
func (p *syncPlan) openJournal(dst syncEnd, directory, contents, slash bool) (*transferJournal, error) {
	key := p.journalKey(dst, contents, slash)
	file := p.owner.state("transfers", key)
	unlock, e := checkpointLock(file)
	if e != nil {
		return nil, e
	}
	j := &transferJournal{path: file, unlock: unlock, index: p.owner.state("transfer-index", key)}
	success := false
	defer func() {
		if !success {
			j.close(false)
		}
	}()
	e = readJSON(file, &j.state)
	if errors.Is(e, os.ErrNotExist) {
		if e = safeRemove(j.index); e != nil {
			return nil, e
		}
		j.state = copyState{Group: p.owner.taskGroup, Key: key, ID: hexID(), Op: p.op, Dest: p.to.root, BundleID: p.bundleID, Directory: directory, Overwrite: p.overwrite}
		if e = writeCheckpoint(file, j.state); e != nil {
			return nil, e
		}
	} else if e != nil {
		return nil, e
	} else {
		s := j.state
		leaf := filepath.Base(p.from.root)
		if s.Key != key || s.Op != p.op || s.BundleID != p.bundleID || s.Directory != directory || s.Overwrite != p.overwrite || !validDigest(s.ID, 16) || (s.Dest != dst.root && s.Dest != dst.name(leaf)) {
			return nil, fail("未完成任务的路径、类型或覆盖授权不同，请查看 pending")
		}
		p.to.root = s.Dest
		j.resuming = true
		if _, e = os.Stat(j.index); e != nil && s.Cleaning {
			return nil, fail("移动清单缺失，不清理源")
		}
	}
	if e = os.MkdirAll(filepath.Dir(j.index), 0700); e != nil {
		return nil, fileSpaceError(checkpointSpace, j.index, e)
	}
	j.db, e = bolt.Open(j.index, 0600, &bolt.Options{Timeout: time.Second})
	if e != nil {
		return nil, fileSpaceError(checkpointSpace, j.index, e)
	}
	e = j.update(func(tx *bolt.Tx) error {
		if owner := tx.Bucket(indexOwner); owner != nil {
			if string(owner.Get([]byte("key"))) != key || string(owner.Get([]byte("id"))) != j.state.ID {
				return fail("目录传输索引与任务不匹配，已保留")
			}
		} else {
			owner, err := tx.CreateBucket(indexOwner)
			if err != nil {
				return err
			}
			if err = owner.Put([]byte("key"), []byte(key)); err != nil {
				return err
			}
			if err = owner.Put([]byte("id"), []byte(j.state.ID)); err != nil {
				return err
			}
		}
		if tx.Bucket(copied) == nil && j.state.Cleaning {
			return fail("移动记录不完整")
		}
		if _, e := tx.CreateBucketIfNotExists(copied); e != nil {
			return e
		}
		if _, e := tx.CreateBucketIfNotExists(intents); e != nil {
			return e
		}
		b, e := tx.CreateBucketIfNotExists(sealed)
		if e == nil && j.resuming {
			j.unseen = b.Stats().KeyN
			if j.state.Cleaning && j.state.FrozenPages != j.unseen {
				return fail("移动批次清单不完整，保留源")
			}
		}
		return e
	})
	if e != nil {
		return nil, e
	}
	p.owner.progress.watch(file, j.state.ID)
	success = true
	return j, nil
}
func (j *transferJournal) close(done bool) error {
	defer j.unlock()
	if j.encoder != nil {
		j.encoder.Close()
	}
	if j.db != nil {
		if !j.resuming && !j.started && !j.state.Cleaning && !done {
			_ = j.db.View(func(tx *bolt.Tx) error {
				b := tx.Bucket(copied)
				if b != nil {
					k, _ := b.Cursor().First()
					done = k == nil && tx.Bucket(sealed) != nil && tx.Bucket(sealed).Stats().KeyN == 0
				}
				return nil
			})
		}
		if err := j.db.Close(); err != nil {
			return fileSpaceError(checkpointSpace, j.index, err)
		}
	}
	if done {
		if err := safeRemove(j.index); err != nil {
			return err
		}
		return safeRemove(j.path)
	}
	return nil
}

// The journal and index share a basename. Avoid opening a live Bolt database.
// Only an index with its own matching realm and generation can be recovered
// without a journal. Older index-only files remain visible for manual review.
func (c *Client) orphanIndex(p string) (r pendingItem, err error) {
	parent := filepath.Join(c.checkpointBase(), "transfers", filepath.Base(p))
	if _, e := os.Lstat(parent); e == nil {
		return r, nil
	} else if !errors.Is(e, os.ErrNotExist) {
		return r, e
	}
	st, e := os.Lstat(p)
	if e != nil {
		return r, e
	}
	if !st.Mode().IsRegular() || st.Size() == 0 {
		return r, fail("无法核验目录传输索引")
	}
	// A damaged Bolt page can panic when traversed, even in a read-only
	// transaction. Isolate that failure to the detached file being inspected.
	defer func() {
		if recover() != nil {
			r, err = pendingItem{}, fail("无法核验目录传输索引")
		}
	}()
	db, e := bolt.Open(p, 0600, &bolt.Options{ReadOnly: true, Timeout: 100 * time.Millisecond})
	if e != nil {
		return r, e
	}
	defer db.Close()
	e = db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(indexOwner)
		if b == nil {
			return fail("旧索引缺少归属信息")
		}
		key, id := string(b.Get([]byte("key"))), string(b.Get([]byte("id")))
		if !validDigest(key, 32) || !validDigest(id, 16) {
			return fail("目录传输索引记录无效")
		}
		if c.state("transfer-index", key) != p {
			return nil
		}
		r = pendingItem{file: p, token: id, ID: digestID("orphan-index", filepath.Base(p), id)[:12], Kind: "orphan-index", Target: "本地传输索引", Advice: "主记录已丢失，可清理此索引"}
		return nil
	})
	return r, e
}
func (j *transferJournal) update(fn func(*bolt.Tx) error) error {
	return fileSpaceError(checkpointSpace, j.index, j.db.Update(fn))
}
func (j *transferJournal) save(pair filePair) error {
	key := "0" + pair.Relative
	if pair.Action == "dir" {
		depth := 0
		if pair.Relative != "" {
			depth = strings.Count(pair.Relative, "/") + 1
		}
		key = fmt.Sprintf("1%08d/%s", 1000000-depth, pair.Relative)
	}
	raw, e := json.Marshal(pair)
	if e != nil {
		return e
	}
	return j.update(func(tx *bolt.Tx) error { return tx.Bucket(copied).Put([]byte(key), raw) })
}
func (j *transferJournal) directory(rel string, i Info) error {
	return j.save(filePair{Relative: rel, Action: "dir", Source: fileProof{Info: i}})
}
func (j *transferJournal) reuse(rel string, from, to syncEnd) (bool, error) {
	var item filePair
	found := false
	e := j.db.View(func(tx *bolt.Tx) error {
		v := tx.Bucket(copied).Get([]byte("0" + rel))
		if v == nil {
			return nil
		}
		found = true
		return json.Unmarshal(v, &item)
	})
	if e != nil || !found {
		return false, e
	}
	if e = from.matches(rel, item.Source); e != nil {
		return false, e
	}
	if e = to.matches(rel, item.Destination); e != nil {
		return false, e
	}
	return true, nil
}
func (j *transferJournal) each(fn func(filePair) error) error {
	return scanBolt(j.db, copied, func(_, raw []byte) error {
		var item filePair
		if err := json.Unmarshal(raw, &item); err != nil {
			return err
		}
		if item.Relative != "" && !safeRelative(item.Relative) {
			return fail("移动清单路径无效")
		}
		return fn(item)
	})
}
func absent(e error) bool { return errors.Is(e, os.ErrNotExist) || isCode(e, "not_found") }
func (p *syncPlan) cleanupMove(resume bool) error {
	j := p.journal
	total := p.result.Scanned
	if resume {
		total = 0
	}
	p.owner.progress.phase("核验两端", "文件", total)
	// No source removal until every destination has been checked.
	if err := p.movePages(false); err != nil {
		return err
	}
	err := j.each(func(pair filePair) error {
		rel := pair.Relative
		if pair.Action == "bundle" {
			return p.checkNested(pair, resume, false)
		}
		if pair.Action == "dir" {
			d, ok, e := p.to.item(rel)
			if e != nil {
				return e
			}
			if !ok || !d.Dir {
				return fail("移动目标目录缺失 %q", p.to.name(rel))
			}
			return nil
		}
		if e := p.to.matches(rel, pair.Destination); e != nil {
			return e
		}
		e := p.from.matches(rel, pair.Source)
		if e == nil || resume && absent(e) {
			p.owner.progress.advance(1)
		}
		if resume && absent(e) {
			return nil
		}
		return e
	})
	if err != nil {
		return err
	}
	if j.state.Directory && !resume {
		if err = p.unchangedTree(); err != nil {
			return err
		}
	}
	if !resume {
		if err = j.db.View(func(tx *bolt.Tx) error {
			j.state.FrozenPages = tx.Bucket(sealed).Stats().KeyN
			return nil
		}); err != nil {
			return err
		}
	}
	j.state.Cleaning = true
	if err = writeCheckpoint(j.path, j.state); err != nil {
		return err
	}
	p.owner.progress.phase("清理源", "文件", total)
	if err := p.movePages(true); err != nil {
		return err
	}
	return j.each(func(pair filePair) error {
		if pair.Action == "bundle" {
			return p.checkNested(pair, resume, true)
		}
		dir := pair.Action == "dir"
		if !dir {
			if e := p.to.matches(pair.Relative, pair.Destination); e != nil {
				return e
			}
		}
		e := p.from.removePinned(pair.Relative, pair.Source, dir)
		if resume && absent(e) {
			return nil
		}
		if e != nil {
			return e
		}
		if dir {
			p.result.DeletedDirs++
		} else {
			p.owner.progress.advance(1)
			p.result.Deleted++
			p.result.DeletedBytes += pair.Source.Info.Size
		}
		return nil
	})
}
