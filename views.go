package main

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

const filesNotice = "已进入只读文件清单视图。这里显示归档时的目录和文件名，OBS 实际存放的是清单和 tar 分片。"

func (c *Client) switchView(args []string) (any, error) {
	if len(args) != 1 {
		return nil, fail("usage: view files|shards")
	}
	switch args[0] {
	case "files":
		root := c.cwd
		if c.filesView != nil {
			root = c.archiveRoot
		}
		a, e := c.currentArchive(root)
		m := a.manifest
		if e != nil {
			return nil, e
		}
		c.archiveRoot = root
		c.filesView = &m
		return filesNotice, nil
	case "shards":
		if c.filesView != nil {
			c.cwd = c.archiveRoot
		}
		c.filesView = nil
		c.archiveRoot = ""
		return c.cwd, nil
	}
	return nil, fail("choose files or shards")
}
func memberPage(m *manifest, rel string) (Page, error) {
	children := map[string]Info{}
	for _, dir := range m.Directories {
		if path.Dir(dir) == rel {
			key := path.Base(dir)
			children[key] = Info{Key: key, Dir: true}
		}
	}
	for _, f := range m.Files {
		if path.Dir(f.Name) == rel {
			key := path.Base(f.Name)
			children[key] = Info{Key: key, Size: f.Size, SHA: f.SHA}
		}
	}
	out := Page{Entries: []Info{}}
	for _, v := range children {
		out.Entries = append(out.Entries, v)
	}
	sort.Slice(out.Entries, func(i, j int) bool { return out.Entries[i].Key < out.Entries[j].Key })
	return out, nil
}
func (c *Client) memberRelative(p string) (string, bool) {
	if p == c.archiveRoot {
		return ".", true
	}
	return strings.CutPrefix(p, c.archiveRoot+"/")
}
func (c *Client) logicalCommand(args []string, o options) (any, bool, error) {
	op := args[0]
	m := c.filesView
	if op == "pwd" {
		return c.cwd, true, nil
	}
	if op == "du" || op == "pack" {
		return nil, true, fail("%s 使用实际 OBS 对象，请用 view shards 返回归档根目录", op)
	}
	if op == "link" {
		return nil, true, fail("归档成员需用 get 或 restore 提取。要分享实际分片，请用 view shards 后选择单个 OBS 对象。")
	}
	if op != "cd" && op != "ls" && op != "stat" && op != "get" {
		return nil, true, fail("清单视图只读，使用 view shards 返回归档根目录")
	}
	if op == "get" && len(args) != 3 || op == "stat" && len(args) != 2 || (op == "cd" || op == "ls") && len(args) > 2 {
		return nil, true, fail("see help %s", op)
	}
	p := c.cwd
	var e error
	if len(args) > 1 {
		p, e = c.path(args[1])
	} else if op == "cd" {
		p = c.h.Home
	}
	if e != nil {
		return nil, true, e
	}
	rel, inside := c.memberRelative(p)
	if !inside {
		if op != "cd" {
			return nil, true, fail("path outside the archive; use view shards")
		}
		value, err := c.execute(args, o)
		if err == nil {
			c.filesView = nil
			c.archiveRoot = ""
		}
		return value, true, err
	}
	isDir := rel == "." || slices.Contains(m.Directories, rel)
	if !isDir {
		for _, f := range m.Files {
			if f.Name != rel {
				continue
			}
			if op == "stat" {
				return f, true, nil
			}
			if op != "get" || o.b["recursive"] {
				return nil, true, fail("expected an archive directory")
			}
			dst := args[2]
			if st, er := os.Stat(dst); er == nil && st.IsDir() {
				dst = filepath.Join(dst, path.Base(rel))
			}
			o.paths = []string{rel}
			v, er := c.restoreFrom(*m, c.archiveRoot, filepath.Dir(dst), o, "", filepath.Base(dst))
			return v, true, er
		}
		return nil, true, fail("archive member not found")
	}
	switch op {
	case "cd":
		c.cwd = p
		return p, true, nil
	case "ls", "stat":
		v, er := memberPage(m, rel)
		return v, true, er
	default:
		if !o.b["recursive"] {
			return nil, true, fail("use get -r for an archive directory")
		}
		strip := ""
		if rel != "." {
			o.paths = []string{rel}
			strip = rel
		}
		v, er := c.restoreFrom(*m, c.archiveRoot, args[2], o, strip, "")
		return v, true, er
	}
}

type shardRow struct {
	Object     string `json:"object"`
	Generation string `json:"generation"`
	Shard      int    `json:"shard,omitempty"`
	Bytes      int64  `json:"bytes"`
	Files      int    `json:"files,omitempty"`
	Status     string `json:"status"`
}
type shardView struct {
	View       string     `json:"view"`
	Generation string     `json:"generation,omitempty"`
	Manifest   string     `json:"manifest_status"`
	Next       string     `json:"next,omitempty"`
	Shards     []shardRow `json:"shards"`
}

func (c *Client) inspectArchive(p string, o options) (any, bool, error) {
	limit, e := intOpt(o, "limit", 500, 1, 1000)
	if e != nil {
		return nil, false, e
	}
	cursor := o.v["cursor"]
	token := "shards." + digestID(p) + "."
	after := ""
	found := o.b["shards"]
	if strings.HasPrefix(cursor, "shards.") {
		encoded, ok := strings.CutPrefix(cursor, token)
		if !ok {
			return nil, false, fail("invalid shard cursor for directory")
		}
		raw, err := base64.RawURLEncoding.DecodeString(encoded)
		if err != nil {
			return nil, false, err
		}
		after, found = string(raw), true
	}
	if !found {
		page, err := c.list(p, cursor, limit, o.b["refresh"])
		if err != nil {
			return nil, false, err
		}
		maybeManifest := page.Next != "" || cursor != ""
		for _, v := range page.Entries {
			if v.Key == ".bucketport-archives" && v.Dir {
				found = true
				break
			}
			maybeManifest = maybeManifest || v.Key == "manifest.json" && !v.Dir
		}
		if !found && maybeManifest {
			info, err := c.stat(path.Join(p, "manifest.json"))
			if err != nil && !isCode(err, "not_found") {
				return nil, false, err
			}
			found = info.Archive
			if !found && (page.Next != "" || cursor != "") {
				parts, err := c.list(path.Join(p, ".bucketport-archives"), "", 1, o.b["refresh"])
				if err != nil {
					return nil, false, err
				}
				found = len(parts.Entries) > 0
			}
		}
		if !found {
			return page, true, nil
		}
	}
	result := shardView{View: "shards", Manifest: "ok", Shards: []shardRow{}}
	a, er := c.currentArchive(p)
	m := a.manifest
	if er != nil {
		result.Manifest = er.Error()
	} else {
		result.Generation = m.Generation
	}
	rows := map[string]shardRow{}
	if er == nil {
		counts := make([]int, len(m.Shards))
		for _, f := range m.Files {
			counts[f.Shard-1]++
		}
		for i, s := range m.Shards {
			rows[s.Name] = shardRow{s.Name, m.Generation, i + 1, s.Size, counts[i], "missing"}
		}
	}
	e = c.walkEntries(path.Join(p, ".bucketport-archives"), func(k string, info Info) error {
		if info.Dir || !strings.HasSuffix(k, ".tar") {
			return nil
		}
		rel := strings.TrimPrefix(k, p+"/")
		row, ok := rows[rel]
		if ok {
			row.Status = "current"
			if row.Bytes != info.Size || m.Shards[row.Shard-1].ETag != info.ETag {
				row.Status = "changed"
			}
		} else {
			row = shardRow{Object: rel, Generation: path.Base(path.Dir(k)), Status: "unreferenced"}
			if er != nil {
				row.Status = "unknown"
			}
		}
		row.Bytes = info.Size
		rows[rel] = row
		return nil
	})
	if e != nil {
		return nil, true, e
	}
	for _, r := range rows {
		if r.Object > after {
			result.Shards = append(result.Shards, r)
		}
	}
	sort.Slice(result.Shards, func(i, j int) bool { return result.Shards[i].Object < result.Shards[j].Object })
	if len(result.Shards) > limit {
		result.Shards = result.Shards[:limit]
		result.Next = token + base64.RawURLEncoding.EncodeToString([]byte(result.Shards[limit-1].Object))
	}
	return result, true, nil
}
func (c *Client) archiveCommand(args []string, o options) (any, error) {
	if len(args) < 2 {
		return nil, fail("see help %s", args[0])
	}
	p, e := c.path(args[1])
	if e != nil {
		return nil, e
	}
	if args[0] == "restore" && !o.b["list"] {
		if len(args) != 3 {
			return nil, fail("usage: restore ARCHIVE LOCAL_DIR")
		}
		return c.restore(p, args[2], o)
	}
	if len(args) != 2 {
		return nil, fail("unexpected argument")
	}
	a, e := c.currentArchive(p)
	m := a.manifest
	if e != nil {
		return nil, e
	}
	switch args[0] {
	case "verify":
		return c.verifyArchive(p, m, o)
	case "retire":
		return c.retireGeneration(p, a, o)
	default:
		sh, e := intOpt(o, "shard", 0, 1, len(m.Shards))
		if e != nil {
			return nil, e
		}
		files, dirs, e := m.selection(o.paths, sh)
		if e != nil {
			return nil, e
		}
		type totals struct {
			Files int   `json:"files"`
			Bytes int64 `json:"bytes"`
		}
		groups := map[string]totals{".": {}}
		for _, d := range dirs {
			groups[d] = totals{}
		}
		for _, f := range files {
			for d := path.Dir(f.Name); ; d = path.Dir(d) {
				v := groups[d]
				v.Files++
				v.Bytes += f.Size
				groups[d] = v
				if d == "." {
					break
				}
			}
		}
		return map[string]any{"generation": m.Generation, "directories": groups, "files": files}, nil
	}
}
func (c *Client) markRetired(p string, old manifest) error {
	b, e := json.Marshal(old)
	if e != nil {
		return e
	}
	key := path.Join(p, ".bucketport-archives", old.Generation, "retired.json")
	return c.createMetadata(key, b)
}
func (c *Client) retireGeneration(p string, current publishedArchive, o options) (any, error) {
	if _, e := c.s.Call(Request{Op: "allow-write", Path: p}); e != nil {
		return nil, e
	}
	gen := o.v["generation"]
	if !validDigest(gen, 16) || gen == current.Generation {
		return nil, fail("choose a retired generation")
	}
	checkLive := func() error {
		_, key, err := c.latestSlot(p)
		if err != nil {
			return err
		}
		if key != current.slot {
			return fault("conflict", "current generation changed; rerun retirement")
		}
		info, err := c.stat(key)
		if err != nil {
			return err
		}
		if !info.same(current.identity) || info.SHA != current.identity.SHA {
			return fault("conflict", "current generation changed; rerun retirement")
		}
		return nil
	}
	if e := checkLive(); e != nil {
		return nil, e
	}
	dir := path.Join(p, ".bucketport-archives", gen)
	receipt := path.Join(dir, "retired.json")
	old, e := c.readManifest(receipt)
	if isCode(e, "not_found") {
		page, err := c.list(dir, "", 1, true)
		if err != nil {
			return nil, err
		}
		if len(page.Entries) == 0 && !page.MarkerObject && page.Next == "" {
			return map[string]any{"generation": gen, "objects": []string{}, "bytes": 0, "dry_run": o.b["dry-run"]}, nil
		}
	}
	if e != nil {
		return nil, fail("published retirement record required: %w", e)
	}
	if old.Generation != gen {
		return nil, fail("retirement record mismatch")
	}
	ri, e := c.stat(receipt)
	if e != nil {
		return nil, e
	}
	b, e := json.Marshal(old)
	if e != nil || !verified(ri, hashString(b), int64(len(b))) {
		return nil, fail("retirement record changed")
	}
	var objects []string
	var bytes int64
	for _, s := range old.Shards {
		key, info, err := c.shardObject(p, s)
		if isCode(err, "not_found") {
			continue
		}
		if err != nil {
			return nil, err
		}
		objects = append(objects, s.Name)
		bytes += s.Size
		if !o.b["dry-run"] {
			if e = checkLive(); e != nil {
				return nil, e
			}
			if _, e = c.s.Call(Request{Op: "delete", Path: key, Expected: &info}); e != nil {
				return nil, e
			}
		}
	}
	// The receipt remains until all generation-specific objects have been reclaimed.
	inventory := generationManifest(p, gen)
	if i, err := c.stat(inventory); err == nil {
		if !verified(i, hashString(b), int64(len(b))) {
			return nil, fail("retired inventory changed")
		}
		objects = append(objects, strings.TrimPrefix(inventory, p+"/"))
		bytes += i.Size
		if !o.b["dry-run"] {
			if e = checkLive(); e != nil {
				return nil, e
			}
			if _, e = c.s.Call(Request{Op: "delete", Path: inventory, Expected: &i}); e != nil {
				return nil, e
			}
		}
	} else if !isCode(err, "not_found") {
		return nil, err
	}
	if !o.b["dry-run"] {
		if e = checkLive(); e != nil {
			return nil, e
		}
		if _, e = c.s.Call(Request{Op: "delete", Path: receipt, Expected: &ri}); e != nil {
			return nil, e
		}
	}
	clear(c.pages)
	return map[string]any{"generation": gen, "objects": objects, "bytes": bytes, "dry_run": o.b["dry-run"]}, nil
}
