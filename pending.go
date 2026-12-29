package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// No URLs, program arguments, credentials or upload IDs in the public view.
// Recompute the keyed journal name with this connection's realm before listing.
type locator struct{ Source, Target, Realm, Tag, Version, Modified string }
type movePlan struct {
	Pending    locator
	Generation string
	Files      []string
}
type pendingItem struct {
	plan     *tarPlan
	worker   string
	group    string
	remote   string
	children pendingList
	modified int64
	Progress string `json:"progress,omitempty"`
	Busy     bool   `json:"busy"`
	Bytes    int64  `json:"completed_bytes,omitempty"`
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Target   string `json:"target"`
	Advice   string `json:"next"`
	file     string
	token    string
	loc      locator
}
type pendingList []pendingItem

func (l pendingList) print() {
	if len(l) == 0 {
		fmt.Println("当前入口没有可继续或放弃的任务。用 cleanup --dry-run 查看后台回收情况。")
		return
	}
	for _, r := range l {
		fmt.Printf("%s  %-8s  %s\n    %s\n", r.ID, r.Kind, safeLabel(r.Target), r.Advice)
		if r.Progress != "" {
			fmt.Printf("    %s\n", r.Progress)
		}
		if r.Bytes > 0 {
			fmt.Printf("    已确认 %s\n", readableSize(r.Bytes))
		}
	}
	fmt.Println("pending show ID   查看任务     pending discard ID   放弃任务")
}
func (c *Client) inspectPending(p string) (r pendingItem, err error) {
	k := filepath.Base(filepath.Dir(p))
	r.file = p
	r.Advice = "重跑原命令可检查并恢复进度"
	var args []string
	var loc locator
	switch k {
	case "transfer-index":
		return c.orphanIndex(p)
	case "volume-exports":
		var s downloadState
		if err = readJSON(p, &s); err != nil {
			return
		}
		if !validDigest(s.ObjectID, 32) || !filepath.IsAbs(s.Target) {
			return r, fail("invalid volume checkpoint")
		}
		loc.Target = s.Target
		loc.Tag = s.ObjectID
		r.group = s.Group
		r.Kind = "export"
		r.Target = "local:" + s.Target
		r.token = fmt.Sprint(s.ObjectID, s.Birth, s.Device, s.Inode)
		args = []string{s.Target, s.ObjectID}
	case "volume-imports":
		var cp importReceipt
		if err = readJSON(p, &cp); err != nil {
			return
		}
		loc.Target = cp.Root
		r.token = cp.Instance
		r.Kind = "import"
		r.Advice = "等待其他迁移卷。重跑 bundle import 继续导入"
		args = []string{cp.Root}
	case "transfers":
		var state copyState
		if err = readJSON(p, &state); err != nil {
			return
		}
		r.group = state.Group
		r.Kind = "tree-" + state.Op
		r.Target = state.Dest
		r.token = state.ID
		loc = locator{Target: state.Dest, Tag: state.Key}
		args = []string{state.Key}
		if state.Cleaning {
			r.Advice = "目标已核验。重跑原命令完成源清理，放弃记录不会回滚"
		}
	case "streams", "fetches":
		var cp fetchState
		if err = readJSON(p, &cp); err != nil {
			return
		}
		r.group = cp.Group
		args = []string{cp.Path}
		r.Bytes = cp.Offset
		r.token = cp.ID
		if r.token == "" {
			r.token = cp.Integrity
		}
		r.Kind = "fetch"
		loc.Target = cp.Path
		if k == "streams" {
			r.Kind = "stream"
			r.Advice = "流不可续读。放弃此记录并重新生成"
		}
		if cp.SHA != "" {
			r.Advice = "已读完，发布或回读结果待核对。重跑原命令核对上次结果"
		}
		if cp.Published != nil {
			r.Advice = "已发布，回读待确认。重跑原命令核对"
		}
	case "uploads":
		var s uploadState
		if err = readJSON(p, &s); err != nil {
			return
		}
		loc = s.Pending
		r.group = s.Group
		args = []string{loc.Source, loc.Target}
		r.Kind = "upload"
		r.token = s.ID
	case "downloads":
		var s downloadState
		if err = readJSON(p, &s); err != nil {
			return
		}
		loc = s.Pending
		r.group = s.Group
		args = []string{loc.Source, s.Target, loc.Tag, loc.Version, loc.Modified}
		r.Kind = "download"
		if strings.HasPrefix(loc.Source, "restore:") {
			r.Kind = "restore"
			r.Advice = "恢复中断。清理临时文件后重跑原命令"
		}
		if s.Target == "" && s.Partial != "" {
			return r, fail("旧版临时文件缺少归属信息")
		}
		if strings.HasPrefix(loc.Source, "tar:") {
			r.Kind = "tar-local"
			r.plan = s.Plan
			if side, err := os.OpenRoot(filepath.Dir(s.Target)); err == nil {
				cp, err := readDownloadAt(side, ".bucketport-"+filepath.Base(p)+".part.resume")
				side.Close()
				if err == nil && cp.ObjectID == s.ObjectID && cp.Inode == s.Inode {
					r.Bytes = cp.Size
				}
			}
			r.Advice = "重跑原 tar 命令续传。源已变化时先放弃旧断点"
		}
		r.token = fmt.Sprint(s.ObjectID, s.Birth, s.Device, s.Inode)
		r.Target = "local:" + s.Target
		loc.Target = s.Target
	case "moves", "tree-moves":
		if k == "tree-moves" {
			var s movePlan
			if err = readJSON(p, &s); err != nil {
				return
			}
			loc = s.Pending
			r.token = s.Generation
			args = []string{loc.Source, loc.Realm, loc.Target}
		} else {
			var s moveRecord
			if err = readJSON(p, &s); err != nil {
				return
			}
			loc = s.Pending
			r.token = loc.Tag
			args = []string{loc.Source, loc.Realm, loc.Target, ""}
		}
		r.Kind = "mv"
		r.Advice += "。放弃记录不会回滚已经移动的文件"
	case "bundle-builds":
		var s buildJournal
		if err = readJSON(p, &s); err != nil {
			return
		}
		loc = s.Pending
		r.token = s.ID
		args = []string{loc.Target, loc.Source, loc.Tag}
		r.group = s.Group
		r.Kind = "bundle"
	case "tar-jobs":
		var j tarState
		if err = readJSON(p, &j); err != nil {
			return
		}
		if !j.valid() {
			return r, fail("tar 断点无效")
		}
		r.group = j.Group
		r.Kind = j.Action
		r.Target = j.Target
		r.token = j.ID
		loc = locator{Source: j.Source, Target: j.Target}
		args = []string{j.Action, j.Target}
		r.Advice = "重跑原命令核对并继续。放弃任务会保留已写出的文件"
	case "tar-runs":
		var s packRun
		if err = readJSON(p, &s); err != nil {
			return
		}
		loc = locator{Source: s.Source, Target: s.Target}
		r.token = s.Generation
		r.group = s.Group
		args = []string{s.Target}
		r.Kind = "tar"
	default:
		return
	}
	if loc.Target == "" || r.token == "" {
		return r, fail("断点缺少目标或任务标识")
	}
	if c.state(k, args...) == p {
		r.ID = digestID(k, filepath.Base(p), r.token)[:12]
		if r.Target == "" {
			r.Target = "obs:" + loc.Target
		}
		r.loc = loc
	}
	return
}
func (c *Client) localPending(a []string) (any, error) {
	if len(a) == 2 && (a[0] == "show" || a[0] == "discard") && strings.HasPrefix(a[1], "obs:") {
		return c.pendingImport(a[0], strings.TrimPrefix(a[1], "obs:"))
	}
	if len(a) != 0 && (len(a) != 2 || (a[0] != "show" && a[0] != "discard")) {
		return nil, fail("用法 pending [show ID | discard ID]")
	}
	done, e := c.useCheckpoints()
	if e != nil {
		return nil, e
	}
	defer done()
	list := pendingList{}
	retain := func(p string) {
		id := digestID("retained", p)[:12]
		if len(a) == 0 || a[1] == id {
			list = append(list, pendingItem{ID: id, Kind: "retained", Target: "本地断点", Advice: "记录无法核验，已保留。请检查断点盘和目录权限。"})
		}
	}
	files, e := scanCheckpointFiles(c.checkpointBase(), false, retain)
	if e != nil {
		return nil, e
	}
	for _, p := range files {
		if !strings.HasSuffix(p, ".json") {
			continue
		}
		r, e := c.inspectPending(p)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			retain(p)
			continue
		}
		if r.ID != "" && (len(a) == 0 || a[1] == r.ID) {
			if r.Kind == "export" || r.Kind == "download" || r.Kind == "tar-local" {
				lock := filepath.Join(filepath.Dir(r.loc.Target), ".bucketport-"+digestID("download-lock", filepath.Base(r.loc.Target))+".lock")
				if file, err := os.OpenFile(lock, os.O_RDWR, 0); err == nil {
					if tryLockFile(file) != nil {
						r.Busy = true
						r.Advice = "下载任务正在运行"
					}
					file.Close()
				}
			} else {
				done, err := fileLockWith(c.pendingLock(r), tryLockFile)
				if err != nil {
					r.Busy = true
					r.Advice = "任务或同组断点正在使用，请稍后查看"
				} else {
					done()
				}
			}
			r.Progress = r.live()
			if r.Progress != "" {
				r.Advice = "任务正在运行"
			}
			if st, er := os.Lstat(p); er == nil {
				r.modified = st.ModTime().Unix()
			}
			list = append(list, r)
		}
	}
	if len(a) == 0 {
		return list, nil
	}
	if len(list) != 1 {
		return nil, fail("未找到唯一的任务，请重新查看 pending")
	}
	if a[0] == "show" {
		return list, nil
	}
	r := list[0]
	if r.Busy {
		return nil, fail("任务正忙，未放弃传输")
	}
	if e = c.discardPending(r); e != nil {
		return nil, e
	}
	return "已清理 " + r.ID + "，已发布的文件保持原状", nil
}
func (c *Client) pendingLock(r pendingItem) string {
	if r.Kind == "orphan-index" {
		return lockPath(filepath.Join(c.checkpointBase(), "transfers", filepath.Base(r.file)))
	}
	return lockPath(r.file)
}
func (c *Client) discardPending(r pendingItem) error {
	if r.Kind == "retained" {
		return fail("无法核验断点，已保留")
	}
	p, l := r.file, r.loc
	switch r.Kind {
	case "import":
		_, err := c.pendingImportChecked("discard", l.Target, r.token)
		return err
	case "bundle":
		_, err := c.buildDataset(l.Source, l.Target, options{b: map[string]bool{"abort": true}, v: map[string]string{"shard-mib": l.Tag, "discard-id": r.token}}, false)
		return err
	case "tar":
		_, e := c.trackedPack(l.Source, l.Target, true, r.token)
		return e
	}
	var done func()
	var d *os.Root
	var e error
	if r.Kind == "export" || r.Kind == "download" || r.Kind == "tar-local" {
		var err error
		d, err = os.OpenRoot(filepath.Dir(l.Target))
		if err != nil {
			return err
		}
		defer d.Close()
		done, e = acquireDownload(d, filepath.Base(l.Target), tryLockFile)
	} else {
		done, e = fileLockWith(c.pendingLock(r), tryLockFile)
	}
	if e != nil {
		return busyCheckpoint("pending", e)
	}
	defer done()
	now, e := c.inspectPending(p)
	if e != nil {
		return e
	}
	if now.ID != r.ID {
		return fail("任务已改变，请重新查看 pending")
	}
	switch r.Kind {
	case "orphan-index":
		// inspectPending above rechecked that no journal appeared under the lock.
		return safeRemove(p)
	case "tar-upload", "tar-extract":
		var j tarState
		if e = readJSON(p, &j); e != nil {
			return e
		}
		if !j.valid() || j.ID != r.token || j.Target != r.Target {
			return fail("tar 任务已变化")
		}
		if e = c.abortTarPart(j); e != nil {
			return e
		}
	case "stream", "fetch":
		j := fetchJob{c: c, journal: p, cp: fetchState{Path: l.Target}}
		ok, err := j.load(true)
		if err != nil {
			return err
		}
		if !ok {
			return fail("传输记录已不存在")
		}
		_, e = j.abort()
		return e
	case "upload":
		_, e = c.s.Call(Request{Op: "abort", Path: l.Target, ID: r.token})
		if e != nil && !isCode(e, "not_found") {
			return e
		}
	case "export":
		var cp downloadState
		if e = readJSON(p, &cp); e != nil {
			return e
		}
		name := "." + filepath.Base(cp.Target) + "." + cp.ObjectID + ".partial"
		if cp.Partial != filepath.Join(d.Name(), name) || cp.ObjectID != l.Tag || cp.Target != l.Target {
			return fail("导出断点与目标不匹配")
		}
		if err := partialIdentity(d, name, cp); err == nil {
			if err = d.Remove(name); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	case "download", "tar-local", "restore":
		if r.Kind == "restore" {
			d, e = os.OpenRoot(filepath.Dir(l.Target))
			if e != nil {
				return e
			}
			defer d.Close()
		}
		var cp downloadState
		if e = readJSON(p, &cp); e != nil {
			return e
		}
		part := ".bucketport-" + filepath.Base(p) + ".part"
		if cp.Partial != filepath.Join(d.Name(), part) || !validDigest(cp.ObjectID, 32) {
			return fail("下载记录不匹配，保留文件")
		}
		if e = removeDownloadPartial(d, part, cp); e != nil {
			return e
		}
	case "tree-cp", "tree-mv":
		if err := safeRemove(c.state("transfer-index", l.Tag)); err != nil {
			return err
		}
	case "mv":
		if filepath.Base(filepath.Dir(p)) == "tree-moves" {
			var plan movePlan
			if e = readJSON(p, &plan); e != nil {
				return e
			}
			for _, k := range plan.Files {
				if e = safeRemove(c.state("moves", k, l.Realm, l.Target+strings.TrimPrefix(k, l.Source), plan.Generation)); e != nil {
					return e
				}
			}
			if e = safeRemove(c.state("tree-progress", l.Source, l.Realm, l.Target, plan.Generation)); e != nil {
				return e
			}
		}
	default:
		return fail("未知任务")
	}
	return os.Remove(p)
}
