package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// All recursive user-initiated removals pass this point once. The path has
// already been resolved. Never read a second line from a script as consent.
func (c *Client) confirmRemoval(target string, o options) error {
	if o.b["dry-run"] || o.b["json"] || c.shellEditor == nil && !interactive(o) {
		return nil
	}
	answer, err := c.askWithNotice("即将递归删除 "+safeLabel(target), "确认删除？[y/N] ")
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, errEditCancel) {
		return err
	}
	if err != nil || answer != "y" {
		return fault("cancelled", "已取消删除")
	}
	return nil
}

// Resolve only the parent. The final component belongs to the selected
// directory even if it is a link to a different filesystem or a broken link.
func (c *Client) changePath(raw string) (string, error) {
	if raw == "" || strings.IndexByte(raw, 0) >= 0 {
		return "", fail("请指定本地路径")
	}
	leaf := filepath.Base(raw)
	if leaf == "." || leaf == ".." || !localComponent(leaf) || filepath.VolumeName(raw) != "" && !filepath.IsAbs(raw) {
		return "", fail("请指定具体的本地文件或目录，不能操作根目录、. 或 ..")
	}
	// Lexically folding a/../b could silently select a different b when a is
	// a symlink. Allow leading ../ for navigation, never collapse an alias.
	named := false
	for _, part := range strings.Split(filepath.ToSlash(raw), "/") {
		switch part {
		case "", ".":
		case "..":
			if named {
				return "", fail("路径中含有可能改变目标的 ..，请改用明确的路径")
			}
		default:
			named = true
		}
	}
	p, e := filepath.Abs(c.localPath(raw))
	if e != nil {
		return "", e
	}
	if filepath.Dir(p) == p || filepath.Base(p) != leaf {
		return "", fail("请指定具体的文件或目录")
	}
	parent, e := filepath.EvalSymlinks(filepath.Dir(p))
	if e != nil {
		return "", fmt.Errorf("无法访问上级目录 %q: %w", filepath.Dir(p), e)
	}
	return filepath.Join(parent, leaf), nil
}

// A home or working directory can itself be a link. Check its spelling
// as well as the resolved path, including any ancestor symlinks. Do not
// resolve an unrelated leaf link: removing that link is safe.
func (c *Client) guardLocalSelection(target string, info os.FileInfo) error {
	if filepath.Dir(target) == target {
		return fail("不能删除文件系统根目录")
	}
	cwd, e := os.Getwd()
	if e != nil {
		return e
	}
	home, e := os.UserHomeDir()
	if e != nil {
		return fmt.Errorf("无法核对用户家目录: %w", e)
	}
	for _, active := range []string{home, cwd, c.localDir} {
		if active == "" {
			continue
		}
		real, e := filepath.EvalSymlinks(active)
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			return fmt.Errorf("无法核对受保护的目录 %q: %w", active, e)
		}
		for _, p := range []string{active, real} {
			if p == "" {
				continue
			}
			if rel, e := filepath.Rel(target, p); e == nil && filepath.IsLocal(rel) {
				return fail("不能删除家目录、当前工作目录或其上级目录 %q", target)
			}
			// Also cover case-insensitive spellings and links in a parent.
			for at := p; ; at = filepath.Dir(at) {
				if st, err := os.Lstat(at); err == nil && os.SameFile(st, info) {
					return fail("目标是家目录、当前工作目录或其上级目录 %q", target)
				}
				if filepath.Dir(at) == at {
					break
				}
			}
		}
	}
	if info.IsDir() {
		return guardDirectory(target, true)
	}
	return nil
}

func (c *Client) localChange(op, raw string, o options) (any, error) {
	target, e := c.changePath(raw)
	if e != nil {
		return nil, e
	}
	label := "local:" + target
	if bucketportMountSource(target, true) != "" {
		return nil, fail("Bucketport 挂载只读。请用 stat 查看已挂载文件或目录对应的 obs: 路径，再通过该路径管理文件")
	}
	base, leaf := filepath.Dir(target), filepath.Base(target)
	parent, e := openUnderMode(base, "", false)
	if e != nil {
		return nil, e
	}
	defer parent.Close()
	if op == "mkdir" {
		if e = parent.Mkdir(leaf, 0777); e != nil {
			return nil, fmt.Errorf("创建 %q 失败: %w", label, spaceError(destinationSpace, base, e))
		}
		return label, nil
	}
	info, e := parent.Lstat(leaf)
	if e != nil {
		return nil, e
	}
	recursive, dry := o.b["recursive"], o.b["dry-run"]
	if info.IsDir() {
		if op == "rm" && !recursive {
			return nil, fail("这是目录。删除空目录请用 rmdir，递归删除请用 rm -r")
		}
	} else if op == "rmdir" || os.IsPathSeparator(raw[len(raw)-1]) {
		return nil, fail("目标不是目录 %q。删除符号链接请用 rm 并去掉末尾的目录分隔符", label)
	}
	if info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		if e = c.guardLocalSelection(target, info); e != nil {
			return nil, e
		}
	}
	if op == "rmdir" {
		if e = checkLocalEntry(parent, leaf, info); e != nil {
			return nil, e
		}
		if e = parent.Remove(leaf); e != nil {
			return nil, fmt.Errorf("只能删除空目录 %q: %w", label, e)
		}
		return label, nil
	}
	if op != "rm" {
		return nil, fail("未知的本地操作")
	}
	// Pin the original directory across the prompt. Detect re-creation even
	// when the OS would otherwise reuse its inode immediately.
	if info.IsDir() && !dry {
		hold, e := parent.OpenRoot(leaf)
		if e != nil {
			return nil, e
		}
		defer hold.Close()
		if e = checkLocalEntry(hold, ".", info); e != nil {
			return nil, e
		}
	}
	if recursive && !dry {
		if e = c.confirmRemoval(label, o); e != nil {
			return nil, e
		}
		now, e := c.changePath(raw)
		if e != nil {
			return nil, e
		}
		if now != target {
			return nil, fail("目标路径已变化，停止删除")
		}
		if info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			if e = c.guardLocalSelection(target, info); e != nil {
				return nil, e
			}
		}
	}
	m := localRemoval{client: c, dry: dry, progress: c.progress, root: target, identity: info}
	phase := "删除本地文件"
	if dry {
		phase = "预演删除"
	}
	m.progress.phase(phase, "项", 0)
	if e = m.visit(parent, leaf, info); e != nil {
		if m.removed != 0 {
			return nil, fmt.Errorf("已删除 %d 项，剩余内容请重新核对: %w", m.removed, e)
		}
		return nil, e
	}
	if dry {
		return removalPlan{Dry: true, Target: label, Recursive: recursive, Files: m.files, Directories: m.dirs, Bytes: m.bytes, Links: m.links}, nil
	}
	return removalResult{m.removed}, nil
}

type localRemoval struct {
	client                             *Client
	dry                                bool
	progress                           *progress
	root                               string
	identity                           os.FileInfo
	files, dirs, bytes, links, removed int64
}

func checkLocalEntry(d *os.Root, leaf string, expected os.FileInfo) error {
	st, e := d.Lstat(leaf)
	if e != nil {
		return e
	}
	if !os.SameFile(st, expected) || st.Mode().Type() != expected.Mode().Type() {
		return fail("目标 %q 已被替换，停止删除", filepath.Join(d.Name(), leaf))
	}
	return nil
}

func (m *localRemoval) checkRoot() error {
	st, e := os.Lstat(m.root)
	if e != nil {
		return e
	}
	if !os.SameFile(st, m.identity) {
		return fail("目标 %q 已被替换，停止删除", m.root)
	}
	return nil
}

// The same descriptor-relative walk powers previews and deletion. One
// directory page per depth, no all-path journal and no symlink traversal.
func (m *localRemoval) visit(parent *os.Root, name string, st os.FileInfo) error {
	if err := m.client.cancelled(); err != nil {
		return err
	}
	var size int64
	switch {
	case st.IsDir():
		if e := m.children(parent, name, st); e != nil {
			return e
		}
		m.dirs++
	case st.Mode().IsRegular():
		m.files++
		size = st.Size()
		m.bytes += size
	case st.Mode()&os.ModeSymlink != 0:
		m.links++
	default:
		return fail("不删除设备、管道等特殊文件 %q", filepath.Join(parent.Name(), name))
	}
	if !m.dry {
		if err := m.client.cancelled(); err != nil {
			return err
		}
		if e := m.checkRoot(); e != nil {
			return e
		}
		// An open directory handle remains usable after a rename. Also
		// check the path visible to the caller before touching that tree.
		if full := filepath.Join(parent.Name(), name); full != m.root {
			named, e := os.Lstat(full)
			if e != nil {
				return e
			}
			if !os.SameFile(named, st) {
				return fail("路径 %q 已变化，停止删除", full)
			}
		}
		if e := checkLocalEntry(parent, name, st); e != nil {
			return e
		}
		if e := parent.Remove(name); e != nil {
			return e
		}
		m.removed++
	}
	m.progress.found(size)
	return nil
}

func (m *localRemoval) children(parent *os.Root, name string, st os.FileInfo) error {
	dir, e := parent.OpenRoot(name)
	if e != nil {
		return e
	}
	defer dir.Close()
	if e = m.checkRoot(); e != nil {
		return e
	}
	if e = checkLocalEntry(dir, ".", st); e != nil {
		return e
	}
	f, e := dir.Open(".")
	if e != nil {
		return e
	}
	defer f.Close()
	for {
		batch, err := f.ReadDir(256)
		if err != nil && err != io.EOF {
			return err
		}
		if e = checkLocalEntry(parent, name, st); e != nil {
			return e
		}
		for _, entry := range batch {
			info, e := dir.Lstat(entry.Name())
			if e != nil {
				return e
			}
			if e = m.visit(dir, entry.Name(), info); e != nil {
				return e
			}
		}
		if err == io.EOF || len(batch) == 0 {
			return nil
		}
	}
}
