package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
)

// Run slots are append-only. A delayed cleanup can only touch its own random
// generation, even if another machine has already started the next run.
const packSpace = ".bucketport-packs"
const packPageSize = 128
const maxPackPart int64 = 64 << 20
const maxPackSize = maxPackPart * 10000

type packRun struct {
	Plan       tarPlan `json:"archive_plan"`
	Group      string  `json:",omitempty"`
	Source     string  `json:"source"`
	Target     string  `json:"target"`
	Generation string  `json:"generation"`
	Upload     string  `json:"upload"`
}
type packSummary struct {
	Pages    int    `json:"pages"`
	Files    int64  `json:"files"`
	Bytes    int64  `json:"source_bytes"`
	TarBytes int64  `json:"tar_bytes"`
	Digest   string `json:"inventory_sha256"`
}
type packReceipt struct {
	tarStats
	SHA      string `json:"sha256,omitempty"`
	Path     string `json:"path"`
	Files    int64  `json:"files"`
	Bytes    int64  `json:"source_bytes"`
	TarBytes int64  `json:"tar_bytes"`
	ETag     string `json:"etag,omitempty"`
	Aborted  bool   `json:"aborted,omitempty"`
}
type packJob struct {
	*Client
	packRun
	base string
}

func (j packJob) work() string   { return path.Join(j.base, "work", j.Generation) }
func (j packJob) closed() string { return path.Join(j.base, "closed", j.Generation) }

func (c *Client) packRecord(key string, out any) (bool, error) {
	i, err := c.stat(key)
	if isCode(err, "not_found") {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !validDigest(i.SHA, 32) {
		return false, fail("invalid pack record identity at %s", key)
	}
	return true, c.recordJSON(key, i, 2<<20, out)
}
func (c *Client) putPackRecord(key string, value any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(body) > 2<<20 {
		return fail("pack record too large")
	}
	return c.createMetadata(key, body)
}
func (j packJob) checkOpen() error {
	_, err := j.stat(j.closed())
	if isCode(err, "not_found") {
		return nil
	}
	if err != nil {
		return err
	}
	return fault("closed", "pack run already closed")
}
func (j packJob) saveWork(key string, value any) error {
	if err := j.putPackRecord(key, value); err != nil {
		return err
	}
	// Close/abort can run on another client, including during inventory.
	if err := j.checkOpen(); err != nil {
		if isCode(err, "closed") {
			return errors.Join(err, j.cleanWork())
		}
		return err
	}
	return nil
}
func within(p, root string) bool { return p == root || strings.HasPrefix(p, root+"/") }

func (c *Client) pack(source, target string, abort bool) (any, error) {
	return c.trackedPack(source, target, abort, "")
}
func (c *Client) trackedPack(source, target string, abort bool, expected string) (any, error) {
	return c.packWithPlan(source, target, abort, expected, tarPlan{})
}
func (c *Client) packWithPlan(source, target string, abort bool, expected string, plan tarPlan) (result any, failure error) {
	defer func() {
		if v, ok := result.(packReceipt); ok && !v.Aborted {
			v.finish(c.tarMeter, v.TarBytes)
			result = v
		}
	}()
	if !c.h.Pack {
		return nil, fault("upgrade_required", "请升级提供此入口的 Bucketport 服务以使用 pack")
	}
	src, err := c.path(source)
	if err != nil {
		return nil, err
	}
	dst, err := c.path(target)
	if err != nil {
		return nil, err
	}
	release, err := c.useCheckpoints()
	if err != nil {
		return nil, err
	}
	defer release()
	record := c.state("tar-runs", dst)
	unlock, err := lockCheckpoint(record, tryLockFile)
	if err != nil {
		return nil, busyCheckpoint("tar", err)
	}
	defer unlock()
	defer func() {
		if failure == nil {
			failure = safeRemove(record)
		}
	}()
	private := path.Join(c.h.Home, packSpace)
	if source == "" || target == "" || strings.HasSuffix(target, "/") || src == "/" || src == "/home" ||
		within(dst, src) || within(src, dst) || within(src, private) || within(dst, private) || protectedShard(dst) {
		return nil, fail("请选择一个 OBS 源目录和位于它外部的独立目标文件，避开 Bucketport 管理目录")
	}
	if _, err = physicalDir(c, src); err != nil {
		return nil, err
	}
	if _, err = physical(c, dst, true); err != nil {
		return nil, err
	}
	if err = c.ordinaryObject(dst); err != nil {
		return nil, err
	}

	base := path.Join(private, digestID(dst))
	runs := path.Join(base, "runs")
	pg, err := c.list(runs, "", 1, true)
	if err != nil {
		return nil, err
	}
	next := maxRevision
	if len(pg.Entries) > 0 {
		key := pg.Entries[0].Key
		n, err := strconv.ParseInt(key, 10, 64)
		if err != nil || n < 1 || n > maxRevision || key != fmt.Sprintf("%016d", n) || pg.Entries[0].Dir {
			return nil, fail("invalid pack run slot")
		}
		next = n - 1
		var run packRun
		found, err := c.packRecord(path.Join(runs, key), &run)
		if err != nil {
			return nil, err
		}
		if !found || !validDigest(run.Generation, 16) || !validID(run.Upload) || run.Target != dst {
			return nil, fail("invalid pack run record")
		}
		if expected != "" && expected != run.Generation {
			return nil, fail("打包代号已改变，未取消其他任务")
		}
		j := packJob{c, run, base}
		var closed packReceipt
		finished, err := c.packRecord(j.closed(), &closed)
		if err != nil {
			return nil, err
		}
		if !finished || abort {
			if (!abort || plan.Revision != 0) && run.Plan != plan {
				return nil, fail("未完成任务的归档版本、格式或目录层级不同，请用原版本和原参数继续，或核对 pending")
			}
			if run.Source != src {
				return nil, fail("目标的打包任务使用源目录 %s", run.Source)
			}
			if finished {
				return closed, j.cleanWork()
			}
			if abort {
				return j.cancel()
			}
			if err = writeCheckpoint(record, run); err != nil {
				return nil, err
			}
			c.progress.watch(record, run.Generation)
			return j.resume()
		}
		if err = j.cleanWork(); err != nil {
			return nil, err
		}
		// Closed receipts describe earlier runs. A new invocation must check the target again.
	}
	if abort {
		return nil, fault("not_found", "没有这次打包的记录")
	}
	if next < 1 {
		return nil, fail("pack run slots exhausted")
	}
	if _, err = c.stat(dst); err == nil {
		return nil, fault("exists", "目标文件已存在，请选择新的文件名")
	} else if !isCode(err, "not_found") {
		return nil, err
	}
	if p, err := c.list(dst, "", 1, true); err != nil {
		return nil, err
	} else if p.MarkerObject || len(p.Entries) > 0 || p.Next != "" {
		return nil, fail("目标是现有目录，请指定 tar 文件名")
	}
	probe, err := c.list(src, "", 1, true)
	if err != nil {
		return nil, err
	}
	if c.tarSource == nil && len(probe.Entries) == 0 && !probe.MarkerObject && probe.Next == "" && !c.h.space(src) {
		return nil, fault("not_found", "源目录不存在或指定了单个文件: "+src)
	}

	gen := hexID()
	if err = c.probePack(path.Join(base, "probe", gen), gen); err != nil {
		return nil, err
	}
	a, err := c.s.Call(Request{Op: "start", Path: dst, PackID: gen})
	if err != nil {
		return nil, err
	}
	if !validID(a.ID) {
		return nil, fail("missing pack upload ID")
	}
	run := packRun{Plan: plan, Source: src, Target: dst, Generation: gen, Upload: a.ID, Group: c.taskGroup}
	slot := path.Join(runs, fmt.Sprintf("%016d", next))
	if err = c.putPackRecord(slot, run); err != nil {
		// Abort only the losing initiation. An uncertain write might own the slot.
		var winner packRun
		found, readErr := c.packRecord(slot, &winner)
		if readErr != nil {
			return nil, errors.Join(err, readErr)
		}
		if !found || winner != run {
			_, abortErr := c.s.Call(Request{Op: "abort", Path: dst, ID: a.ID})
			if isCode(abortErr, "not_found") {
				abortErr = nil
			}
			return nil, errors.Join(fault("conflict", "未取得目标任务，请用原命令重试"), err, abortErr)
		}
	}
	j := packJob{c, run, base}
	if err = writeCheckpoint(record, run); err != nil {
		return nil, err
	}
	c.progress.watch(record, run.Generation)
	return j.resume()
}

// Some bucket configurations ignore forbid-overwrite. Exercise both operations
// on a unique disposable key before relying on them for journals or publication.
func (c *Client) probePack(key, gen string) (result error) {
	if err := c.probeCreateOnly(key, gen); err != nil {
		return err
	}
	a, err := c.s.Call(Request{Op: "start", Path: key, PackID: gen})
	if err != nil {
		return err
	}
	defer func() {
		_, e := c.s.Call(Request{Op: "abort", Path: key, ID: a.ID})
		if !isCode(e, "not_found") {
			result = errors.Join(result, e)
		}
	}()
	data := []byte(gen)
	et, err := c.send(Request{Op: "part", Path: key, ID: a.ID, Number: 1, MD5: md5String(data)}, bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return err
	}
	if err = c.createMetadata(key, data); err != nil {
		return err
	}
	defer func() {
		i, e := c.stat(key)
		if e == nil && (i.PackID == gen || verified(i, hashString(data), int64(len(data)))) {
			_, e = c.s.Call(Request{Op: "delete", Path: key, Expected: &i})
		}
		if !isCode(e, "not_found") {
			result = errors.Join(result, e)
		}
	}()
	_, err = c.s.Call(Request{Op: "pack-finish", Path: key, ID: a.ID, Pieces: []Piece{{1, et, int64(len(data))}}})
	if isCode(err, "exists") {
		return nil
	}
	if err != nil {
		return err
	}
	return fault("unsupported", "此 OBS 配置未强制执行分段合并时禁止覆盖，已停止打包")
}

// Work keys are unique to this run and never reused by a later run.
func (j packJob) cleanWork() error {
	j.progress.phase("清理打包记录", "项", 0)
	cursor := ""
	for {
		a, err := j.s.Call(Request{Op: "pack-list", Path: j.work(), Marker: cursor, Limit: 1000})
		if err != nil {
			return err
		}
		if a.Page == nil {
			return fail("missing pack work listing")
		}
		for _, i := range a.Page.Entries {
			if !safeName(i.Key) {
				return fail("invalid pack work key")
			}
			_, err = j.s.Call(Request{Op: "delete", Path: path.Join(j.work(), i.Key)})
			if err != nil && !isCode(err, "not_found") {
				return err
			}
			j.progress.advance(1)
		}
		cursor = a.Page.Next
		if cursor == "" {
			return nil
		}
	}
}
func (j packJob) closeWith(r packReceipt) (packReceipt, error) {
	if err := j.putPackRecord(j.closed(), r); err != nil {
		return r, err
	}
	return r, j.cleanWork()
}
func (j packJob) published(i Info) (packReceipt, error) {
	var s packSummary
	ok, err := j.packRecord(path.Join(j.work(), "summary"), &s)
	if err != nil {
		return packReceipt{}, err
	}
	if !ok {
		// A concurrent finisher may already have removed the inventory.
		var done packReceipt
		found, e := j.packRecord(j.closed(), &done)
		if e != nil {
			return done, e
		}
		if found && !done.Aborted && done.ETag == i.ETag && done.TarBytes == i.Size {
			return done, j.cleanWork()
		}
	}
	size := s.TarBytes
	var encoded encodedArchive
	if ok && j.Plan.compressed() {
		ok, err = j.packRecord(path.Join(j.work(), "encoded"), &encoded)
		if err != nil {
			return packReceipt{}, err
		}
		if !validDigest(encoded.SHA, 32) || encoded.Size < 1 || encoded.Size > maxPackSize {
			ok = false
		}
		size = encoded.Size
	}
	if !ok || i.PackID != j.Generation || i.Size != size {
		return packReceipt{}, fail("published tar identity or size differs")
	}
	return j.closeWith(packReceipt{tarStats: tarStats{Compression: j.Plan.Codec, StreamBytes: s.TarBytes}, SHA: encoded.SHA, Path: j.Target, Files: s.Files, Bytes: s.Bytes, TarBytes: size, ETag: i.ETag})
}
func (j packJob) cancel() (packReceipt, error) {
	_, err := j.s.Call(Request{Op: "abort", Path: j.Target, ID: j.Upload})
	if err != nil && !isCode(err, "not_found") {
		return packReceipt{}, err
	}
	i, err := j.stat(j.Target)
	if err == nil && i.PackID == j.Generation {
		return j.published(i)
	}
	if err != nil && !isCode(err, "not_found") {
		return packReceipt{}, err
	}
	return j.closeWith(packReceipt{Path: j.Target, Aborted: true})
}

// A second client may finish the same immutable inventory while this reader
// is still fetching a page. Reconcile an error with the winning receipt.
func (j packJob) resume() (packReceipt, error) {
	r, err := j.transfer()
	if err == nil {
		return r, nil
	}
	var done packReceipt
	closed, readErr := j.packRecord(j.closed(), &done)
	if readErr != nil || !closed || done.Aborted {
		return r, err
	}
	i, readErr := j.stat(j.Target)
	if readErr == nil && i.PackID == j.Generation && i.ETag == done.ETag && i.Size == done.TarBytes {
		return done, j.cleanWork()
	}
	return r, err
}

func (j packJob) transfer() (packReceipt, error) {
	i, err := j.stat(j.Target)
	if err == nil {
		if i.PackID == j.Generation {
			return j.published(i)
		}
		return packReceipt{}, fault("exists", "目标已被其他对象占用。用原命令加 --abort 回收未完成的任务")
	}
	if !isCode(err, "not_found") {
		return packReceipt{}, err
	}
	have, err := j.s.Call(Request{Op: "parts", Path: j.Target, ID: j.Upload})
	if err != nil {
		if isCode(err, "not_found") {
			if now, e := j.stat(j.Target); e == nil && now.PackID == j.Generation {
				return j.published(now)
			}
			return packReceipt{}, fail("OBS 分段任务已消失。用原命令加 --abort 结束记录，然后重新打包")
		}
		return packReceipt{}, err
	}
	j.progress.transfer("扫描目录", true)
	s, err := j.inventory()
	if err != nil {
		return packReceipt{}, err
	}
	j.progress.transfer("生成 tar", true)
	var pieces []Piece
	if j.Plan.compressed() {
		pieces, err = j.writeCompressed(s, have.Pieces)
	} else {
		pieces, err = j.writeParts(s, have.Pieces)
	}
	if err != nil {
		return packReceipt{}, err
	}
	j.progress.phase("合并 tar 分段", "", 0)
	_, finishErr := j.s.Call(Request{Op: "pack-finish", Path: j.Target, ID: j.Upload, Pieces: pieces})
	i, err = j.stat(j.Target)
	if err == nil && i.PackID == j.Generation {
		return j.published(i)
	}
	if finishErr != nil {
		return packReceipt{}, finishErr
	}
	if err != nil {
		return packReceipt{}, err
	}
	return packReceipt{}, fail("OBS returned a different published object")
}
