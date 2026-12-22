package main

import (
	"bytes"
	"context"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

func intOpt(o options, k string, def, minVal, maxVal int) (int, error) {
	s, set := o.v[k]
	if !set {
		return def, nil
	}
	n, e := strconv.Atoi(s)
	if e != nil || n < minVal || n > maxVal {
		return 0, fail("--%s must be between %d and %d", k, minVal, maxVal)
	}
	return n, nil
}
func safeName(s string) bool {
	return s != "" && s != "." && s != ".." && !badChars(s) && !strings.Contains(s, "/")
}
func safeRelative(s string) bool {
	if s == "" || strings.HasPrefix(s, "/") {
		return false
	}
	for _, v := range strings.Split(s, "/") {
		if !safeName(v) {
			return false
		}
	}
	return true
}
func (c *Client) walk(prefix string) ([]string, error) {
	var found []string
	e := c.walkEntries(prefix, func(k string, _ Info) error { found = append(found, k); return nil })
	return found, e
}
func (c *Client) walkEntries(prefix string, yield func(string, Info) error) error {
	var visit func(string) error
	visit = func(dir string) error {
		cursor := ""
		for {
			pg, e := c.readPage(dir, cursor, 1000)
			if e != nil {
				return e
			}
			if pg.MarkerObject && cursor == "" && !c.h.space(dir) {
				if e = yield(dir+"/", Info{Dir: true}); e != nil {
					return e
				}
			}
			for _, i := range pg.Entries {
				if !safeName(i.Key) {
					return fail("unsupported OBS path component in directory")
				}
				p := path.Join(dir, i.Key)
				if dir == "/home" && c.h.Site && p != c.h.Home {
					continue
				}
				if i.Dir {
					if e = visit(p); e != nil {
						return e
					}
				} else {
					if e = yield(p, i); e != nil {
						return e
					}
				}
			}
			cursor = pg.Next
			if cursor == "" {
				break
			}
		}
		return nil
	}
	return visit(prefix)
}
func (c *Client) remove(p string, recursive bool) (any, error) {
	if _, e := c.s.Call(Request{Op: "allow-write", Path: p}); e != nil {
		return nil, e
	}
	if e := c.ordinaryObject(p); e != nil {
		return nil, e
	}
	if c.h.space(p) {
		return nil, fail("不能删除空间根目录")
	}
	if !recursive {
		return c.deleteKeys([]string{p})
	}
	// Protect special objects across the whole subtree before the first
	// deletion. Large trees need another LIST pass, not an all-path journal
	// or temporary disk proportional to the number of names.
	const width = 1000
	var batches [][32]byte
	var keys []string
	var order, protected bool
	c.progress.phase("检查删除范围", "对象", 0)
	e := c.walkEntries(p, func(k string, _ Info) error {
		c.progress.advance(1)
		if k == path.Join(p, orderMarker) {
			order = true
		}
		if hiddenDatasetPath(k) || protectedShard(k) {
			protected = true
		}
		if err := c.ordinaryObject(k); err != nil {
			return err
		}
		if len(keys) == width {
			batches = append(batches, pageID(keys))
			keys = keys[:0]
		}
		keys = append(keys, k)
		return nil
	})
	if e != nil {
		return nil, e
	}
	if order {
		// A sampling manifest owns a small, explicit set of internal pages.
		_, index, err := openOrder(c, p)
		if err != nil {
			return nil, err
		}
		allowed := map[string]bool{path.Join(p, orderMarker): true}
		for _, v := range index.Pages {
			if !v.valid() {
				return nil, fail("invalid order page")
			}
			allowed[dsBlobPath(p, "samples", v.Hash)] = true
		}
		keys = nil
		if err = c.walkEntries(p, func(k string, _ Info) error {
			if !allowed[k] {
				return fail("采样清单目录还有其他对象，已保留")
			}
			keys = append(keys, k)
			return nil
		}); err != nil {
			return nil, err
		}
		return c.deleteKeys(keys)
	}
	if protected {
		return nil, fail("目录中含 bundle，已保留。请单独处理该 bundle")
	}
	if len(batches) == 0 {
		return c.deleteKeys(keys)
	}
	c.progress.phase("删除", "对象", int64(len(batches)*width+len(keys)))
	batches = append(batches, pageID(keys))
	keys = keys[:0]
	removed := 0
	flush := func() error {
		if len(batches) == 0 || pageID(keys) != batches[0] {
			return fail("目录清单已变化，停止删除")
		}
		if _, err := c.deleteBatch(keys); err != nil {
			return err
		}
		removed += len(keys)
		batches = batches[1:]
		keys = keys[:0]
		return nil
	}
	e = c.walkEntries(p, func(k string, _ Info) error {
		keys = append(keys, k)
		if len(keys) == width {
			return flush()
		}
		return nil
	})
	if e == nil && len(keys) > 0 {
		e = flush()
	}
	if e == nil && len(batches) != 0 {
		e = fail("目录清单已缩短")
	}
	if e != nil {
		return nil, fail("已删除完整批次中的 %d 个对象。%w", removed, e)
	}
	return removalResult{int64(removed)}, nil
}

// Only callers that proved ownership of the exact unpublished, retired,
// or staging prefix may remove private storage. Ordinary rm keeps its guard.
func (c *Client) removePrivateTree(p string) (any, error) {
	if !hiddenDatasetPath(p) || path.Clean(p) != p {
		return nil, fail("invalid internal prefix")
	}
	if _, err := c.s.Call(Request{Op: "allow-write", Path: p}); err != nil {
		return nil, err
	}
	keys, e := c.walk(p)
	if e != nil {
		return nil, e
	}
	return c.deleteKeys(keys)
}
func (c *Client) removePublication(d *dsRead) (any, error) {
	root := d.root
	if _, e := c.s.Call(Request{Op: "allow-write", Path: root}); e != nil {
		return nil, e
	}
	marker := publicationKey(root, 0)
	files, e := c.walk(root)
	if e == nil && c.h.Registry && d.m.Format == portableFormat {
		var rest []string
		rest, e = c.walk(path.Join(root, datasetObjects))
		files = append(files, rest...)
	}
	if e != nil {
		return nil, e
	}
	keys := make([]string, 0, len(files))
	for _, key := range files {
		if key == marker {
			continue
		}
		if !strings.HasPrefix(key, path.Join(root, datasetObjects)+"/") {
			return nil, fail("bundle 同级还有其他对象，已保留")
		}
		keys = append(keys, key)
	}
	latest, e := latestPublication(c, root)
	if e != nil {
		return nil, e
	}
	if latest.id() != d.m.id() {
		return nil, fault("conflict", "bundle 已改变，未删除")
	}
	i, e := c.stat(marker)
	if e != nil {
		return nil, e
	}
	if _, e = c.s.Call(Request{Op: "delete", Path: marker, Expected: &i}); e != nil {
		return nil, e
	}
	ret, e := c.deleteKeys(keys)
	if e != nil {
		return nil, fail("已撤下 bundle，仍有内部对象待清理。%w", e)
	}
	if c.h.Registry && d.m.Format == portableFormat {
		if _, e = c.s.Call(Request{Op: "bundle-release", Path: root}); e != nil {
			return nil, e
		}
	}
	return removalResult{ret.Removed + 1}, nil
}
func (c *Client) deleteKeys(files []string) (*removalResult, error) {
	c.progress.phase("删除", "对象", int64(len(files)))
	return c.deleteBatch(files)
}
func (c *Client) deleteBatch(files []string) (*removalResult, error) {
	var removed atomic.Int64
	e := parallelParts(c, len(files), func(worker *Client, k int) error {
		f := files[k]
		i, err := worker.stat(f)
		if err != nil {
			return err
		}
		if _, err = worker.s.Call(Request{Op: "delete", Path: f, Expected: &i}); err != nil {
			return err
		}
		removed.Add(1)
		c.progress.advance(1)
		return nil
	})
	if e != nil {
		clear(c.pages)
		return nil, fail("removed %d objects: %w", removed.Load(), e)
	}
	clear(c.pages)
	return &removalResult{int64(len(files))}, nil
}

func localMatchesAt(dir *os.Root, name string, remote Info) (bool, error) {
	file, e := openRegularAt(dir, name, os.O_RDONLY)
	if e != nil {
		return false, e
	}
	defer file.Close()
	st, e := file.Stat()
	if e != nil {
		return false, e
	}
	if !st.Mode().IsRegular() || st.Size() != remote.Size {
		return false, nil
	}
	sha, md, _, e := checksum(file)
	if e != nil {
		return false, e
	}
	if remote.SHA != "" {
		return sha == remote.SHA, nil
	}
	return validDigest(remote.ETag, 16) && strings.EqualFold(remote.ETag, md5Hex(md)), nil
}

type treeFile struct {
	local, key, name string
	size             int64
	listed           Info
}
type treeProducer func(func(treeFile) error) error

// Allow metadata lookups, checks and fsync to overlap without changing
// the number of simultaneous object bodies authorized by --jobs.
func transferWindows(jobs int) (int, chan struct{}) {
	width := min(16, max(1, jobs))
	count := width
	if width > 1 {
		count = min(32, width*2)
	}
	return count, make(chan struct{}, width)
}

func (c *Client) transferTree(produce treeProducer, transfer func(*Client, treeFile) (bool, error)) (int, error) {
	parent := c.commandContext
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	tasks := make(chan treeFile)
	var workers sync.WaitGroup
	var once sync.Once
	var first error
	var done atomic.Int64
	stop := func(err error) { once.Do(func() { first = err; cancel() }) }
	slots := make(chan struct{}, min(16, max(1, c.jobs)))
	// Small files spend much of their time on metadata and fsync. Overlap
	// that work while independently limiting actual transfers, including
	// multipart PUT and GET, to the requested width.
	count, window := transferWindows(cap(slots))
	for range count {
		workers.Add(1)
		go func() {
			defer workers.Done()
			worker := *c
			worker.slots = slots
			worker.dataWindow = window
			worker.pages = map[string]cachedPage{}
			for task := range tasks {
				if ctx.Err() != nil {
					return
				}
				small := task.size > 0 && task.size <= 1<<20
				if !small {
					select {
					case slots <- struct{}{}:
					case <-ctx.Done():
						return
					}
				}
				if ctx.Err() != nil {
					if !small {
						<-slots
					}
					return
				}
				worker.activity = c.progress.start(task.name, task.size)
				skip, err := transfer(&worker, task)
				worker.activity.end(err == nil, skip)
				if !small {
					<-slots
				}
				if err != nil {
					stop(err)
					return
				}
				done.Add(1)
			}
		}()
	}
	err := produce(func(f treeFile) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case tasks <- f:
			return nil
		}
	})
	if err != nil {
		stop(err)
	}
	close(tasks)
	workers.Wait()
	if first == nil {
		first = c.cancelled()
	}
	clear(c.pages)
	return int(done.Load()), first
}

// Reuse the listing only for the conditional GET. Its ETag does not replace
// the version, size and digest checks against the current object before publish.
func (c *Client) smallTreeFile(dir *os.Root, name string, f treeFile) (Info, string, error) {
	unlock, err := downloadLock(dir, name)
	if err != nil {
		return Info{}, "", err
	}
	defer unlock()
	buf := make([]byte, f.size)
	actual := checksumReceipt{listed: true}
	if err = c.readBlockInto(f.key, f.listed, 0, buf, &actual); err != nil {
		return Info{}, "", err
	}
	current, err := c.stat(f.key)
	if err != nil {
		return Info{}, "", err
	}
	sha := dsHash(buf)
	if current.Size != f.size || current.ETag != actual.ETag || objectVersion(current.Version) != objectVersion(actual.Version) || current.Modified != f.listed.Modified || current.SHA != "" && current.SHA != sha {
		return Info{}, "", fault("conflict", "source changed or checksum mismatch during download")
	}
	if err = c.publishMember(dir, name, restoreMember{Size: f.size, SHA: sha, Mode: 0600}, bytes.NewReader(buf), false); err != nil {
		return Info{}, "", err
	}
	return current, sha, applyStamp(dir, name, current)
}

type placement struct{ Region, Bucket, Key string }
type moveRecord struct {
	Pending locator
	Source  Info
	Dest    *Info
}

func (c *Client) endpoint(input string) (*Client, string, func(), error) {
	alias, p, ok := qualified(input)
	if !ok {
		if strings.Contains(input, ":/") && !strings.HasPrefix(input, "/") {
			return nil, "", nil, fail("无效入口路径")
		}
		p, e := c.path(input)
		return c, p, func() {}, e
	}
	target, e := namedEntry(alias)
	if e != nil {
		return nil, "", nil, e
	}
	p, e = c.path(p)
	if e != nil {
		return nil, "", nil, e
	}
	if target == c.target || alias == "system" && c.target.Host != "" {
		return c, p, func() {}, nil
	}
	other, e := openClient(target)
	if e != nil {
		return nil, "", nil, e
	}
	other.checkpoints = c.checkpoints
	other.taskGroup = c.taskGroup
	other.commandContext = c.commandContext
	return other, p, func() { other.s.Close() }, nil
}
func physical(c *Client, p string, write bool) (placement, error) {
	op := "locate"
	if write {
		op = "locate-write"
	}
	a, e := c.s.Call(Request{Op: op, Path: p})
	if e != nil {
		return placement{}, e
	}
	if a.Location == nil {
		return placement{}, fail("missing placement")
	}
	return *a.Location, nil
}
func physicalDir(c *Client, p string) (placement, error) {
	a, e := c.s.Call(Request{Op: "locate-dir", Path: p})
	if e != nil {
		return placement{}, e
	}
	if a.Location == nil {
		return placement{}, fail("missing placement")
	}
	return *a.Location, nil
}
func sameControl(a, b *Client) bool {
	return baseSession(a.s) == baseSession(b.s) || a.h.Registry && b.h.Registry && a.h.Station != "" && a.h.Station == b.h.Station && a.h.Realm == b.h.Realm
}

func nativeCopy(src *Client, sp string, dst *Client, dp string, origin Info, ow bool) error {
	if sameControl(src, dst) {
		_, e := dst.s.Call(Request{Op: "copy", Path: sp, To: dp, Expected: &origin, Overwrite: ow})
		return e
	}
	from, e := physical(src, sp, false)
	if e != nil {
		return e
	}
	to, e := physical(dst, dp, true)
	if e != nil {
		return e
	}
	if from == to {
		return fail("source and destination identify the same object")
	}
	if from.Region != to.Region {
		return fault("route", "regions differ; explicitly download/upload on your chosen client or use an authorized cloud migration")
	}
	var personal *Backend
	if b, ok := baseSession(dst.s).(*Backend); ok {
		personal = b
	} else if b, ok := baseSession(src.s).(*Backend); ok {
		personal = b
	}
	if personal == nil {
		return fault("route", "no personal identity available to authorize both ends of native copy")
	}
	p := personal.cloud.profile
	p.Region = to.Region
	p.Bucket = to.Bucket
	target, e := openCloud(p, personal.cloud.keys, false)
	if e != nil {
		return e
	}
	p.Bucket = from.Bucket
	source := &Cloud{profile: p}
	return target.copyFrom(source, from.Key, to.Key, origin, ow)
}
