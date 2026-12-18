package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Each writer owns an independent immutable tree. Only the small descriptor
// competes for the next sequence. Readers keep using their pinned tree.
func (m dsManifest) storage(root string) string {
	if m.Format == portableFormat {
		return path.Join(root, datasetObjects, "store", m.Instance)
	}
	if m.Generation == "" {
		return root
	} // first-generation content-addressed layout
	return path.Join(root, datasetObjects, "generations", m.Generation)
}
func (m dsManifest) id() string {
	if m.Generation == "" {
		return m.Root.Hash
	}
	return m.Generation
}
func revisionDir(root string) string { return path.Join(root, datasetObjects, "revisions") }

const lastRevision = 999999999999999999

func publicationKey(root string, n int64) string {
	if n == 0 {
		return path.Join(root, datasetMarker)
	}
	return path.Join(revisionDir(root), fmt.Sprintf("%018d", lastRevision-n))
}
func readPublication(c *Client, root string, n int64) (dsManifest, error) {
	var m dsManifest
	k := publicationKey(root, n)
	i, e := c.stat(k)
	if e != nil {
		return m, e
	}
	data, e := dsBytes(c, k, i, 16<<20)
	if e != nil {
		return m, e
	}
	return parsePublication(data, root, n)
}
func parsePublication(data []byte, root string, n int64) (dsManifest, error) {
	var m dsManifest
	if e := json.Unmarshal(data, &m); e != nil {
		return m, e
	}
	if err := m.validateParents(); err != nil {
		return m, err
	}
	if m.Format == portableFormat && (!validDigest(m.Instance, 16) || m.Root.Logical != m.Version || !validDigest(m.Root.Layout, 32)) {
		return m, fail("invalid portable bundle")
	}
	if (m.Format != portableFormat && m.Format != appendFormat && m.Format != datasetFormat && m.Format != jsonDatasetFormat && m.Format != legacyDatasetFormat) || m.Format != legacyDatasetFormat && (m.Statistics == nil || !m.Statistics.valid()) || !m.Root.valid() || !validDigest(m.Version, 32) || m.Files < 0 || m.Dirs < 0 || m.Bytes < 0 || m.Revision != n || m.Generation == "" && n != 0 || m.Generation != "" && !validDigest(m.Generation, 16) {
		return m, fail("invalid bundle descriptor at %s", root)
	}
	return m, nil
}
func latestPublication(c *Client, root string) (dsManifest, error) {
	m, e := readPublication(c, root, 0)
	if e != nil {
		return m, e
	}
	a, e := c.s.Call(Request{Op: "ls", Path: revisionDir(root), Limit: 1})
	if e != nil {
		return m, e
	}
	pg := a.Page
	if pg == nil {
		return m, fail("missing bundle revision list")
	}
	if len(pg.Entries) == 0 {
		return m, nil
	}
	seq, e := strconv.ParseInt(pg.Entries[0].Key, 10, 64)
	if e != nil || seq < 0 || seq >= lastRevision {
		return m, fail("invalid bundle revision")
	}
	return readPublication(c, root, lastRevision-seq)
}

type buildJournal struct {
	Group    string `json:",omitempty"`
	Instance string
	Intent   string
	Append   bool
	fresh    bool
	Pending  locator
	ID       string `json:"id"`
	Revision int64  `json:"revision"`
}

func (c *Client) beginBuild(root, source string, o options) (buildJournal, func(bool) error, error) {
	noop := func(bool) error { return nil }
	var j buildJournal
	var closeTask func(bool) error
	release, err := c.useCheckpoints()
	if err != nil {
		return j, noop, err
	}
	journal := c.state("bundle-builds", root, source, o.v["shard-mib"])
	acquire := lockFile
	if o.v["discard-id"] != "" {
		acquire = tryLockFile
	}
	unlock, err := fileLockWith(lockPath(journal), acquire)
	if err != nil {
		release()
		return j, noop, err
	}
	done := false
	finish := func(discard bool) error {
		if done {
			return nil
		}
		done = true
		defer release()
		defer unlock()
		if closeTask != nil {
			if err := closeTask(discard); err != nil {
				return err
			}
		}
		if discard {
			return os.Remove(journal)
		}
		return nil
	}
	layoutHash := ""
	if o.v["layout"] != "" && !o.b["abort"] {
		raw, e := os.ReadFile(o.v["layout"])
		if e != nil {
			return j, finish, e
		}
		layoutHash = dsHash(raw)
	}
	intent := digestID("v5", o.v["build-kind"], layoutHash, o.v["order"], fmt.Sprint(o.b["overwrite"], o.b["append"], o.b["samples"], o.b["remove-source"]))
	err = readJSON(journal, &j)
	if errors.Is(err, os.ErrNotExist) {
		if o.b["abort"] {
			return j, finish, fault("not_found", "当前客户端没有对应的构建断点")
		}
		m, e := latestPublication(c, root)
		if e == nil {
			if !o.b["overwrite"] && !o.b["append"] {
				return j, finish, fault("exists", "bundle 已存在。添加新文件用 bundle append，完整替换用 bundle replace，或另选路径")
			}
			if m.Format != portableFormat {
				return j, finish, fail("旧格式只读，请用 bundle repack 创建新包")
			}
			j.Instance = m.Instance
			j.Revision = m.Revision + 1
		} else if !isCode(e, "not_found") {
			return j, finish, e
		} else {
			if o.b["append"] || o.b["overwrite"] {
				return j, finish, fail("追加或替换需要已有 bundle，首批请直接 bundle create")
			}
			if _, err := c.stat(path.Join(importPrefix(root), "plan")); !isCode(err, "not_found") {
				if err != nil {
					return j, finish, err
				}
				return j, finish, fault("conflict", "目标有未完成的导入。请查看 pending show obs:"+root)
			}
			pg, err := c.list(root, "", 3, true)
			if err != nil {
				return j, finish, err
			}
			if pg.MarkerObject || pg.Next != "" {
				return j, finish, fail("目标目录已存在")
			}
			for _, i := range pg.Entries {
				if i.Key != datasetObjects || !i.Dir {
					return j, finish, fail("目标目录非空，请选择新路径")
				}
			}
			if _, err = c.stat(root); err == nil {
				return j, finish, fail("目标已存在普通文件")
			} else if !isCode(err, "not_found") {
				return j, finish, err
			}
		}
		j.Pending = locator{Source: source, Target: root, Tag: o.v["shard-mib"]}
		j.Intent = intent
		j.Append = o.b["append"]
		j.fresh = true
		j.ID = hexID()
		j.Group = c.taskGroup
		if j.Instance == "" {
			j.Instance = j.ID
		}
		err = writeJSON(journal, j)
	}
	if err == nil && !o.b["abort"] && (j.Append != o.b["append"] || j.Intent != intent) {
		return j, finish, fail("已有不同模式的构建断点，请先查看 pending")
	}
	if err == nil && (!validDigest(j.ID, 16) || !validDigest(j.Instance, 16) && !(o.b["abort"] && j.Instance == "") || j.Revision < 0 || j.Revision >= lastRevision) {
		err = fail("invalid bundle journal")
	}
	if expect := o.v["discard-id"]; err == nil && expect != "" && expect != j.ID {
		err = fail("任务已改变，请重新查看 pending")
	}
	if err == nil && !o.b["abort"] {
		if j.Revision > 0 {
			latest, e := latestPublication(c, root)
			if e != nil {
				return j, finish, e
			}
			if latest.Instance != j.Instance {
				return j, finish, fail("目标 bundle 已替换，请核对 pending")
			}
		}
		if c.h.Site && !c.h.Registry {
			return j, finish, fail("请先将共享站点服务升级到 v6")
		}
		if c.h.Registry {
			if _, err = c.s.Call(Request{Op: "bundle-reserve", Path: root}); err != nil {
				return j, finish, err
			}
		}
		if c.h.Tasks {
			_, closeTask, err = c.acquireJob(root, taskRef{Kind: "bundle", ID: j.ID, Group: j.Group, Instance: j.Instance, Revision: j.Revision})
			if err != nil {
				return j, finish, err
			}
		}
		c.progress.watch(journal, j.ID)
	}
	return j, finish, err
}

func (c *Client) retireBundle(name string, o options) (any, error) {
	root, e := c.path(name)
	if e != nil {
		return nil, e
	}
	if _, e = c.s.Call(Request{Op: "allow-write", Path: root}); e != nil {
		return nil, e
	}
	m, e := latestPublication(c, root)
	if e != nil {
		return nil, e
	}
	id := o.v["generation"]
	if id == "" || id == m.id() {
		return nil, fail("请用 --generation 指定已经停用的旧版本，当前版本不能回收")
	}
	if m.Format == portableFormat {
		return nil, fail("当前格式复用内容对象，不能按发布代删除。可用 bundle repack 另建紧凑副本。")
	}
	if slices.Contains(m.Parents, id) {
		return nil, fail("当前 bundle 仍引用该版本的分片，不能回收。可用 bundle repack 创建独立副本。")
	}
	for n := int64(0); n < m.Revision; n++ {
		old, err := readPublication(c, root, n)
		if err != nil {
			return nil, err
		}
		if old.id() != id {
			continue
		}
		roots := []string{old.storage(root)}
		if old.Generation == "" {
			roots = nil
			for _, kind := range []string{"pages", "samples", "shards", "probes", "summary"} {
				roots = append(roots, path.Join(root, datasetObjects, kind))
			}
		}
		count := 0
		for _, p := range roots {
			if !strings.HasPrefix(p, path.Join(root, datasetObjects)+"/") {
				return nil, fail("invalid generation")
			}
			keys, err := c.walk(p)
			if err != nil {
				return nil, err
			}
			count += len(keys)
			if !o.b["dry-run"] {
				if _, err = c.removePrivateTree(p); err != nil {
					return nil, err
				}
			}
		}
		return map[string]any{"generation": id, "objects": count, "dry_run": o.b["dry-run"]}, nil
	}
	return nil, fault("not_found", "未找到该 bundle 的旧版本")
}

// Cleanup walks only the fixed inventory, never files that appeared later.
// Each deletion reopens the original regular file under an anchored directory.
func (d *dsRead) cleanSource(src string) error {
	if _, e := d.verify(false); e != nil {
		return e
	}
	root, e := os.OpenRoot(src)
	if e != nil {
		return e
	}
	defer root.Close()
	d.client.progress.phase("核验并清理源", "文件", d.m.Files)
	n := 0
	return d.walk("", "", func(f dsFile) error {
		if f.Dir {
			return nil
		}
		d.client.progress.advance(1)
		if n%1024 == 0 {
			current, e := latestPublication(d.client, d.root)

			if e != nil {
				return e
			}
			if current.id() != d.m.id() {
				return fail("bundle 版本已变化，已停止清理")
			}
		}
		n++
		file, e := openRegularAt(root, f.Path, os.O_RDONLY)
		if errors.Is(e, os.ErrNotExist) {
			return nil
		}
		if e != nil {
			return e
		}
		defer file.Close()
		st, e := file.Stat()
		if e != nil {
			return e
		}
		before, e := fileIdentity(file, st)
		if e != nil {
			return e
		}
		if f.SourceID == "" || f.SourceID != digestID(fmt.Sprint(before)) {
			return fail("源文件身份已变化，保留 %s", f.Path)
		}
		digest, _, size, e := checksum(file)
		if e != nil {
			return e
		}
		if digest != f.Hash || size != f.Bytes {
			return fail("本地文件发生变化，已保留 %s", f.Path)
		}
		if e = file.Close(); e != nil {
			return e
		}
		after, e := pathIdentity(filepath.Join(root.Name(), filepath.FromSlash(f.Path)))
		if e != nil {
			return e
		}
		if after != before {
			return fail("本地文件身份发生变化，已保留 %s", f.Path)
		}
		return root.Remove(f.Path)
	})
}
func (c *Client) completeBuild(root, src string, m dsManifest, o options, finish func(bool) error) (any, error) {
	clear(c.pages)
	if o.b["remove-source"] {
		d := dsRead{root: root, m: m, client: c, pages: newPageCache(32 << 20)}
		if e := d.cleanSource(src); e != nil {
			return nil, e
		}
	}
	return datasetReport(root, m), finish(true)
}
func bundleReadOnly(root string) error {
	return fault("read_only", "obs:"+root+" 是 bundle，内部文件只读。请在外部创建副本，或使用 bundle append、bundle replace 发布新版本。")
}
