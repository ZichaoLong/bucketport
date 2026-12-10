package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func intOpt(o options, k string, def, minVal, maxVal int) (int, error) {
	s := o.v[k]
	if s == "" {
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
func openUnder(base, rel string) (*os.File, error) {
	if e := os.MkdirAll(base, 0700); e != nil {
		return nil, e
	}
	fd, e := syscall.Open(base, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if e != nil {
		return nil, e
	}
	if rel != "." && rel != "" {
		if !safeRelative(rel) {
			syscall.Close(fd)
			return nil, fail("unsafe directory name")
		}
		for _, part := range strings.Split(rel, "/") {
			next, er := syscall.Openat(fd, part, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
			if er == syscall.ENOENT {
				if er = syscall.Mkdirat(fd, part, 0700); er == nil || er == syscall.EEXIST {
					next, er = syscall.Openat(fd, part, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
				}
			}
			syscall.Close(fd)
			if er != nil {
				return nil, er
			}
			fd = next
		}
	}
	return os.NewFile(uintptr(fd), filepath.Join(base, rel)), nil
}
func fdPath(f *os.File, leaf string) string { return fmt.Sprintf("/proc/self/fd/%d/%s", f.Fd(), leaf) }
func (c *Client) walk(prefix string) ([]string, error) {
	var found []string
	var visit func(string) error
	visit = func(dir string) error {
		cursor := ""
		for {
			pg, e := c.list(dir, cursor, 1000, true)
			if e != nil {
				return e
			}
			if pg.MarkerObject && cursor == "" && dir != "/public" && dir != c.h.Home {
				found = append(found, dir+"/")
			}
			for _, i := range pg.Entries {
				if !safeName(i.Key) {
					return fail("unsupported OBS path component in directory")
				}
				p := path.Join(dir, i.Key)
				if i.Dir {
					if e = visit(p); e != nil {
						return e
					}
				} else {
					found = append(found, p)
				}
			}
			cursor = pg.Next
			if cursor == "" {
				break
			}
		}
		return nil
	}
	e := visit(prefix)
	return found, e
}
func (c *Client) remove(p string, recursive bool) (any, error) {
	if _, e := c.s.Call(Request{Op: "allow-write", Path: p}); e != nil {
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
	for n, f := range files {
		i, er := c.stat(f)
		if er != nil {
			return nil, er
		}
		if _, er = c.s.Call(Request{Op: "delete", Path: f, Expected: &i}); er != nil {
			return nil, fail("removed %d objects: %w", n, er)
		}
	}
	clear(c.pages)
	return map[string]int{"removed": len(files)}, nil
}

// A recursive retry can encounter files already published before the interruption.
func localMatches(local string, remote Info) (bool, error) {
	file, e := os.OpenFile(local, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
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
func (c *Client) getTree(p, local string, ow bool) (any, error) {
	files, e := c.walk(p)
	if e != nil {
		return nil, e
	}
	for i, k := range files {
		rel := strings.TrimPrefix(k, strings.TrimSuffix(p, "/")+"/")
		if rel == "" || strings.HasSuffix(rel, "/") {
			f, er := openUnder(local, strings.TrimSuffix(rel, "/"))
			if er != nil {
				return nil, er
			}
			f.Close()
			continue
		}
		if !safeRelative(rel) {
			return nil, fail("invalid relative object key")
		}
		d, er := openUnder(local, path.Dir(rel))
		if er != nil {
			return nil, er
		}
		dst := fdPath(d, path.Base(rel))
		_, er = c.get(k, dst, ow)
		if isCode(er, "exists") {
			info, err := c.stat(k)
			if err == nil {
				var ok bool
				ok, err = localMatches(dst, info)
				if ok {
					er = nil
				}
			}
			if err != nil {
				er = err
			}
		}
		d.Close()
		if er != nil {
			return nil, fail("downloaded %d entries: %w", i, er)
		}
	}
	return map[string]int{"entries": len(files)}, nil
}
func (c *Client) putTree(local, p string, ow, remove bool) (any, error) {
	count := 0
	e := filepath.WalkDir(local, func(f string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fail("unsupported local entry %s", f)
		}
		rel, e := filepath.Rel(local, f)
		if e != nil || !safeRelative(filepath.ToSlash(rel)) {
			return fail("unsupported local path")
		}
		target := path.Join(p, filepath.ToSlash(rel))
		_, e = c.put(f, target, ow, remove)
		if !remove && isCode(e, "exists") {
			info, er := c.stat(target)
			if er != nil {
				return er
			}
			ok, er := localMatches(f, info)
			if er != nil {
				return er
			}
			if ok {
				e = nil
			}
		}
		if e == nil {
			count++
		}
		return e
	})
	if e != nil {
		return nil, fail("uploaded %d entries: %w", count, e)
	}
	return map[string]int{"uploaded": count}, nil
}

type placement struct{ Region, Bucket, Key string }
type moveRecord struct {
	Source Info
	Dest   *Info
}

func (c *Client) endpoint(input string) (*Client, string, func(), error) {
	alias, p, ok := strings.Cut(input, ":")
	if !ok || !validAlias(alias) && alias != "system" && alias != "user-service" || !strings.HasPrefix(p, "/") {
		p, e := c.path(input)
		return c, p, func() {}, e
	}
	if alias == c.label || alias == "system" && strings.HasPrefix(c.label, "system@") {
		p, e := c.path(p)
		return c, p, func() {}, e
	}
	s, label, e := openSession(alias, "")
	if e != nil {
		return nil, "", nil, e
	}
	other, e := client(s, label)
	if e != nil {
		s.Close()
		return nil, "", nil, e
	}
	p, e = other.path(p)
	return other, p, func() { s.Close() }, e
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
	var batch struct {
		Generation string
		Files      []string
	}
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
			if plan != "" {
				batch.Generation = hexID()
				batch.Files = files
				if e = writeJSON(plan, batch); e != nil {
					return nil, e
				}
			}
		}
	}
	start := 0
	progress := ""
	if plan != "" {
		progress = src.state("tree-progress", sp, dst.h.Realm, dp, batch.Generation)
		if e = readJSON(progress, &start); e != nil && !errors.Is(e, os.ErrNotExist) {
			return nil, e
		}
	}
	for i := start; i < len(files); i++ {
		key := files[i]
		dest := dp + strings.TrimPrefix(key, sp)
		if e = copyOne(src, key, dst, dest, op == "mv", ow, batch.Generation); e != nil {
			return nil, fail("%s stopped at %d/%d (%s): %w", op, i, len(files), key, e)
		}
		if progress != "" {
			if e = writeJSON(progress, i+1); e != nil {
				return nil, e
			}
		}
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
