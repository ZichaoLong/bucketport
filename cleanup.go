package main

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

type importReceipt struct{ Root, Instance string }

func (c *Client) rememberImport(root string, s importState, finished bool) error {
	p := c.state("volume-imports", root)
	if finished {
		var old importReceipt
		if e := readJSON(p, &old); errors.Is(e, os.ErrNotExist) {
			return nil
		} else if e != nil {
			return e
		}
		if old.Instance != s.Instance {
			return fail("导入身份已变化")
		}
		return safeRemove(p)
	}
	return writeCheckpoint(p, importReceipt{Root: root, Instance: s.Instance})
}

// Merge journal rows and durable site records by operation. Retain the
// underlying immutable identity for every subsequent recheck.
func (c *Client) tasks(system bool) (pendingList, error) {
	return c.taskInventory(system, nil)
}
func (c *Client) taskInventory(system bool, report *cleanupSummary) (pendingList, error) {
	var entries pendingList
	if system {
		var e error
		entries, e = managedTasks("", "")
		if e != nil {
			return nil, e
		}
	} else {
		v, e := c.localPending(nil)
		if e != nil {
			return nil, e
		}
		entries = v.(pendingList)
	}
	if c.h.Tasks {
		a, e := c.s.Call(Request{Op: "task-list", Overwrite: system})
		if e != nil {
			return nil, e
		}
		if report != nil {
			report.Reclaiming = a.Reclaiming
		}
		for _, t := range a.Tasks {
			advice := "可在原客户端重试，或在此放弃云端任务"
			if t.Kind == "import" {
				advice = "分卷导入尚未收齐。pending show obs:" + safeLabel(t.Target) + " 查看缺卷"
			}
			if t.Busy {
				advice = "任务正在运行"
			}
			entries = append(entries, pendingItem{ID: digestID(t.ID)[:12], remote: t.ID, group: t.Group, Kind: t.Kind, Target: "obs:" + t.Target, Busy: t.Busy, Advice: advice, modified: t.Updated})
		}
	}
	groups := map[string]int{}
	out := pendingList{}
	for _, v := range entries {
		k := v.group
		if !validDigest(k, 16) {
			k = v.ID
		}
		i, ok := groups[k]
		if !ok {
			i = len(out)
			groups[k] = i
			out = append(out, v)
		}
		x := &out[i]
		if strings.HasPrefix(v.Kind, "tree-") || strings.HasPrefix(v.Kind, "tar-") || v.Kind == "bundle" || v.Kind == "import" {
			x.Kind = v.Kind
			x.Target = v.Target
			x.Advice = v.Advice
		}
		if s := v.Progress; s != "" {
			x.Progress = s
		}
		x.Busy = x.Busy || v.Busy
		x.modified = max(x.modified, v.modified)
		if v.group != "" {
			x.ID = digestID("pending", k)[:12]
		}
		x.children = append(x.children, v)
	}
	slices.SortFunc(out, func(a, b pendingItem) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}
func (c *Client) discardGroup(x pendingItem, system bool) error {
	_, err := c.clearGroup(x, system)
	return err
}
func (c *Client) clearGroup(x pendingItem, system bool) (queued bool, err error) {
	if x.Kind == "retained" {
		return false, fail("无法核验断点，已保留")
	}
	if x.Busy {
		return false, fault("busy", "任务正在使用，请稍后再试")
	}
	for _, v := range x.children {
		if v.remote != "" {
			a, e := c.s.Call(Request{Op: "task-discard", ID: v.remote, Overwrite: system})
			if e != nil {
				return queued, e
			}
			queued = queued || a.Reclaiming > 0
		}
	}
	// Child uploads/downloads first, the outer resume record last.
	slices.SortStableFunc(x.children, func(a, b pendingItem) int { return strings.Compare(a.Kind, b.Kind) * -1 })
	for _, v := range x.children {
		if v.remote != "" {
			continue
		}
		if system {
			if _, err := managedTasks(v.worker, v.ID); err != nil {
				return queued, err
			}
			continue
		}
		if _, err := c.localPending([]string{"discard", v.ID}); err != nil {
			if _, e := os.Lstat(v.file); !errors.Is(e, os.ErrNotExist) {
				return queued, err
			}
		}
	}
	return queued, nil
}
func (c *Client) pending(a []string) (any, error) {
	if len(a) == 2 && strings.HasPrefix(a[1], "obs:") {
		return c.localPending(a)
	}
	if len(a) > 0 && (len(a) != 2 || a[0] != "show" && a[0] != "discard") {
		return nil, fail("用法 pending [show ID | discard ID]")
	}
	rows, e := c.tasks(false)
	if e != nil {
		return nil, e
	}
	if len(a) == 0 {
		return rows, nil
	}
	matches := pendingList{}
	for _, x := range rows {
		if a[1] == x.ID {
			matches = append(matches, x)
		}
	}
	if len(matches) != 1 {
		return nil, fail("未找到唯一的任务，请重新查看 pending")
	}
	if a[0] == "show" {
		return matches, nil
	}
	queued, e := c.clearGroup(matches[0], false)
	if e != nil {
		return nil, e
	}
	if queued {
		return "已放弃 " + a[1] + "，站点正在后台回收或复查。已发布文件保持原状。", nil
	}
	return "已清理 " + a[1] + "，已发布的文件保持原状", nil
}

type cleanupSummary struct {
	Retained     int      `json:"retained"`
	RetainedUIDs []string `json:"retained_uids,omitempty"`
	Reclaiming   int      `json:"reclaiming"`
	Queued       int      `json:"queued"`
	Preview      bool     `json:"preview"`
	Stopped      int      `json:"interrupted"`
	Busy         int      `json:"busy"`
	Imports      int      `json:"imports"`
	Removed      int      `json:"removed"`
	Failed       int      `json:"failed"`
}

func (r cleanupSummary) print() {
	if r.Retained > 0 {
		fmt.Printf("无法核验 %d 项，已保留。", r.Retained)
		if len(r.RetainedUIDs) > 0 {
			fmt.Printf(" 涉及 UID %s。", strings.Join(r.RetainedUIDs, ", "))
		}
		fmt.Println()
	}
	if r.Reclaiming > 0 {
		fmt.Printf("检查时站点已有 %d 条记录在后台回收或复查。\n", r.Reclaiming)
	}
	if r.Preview {
		fmt.Printf("预览  中断 %d 项，分卷导入 %d 项，跳过活动任务 %d 项。未执行清理。\n", r.Stopped, r.Imports, r.Busy)
		return
	}
	fmt.Printf("已清理 %d 项，跳过活动任务 %d 项。已发布文件保持原状。\n", r.Removed, r.Busy)
	if r.Queued > 0 {
		fmt.Printf("另有 %d 项已放弃，站点将在后台继续回收或复查。\n", r.Queued)
	}
	if r.Failed > 0 {
		fmt.Printf("清理失败 %d 项，请检查后重试。\n", r.Failed)
	}
	if r.Imports > 0 {
		fmt.Printf("保留了 %d 项未完成的分卷导入。\n", r.Imports)
	}
}
func cleanupCutoff(o options) (int64, error) {
	age, has := o.v["older-than"]
	if !o.b["system"] {
		if has || o.b["all"] {
			return 0, fail("全站清理需要 --system")
		}
		return 0, nil
	}
	if o.b["all"] == has {
		return 0, fail("请指定 --system --all 或 --system --older-than 30d")
	}
	if !has {
		return 0, nil
	}
	n, e := strconv.Atoi(strings.TrimSuffix(age, "d"))
	if e != nil || n < 1 || n > 36500 || age != strconv.Itoa(n)+"d" {
		return 0, fail("请输入天数，例如 --older-than 30d")
	}
	return time.Now().Add(-time.Duration(n) * 24 * time.Hour).Unix(), nil
}
func (c *Client) enumerate(system bool, cut int64) (pendingList, cleanupSummary, error) {
	var r cleanupSummary
	rows, e := c.taskInventory(system, &r)
	var ready pendingList
	for _, x := range rows {
		if x.Kind == "retained" {
			r.Retained++
			if x.worker != "" && !slices.Contains(r.RetainedUIDs, x.worker) {
				r.RetainedUIDs = append(r.RetainedUIDs, x.worker)
			}
			continue
		}
		if x.Busy {
			r.Busy++
			continue
		}
		if cut > 0 && (x.modified == 0 || x.modified > cut) {
			continue
		}
		if x.Kind == "import" {
			r.Imports++
		} else {
			r.Stopped++
		}
		ready = append(ready, x)
	}
	return ready, r, e
}
func (c *Client) applyCleanup(rows pendingList, system, imports bool, r *cleanupSummary) error {
	var first error
	for _, x := range rows {
		if x.Kind == "import" && !imports {
			continue
		}
		if queued, e := c.clearGroup(x, system); e != nil {
			r.Failed++
			if first == nil {
				first = fmt.Errorf("%s: %w", x.ID, e)
			}
		} else {
			if queued {
				r.Queued++
			} else {
				r.Removed++
			}
			if x.Kind == "import" {
				r.Imports--
			}
		}
	}
	return first
}
func (c *Client) cleanup(o options) (any, error) {
	system := o.b["system"]
	if system && (!c.h.Manager || !c.h.Tasks || c.target.Profile != "system" || os.Geteuid() != 0) {
		return nil, fail("站点管理请用 root 在服务器执行")
	}
	cut, e := cleanupCutoff(o)
	if e != nil {
		return nil, e
	}
	rows, r, e := c.enumerate(system, cut)
	if e != nil {
		return nil, e
	}
	imports := o.b["include-imports"]
	if o.b["dry-run"] || !interactive(o) && !o.b["yes"] {
		r.Preview = true
		return r, nil
	}
	if !o.b["yes"] && r.Stopped+r.Imports > 0 {
		fmt.Fprintf(os.Stderr, "中断 %d 项，运行中 %d 项已跳过。已发布文件保留，放弃后需重新传输。\n", r.Stopped, r.Busy)
		prompt := "确认清理？[y/N] "
		if r.Imports > 0 {
			fmt.Fprintf(os.Stderr, "另有 %d 项分卷导入尚未收齐。\n", r.Imports)
			if imports {
				prompt = "确认连同分卷导入一起清理？[y/N] "
			} else {
				prompt = "y 保留导入，all 全部清理，回车取消 "
			}
		}
		reply, err := c.ask(prompt)
		if err != nil || reply != "y" && !(r.Imports > 0 && reply == "all") {
			return "已取消", nil
		}
		imports = imports || reply == "all"
	}
	if e = c.applyCleanup(rows, system, imports, &r); e != nil {
		return r, fmt.Errorf("保留 %d 项待重试，%w", r.Failed, e)
	}
	if r.Retained > 0 {
		return r, fail("部分断点无法核验，已保留")
	}
	return r, nil
}

// The worker returns opaque group and journal identities, never local names.
// Deletion re-opens exactly the selected journal with the account's own UID.
func localTaskWorker(id string) error {
	c, e := openClient(entry{Profile: "system"})
	if e != nil {
		return e
	}
	defer c.s.Close()
	if id != "" {
		if !validDigest(id, 6) {
			return fail("invalid task identifier")
		}
		_, e = c.localPending([]string{"discard", id})
		if e != nil {
			return e
		}
		return emit([]taskView{}, true)
	}
	v, e := c.localPending(nil)
	if e != nil {
		return e
	}
	rows := []taskView{}
	for _, r := range v.(pendingList) {
		group := r.group
		if group == "" {
			group = r.ID
		}
		rows = append(rows, taskView{ID: r.ID, Kind: r.Kind, Group: digestID(c.h.Realm, group)[:32], Updated: r.modified, Busy: r.Busy})
	}
	return emit(rows, true)
}
