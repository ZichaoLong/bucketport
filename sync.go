package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"
)

// An endpoint holds a resolved name. Never pass local names through path.Clean
// or let a control channel interpret a client-supplied local path.
type syncEnd struct {
	c    *Client
	root string
}

func (s syncEnd) name(rel string) string {
	if rel == "" {
		return s.root
	}
	if s.c == nil {
		return filepath.Join(s.root, filepath.FromSlash(rel))
	}
	return path.Join(s.root, rel)
}
func (s syncEnd) realm() string {
	if s.c == nil {
		return "local"
	}
	return s.c.h.Realm
}
func (s syncEnd) label() string {
	if s.c == nil {
		return "local:" + s.root
	}
	return "obs:" + s.root
}
func (s syncEnd) spaceRoot() bool {
	if s.c == nil {
		return filepath.Dir(s.root) == s.root
	}
	return s.c.h.space(s.root)
}
func (s syncEnd) parent(rel string, create bool) (*os.Root, string, error) {
	root, sub, leaf := s.root, path.Dir(rel), path.Base(rel)
	if rel == "" {
		root, sub, leaf = filepath.Dir(s.root), ".", filepath.Base(s.root)
	}
	if !localComponent(leaf) {
		return nil, "", fail("无效本地文件名 %q", leaf)
	}
	d, e := openUnderMode(root, sub, create)
	return d, leaf, e
}
func (c *Client) syncEndpoint(arg string) (syncEnd, func(), error) {
	none := func() {}
	kind, name := location(arg)
	if name == "" || kind == "obs" && strings.HasPrefix(name, "//") {
		return syncEnd{}, none, fail("请指定路径")
	}
	if kind == "local" {
		base, e := filepath.Abs(c.localPath(name))
		if e != nil {
			return syncEnd{}, none, e
		}
		dir, _, e := resolveLocalRoot(filepath.Dir(base))
		if e != nil {
			return syncEnd{}, none, e
		}
		if filepath.Dir(base) != base {
			base = filepath.Join(dir, filepath.Base(base))
		}
		return syncEnd{nil, base}, none, nil
	}
	remote, done := c, none
	var e error
	if kind == "obs" {
		name, e = c.path(name)
	} else {
		remote, name, done, e = c.endpoint(name)
	}
	if e != nil {
		return syncEnd{}, none, e
	}
	if name == "/" || name == "/home" || hiddenDatasetPath(name) || protectedShard(name) || within(name, path.Join(remote.h.Home, packSpace)) {
		done()
		return syncEnd{}, none, fail("请选择普通文件或目录，bundle 内部路径受保护")
	}
	return syncEnd{remote, name}, done, nil
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
func canonicalTime(v string) string {
	t, e := time.Parse(time.RFC3339Nano, v)
	if e != nil {
		return ""
	}
	return stamp(t)
}
func (i Info) fileTime() string {
	if v := canonicalTime(i.Mtime); v != "" {
		return v
	}
	return canonicalTime(i.Modified)
}
func applyStamp(dir *os.Root, leaf string, i Info) error {
	v := i.fileTime()
	if v == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return err
	}
	return dir.Chtimes(leaf, time.Now(), t)
}
func localInfo(st os.FileInfo) Info {
	return Info{Key: st.Name(), Size: st.Size(), Dir: st.IsDir(), Mtime: stamp(st.ModTime())}
}
func (s syncEnd) item(rel string) (Info, bool, error) {
	name := s.name(rel)
	if s.c == nil {
		var st os.FileInfo
		var e error
		if rel == "" {
			st, e = os.Lstat(name)
		} else {
			var d *os.Root
			var leaf string
			d, leaf, e = s.parent(rel, false)
			if e == nil {
				st, e = d.Lstat(leaf)
				d.Close()
			}
		}
		if errors.Is(e, os.ErrNotExist) {
			return Info{}, false, nil
		}
		if e != nil {
			return Info{}, false, e
		}
		if !st.IsDir() && !st.Mode().IsRegular() {
			return Info{}, false, fault("conflict", "拒绝符号链接或特殊文件 "+name)
		}
		return localInfo(st), true, nil
	}
	if rel == "" && s.spaceRoot() {
		return Info{Dir: true}, true, nil
	}
	i, e := s.c.stat(name)
	if e == nil {
		if i.Archive {
			return i, false, fail("受保护的旧归档 %q", name)
		}
		return i, true, nil
	}
	if !isCode(e, "not_found") {
		return i, false, e
	}
	pg, e := s.c.readPage(name, "", 1)
	if e != nil {
		return i, false, e
	}
	return Info{Dir: true}, pg.MarkerObject || len(pg.Entries) > 0 || pg.Next != "", nil
}

type syncResult struct {
	Route        string   `json:"route,omitempty"`
	Operation    string   `json:"operation"`
	Destination  string   `json:"destination"`
	Dry          bool     `json:"dry_run"`
	Scanned      int64    `json:"scanned"`
	Created      int64    `json:"created"`
	Updated      int64    `json:"updated"`
	Directories  int64    `json:"directories_created"`
	Skipped      int64    `json:"skipped"`
	Unchanged    int64    `json:"unchanged"`
	Ignored      int64    `json:"ignored"`
	Resumed      int64    `json:"resumed"`
	Verified     int64    `json:"verified"`
	Deleted      int64    `json:"deleted"`
	DeletedBytes int64    `json:"deleted_bytes"`
	DeletedDirs  int64    `json:"deleted_directories"`
	Bytes        int64    `json:"bytes"`
	Readback     int64    `json:"verification_bytes"`
	Conflicts    int64    `json:"conflicts"`
	Failed       int64    `json:"failed"`
	Seconds      float64  `json:"seconds"`
	Preview      []string `json:"preview,omitempty"`
	Issues       []string `json:"issues,omitempty"`
}

func (r syncResult) print() {
	title := r.Operation
	if r.Route == "client-relay" {
		title += " 经本设备中转"
	}
	if r.Dry {
		title += " 预演"
	}
	fmt.Printf("%s → %s  %.2fs\n扫描 %d   新增 %d   更新 %d   新目录 %d   传输 %s\n", title, r.Destination, r.Seconds, r.Scanned, r.Created, r.Updated, r.Directories, readableSize(r.Bytes))
	fmt.Printf("跳过 %d（快速匹配 %d，忽略已有 %d，恢复 %d）   核验 %d   冲突 %d   失败 %d\n", r.Skipped, r.Unchanged, r.Ignored, r.Resumed, r.Verified, r.Conflicts, r.Failed)
	if r.Deleted+r.DeletedDirs > 0 {
		fmt.Printf("删除 %d 个文件、%d 个目录，共 %s\n", r.Deleted, r.DeletedDirs, readableSize(r.DeletedBytes))
	}
	for _, v := range r.Preview {
		fmt.Println("  ", v)
	}
	for _, v := range r.Issues {
		fmt.Println("  ", v)
	}
	if r.Ignored+r.Unchanged > 0 {
		fmt.Println("跳过项没有核验内容，清理本地数据前请单独确认。")
	}
}

type syncPlan struct {
	relay, checksum                          bool
	opts                                     options
	embedded                                 map[string]string
	from, to                                 syncEnd
	owner                                    *Client
	op                                       string
	dry, overwrite, sizeOnly, ignore, mirror bool
	mu                                       sync.Mutex
	result                                   syncResult
	gate                                     sync.RWMutex
	policy                                   string
	interactive                              bool
	journal                                  *transferJournal
	record                                   *batchLog
	bundleID                                 string
	excludeBase                              string
	inventory                                treeFingerprint
	roots                                    [2]os.FileInfo
}

func (p *syncPlan) sample(action, rel string) {
	if p.dry && len(p.result.Preview) < 20 {
		p.result.Preview = append(p.result.Preview, fmt.Sprintf("%s %q", action, rel))
	}
}
func (p *syncPlan) problem(rel string, e error, conflict bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if conflict {
		p.result.Conflicts++
	} else {
		p.result.Failed++
	}
	// Terminal space faults are already returned with the failing path.
	if !isSpaceError(e) && len(p.result.Issues) < 20 {
		p.result.Issues = append(p.result.Issues, fmt.Sprintf("%q · %v", rel, e))
	}
}
func interactive(o options) bool {
	return !o.b["json"] && !o.b["dry-run"] && term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())) && term.IsTerminal(int(os.Stderr.Fd()))
}
func (c *Client) ask(msg string) (string, error) {
	return c.askWithNotice("", msg)
}

// Print a long target separately while progress is paused. The line editor
// only needs to redraw the short prompt, even on a split terminal.
func (c *Client) askWithNotice(notice, msg string) (string, error) {
	if p := c.progress; p != nil && p.terminal {
		p.mu.Lock()
		p.paused = true
		fmt.Fprint(os.Stderr, "\r\x1b[2K")
		p.mu.Unlock()
		defer func() { p.mu.Lock(); p.paused = false; p.mu.Unlock() }()
	}
	if notice != "" {
		if _, e := fmt.Fprintln(os.Stderr, notice); e != nil {
			return "", e
		}
	}
	var answer string
	var e error
	if c.shellEditor != nil {
		answer, e = c.shellEditor.read(msg, confirmInput)
	} else {
		fmt.Fprint(os.Stderr, msg)
		answer, e = bufio.NewReader(os.Stdin).ReadString('\n')
	}
	if e != nil {
		return "", e
	}
	return strings.TrimSpace(answer), nil
}
func (p *syncPlan) conflict(name string) (bool, error) {
	p.gate.Lock()
	defer p.gate.Unlock()
	for {
		switch p.policy {
		case "all":
			return true, nil
		case "skip":
			return false, nil
		case "stop":
			return false, fail("操作已停止")
		}
		if !p.interactive {
			return false, fault("exists", fmt.Sprintf("%q 已存在，覆盖请加 --overwrite", name))
		}
		a, e := p.owner.ask(fmt.Sprintf("%q 已存在。覆盖 [y]  全部覆盖 [a]  跳过 [n]  全部跳过 [s]  停止 [q] ", name))
		if e != nil {
			p.policy = "stop"
			return false, e
		}
		switch a {
		case "y":
			return true, nil
		case "n":
			return false, nil
		case "a":
			p.policy = "all"
		case "s":
			p.policy = "skip"
		case "q", "":
			p.policy = "stop"
		}
	}
}
func (p *syncPlan) validate(directory bool) error {
	a, b := p.from, p.to
	if a.c == nil && b.c == nil {
		return fail("至少需要一个 OBS 路径")
	}
	if b.c != nil {
		if hiddenDatasetPath(b.root) {
			return fail("目标是内部保留路径")
		}
		if p.op == "sync" && p.bundleID != "" && !p.opts.b["expand"] {
			if d, rel, e := b.c.findDataset(b.root); e != nil {
				return e
			} else if d != nil && rel != "" {
				return bundleReadOnly(d.root)
			}
		} else if err := b.c.writable(b.root); err != nil {
			return err
		}
		for k := path.Dir(b.root); !b.c.h.space(k); k = path.Dir(k) {
			if _, e := b.c.stat(k); e == nil {
				return fail("上级路径已有文件 %q", k)
			} else if !isCode(e, "not_found") {
				return e
			}
		}
	}
	if a.c != nil && b.c != nil {
		u, e := physicalDir(a.c, a.root)
		if e != nil {
			return e
		}
		v, e := physicalDir(b.c, b.root)
		if e != nil {
			return e
		}
		if err := p.checkRoute(u, v); err != nil {
			return err
		}
		if u.Bucket == v.Bucket && (strings.HasPrefix(u.Key, v.Key) || strings.HasPrefix(v.Key, u.Key)) {
			return fail("源与目标重叠")
		}
	}
	if p.op == "mv" {
		if a.spaceRoot() {
			return fail("不能移动根目录")
		}
		if a.c != nil {
			if _, e := a.c.s.Call(Request{Op: "allow-write", Path: a.root}); e != nil {
				return e
			}
		}
	}
	if p.op == "mv" && directory && a.c == nil && !p.dry {
		if err := guardDirectory(a.root, true); err != nil {
			return err
		}
	}
	if p.mirror && b.spaceRoot() {
		return fail("--delete 不能用于空间根目录")
	}
	return nil
}
func slashName(raw string) string {
	k, s := location(raw)
	if k == "local" {
		s = filepath.ToSlash(s)
	}
	return s
}
func (c *Client) syncCommand(args []string, o options) (any, error) {
	return c.transferCommand(args, o)
}
func (c *Client) transferCommand(args []string, o options) (out any, err error) {
	op := args[0]
	if len(args) != 3 {
		return nil, fail("用法 %s SOURCE TARGET", op)
	}
	if o.b["size-only"] && o.b["ignore-existing"] {
		return nil, fail("请选择 --size-only 或 --ignore-existing")
	}
	lk, _ := location(args[1])
	rk, _ := location(args[2])
	if (lk == "local" || rk == "local") && (lk == "" && !strings.Contains(args[1], ":/") || rk == "" && !strings.Contains(args[2], ":/") || lk == rk) {
		return nil, fail("跨空间写明两端，例如 cp local:./a obs:a")
	}
	if op == "sync" && (lk == "" && !strings.Contains(args[1], ":/") || rk == "" && !strings.Contains(args[2], ":/")) {
		return nil, fail("sync 请明确写出两端，例如 sync local:./data/ obs:data/")
	}
	src, closeS, e := c.syncEndpoint(args[1])
	if e != nil {
		return nil, e
	}
	defer closeS()
	dst, closeD, e := c.syncEndpoint(args[2])
	if e != nil {
		return nil, e
	}
	defer closeD()
	if dst.c == nil {
		defer func() { err = fileSpaceError(destinationSpace, dst.root, err) }()
	}

	if src.c == nil && dst.c == nil {
		return nil, fail("请用系统命令操作本地文件")
	}
	for _, remote := range []*Client{src.c, dst.c} {
		if remote != nil {
			remote.jobs = c.jobs
			remote.progress = c.progress
			remote.checkpoints = c.checkpoints
			defer clear(remote.pages)
		}
	}
	if o.b["checksum"] && (o.b["size-only"] || o.b["ignore-existing"]) {
		return nil, fail("--checksum 不能与快速跳过选项组合")
	}
	for _, pattern := range o.excludes {
		if _, e := path.Match(pattern, ""); e != nil || pattern == "" {
			return nil, fail("无效排除模式")
		}
	}
	p := &syncPlan{opts: o, checksum: o.b["checksum"], embedded: map[string]string{}, owner: c, from: src, to: dst, op: op, dry: o.b["dry-run"], overwrite: o.b["overwrite"], sizeOnly: o.b["size-only"], ignore: o.b["ignore-existing"], mirror: o.b["delete"], interactive: interactive(o)}
	p.result = syncResult{Operation: op, Dry: p.dry}
	start := time.Now()
	raw := slashName(args[1])
	trail := strings.HasSuffix(raw, "/")
	contents := path.Base(raw) == "." || strings.HasSuffix(strings.TrimRight(raw, "/"), "/.")
	if op == "mv" && contents {
		return nil, fail("mv 需要具体目录名")
	}
	if op == "sync" {
		if file, set := o.v["check-record"]; set {
			if len(o.v) != 1 || p.mirror || p.ignore || p.sizeOnly || p.dry {
				return nil, fail("--check-record 仅核对记录，请单独使用")
			}
			if !trail && !contents {
				leaf := path.Base(filepath.ToSlash(src.root))
				if !safeName(leaf) {
					return nil, fail("源名称无效")
				}
				p.to.root = dst.name(leaf)
			}
			p.result.Destination = p.to.label()
			return p.checkRecord(file)
		}
	}
	if dst.c != nil {
		if _, e := dst.c.s.Call(Request{Op: "allow-write", Path: dst.root}); e != nil {
			return nil, e
		}
	}
	if op == "mv" && src.c != nil {
		if _, e := src.c.s.Call(Request{Op: "allow-write", Path: src.root}); e != nil {
			return nil, e
		}
	}
	var d *dsRead
	var rel string
	var f dsFile
	if src.c != nil {
		d, rel, e = src.c.findDataset(src.root)
		if e != nil {
			return nil, e
		}
		if d != nil {

			f, e = d.lookup(rel)
			if e != nil {
				return nil, e
			}
		}
	}
	var si Info
	var ok bool
	if d != nil {
		si = Info{Dir: f.Dir, Size: f.Bytes}
		ok = true
	} else {
		si, ok, e = src.item("")
		if e != nil {
			return nil, e
		}
	}
	if !ok && op == "mv" && !p.dry {
		// A DELETE acknowledgement may have been lost, including the last
		// object under an implicit directory. Verify every frozen destination.
		slash := strings.HasSuffix(slashName(args[2]), "/")
		var state copyState
		if e = readJSON(c.state("transfers", p.journalKey(dst, contents, slash)), &state); e == nil && state.Cleaning {
			j, openErr := p.openJournal(dst, state.Directory, contents, slash)
			if openErr != nil {
				return nil, openErr
			}
			defer func() {
				if e := j.close(err == nil); err == nil {
					err = e
				}
			}()
			p.journal = j
			if !j.state.Cleaning {
				return nil, fail("任务状态已变化")
			}
			if err = p.validate(state.Directory); err != nil {
				return nil, err
			}
			p.result.Destination = p.to.label()
			err = p.cleanupMove(true)
			p.result.Seconds = time.Since(start).Seconds()
			return p.result, err
		}
	}
	if !ok {
		return nil, fault("not_found", "源不存在 "+src.label())
	}
	if !si.Dir && (op == "sync" || contents || trail) {
		return nil, fail("源不是目录")
	}
	if si.Dir && op == "cp" && !o.b["recursive"] {
		return nil, fail("复制目录请加 -r")
	}
	target, isTarget, e := dst.item("")
	if e != nil {
		return nil, e
	}
	targetSlash := strings.HasSuffix(slashName(args[2]), "/")
	if targetSlash && (isTarget && !target.Dir || !isTarget && !si.Dir) {
		return nil, fail("目标需要是已存在的目录")
	}
	include := op == "sync" && !trail && !contents || op != "sync" && isTarget && target.Dir && !contents
	if include {
		leaf := path.Base(filepath.ToSlash(src.root))
		if !safeName(leaf) {
			return nil, fail("源名称无效")
		}
		p.to.root = dst.name(leaf)
	}
	if d != nil && rel == "" {
		p.bundleID = d.m.id()
	}
	if p.op != "sync" && !p.dry {
		j, openErr := p.openJournal(dst, si.Dir, contents, targetSlash)
		if openErr != nil {
			return nil, openErr
		}
		p.journal = j
		defer func() {
			if e := j.close(err == nil); err == nil {
				err = e
			}
		}()
	}
	p.result.Destination = p.to.label()
	if err = p.validate(si.Dir); err != nil {
		return nil, err
	}
	if src.c != nil && dst.c != nil {
		p.result.Route = p.routeName()
	}
	dest, exists, e := p.to.item("")
	if e != nil {
		return nil, e
	}
	if exists && dest.Dir != si.Dir {
		return nil, fault("conflict", "文件和目录类型冲突")
	}
	if p.op == "mv" && si.Dir && exists && (p.journal == nil || !p.journal.resuming) {
		empty, e := p.to.empty()
		if e != nil {
			return nil, e
		}
		if !empty {
			return nil, fail("mv 不合并非空目录")
		}
	}
	if d != nil {
		if op != "sync" || dst.c != nil && rel == "" && !o.b["expand"] {
			return p.bundleTransfer(d, rel, f, o, exists)
		}
		p.from.c = memberClient(d)
	}

	if op == "sync" {
		if p.mirror {
			if err = p.checkRoots(true); err != nil {
				return nil, err
			}
		}
		if file, set := o.v["record"]; set {
			if p.dry {
				return nil, fail("--record 不能与 --dry-run 组合")
			}
			if err = p.openRecord(file); err != nil {
				return nil, err
			}
			defer func() {
				if e := p.record.close(err == nil); err == nil {
					err = e
				}
			}()
		}
	}
	label := "云内复制"
	if src.c == nil {
		label = "上传"
	} else if dst.c == nil {
		label = "下载"
	}
	if op == "sync" {
		label = "同步"
	}
	if p.dry {
		label = "预演" + label
	}
	c.progress.transfer(label, si.Dir)
	if p.journal != nil && p.journal.state.Cleaning {
		err = p.cleanupMove(true)
	} else if si.Dir {
		err = p.directory("", !exists)
	} else {
		err = p.process([]Info{si}, "", true, !exists)
	}
	if err == nil && p.journal != nil && !p.journal.state.Cleaning && p.journal.unseen != 0 {
		err = fail("已完成批次与当前目录不一致，已保留源和断点，请核对后查看 pending")
	}
	if err == nil && p.result.Failed+p.result.Conflicts == 0 {
		if p.mirror {
			err = p.prune()
		}
		if p.op == "mv" && !p.dry && !p.journal.state.Cleaning && p.result.Ignored == 0 {
			err = p.cleanupMove(false)
		}
	}
	if err != nil {
		if p.to.c == nil {
			err = fileSpaceError(destinationSpace, p.to.root, err)
		}
		p.problem(".", err, isCode(err, "conflict") || isCode(err, "exists"))
	}
	c.progress.scannedAll()
	p.result.Seconds = time.Since(start).Seconds()
	if err != nil && (!si.Dir || isSpaceError(err)) {
		if si.Dir && !p.dry {
			err = spaceState(err, "check_target", "目录可能已部分写入，请先核对目标。")
		}
		return p.result, err
	}
	if p.result.Failed+p.result.Conflicts > 0 {
		return p.result, fault("incomplete", "操作未完成，请核对摘要和目标后重试")
	}
	return p.result, nil
}
func (s syncEnd) empty() (bool, error) {
	if s.c != nil {
		pg, e := s.c.readPage(s.root, "", 1)
		return len(pg.Entries) == 0 && pg.Next == "", e
	}
	f, e := os.Open(s.root)
	if e != nil {
		return false, e
	}
	defer f.Close()
	_, e = f.Readdirnames(1)
	if e == io.EOF {
		return true, nil
	}
	return false, e
}
