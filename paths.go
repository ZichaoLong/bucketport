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
	copyPath
	sourcePath
	targetPath
)

var pathsFor = map[string][]pathRole{
	"sync": {sourcePath, sourcePath},
	"ls":   {browsePath}, "cd": {browsePath}, "stat": {browsePath}, "du": {browsePath},
	"cat": {browsePath}, "less": {browsePath}, "head": {browsePath}, "tail": {browsePath},
	"put": {localPath, remotePath}, "abort-put": {localPath, remotePath}, "get": {remotePath, localPath},
	"cp": {copyPath, copyPath}, "mv": {copyPath, copyPath}, "tar": {remotePath, remotePath},
	"rm": {remotePath}, "mkdir": {remotePath}, "rmdir": {remotePath}, "link": {remotePath}, "checksum": {remotePath},
	"object stat": {remotePath}, "object checksum": {remotePath},
	"bundle create": {sourcePath, targetPath}, "bundle abort": {sourcePath, targetPath},
	"bundle repack": {targetPath, targetPath}, "bundle index": {remotePath}, "bundle reindex": {remotePath}, "bundle info": {remotePath}, "bundle verify": {remotePath},
	"bundle retire": {remotePath}, "bundle samples": {remotePath}, "bundle save-order": {remotePath, remotePath},
	"prefetch": {remotePath},
}
var inputPaths = map[string]pathRole{"preview-index": localPath, "layout": localPath, "from": localPath, "files-from": localPath, "order": remotePath}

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
		return "", false, fail("路径方向有误，上传用 put local:源 obs:目标，下载用 get obs:源 local:目标")
	}
	local := prefix == "local" || role == localPath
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
	if (key == "cp" || key == "mv") && len(a) == 3 && (local[0] || local[1]) {
		first, _ := location(args[1])
		second, _ := location(args[2])
		if first == "" || second == "" || local[0] == local[1] {
			return nil, false, fail("跨空间操作需写明两端，例如 cp local:./a obs:a 或 cp obs:a local:./a")
		}
		if local[0] {
			a[0] = "put"
			if key == "mv" {
				o.b["remove-source"] = true
			}
		} else {
			a[0] = "get"
			if key == "mv" {
				o.b["move-out"] = true
			}
		}
		return a, false, nil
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
		if !st.IsDir() {
			return Page{Entries: []Info{{Key: st.Name(), Size: st.Size()}}}, nil
		}
		entries, e := os.ReadDir(p)
		if e != nil {
			return nil, e
		}
		var page Page
		for _, v := range entries {
			i, e := v.Info()
			if e != nil {
				return nil, e
			}
			page.Entries = append(page.Entries, Info{Key: v.Name(), Dir: i.IsDir(), Size: i.Size()})
		}
		return page, nil
	case "stat":
		r := map[string]any{"local": p, "size": st.Size(), "directory": st.IsDir(), "mode": st.Mode().String()}
		if c.target.Profile == "system" && c.target.Host == "" {
			if status, err := mountRequest("/public", nil, false); err == nil && visibleDatasetMount(status.Mountpoint) {
				if rel, err := filepath.Rel(status.Mountpoint, p); err == nil && filepath.IsLocal(rel) {
					v := "/" + filepath.ToSlash(rel)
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
		}
		return r, nil
	case "du":
		var n, count int64
		e = filepath.WalkDir(p, func(_ string, f os.DirEntry, e error) error {
			if e != nil {
				return e
			}
			i, e := f.Info()
			if e == nil && i.Mode().IsRegular() {
				n += i.Size()
				count++
			}
			return e
		})
		return map[string]any{"local": p, "bytes": n, "files": count}, e
	default:
		if !st.Mode().IsRegular() {
			return nil, fail("需要普通文件")
		}
		f, e := os.Open(p)
		if e != nil {
			return nil, e
		}
		defer f.Close()
		return display(a[0], st.Size(), f.ReadAt, o)
	}
}
