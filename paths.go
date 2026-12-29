package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type positions struct {
	Local string `json:"local"`
	OBS   string `json:"obs"`
}

// These roles drive both parsing and completion. A missing prefix only
// has a meaning for fixed-direction commands and OBS-only operations.
type pathRole uint8

const (
	noPath pathRole = iota
	remotePath
	localPath
	browsePath
	managePath
	copyPath
	sourcePath
	targetPath
)

var pathsFor = map[string][]pathRole{
	"bundle export": {targetPath, localPath}, "bundle import": {localPath, targetPath},
	"sync": {sourcePath, sourcePath},
	"ls":   {browsePath}, "cd": {browsePath}, "stat": {browsePath}, "du": {browsePath},
	"cat": {browsePath}, "less": {browsePath}, "head": {browsePath}, "tail": {browsePath},

	"cp": {copyPath, copyPath}, "mv": {copyPath, copyPath}, "tar": {browsePath, browsePath},
	"rm": {managePath}, "mkdir": {managePath}, "rmdir": {managePath}, "link": {remotePath}, "checksum": {remotePath},
	"object stat": {remotePath}, "object checksum": {remotePath},
	"bundle append": {sourcePath, targetPath}, "bundle replace": {sourcePath, targetPath}, "bundle create": {sourcePath, targetPath}, "bundle abort": {sourcePath, targetPath},
	"bundle repack": {targetPath, targetPath}, "bundle index": {remotePath}, "bundle reindex": {remotePath}, "bundle info": {remotePath}, "bundle verify": {remotePath},
	"bundle retire": {remotePath}, "bundle samples": {remotePath}, "bundle save-order": {remotePath, remotePath},
	"prefetch": {remotePath},
}
var inputPaths = map[string]pathRole{"record": localPath, "check-record": localPath, "preview-index": localPath, "layout": localPath, "from": localPath, "files-from": localPath, "order": remotePath}

func location(s string) (string, string) {
	for _, key := range []string{"local", "obs"} {
		if value, ok := strings.CutPrefix(s, key+":"); ok {
			return key, value
		}
	}
	return "", s
}
func (c *Client) localPath(p string) string {
	if c != nil && c.localDir != "" && !filepath.IsAbs(p) {
		return filepath.Join(c.localDir, p)
	}
	return p
}
func (c *Client) parsePath(s string, role pathRole) (string, bool, error) {
	prefix, p := location(s)
	if p == "" || prefix == "obs" && strings.HasPrefix(p, "//") {
		return "", false, fail("请指定路径，例如 local:./images 或 obs:/public/images。obs:// 用于配置桶。")
	}
	if role == sourcePath && prefix == "" || role == targetPath && prefix != "obs" {
		return "", false, fail("请明确来源和目标，例如 bundle create local:./images obs:images")
	}
	if role == localPath && prefix == "obs" || prefix == "local" && (role == remotePath || role == targetPath) {
		return "", false, fail("路径方向有误，跨空间请用 cp local:源 obs:目标 或 cp obs:源 local:目标")
	}
	local := prefix == "local" || role == localPath
	if local && role == managePath {
		// Preserve the last component (including . and ..) for destructive
		// operations. Only localChange can resolve it against the local cwd.
		return p, true, nil
	}
	if local {
		p = c.localPath(p)
		if role == sourcePath {
			var e error
			p, e = filepath.Abs(p)
			if e != nil {
				return "", false, e
			}
		}
	} else if role == sourcePath {
		p = "obs:" + p
	}
	return p, local, nil
}
func (c *Client) route(args []string, o options) ([]string, bool, error) {
	a := slices.Clone(args)
	key := docKey(a)
	start := len(strings.Fields(key))
	local := []bool{false, false}
	for i, role := range pathsFor[key] {
		if i+start >= len(a) {
			break
		}
		p, l, e := c.parsePath(a[i+start], role)
		if e != nil {
			return nil, false, e
		}
		if !l && role != sourcePath && a[0] != "object" && hiddenDatasetPath(p) {
			return nil, false, fail("bundle 内部存储路径受保护。请使用 bundle info 或在 bundle 中执行 view shards")
		}
		if role == copyPath && strings.HasPrefix(a[i+start], "obs:") && !strings.HasPrefix(p, "/") {
			// Resolve explicitly named OBS paths before parsing profile aliases.
			trail := strings.HasSuffix(p, "/")
			p, e = c.path(p)
			if e != nil {
				return nil, false, e
			}
			if trail {
				p += "/"
			}
		}
		a[i+start] = p
		local[i] = l
	}
	for opt, role := range inputPaths {
		if v, ok := o.v[opt]; ok {
			p, _, e := c.parsePath(v, role)
			if e != nil {
				return nil, false, e
			}
			o.v[opt] = p
		}
	}
	if key == "tar" {
		o.b["tar-source-local"], o.b["local-tar"] = local[0], local[1]
	}
	if key == "bundle abort" {
		a[1] = "create"
		o.b["abort"] = true
	}
	return a, local[0] && len(pathsFor[key]) == 1, nil
}

func (c *Client) here() (positions, error) {
	p, e := filepath.Abs(c.localPath("."))
	return positions{p, c.cwd}, e
}
func (c *Client) localCommand(a []string, o options) (any, error) {
	if len(a) != 2 {
		return nil, fail("use %s local:PATH", a[0])
	}
	for _, flag := range strings.Fields(commands[a[0]].flags) {
		_, has := o.v[flag]
		if (has || o.b[flag]) && obsOnlyFlag(a[0], flag) {
			return nil, fail("--%s 仅适用于 OBS 路径", flag)
		}
	}
	if a[0] == "mkdir" || a[0] == "rmdir" || a[0] == "rm" {
		return c.localChange(a[0], a[1], o)
	}
	p, e := filepath.Abs(a[1])
	if e != nil {
		return nil, e
	}
	st, e := os.Stat(p)
	if e != nil {
		return nil, e
	}
	switch a[0] {
	case "cd":
		if !st.IsDir() {
			return nil, fail("需要目录")
		}
		c.localDir = p
		return c.here()
	case "ls":
		limit, e := intOpt(o, "limit", 0, 1, 1000)
		if e != nil {
			return nil, e
		}
		if !st.IsDir() {
			i := Info{Key: st.Name(), Size: st.Size()}
			if o.v["time"] != "" {
				i.Mtime = stamp(st.ModTime())
			}
			return Page{Entries: []Info{i}}, nil
		}
		entries, e := os.ReadDir(p)
		if e != nil {
			return nil, e
		}
		if limit > 0 && len(entries) > limit {
			entries = entries[:limit]
		}
		var page Page
		for _, v := range entries {
			if err := c.cancelled(); err != nil {
				return nil, err
			}
			i, e := v.Info()
			if e != nil {
				return nil, e
			}
			row := Info{Key: v.Name(), Dir: i.IsDir(), Size: i.Size()}
			if o.v["time"] != "" && i.Mode().IsRegular() {
				row.Mtime = stamp(i.ModTime())
			}
			page.Entries = append(page.Entries, row)
		}
		return page, nil
	case "stat":
		r := map[string]any{"local": p, "size": st.Size(), "directory": st.IsDir(), "mode": st.Mode().String()}
		if st.Mode().IsRegular() {
			r["mtime"] = stamp(st.ModTime())
		}
		if status, err := c.matchMount("", p); err == nil {
			if v := status.virtual(p); v != "" {
				r["obs"] = "obs:" + v
				r["mount"] = "只读挂载，管理文件请用 bucketport shell"
				d, _, err := c.findDataset(v)
				if err != nil {
					return nil, err
				}
				if d != nil {
					r["bundle"] = "obs:" + d.root
					r["access"] = "bundle · 只读"
				}
			}
		}
		return r, nil
	case "du":
		depth, err := intOpt(o, "max-depth", 0, 0, 1)
		if err != nil {
			return nil, err
		}
		c.progress.phase("统计本地目录", "文件", 0)
		var total duCount
		groups := duGroups{}
		e = filepath.WalkDir(p, func(name string, f os.DirEntry, e error) error {
			if err := c.cancelled(); err != nil {
				return err
			}
			if e != nil {
				return e
			}
			key := ""
			if depth == 1 && name != p {
				rel, err := filepath.Rel(p, name)
				if err != nil {
					return err
				}
				first, _, nested := strings.Cut(filepath.ToSlash(rel), "/")
				if nested || f.IsDir() {
					key = filepath.Join(p, first)
				}
			}
			if f.IsDir() {
				if key != "" {
					return groups.add(key, duCount{})
				}
				return nil
			}
			i, err := f.Info()
			if err != nil {
				return err
			}
			if !i.Mode().IsRegular() {
				return nil
			}
			c.progress.found(i.Size())
			v := duCount{i.Size(), 1}
			if err = total.add(v); err != nil {
				return err
			}
			if key != "" {
				return groups.add(key, v)
			}
			return nil
		})
		if e != nil {
			return nil, e
		}
		result := localUsage{p, total.Bytes, total.Objects, nil}
		for name, v := range groups {
			result.Directories = append(result.Directories, localRow{name, v.Bytes, v.Objects})
		}
		slices.SortFunc(result.Directories, func(a, b localRow) int {
			if a.Bytes > b.Bytes {
				return -1
			}
			if a.Bytes < b.Bytes {
				return 1
			}
			return strings.Compare(a.Local, b.Local)
		})
		return result, nil
	default:
		if !st.Mode().IsRegular() {
			return nil, fail("需要普通文件")
		}
		f, e := os.Open(p)
		if e != nil {
			return nil, e
		}
		defer f.Close()
		return display(a[0], st.Size(), func(buf []byte, off int64) (int, error) {
			if err := c.cancelled(); err != nil {
				return 0, err
			}
			return f.ReadAt(buf, off)
		}, o)
	}
}

type localRow struct {
	Local string `json:"local"`
	Bytes int64  `json:"bytes"`
	Files int64  `json:"files"`
}
type localUsage struct {
	Local       string     `json:"local"`
	Bytes       int64      `json:"bytes"`
	Files       int64      `json:"files"`
	Directories []localRow `json:"directories,omitempty"`
}
