package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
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
			if pg.MarkerObject && cursor == "" && dir != "/public" && dir != c.h.Home {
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
	files := []string{p}
	var e error
	if recursive {
		if p == "/" || p == "/home" {
			return nil, fail("choose a concrete home or public prefix")
		}
		files, e = c.walk(p)
		if e != nil {
			return nil, e
		}
	}
	if recursive {
		for _, k := range files {
			if k != path.Join(p, orderMarker) {
				continue
			}
			_, order, err := openOrder(c, p)
			if err != nil {
				return nil, err
			}
			allowed := map[string]bool{k: true}
			for _, v := range order.Pages {
				if !v.valid() {
					return nil, fail("invalid order page")
				}
				allowed[dsBlobPath(p, "samples", v.Hash)] = true
			}
			for _, f := range files {
				if !allowed[f] {
					return nil, fail("采样清单目录还有其他对象，已保留")
				}
			}
			return c.deleteKeys(files)
		}
	}
	for _, k := range files {
		if hiddenDatasetPath(k) || protectedShard(k) {
			return nil, fail("目录中含 bundle，已保留。请单独处理该 bundle")
		}
		if e = c.ordinaryObject(k); e != nil {
			return nil, e
		}
	}
	return c.deleteKeys(files)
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
	return map[string]int{"removed": ret["removed"] + 1}, nil
}
func (c *Client) deleteKeys(files []string) (map[string]int, error) {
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
		return nil
	})
	if e != nil {
		clear(c.pages)
		return nil, fail("removed %d objects: %w", removed.Load(), e)
	}
	clear(c.pages)
	return map[string]int{"removed": len(files)}, nil
}

// A recursive retry can encounter files already published before the interruption.
func localMatches(local string, remote Info) (bool, error) {
	dir, e := os.OpenRoot(filepath.Dir(local))
	if e != nil {
		return false, e
	}
	defer dir.Close()
	return localMatchesAt(dir, filepath.Base(local), remote)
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
	local, key string
	size       int64
	listed     Info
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
	ctx, cancel := context.WithCancel(context.Background())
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
				worker.activity = c.progress.start(task.local, task.size)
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
	} else {
		c.progress.scannedAll()
	}
	close(tasks)
	workers.Wait()
	clear(c.pages)
	return int(done.Load()), first
}

type treePlan struct {
	rels  []string
	files []treeFile
}

func (t *treePlan) add(root, k string, i Info) error {
	if hiddenDatasetPath(k) {
		return fail("目录中含 bundle，请单独操作该 bundle 根目录")
	}
	rel := strings.TrimPrefix(k, strings.TrimSuffix(root, "/")+"/")
	t.rels = append(t.rels, rel)
	if rel != "" && !i.Dir {
		t.files = append(t.files, treeFile{rel, k, i.Size, i})
	}
	return nil
}
func (c *Client) getTree(p, local string, ow bool) (any, error) {
	var t treePlan
	if err := c.walkEntries(p, func(k string, i Info) error { return t.add(p, k, i) }); err != nil {
		return nil, err
	}
	return c.downloadTree(t, local, ow)
}

// Reuse the listing only for the conditional GET. Its ETag does not replace
// the version, size and digest checks against the current object before publish.
func (c *Client) smallTreeFile(dir *os.Root, name string, f treeFile) error {
	unlock, err := downloadLock(dir, name)
	if err != nil {
		return err
	}
	defer unlock()
	buf := make([]byte, f.size)
	actual := checksumReceipt{listed: true}
	if err = c.readBlockInto(f.key, f.listed, 0, buf, &actual); err != nil {
		return err
	}
	current, err := c.stat(f.key)
	if err != nil {
		return err
	}
	sha := dsHash(buf)
	if current.Size != f.size || current.ETag != actual.ETag || objectVersion(current.Version) != objectVersion(actual.Version) || current.Modified != f.listed.Modified || current.SHA != "" && current.SHA != sha {
		return fault("conflict", "source changed or checksum mismatch during download")
	}
	return writeVerifiedMember(dir, name, restoreMember{Size: f.size, SHA: sha, Mode: 0600}, bytes.NewReader(buf), false, c.checkpointBase())
}
func (c *Client) downloadTree(t treePlan, local string, ow bool) (any, error) {
	local, _, e := resolveLocalRoot(local)
	if e != nil {
		return nil, e
	}
	rels, files := t.rels, t.files
	for _, f := range files {
		c.progress.discover(f.size)
	}
	if e = checkLocalTree(rels); e != nil {
		return nil, e
	}
	for _, rel := range rels {
		if rel == "" || strings.HasSuffix(rel, "/") {
			dir, err := openUnder(local, strings.TrimSuffix(rel, "/"))
			if err != nil {
				return nil, err
			}
			dir.Close()
		}
	}
	c.progress.scannedAll()
	n, e := c.transferTree(func(yield func(treeFile) error) error {
		for _, f := range files {
			if er := yield(f); er != nil {
				return er
			}
		}
		return nil
	},
		func(worker *Client, f treeFile) (bool, error) {
			dir, er := openUnder(local, path.Dir(f.local))
			if er != nil {
				return false, er
			}
			defer dir.Close()
			name := path.Base(f.local)
			if f.size > 0 && f.size <= 1<<20 && etagRE.MatchString(f.listed.ETag) {
				if _, err := dir.Lstat(name); errors.Is(err, os.ErrNotExist) {
					return false, worker.smallTreeFile(dir, name, f)
				}
			}
			info, er := worker.stat(f.key)
			if er != nil {
				return false, er
			}
			if info.Size != f.size || f.listed.ETag != "" && info.ETag != f.listed.ETag {
				return false, fault("conflict", "source changed after listing")
			}
			_, er = worker.getAt(f.key, dir, name, info, ow)
			if isCode(er, "exists") {
				ok, check := localMatchesAt(dir, name, info)
				if check != nil {
					return false, check
				}
				if ok {
					return true, nil
				}
			}
			return false, er
		})
	if e != nil {
		return nil, fail("downloaded %d files: %w", n, e)
	}
	return map[string]int{"entries": len(rels)}, nil
}
func (c *Client) putTree(local, p string, ow, remove bool) (any, error) {
	walk := func(yield func(treeFile) error) error {
		return filepath.WalkDir(local, func(f string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if f == local {
				if !d.IsDir() {
					return fail("put -r expects a directory")
				}
				return nil
			}
			if hiddenDatasetPath(d.Name()) {
				return fail("受保护的 bundle 路径 %q", d.Name())
			}
			if !safeName(d.Name()) {
				return fail("unsupported OBS name %q; names must be valid UTF-8", f)
			}
			if d.IsDir() {
				if yield != nil {
					sub, err := filepath.Rel(local, f)
					if err != nil {
						return err
					}
					if err = c.writable(path.Join(p, filepath.ToSlash(sub))); err != nil {
						return err
					}
				}
				return nil
			}
			if !d.Type().IsRegular() {
				return fail("unsupported local entry %s", f)
			}
			rel, err := filepath.Rel(local, f)
			if err != nil || !safeRelative(filepath.ToSlash(rel)) {
				return fail("put -r expects a directory")
			}
			if yield == nil {
				return nil
			}
			st, err := d.Info()
			if err != nil {
				return err
			}
			c.progress.discover(st.Size())
			return yield(treeFile{local: f, key: path.Join(p, filepath.ToSlash(rel)), size: st.Size()})
		})
	}
	if remove {
		if err := walk(nil); err != nil {
			return nil, err
		}
	}
	n, e := c.transferTree(walk, func(worker *Client, f treeFile) (bool, error) {
		if er := worker.checkLeaf(f.key); er != nil {
			return false, er
		}
		if er := worker.ordinaryObject(f.key); er != nil {
			return false, er
		}
		sent, er := worker.put(f.local, f.key, ow, remove)
		if !remove && isCode(er, "exists") {
			info, err := worker.stat(f.key)
			if err != nil {
				return false, err
			}
			same := verified(info, sent.SHA, sent.Size)
			if info.SHA == "" {
				same, err = localMatches(f.local, info)
				if err != nil {
					return false, err
				}
			}
			if same {
				return true, nil
			}
		}
		return false, er
	})
	if e != nil {
		return nil, fail("uploaded %d files: %w", n, e)
	}
	return map[string]int{"uploaded": n}, nil
}

type placement struct{ Region, Bucket, Key string }
type moveRecord struct {
	Pending locator
	Source  Info
	Dest    *Info
}

func (c *Client) endpoint(input string) (*Client, string, func(), error) {
	alias, p, ok := strings.Cut(input, ":")
	if !ok || !validAlias(alias) && alias != "system" && alias != "user-service" || !strings.HasPrefix(p, "/") {
		p, e := c.path(input)
		return c, p, func() {}, e
	}
	p, e := c.path(p)
	if e != nil {
		return nil, "", nil, e
	}
	if alias == c.target.Profile || alias == "system" && c.target.Host != "" {
		return c, p, func() {}, nil
	}
	other, e := openClient(entry{Profile: alias})
	if e != nil {
		return nil, "", nil, e
	}
	other.checkpoints = c.checkpoints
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
func nativeCopy(src *Client, sp string, dst *Client, dp string, origin Info, ow bool) error {
	if src.s == dst.s {
		_, e := src.s.Call(Request{Op: "copy", Path: sp, To: dp, Expected: &origin, Overwrite: ow})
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
	if b, ok := dst.s.(*Backend); ok {
		personal = b
	} else if b, ok := src.s.(*Backend); ok {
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
func sameContent(a, b Info) bool {
	return a.Size == b.Size && (a.SHA != "" && a.SHA == b.SHA || a.ETag != "" && a.ETag == b.ETag)
}
func copyOne(src *Client, sp string, dst *Client, dp string, move, ow bool, generation string) error {
	if !move {
		i, e := src.stat(sp)
		if e != nil {
			return e
		}
		return nativeCopy(src, sp, dst, dp, i, ow)
	}
	journal := src.state("moves", sp, dst.h.Realm, dp, generation)
	unlock, e := checkpointLock(journal)
	if e != nil {
		return e
	}
	defer unlock()
	var r moveRecord
	e = readJSON(journal, &r)
	resume := e == nil
	if errors.Is(e, os.ErrNotExist) {
		if generation == "" {
			r.Pending = locator{Source: sp, Target: dp, Realm: dst.h.Realm, Tag: hexID()}
		}
		r.Source, e = src.stat(sp)
		if e != nil {
			return e
		}
		if !ow {
			if _, er := dst.stat(dp); er == nil {
				return fault("exists", "destination exists")
			} else if !isCode(er, "not_found") {
				return er
			}
		}
		e = writeJSON(journal, r)
	}
	if e != nil {
		return e
	}
	if r.Dest == nil {
		existing, er := dst.stat(dp)
		adopt := resume && er == nil && sameContent(r.Source, existing)
		if !adopt {
			if e = nativeCopy(src, sp, dst, dp, r.Source, ow); e != nil {
				return e
			}
		}
		di, er := dst.stat(dp)
		if er != nil {
			return er
		}
		if di.Size != r.Source.Size || r.Source.SHA != "" && di.SHA != r.Source.SHA {
			return fail("destination verification failed; source retained")
		}
		r.Dest = &di
		if e = writeJSON(journal, r); e != nil {
			return e
		}
	}
	di, e := dst.stat(dp)
	if e != nil {
		return e
	}
	if !di.same(*r.Dest) {
		return fault("conflict", "destination changed; source retained")
	}
	_, e = src.s.Call(Request{Op: "delete", Path: sp, Expected: &r.Source})
	if e != nil && !isCode(e, "not_found") {
		return e
	}
	if generation != "" {
		return nil
	} // the tree checkpoint owns this receipt until progress is durable
	return os.Remove(journal)
}
func (c *Client) copyCommand(op, source, target string, ow, recursive bool) (any, error) {
	src, sp, closeSrc, e := c.endpoint(source)
	if e != nil {
		return nil, e
	}
	defer closeSrc()
	dst, dp, closeDst, e := c.endpoint(target)
	if e != nil {
		return nil, e
	}
	defer closeDst()
	if _, e = dst.s.Call(Request{Op: "allow-write", Path: dp}); e != nil {
		return nil, e
	}
	if op == "mv" {
		if _, e = src.s.Call(Request{Op: "allow-write", Path: sp}); e != nil {
			return nil, e
		}
	}
	if strings.HasSuffix(target, "/") {
		dp = path.Join(dp, path.Base(sp))
	}
	if e = src.ordinaryObject(sp); e != nil {
		return nil, e
	}
	if e = dst.ordinaryObject(dp); e != nil {
		return nil, e
	}
	sourceBase, er := physicalDir(src, sp)
	if er != nil {
		return nil, er
	}
	destBase, er := physicalDir(dst, dp)
	if er != nil {
		return nil, er
	}
	if sourceBase.Region == destBase.Region && sourceBase.Bucket == destBase.Bucket && (sourceBase.Key == destBase.Key || recursive && (strings.HasPrefix(sourceBase.Key, destBase.Key) || strings.HasPrefix(destBase.Key, sourceBase.Key))) {
		return nil, fail("source and destination overlap")
	}
	files := []string{sp}
	var batch movePlan
	plan := ""
	var unlock func()
	if recursive {
		if sp == "/" || sp == "/home" {
			return nil, fail("choose a concrete source directory")
		}
		if op == "mv" {
			plan = src.state("tree-moves", sp, dst.h.Realm, dp)
			unlock, e = checkpointLock(plan)
			if e != nil {
				return nil, e
			}
			defer unlock()
			e = readJSON(plan, &batch)
			files = batch.Files
			if e != nil && !errors.Is(e, os.ErrNotExist) {
				return nil, e
			}
		}
		if plan == "" || errors.Is(e, os.ErrNotExist) {
			files, e = src.walk(sp)
			if e != nil {
				return nil, e
			}
			// Check the entire tree before moving its first object.
			for _, key := range files {
				if hiddenDatasetPath(key) {
					return nil, fail("目录内含有 bundle，请单独操作该 bundle 根目录")
				}
				if e = src.ordinaryObject(key); e != nil {
					return nil, e
				}
				if e = dst.ordinaryObject(dp + strings.TrimPrefix(key, sp)); e != nil {
					return nil, e
				}
			}
			if plan != "" {
				batch.Pending = locator{Source: sp, Target: dp, Realm: dst.h.Realm}
				batch.Generation = hexID()
				batch.Files = files
				if e = writeJSON(plan, batch); e != nil {
					return nil, e
				}
			}
		}
	}
	if op == "cp" && recursive && len(files) > 1 {
		if e = parallelParts(c, len(files), func(_ *Client, i int) error {
			key := files[i]
			dest := dp + strings.TrimPrefix(key, sp)
			worker := *dst
			worker.pages = make(map[string]cachedPage)
			if err := worker.writable(strings.TrimSuffix(dest, "/")); err != nil {
				return err
			}
			if err := copyOne(src, key, &worker, dest, false, ow, ""); err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
			return nil
		}); e != nil {
			return nil, e
		}
		clear(c.pages)
		return map[string]any{"objects": len(files), "route": "OBS service-side copy", "moved": false}, nil
	}
	start := 0
	progress := ""
	if plan != "" {
		progress = src.state("tree-progress", sp, dst.h.Realm, dp, batch.Generation)
		if e = readJSON(progress, &start); e != nil && !errors.Is(e, os.ErrNotExist) {
			return nil, e
		}
	}
	if start < 0 || start > len(files) {
		return nil, fail("invalid move progress")
	}
	// A durable prefix only advances when every receipt in the batch is
	// durable. Out-of-order completions replay through copyOne after a crash.
	for first := start; first < len(files); {
		stop := min(len(files), first+max(16, c.jobs*4))
		err := parallelParts(c, stop-first, func(_ *Client, n int) error {
			key := files[first+n]
			dest := dp + strings.TrimPrefix(key, sp)
			from, to := *src, *dst
			from.pages = map[string]cachedPage{}
			to.pages = map[string]cachedPage{}
			if recursive {
				if e := to.writable(strings.TrimSuffix(dest, "/")); e != nil {
					return e
				}
			}
			if e := to.ordinaryObject(dest); e != nil {
				return e
			}
			if op == "mv" {
				if hiddenDatasetPath(key) {
					return fail("目录内含有 bundle，请单独操作该 bundle 根目录")
				}
				if e := from.ordinaryObject(key); e != nil {
					return e
				}
			}
			if e := copyOne(&from, key, &to, dest, op == "mv", ow, batch.Generation); e != nil {
				return fmt.Errorf("%s: %w", key, e)
			}
			return nil
		})
		if err != nil {
			clear(c.pages)
			return nil, fail("%s stopped after durable prefix %d/%d: %w", op, first, len(files), err)
		}
		if progress != "" {
			if e = writeJSON(progress, stop); e != nil {
				return nil, e
			}
		}
		first = stop
	}
	if plan != "" {
		for _, key := range files {
			dest := dp + strings.TrimPrefix(key, sp)
			if e = safeRemove(src.state("moves", key, dst.h.Realm, dest, batch.Generation)); e != nil {
				return nil, e
			}
		}
		if e = safeRemove(plan); e != nil {
			return nil, e
		}
		if e = safeRemove(progress); e != nil {
			return nil, e
		}
	}
	clear(c.pages)
	return map[string]any{"objects": len(files), "route": "OBS service-side copy", "moved": op == "mv"}, nil
}
