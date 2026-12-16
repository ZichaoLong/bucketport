package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// A sync is one directed traversal. Never infer deletes from missing names.
// Keep one level of names, not an inventory of every object in both trees.
type syncEnd struct {
	c    *Client // nil for a local tree
	root string
}
type syncEntry struct {
	Info
	invalid bool
}
type syncResult struct {
	Dry         bool     `json:"dry_run"`
	Scanned     int64    `json:"scanned"`
	Created     int64    `json:"created"`
	Updated     int64    `json:"updated"`
	Skipped     int64    `json:"skipped"`
	Conflicts   int64    `json:"conflicts"`
	Failed      int64    `json:"failed"`
	Bytes       int64    `json:"bytes"`
	Directories int64    `json:"directories_created"`
	Readback    int64    `json:"verification_bytes"`
	Seconds     float64  `json:"seconds"`
	Preview     []string `json:"preview,omitempty"`
	Issues      []string `json:"issues,omitempty"`
}

func (r syncResult) print() {
	title, amount := "同步结束", "复制内容"
	if r.Dry {
		title, amount = "同步预演", "预计复制"
	}
	fmt.Printf("%s　%.2fs\n扫描 %d 个文件　新增 %d　更新 %d　跳过 %d　冲突 %d　失败 %d\n%s %s　核验回读 %s　新目录 %d\n", title, r.Seconds, r.Scanned, r.Created, r.Updated, r.Skipped, r.Conflicts, r.Failed, amount, readableSize(r.Bytes), readableSize(r.Readback), r.Directories)
	for _, x := range r.Preview {
		fmt.Println("  " + x)
	}
	if r.Dry && r.Created+r.Updated > int64(len(r.Preview)) {
		fmt.Println("  只显示部分计划变更。")
	}
	for _, x := range r.Issues {
		fmt.Println("  " + x)
	}
	if int64(len(r.Issues)) < r.Failed+r.Conflicts {
		fmt.Println("  只显示部分问题。请修复后重试。")
	}
}

type syncPlan struct {
	from, to       syncEnd
	dry, overwrite bool
	mu             sync.Mutex
	result         syncResult
}

func (p *syncPlan) problem(rel string, e error, conflict bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if conflict {
		p.result.Conflicts++
	} else {
		p.result.Failed++
	}
	if len(p.result.Issues) < 20 {
		p.result.Issues = append(p.result.Issues, fmt.Sprintf("%q · %v", rel, e))
	}
}
func (c *Client) syncEndpoint(arg string) (syncEnd, func(), error) {
	none := func() {}
	kind, name := location(arg)
	if name == "" || strings.HasPrefix(name, "//") && kind == "obs" {
		return syncEnd{}, none, fail("请指定同步目录")
	}
	if kind == "local" {
		base, _, e := resolveLocalRoot(c.localPath(name))
		return syncEnd{nil, base}, none, e
	}
	var remote *Client
	var dir string
	var closeFn func()
	var e error
	if kind == "obs" {
		remote = c
		closeFn = none
		dir, e = c.path(name)
	} else {
		alias, key, ok := strings.Cut(arg, ":")
		if !ok || !validAlias(alias) || !strings.HasPrefix(key, "/") {
			return syncEnd{}, none, fail("同步请写明两端，例如 sync local:./project obs:project")
		}
		remote, dir, closeFn, e = c.endpoint(arg)
	}
	if e != nil {
		return syncEnd{}, none, e
	}
	if dir == "/" || dir == "/home" || hiddenDatasetPath(dir) || protectedShard(dir) {
		closeFn()
		return syncEnd{}, none, fail("请选择普通目录")
	}
	return syncEnd{remote, dir}, closeFn, nil
}
func (p *syncPlan) validate() error {
	a, b := p.from, p.to
	if a.c == nil && b.c == nil {
		return fail("sync 至少需要一个 OBS 目录")
	}
	if b.c != nil {
		if e := b.c.writable(b.root); e != nil {
			return e
		}
	}
	if a.c != nil {
		d, _, e := a.c.findDataset(a.root)
		if e != nil {
			return e
		}
		if d != nil {
			return fail("请用 get -r 取回 bundle，或用 cp -r 复制整包")
		}
	}
	for _, x := range []syncEnd{a, b} {
		if x.c == nil || x.root == x.c.h.Home || x.root == "/public" {
			continue
		}
		for k := x.root; k != "/" && k != "/public" && k != x.c.h.Home && k != "/home"; k = path.Dir(k) {
			if _, e := x.c.stat(k); e == nil {
				return fail("同步目录与普通文件冲突 %q", k)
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
		if u.Region != v.Region {
			return fail("跨区域同步需先下载再上传，或使用云迁移工具")
		}
		if u.Bucket == v.Bucket && (strings.HasPrefix(u.Key, v.Key) || strings.HasPrefix(v.Key, u.Key)) {
			return fail("同步目录重叠")
		}
	}
	return nil
}
func (e syncEnd) list(rel string) (map[string]syncEntry, bool, error) {
	out := make(map[string]syncEntry)
	if e.c == nil {
		d, err := openUnderMode(e.root, rel, false)
		if errors.Is(err, os.ErrNotExist) {
			return out, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		defer d.Close()
		entries, err := fs.ReadDir(d.FS(), ".")
		if err != nil {
			return nil, false, err
		}
		for _, x := range entries {
			st, err := d.Lstat(x.Name())
			if err != nil {
				return nil, false, err
			}
			out[x.Name()] = syncEntry{Info: Info{Key: x.Name(), Dir: st.IsDir(), Size: st.Size()}, invalid: !st.IsDir() && !st.Mode().IsRegular()}
		}
		return out, true, nil
	}
	k := path.Join(e.root, rel)
	marker := ""
	exists := k == e.c.h.Home || k == "/public"
	for {
		a, err := e.c.s.Call(Request{Op: "ls", Path: k, Marker: marker, Limit: 1000})
		if err != nil {
			return nil, false, err
		}
		if a.Page == nil {
			return nil, false, fail("missing directory page")
		}
		exists = exists || a.Page.MarkerObject || len(a.Page.Entries) > 0
		for _, v := range a.Page.Entries {
			if !safeName(v.Key) {
				return nil, false, fail("invalid OBS path %q", v.Key)
			}
			if v.Key == datasetMarker {
				return nil, false, bundleReadOnly(k)
			}
			if _, ok := out[v.Key]; ok {
				return nil, false, fail("同名文件和目录 %q", v.Key)
			}
			out[v.Key] = syncEntry{Info: v}
		}
		if a.Page.Next == "" {
			return out, exists, nil
		}
		if a.Page.Next == marker {
			return nil, false, fail("repeated page marker")
		}
		marker = a.Page.Next
	}
}
func (p *syncPlan) dir(src, dst *Client, rel string, missing bool) error {
	a, ok, err := p.from.list(rel)
	if err != nil {
		return err
	}
	if !ok {
		return fault("not_found", "源目录不存在或已改变")
	}
	var b map[string]syncEntry
	if !missing {
		b, ok, err = p.to.list(rel)
		if err != nil {
			return err
		}
		missing = !ok
	}
	var files, dirs, names []string
	for k, x := range a {
		if !safeName(k) || hiddenDatasetPath(k) || protectedShard(k) || k == packSpace || strings.HasPrefix(k, ".bucketport-") && (strings.HasSuffix(k, ".lock") || strings.HasSuffix(k, ".part") || strings.HasSuffix(k, ".part.resume")) {
			return fail("不支持同步该内部路径 %q", path.Join(rel, k))
		}
		if x.Dir {
			dirs = append(dirs, k)
			names = append(names, k+"/")
		} else {
			files = append(files, k)
			names = append(names, k)
		}
	}
	if dst == nil {
		for k, x := range b {
			if _, same := a[k]; !same {
				if x.Dir {
					k += "/"
				}
				names = append(names, k)
			}
		}
		if err = checkLocalTree(names); err != nil {
			return err
		}
	}
	if missing {
		p.result.Directories++
		if !p.dry {
			if dst == nil {
				d, e := openUnder(p.to.root, rel)
				if e != nil {
					return e
				}
				d.Close()
			} else if len(a) == 0 {
				if _, e := dst.directoryCommand("mkdir", path.Join(p.to.root, rel)); e != nil {
					return e
				}
			}
		}
	}
	sort.Strings(files)
	sort.Strings(dirs)
	p.result.Scanned += int64(len(files))
	parent := src
	if parent == nil {
		parent = dst
	}
	if len(files) > 0 {
		parent.progress.scanning()
		_, err = parent.transferTree(func(yield func(treeFile) error) error {
			for _, k := range files {
				x := a[k]
				parent.progress.discover(x.Size)
				if e := yield(treeFile{local: path.Join(rel, k), key: k, size: x.Size, listed: x.Info}); e != nil {
					return e
				}
			}
			return nil
		}, func(worker *Client, f treeFile) (bool, error) {
			old, exists := b[f.key]
			issue := func(e error, conflict bool) (bool, error) {
				p.problem(f.local, e, conflict)
				// Report this file without counting it as verified or
				// cancelling unrelated work in the same directory.
				worker.activity.end(false, false)
				worker.activity = nil
				return false, nil
			}
			if a[f.key].invalid || old.invalid || old.Dir {
				return issue(fail("文件类型冲突或符号链接"), true)
			}
			se, de := p.from, p.to
			if src == nil {
				de.c = worker
			} else {
				se.c = worker
				if dst != nil {
					copy := *dst
					copy.pages = make(map[string]cachedPage)
					copy.slots = worker.slots
					copy.buffers = worker.buffers
					copy.dataWindow = worker.dataWindow
					copy.activity = worker.activity
					de.c = &copy
				}
			}
			skip, e := p.file(se, de, f, old.Info, exists)
			if e != nil {
				return issue(e, isCode(e, "exists") || isCode(e, "conflict"))
			}
			p.mu.Lock()
			if skip {
				p.result.Skipped++
			} else {
				if exists {
					p.result.Updated++
				} else {
					p.result.Created++
				}
				p.result.Bytes += f.size
				if p.dry && len(p.result.Preview) < 20 {
					action := "新增"
					if exists {
						action = "更新"
					}
					p.result.Preview = append(p.result.Preview, fmt.Sprintf("%s %q", action, f.local))
				}
			}
			p.mu.Unlock()
			return skip, nil
		})
		if err != nil {
			return err
		}
	}
	// Drop file entries before descending. Only directory names matter now.
	for _, k := range files {
		delete(a, k)
		delete(b, k)
	}
	for _, k := range dirs {
		sub := path.Join(rel, k)
		y, ok := b[k]
		if ok && !y.Dir {
			p.problem(sub, fail("目录与文件同名"), true)
			continue
		}
		if err := p.dir(src, dst, sub, !ok); err != nil {
			return fmt.Errorf("%q: %w", sub, err)
		}
	}
	return nil
}
func (e syncEnd) current(rel string, list Info) (Info, error) {
	if e.c == nil {
		return list, nil
	}
	k := path.Join(e.root, rel)
	i, err := e.c.stat(k)
	if err != nil {
		return i, err
	}
	if i.Size != list.Size || i.ETag != list.ETag || i.Modified != list.Modified {
		return i, fault("conflict", "目录扫描后对象发生变化")
	}
	if i.Archive {
		return i, fail("无法同步旧归档，请先导出")
	}
	return i, nil
}
func (p *syncPlan) digest(e syncEnd, rel string, v Info) (string, error) {
	if e.c != nil {
		if validDigest(v.SHA, 32) {
			return v.SHA, nil
		}
		// ETags can identify multipart or encrypted objects. They are never a
		// substitute for a content hash here.
		o := options{v: map[string]string{"etag": v.ETag}}
		if objectVersion(v.Version) != "" {
			o.v["version-id"] = v.Version
		}
		verifier := *e.c
		verifier.activity = nil // verification reads have a separate counter
		r, err := verifier.objectChecksum(path.Join(e.root, rel), o)
		if err == nil {
			p.mu.Lock()
			p.result.Readback += r.Bytes
			p.mu.Unlock()
		}
		return r.SHA, err
	}
	d, err := openUnderMode(e.root, path.Dir(rel), false)
	if err != nil {
		return "", err
	}
	defer d.Close()
	f, err := openRegularAt(d, path.Base(rel), os.O_RDONLY)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", err
	}
	if n != v.Size {
		return "", fault("conflict", "本地文件长度变化")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
func (p *syncPlan) file(s, d syncEnd, f treeFile, old Info, exists bool) (bool, error) {
	rel := f.local
	dst := path.Join(d.root, rel)
	src := path.Join(s.root, rel)
	if d.c != nil {
		if err := d.c.ordinaryObject(dst); err != nil {
			return false, err
		}
	}
	if d.c == nil && !p.dry && !exists && path.Base(src) != "manifest.json" && f.size > 0 && f.size <= 1<<20 && etagRE.MatchString(f.listed.ETag) {
		dir, e := openUnderMode(d.root, path.Dir(rel), false)
		if e != nil {
			return false, e
		}
		defer dir.Close()
		f.key = src
		return false, s.c.smallTreeFile(dir, path.Base(rel), f)
	}
	a, err := s.current(rel, f.listed)
	if err != nil {
		return false, err
	}
	if exists {
		b, e := d.current(rel, old)
		if e != nil {
			return false, e
		}
		if a.Size == b.Size {
			x, e := p.digest(s, rel, a)
			if e != nil {
				return false, e
			}
			y, e := p.digest(d, rel, b)
			if e != nil {
				return false, e
			}
			if strings.EqualFold(x, y) {
				return true, nil
			}
		}
		if !p.overwrite {
			return false, fault("conflict", "内容不同，已保留目标。确认更新请加 --overwrite")
		}
	}
	if d.c != nil {
		if err := d.c.checkLeaf(dst); err != nil {
			return false, err
		}
	}
	if p.dry {
		return false, nil
	}
	if s.c == nil {
		dir, e := openUnderMode(s.root, path.Dir(rel), false)
		if e != nil {
			return false, e
		}
		defer dir.Close()
		file, e := openRegularAt(dir, path.Base(rel), os.O_RDONLY)
		if e != nil {
			return false, e
		}
		defer file.Close()
		st, e := file.Stat()
		if e != nil {
			return false, e
		}
		if st.Size() != a.Size {
			return false, fault("conflict", "本地文件长度变化")
		}
		_, e = d.c.putOpened(file, filepath.Join(s.root, filepath.FromSlash(rel)), dst, exists, false)
		return false, e
	}
	if d.c == nil {
		dir, e := openUnderMode(d.root, path.Dir(rel), false)
		if e != nil {
			return false, e
		}
		defer dir.Close()
		_, e = s.c.getAt(src, dir, path.Base(rel), a, exists)
		return false, e
	}
	if err = nativeCopy(s.c, src, d.c, dst, a, exists); err != nil {
		return false, err
	}
	target, err := d.c.stat(dst)
	if err != nil {
		return false, err
	}
	if target.Size != a.Size || a.SHA != "" && target.SHA != a.SHA {
		return false, fail("复制结果不符")
	}
	s.c.activity.credited(a.Size)
	return false, nil
}

func (c *Client) syncCommand(args []string, o options) (any, error) {
	if len(args) != 3 {
		return nil, fail("用法 sync local:源目录 obs:目标目录 或反向")
	}
	from, closeS, e := c.syncEndpoint(args[1])
	if e != nil {
		return nil, e
	}
	defer closeS()
	to, closeD, e := c.syncEndpoint(args[2])
	if e != nil {
		return nil, e
	}
	defer closeD()
	if from.c == nil && to.c != c || to.c == nil && from.c != c {
		return nil, fail("本地与 OBS 之间请用 --profile 选择入口，路径写成 local: 与 obs:")
	}
	p := syncPlan{from: from, to: to, dry: o.b["dry-run"], overwrite: o.b["overwrite"]}
	p.result.Dry = p.dry
	start := time.Now()
	if e = p.validate(); e != nil {
		return nil, e
	}
	for _, remote := range []*Client{from.c, to.c} {
		if remote != nil {
			remote.jobs = c.jobs
			remote.progress = c.progress
			remote.checkpoints = c.checkpoints
			defer clear(remote.pages)
		}
	}
	if e = p.dir(from.c, to.c, "", false); e != nil {
		p.problem(".", e, false)
	}
	c.progress.scannedAll()
	p.result.Seconds = time.Since(start).Seconds()
	if p.result.Failed+p.result.Conflicts > 0 && !p.dry {
		return p.result, fault("incomplete", "同步未完成，已保留冲突和失败项，请查看摘要并重试")
	}
	if p.result.Failed > 0 {
		return p.result, fault("incomplete", "预演未完成，请查看摘要")
	}
	return p.result, nil
}
