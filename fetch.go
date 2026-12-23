package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path"
	"strings"
	"time"

	"golang.org/x/term"
)

func readFetchLink(scanner *bufio.Scanner, editor *shellEditor) (string, error) {
	fd := int(os.Stdin.Fd())
	if editor != nil {
		return editor.read("HTTPS 链接（不回显）> ", secretInput)
	}
	if term.IsTerminal(fd) {
		fmt.Fprint(os.Stderr, "HTTPS 链接（不回显）> ")
		b, e := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		return string(b), e
	}
	if scanner == nil {
		scanner = bufio.NewScanner(os.Stdin)
	}
	if !scanner.Scan() {
		return "", fail("请从标准输入提供一行 HTTPS 链接")
	}
	return scanner.Text(), nil
}

func (c *Client) fetch(args []string, o options) (any, error) {
	abort, stdin, dry := o.b["abort"], o.b["url-stdin"], o.b["dry-run"]
	expected, hasSHA := o.v["sha256"]
	if hasSHA && !validDigest(expected, 32) {
		return nil, fail("--sha256 需要 64 位十六进制摘要")
	}
	if abort && (stdin || hasSHA || o.b["overwrite"] || o.b["verify"] || dry) {
		return nil, fail("用 fetch --abort obs:目标 取消未完成的任务")
	}
	if (stdin || abort) && len(args) != 1 || !stdin && !abort && len(args) != 2 {
		return nil, fail("用法 fetch URL obs:目标 或 fetch --url-stdin obs:目标 或 fetch --abort obs:目标")
	}
	dst := args[len(args)-1]
	if !strings.HasPrefix(dst, "obs:") || strings.HasSuffix(dst, "/") || path.Base(dst[4:]) == "." || path.Base(dst[4:]) == ".." {
		return nil, fail("请指定 OBS 文件名，例如 obs:downloads/data.bin")
	}
	name, _, err := c.parsePath(dst, targetPath)
	if err != nil {
		return nil, err
	}
	p, err := c.path(name)
	if err != nil {
		return nil, err
	}
	raw := args[0]
	if stdin {
		raw, err = readFetchLink(c.shellScanner, c.shellEditor)
		if err != nil {
			return nil, fail("未读到 HTTPS 链接")
		}
	}
	if !abort {
		if _, err = sourceRequest(context.Background(), raw); err != nil {
			return nil, err
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	c.fetchContext = ctx
	defer func() { c.fetchContext = nil; c.activity = nil }()
	j := fetchJob{c: c, route: "https-to-client-to-obs", cp: fetchState{Group: c.taskGroup, Path: p, Format: 1, Size: -1, Overwrite: o.b["overwrite"], Verify: o.b["verify"], Expected: strings.ToLower(expected)}, meter: &fetchMeter{}}
	result, err := j.run(raw, abort, dry, !o.b["json"])
	if err != nil && ctx.Err() != nil {
		return nil, fault("interrupted", "已中断，重跑同一条 fetch 命令可检查并恢复进度")
	}
	return result, err
}

// Include the uncommitted hash snapshot, receipt chain and publication
// phase in one integrity check. A damaged journal must not silently change a digest.
func (s fetchState) fingerprint() string {
	s.Integrity = ""
	b, _ := json.Marshal(s)
	return hashString(b)
}
func (j *fetchJob) save() error {
	j.cp.Integrity = j.cp.fingerprint()
	if err := writeCheckpoint(j.journal, j.cp); err != nil {
		if j.cp.Published != nil {
			if !j.publishing {
				return spaceState(err, "check_target", "目标已存在，尚未核实内容。重跑原命令核对结果。")
			}
			return spaceState(err, "published", "目标已发布，完成记录未写入。重跑原命令核对结果。")
		}
		if j.input == nil {
			return spaceState(err, "not_published", "本次未发布。腾出空间后重跑原命令，检查已保存的进度。")
		}
		return err
	}
	j.c.progress.watch(j.journal, j.cp.ID)
	return nil
}
func (j *fetchJob) load(abort bool) (bool, error) {
	var cp fetchState
	err := readJSON(j.journal, &cp)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if cp.Format != 1 || cp.Integrity != cp.fingerprint() || cp.Path != j.cp.Path || cp.Count < 0 || cp.Count > 10000 ||
		cp.Size < -1 || cp.Size > maxFetchBytes || cp.Offset < 0 || cp.Offset > maxFetchBytes ||
		cp.Size >= 0 && cp.Offset > cp.Size || !validID(cp.ID) && !(cp.ID == "" && cp.SHA == hashString(nil) && cp.Offset == 0) ||
		cp.SHA != "" && (!validDigest(cp.SHA, 32) || cp.Expected != "" && cp.SHA != cp.Expected || cp.Size >= 0 && cp.Offset != cp.Size) ||
		cp.Published != nil && cp.SHA == "" {
		return false, fail("fetch 断点格式或目标有误")
	}
	if !abort && (cp.Expected != j.cp.Expected || cp.Overwrite != j.cp.Overwrite) {
		return false, fail("请沿用创建断点时的 --sha256 和 --overwrite 选项，或用 pending 查看并放弃断点")
	}
	cp.Verify = cp.Verify || j.cp.Verify
	j.cp = cp
	return true, nil
}
func (j *fetchJob) abort() (any, error) {
	if j.cp.ID != "" && j.cp.Published == nil {
		_, err := j.c.s.Call(Request{Op: "abort", Path: j.cp.Path, ID: j.cp.ID})
		if err != nil && !isCode(err, "not_found") {
			return nil, err
		}
	}
	return fetchReceipt{Path: j.cp.Path, Aborted: true}, os.Remove(j.journal)
}
func (j *fetchJob) current() (*Info, error) {
	i, err := j.c.stat(j.cp.Path)
	if isCode(err, "not_found") {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &i, nil
}
func (j *fetchJob) checkDestination(current *Info, resume bool) error {
	if !j.cp.Overwrite && current != nil {
		return fault("exists", "目标文件已存在，若要覆盖请显式指定 --overwrite")
	}
	if !resume {
		j.cp.Original = current
		return nil
	}
	initial := j.cp.Original
	if (initial == nil) != (current == nil) || initial != nil && !initial.same(*current) {
		return fault("conflict", "目标自任务开始后已变化，保留断点")
	}
	return nil
}

func (j *fetchJob) run(raw string, abort, dry, display bool) (result any, err error) {
	c, s := j.c, &j.cp
	if abort {
		if _, err := c.s.Call(Request{Op: "allow-write", Path: s.Path}); err != nil {
			return nil, err
		}
	} else {
		if err := c.writable(s.Path); err != nil {
			return nil, err
		}
		if err := c.ordinaryObject(s.Path); err != nil {
			return nil, err
		}
		page, err := c.list(s.Path, "", 1, true)
		if err != nil {
			return nil, err
		}
		if page.MarkerObject || len(page.Entries) != 0 || page.Next != "" {
			return nil, fail("请选择文件名，目标已是目录")
		}
	}
	j.meter.size.Store(s.Size)
	j.meter.phase.Store("检查")
	if !abort {
		c.progress = startProgress(display)
		defer func() { c.progress.close(); c.progress = nil }()
		c.progress.mu.Lock()
		c.progress.meter = j.meter
		c.progress.mu.Unlock()
	}
	resume := false
	if !dry {
		release, err := c.useCheckpoints()
		if err != nil {
			return nil, err
		}
		defer release()
		kind := "fetches"
		if j.input != nil {
			kind = "streams"
		}
		j.journal = c.state(kind, s.Path)
		unlock, err := lockCheckpoint(j.journal, tryLockFile)
		if err != nil {
			return nil, busyCheckpoint("fetch", err)
		}
		defer unlock()
		resume, err = j.load(abort)
		if err != nil {
			return nil, err
		}
		if abort {
			if !resume {
				return nil, fault("not_found", "当前客户端没有此目标的 fetch 断点")
			}
			return j.abort()
		}
	}
	current, err := j.current()
	if err != nil {
		return nil, err
	}
	j.meter.size.Store(s.Size)
	if resume {
		c.progress.watch(j.journal, s.ID)
		if j.input != nil && display && s.SHA != "" {
			fmt.Fprintln(os.Stderr, "正在核对上一次上传，本次不会再次运行程序或读取输入")
		}
		j.meter.reused.Store(s.Offset)
		if s.Published != nil {
			if current == nil || !current.same(*s.Published) {
				return nil, fault("conflict", "已发布对象身份变化，未继续校验")
			}
			return j.confirm(*current, false)
		}
		if s.ID != "" {
			err = j.listParts()
			if isCode(err, "not_found") && s.SHA != "" && current != nil {
				// The completion response might have been lost. Size/metadata alone
				// are not proof, even if the caller requested overwrite.
				return j.confirm(*current, true)
			}
			if err != nil {
				return nil, err
			}
		} else if current != nil && s.SHA != "" && current.Size == 0 {
			return j.confirm(*current, true)
		}
	}
	if err = j.checkDestination(current, resume); err != nil {
		return nil, err
	}
	if j.input != nil && s.SHA == "" {
		if resume {
			return nil, fail("有上次未清理的传输。用 pending 查看并放弃后再运行")
		}
		if dry {
			return map[string]any{"dry_run": true, "path": s.Path, "route": j.route, "part_bytes": block, "max_buffer_bytes": 2 * maxFetchPart}, nil
		}
		defer func() {
			if err != nil && !j.publishing && s.ID != "" {
				if _, e := j.abort(); e != nil && !errors.Is(e, os.ErrNotExist) {
					err = fmt.Errorf("%w。未合并，暂时无法回收分段，请用 pending 查看", err)
				}
			}
		}()
		if err = j.pipe(); err != nil {
			return nil, err
		}
	} else if s.SHA == "" {
		for attempt := 0; ; attempt++ {
			if attempt > 0 {
				j.meter.phase.Store("重试")
				select {
				case <-c.fetchContext.Done():
					return nil, c.fetchContext.Err()
				case <-time.After((250 * time.Millisecond) << (attempt - 1)):
				}
			}
			probe, e := j.transfer(raw, dry)
			if e == nil && dry {
				return probe, nil
			}
			if e == nil {
				break
			}
			if !isCode(e, "source_retry") || attempt >= 3 || c.fetchContext.Err() != nil {
				return nil, e
			}
		}
	}
	if err = c.fetchContext.Err(); err != nil {
		return nil, err
	}
	j.meter.phase.Store("发布")
	if err = c.writable(s.Path); err != nil {
		return nil, err
	}
	current, err = j.current()
	if err != nil {
		return nil, err
	}
	if err = j.checkDestination(current, true); err != nil {
		return nil, err
	}
	if err = c.fetchContext.Err(); err != nil {
		return nil, err
	}
	j.publishing = true
	if s.Offset == 0 {
		_, err = c.send(Request{Op: "put", Path: s.Path, MD5: md5String(nil), SHA: s.SHA, Overwrite: s.Overwrite}, bytes.NewReader(nil), 0)
	} else {
		_, err = c.s.Call(Request{Op: "finish", Path: s.Path, ID: s.ID, Pieces: j.pieces, Overwrite: s.Overwrite})
	}
	if err != nil {
		if isCode(err, "exists") || isCode(err, "denied") {
			j.publishing = false
		}
		return nil, err
	}
	clear(c.pages)
	i, err := c.stat(s.Path)
	if err != nil {
		return nil, err
	}
	return j.confirm(i, false)
}

func (j *fetchJob) transfer(raw string, dry bool) (fetchPlan, error) {
	plan := fetchPlan{Path: j.cp.Path, DryRun: dry}
	ctx, cancel := context.WithCancel(j.c.fetchContext)
	defer cancel()
	src, err := openSourceHTTP(ctx, raw, &j.cp, dry)
	if err != nil {
		return plan, err
	}
	defer src.body.Close()
	if src.size > maxFetchBytes {
		return plan, fail("文件超过 fetch 的 625 GiB 上限")
	}
	if j.cp.ID == "" {
		j.cp.Size = src.size
	}
	if dry {
		plan.Bytes, plan.Range, plan.StrongETag = src.size, src.ranged, src.tag != ""
		plan.PartBytes = j.cp.step(1)
		plan.BufferBytes = 2 * plan.PartBytes
		if src.size < 0 {
			plan.BufferBytes = 2 * maxFetchPart
		}
		if src.size != 0 {
			var b [1]byte
			n, e := fetchReader{src.body, cancel, j.meter, 90 * time.Second}.Read(b[:])
			if n != 1 && !(src.size < 0 && e == io.EOF) {
				return plan, fault("source_retry", "下载源未返回文件内容")
			}
		}
		return plan, nil
	}
	return plan, j.stream(ctx, cancel, src)
}

func (j *fetchJob) confirm(i Info, uncertain bool) (any, error) {
	s := &j.cp
	if i.Size != s.Offset || !etagRE.MatchString(i.ETag) || i.SHA != "" && i.SHA != s.SHA {
		return nil, fault("conflict", "无法确认目标文件的大小或身份，请核对现有对象和断点")
	}
	clear(j.c.pages)
	if uncertain {
		s.Verify = true
	}
	if s.Published == nil || uncertain {
		s.Published = &i
		if err := j.save(); err != nil {
			return nil, err
		}
	}
	if s.Verify {
		j.meter.checkStart.Store(time.Now().UnixNano())
		j.meter.phase.Store("回读校验")
		j.meter.size.Store(i.Size)
		opts := options{v: map[string]string{"etag": i.ETag}}
		if objectVersion(i.Version) != "" {
			opts.v["version-id"] = i.Version
		}
		j.c.fetchVerified = &j.meter.checked
		defer func() { j.c.fetchVerified = nil }()
		v, err := j.c.objectChecksum(s.Path, opts)
		if err != nil {
			return nil, fault(asFault(err).Code, "OBS 对象已存在，回读未通过。重跑原命令可再校验。"+asFault(err).Message)
		}
		if v.SHA != s.SHA {
			return nil, fault("checksum_mismatch", "OBS 回读校验失败，保留对象与断点供检查")
		}
		now, err := j.c.stat(s.Path)
		if err != nil {
			return nil, err
		}
		if !now.same(i) {
			return nil, fault("conflict", "回读期间目标已变化，保留断点")
		}
	}
	j.meter.phase.Store("完成")
	return fetchReceipt{Previous: j.input != nil && j.meter.reused.Load() > 0, Path: s.Path, Bytes: i.Size, SHA: s.SHA, ETag: i.ETag, Version: objectVersion(i.Version), Route: j.route, Verified: s.Verify,
		Downloaded: j.meter.download.Load(), Uploaded: j.meter.upload.Load(), Reused: j.meter.reused.Load()}, os.Remove(j.journal)
}
