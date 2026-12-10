package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

type selectedFile struct {
	archiveMember
	dest string
	skip bool
}
type readSpan struct {
	from, end int64
	files     []selectedFile
}
type restorePlan struct {
	Paths           []string `json:"paths"`
	Files           int      `json:"files"`
	NewFiles        int      `json:"new_files"`
	Logical         int64    `json:"new_file_bytes"`
	Cloud           int64    `json:"obs_payload_bytes"`
	Disk            uint64   `json:"estimated_disk_bytes"`
	Available       uint64   `json:"available_bytes"`
	Inodes          int      `json:"estimated_new_inodes"`
	AvailableInodes *uint64  `json:"available_inodes,omitempty"`
	Quota           bool     `json:"quota_checked"`
	root            string
	dirs            []string
	selected        [][]selectedFile
	spans           [][]readSpan
	partial         bool
}

func (m manifest) selection(paths []string, sh int) ([]archiveMember, []string, error) {
	picks := map[string]bool{}
	for _, s := range paths {
		s = strings.TrimSuffix(s, "/")
		if !safeRelative(s) {
			return nil, nil, fail("expected an archive-relative file or directory")
		}
		picks[s] = false
	}
	match := func(s string) bool {
		if len(picks) == 0 {
			return true
		}
		if _, ok := picks[s]; ok {
			picks[s] = true
			return true
		}
		for d := path.Dir(s); d != "."; d = path.Dir(d) {
			if _, ok := picks[d]; ok {
				return true
			}
		}
		return false
	}
	dirs := map[string]bool{}
	parents := func(s string) {
		for d := s; d != "."; d = path.Dir(d) {
			dirs[d] = true
		}
	}
	for _, d := range m.Directories {
		if match(d) && sh == 0 {
			parents(d)
		}
	}
	var files []archiveMember
	for _, f := range m.Files {
		if match(f.Name) && (sh == 0 || sh == f.Shard) {
			files = append(files, f)
			parents(path.Dir(f.Name))
		}
	}
	for s, found := range picks {
		if !found {
			return nil, nil, fail("archive member not found: %s", s)
		}
	}
	names := make([]string, 0, len(dirs))
	for d := range dirs {
		names = append(names, d)
	}
	slices.Sort(names)
	return files, names, nil
}
func existingAncestor(p string) (string, error) {
	for {
		st, e := os.Lstat(p)
		if e == nil {
			if !st.IsDir() {
				return "", fail("expected a local directory: %s", p)
			}
			return p, nil
		}
		if !errors.Is(e, os.ErrNotExist) {
			return "", e
		}
		next := filepath.Dir(p)
		if next == p {
			return "", e
		}
		p = next
	}
}
func makePlan(m manifest, local string, o options, strip, rename string) (restorePlan, error) {
	var plan restorePlan
	sh, e := intOpt(o, "shard", 0, 1, len(m.Shards))
	if e != nil {
		return plan, e
	}
	if len(o.paths) > 0 && sh != 0 {
		return plan, fail("choose --path or --shard")
	}
	files, dirs, e := m.selection(o.paths, sh)
	if e != nil {
		return plan, e
	}
	plan.root, e = filepath.Abs(local)
	if e != nil {
		return plan, e
	}
	ancestor, e := existingAncestor(plan.root)
	if e != nil {
		return plan, e
	}
	plan.Available, plan.Quota, e = availableBytes(ancestor)
	if e != nil {
		return plan, e
	}
	unit, free := allocationInfo(ancestor)
	plan.AvailableInodes = free
	plan.selected = make([][]selectedFile, len(m.Shards))
	plan.spans = make([][]readSpan, len(m.Shards))
	plan.partial = len(o.paths) > 0 || rename != "" || strip != ""
	mapped := func(s string) string {
		if strip == "" {
			return s
		}
		if strings.HasPrefix(s, strip+"/") {
			return strings.TrimPrefix(s, strip+"/")
		}
		return ""
	}
	var names []string
	if rename == "" {
		for _, d := range dirs {
			if s := mapped(d); s != "" {
				plan.dirs = append(plan.dirs, s)
				names = append(names, s+"/")
			}
		}
	}
	for _, f := range files {
		dest := mapped(f.Name)
		if rename != "" {
			dest = rename
		}
		names = append(names, dest)
	}
	if e = checkLocalTree(names); e != nil {
		return plan, e
	}
	for d := plan.root; d != ancestor; d = filepath.Dir(d) {
		plan.Inodes++
		plan.Disk += unit
	}
	for _, d := range plan.dirs {
		if dir, err := openUnderMode(plan.root, d, false); err == nil {
			dir.Close()
		} else if errors.Is(err, os.ErrNotExist) {
			plan.Inodes++
			plan.Disk += unit
		} else {
			return plan, err
		}
	}
	for _, f := range files {
		dest := mapped(f.Name)
		if rename != "" {
			dest = rename
		}
		v := selectedFile{archiveMember: f, dest: dest}
		dir, er := openUnderMode(plan.root, path.Dir(dest), false)
		if er == nil {
			v.skip, er = restoreExisting(dir, path.Base(dest), f, o.b["overwrite"])
			dir.Close()
		}
		if er != nil && !errors.Is(er, os.ErrNotExist) {
			return plan, er
		}
		plan.Files++
		plan.Paths = append(plan.Paths, dest)
		j := f.Shard - 1
		plan.selected[j] = append(plan.selected[j], v)
		if v.skip {
			continue
		}
		plan.NewFiles++
		plan.Logical += f.Size
		plan.Inodes++
		plan.Disk += (uint64(f.Size) + unit - 1) / unit * unit
		if plan.partial {
			spans := plan.spans[j]
			if len(spans) == 0 || f.Offset-spans[len(spans)-1].end > 4096 {
				spans = append(spans, readSpan{from: f.Offset})
			}
			tail := &spans[len(spans)-1]
			tail.end = f.Offset + f.Size
			tail.files = append(tail.files, v)
			plan.spans[j] = spans
		}
	}
	for j, selected := range plan.selected {
		if len(selected) == 0 {
			continue
		}
		if plan.partial {
			for _, s := range plan.spans[j] {
				plan.Cloud += s.end - s.from
			}
		} else {
			plan.Cloud += m.Shards[j].Size
		}
	}
	return plan, nil
}
func (c *Client) shardObject(p string, s shard) (string, Info, error) {
	key := path.Join(p, s.Name)
	obj, e := c.stat(key)
	if e != nil {
		return key, obj, e
	}
	if obj.Size != s.Size || obj.ETag != s.ETag || obj.Version != s.ObjectVersion {
		return key, obj, fail("shard identity changed: %s", s.Name)
	}
	return key, obj, nil
}
func pipeRead(read func(io.Writer) error, consume func(io.Reader) error) error {
	r, w := io.Pipe()
	finished := make(chan error, 1)
	go func() { e := read(w); w.CloseWithError(e); finished <- e }()
	e := consume(r)
	r.CloseWithError(e)
	up := <-finished
	if e != nil {
		return e
	}
	return up
}
func (c *Client) restore(p, local string, o options) (any, error) {
	m, e := c.readManifest(path.Join(p, "manifest.json"))
	if e != nil {
		return nil, e
	}
	return c.restoreFrom(m, p, local, o, "", "")
}
func (c *Client) restoreFrom(m manifest, p, local string, o options, strip, rename string) (any, error) {
	plan, e := makePlan(m, local, o, strip, rename)
	if e != nil {
		return nil, e
	}
	if o.b["dry-run"] {
		return plan, nil
	}
	if plan.Disk > plan.Available {
		return nil, fail("restore needs approximately %d bytes; %d available (quota queried: %t)", plan.Disk, plan.Available, plan.Quota)
	}
	if plan.AvailableInodes != nil && uint64(plan.Inodes) > *plan.AvailableInodes {
		return nil, fail("insufficient free inodes")
	}
	for _, d := range append([]string{"."}, plan.dirs...) {
		dir, err := openUnder(plan.root, d)
		if err != nil {
			return nil, err
		}
		dir.Close()
	}
	progress := c.progress
	if progress != nil {
		progress.mu.Lock()
		progress.files = int64(plan.Files)
		progress.bytes = plan.Cloud
		progress.scanned = true
		progress.mu.Unlock()
	}
	mark := func() {
		if progress != nil {
			progress.mu.Lock()
			progress.done++
			progress.mu.Unlock()
		}
	}
	for j, files := range plan.selected {
		if len(files) == 0 {
			continue
		}
		s := m.Shards[j]
		key, obj, err := c.shardObject(p, s)
		if err != nil {
			return nil, err
		}
		c.activity = progress.start(s.Name, s.Size)
		if plan.partial {
			for _, f := range files {
				if f.skip {
					mark()
				}
			}
			for _, span := range plan.spans[j] {
				err = pipeRead(func(w io.Writer) error { return c.readInterval(key, obj, span.from, span.end, w) }, func(r io.Reader) error {
					cursor := span.from
					for _, f := range span.files {
						if _, er := io.CopyN(io.Discard, r, f.Offset-cursor); er != nil {
							return er
						}
						if er := writeMember(plan.root, f.dest, f.archiveMember, io.LimitReader(r, f.Size), o.b["overwrite"]); er != nil {
							return er
						}
						mark()
						cursor = f.Offset + f.Size
					}
					return nil
				})
				if err != nil {
					break
				}
			}
		} else {
			expected := map[string]archiveMember{}
			for _, f := range files {
				expected[f.Name] = f.archiveMember
			}
			err = pipeRead(func(w io.Writer) error { return c.readObject(key, obj, w) }, func(r io.Reader) error {
				_, er := extractMembers(r, plan.root, s.SHA, expected, o.b["overwrite"], mark)
				return er
			})
		}
		c.activity.end(false, false)
		c.activity = nil
		if err != nil {
			return nil, err
		}
	}
	return map[string]any{"files": plan.Files, "path": plan.root, "quota_checked": plan.Quota, "obs_payload_bytes": plan.Cloud}, nil
}
func (c *Client) verifyArchive(p string, m manifest, o options) (any, error) {
	n, e := intOpt(o, "shard", 0, 1, len(m.Shards))
	if e != nil {
		return nil, e
	}
	count := 0
	for i, s := range m.Shards {
		if n == 0 || n == i+1 {
			c.progress.discover(s.Size)
		}
	}
	c.progress.scannedAll()
	for i, s := range m.Shards {
		if n != 0 && n != i+1 {
			continue
		}
		key, obj, e := c.shardObject(p, s)
		if e != nil {
			return nil, e
		}
		c.activity = c.progress.start(s.Name, s.Size)
		h := sha256.New()
		e = c.readObject(key, obj, h)
		if e == nil && hex.EncodeToString(h.Sum(nil)) != s.SHA {
			e = fail("shard checksum mismatch: %s", s.Name)
		}
		c.activity.end(e == nil, false)
		c.activity = nil
		if e != nil {
			return nil, e
		}
		count++
	}
	return map[string]any{"verified_shards": count, "generation": m.Generation}, nil
}
