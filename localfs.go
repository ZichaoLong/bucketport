package main

import (
	"errors"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Resolve links in the destination explicitly chosen by the user. Remote child
// names are handled separately by openUnder, which refuses symlink traversal.
func resolveLocalRoot(local string) (string, string, error) {
	root, err := filepath.Abs(local)
	if err != nil {
		return "", "", err
	}
	for ancestor := root; ; ancestor = filepath.Dir(ancestor) {
		_, err := os.Lstat(ancestor)
		if errors.Is(err, os.ErrNotExist) && ancestor != filepath.Dir(ancestor) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		base, err := filepath.EvalSymlinks(ancestor)
		if err != nil {
			return "", "", err
		}
		st, err := os.Stat(base)
		if err != nil {
			return "", "", err
		}
		if !st.IsDir() {
			return "", "", fail("expected a local directory: %s", ancestor)
		}
		rel, err := filepath.Rel(ancestor, root)
		if err != nil {
			return "", "", err
		}
		return filepath.Join(base, rel), base, nil
	}
}

// Keep directory handles all the way through creating and publishing downloaded files.
func openUnder(base, rel string) (*os.Root, error) {
	return openUnderMode(base, rel, true)
}
func openUnderMode(base, rel string, create bool) (*os.Root, error) {
	base, err := filepath.Abs(base)
	if err != nil {
		return nil, err
	}
	if create {
		if e := os.MkdirAll(base, 0700); e != nil {
			return nil, e
		}
	}
	info, e := os.Lstat(base)
	if e != nil {
		return nil, e
	}
	if !info.IsDir() {
		return nil, fail("expected a local directory: %s", base)
	}
	actual, e := filepath.EvalSymlinks(base)
	if e != nil {
		return nil, e
	}
	dir, e := os.OpenRoot(actual)
	if e != nil {
		return nil, e
	}
	opened, e := dir.Stat(".")
	if e != nil || !os.SameFile(info, opened) {
		dir.Close()
		return nil, fail("local directory changed: %s", base)
	}
	if rel == "." || rel == "" {
		return dir, nil
	}
	for _, name := range strings.Split(rel, "/") {
		if !localComponent(name) {
			dir.Close()
			return nil, fail("unsupported local directory name %q", name)
		}
		info, e = dir.Lstat(name)
		if create && errors.Is(e, os.ErrNotExist) {
			if e = dir.Mkdir(name, 0700); e != nil && !errors.Is(e, os.ErrExist) {
				dir.Close()
				return nil, e
			}
			info, e = dir.Lstat(name)
		}
		if e != nil {
			dir.Close()
			return nil, e
		}
		if !info.IsDir() {
			dir.Close()
			return nil, fail("expected a local directory: %s", name)
		}
		next, err := dir.OpenRoot(name)
		dir.Close()
		if err != nil {
			return nil, err
		}
		opened, err = next.Stat(".")
		if err != nil || !os.SameFile(info, opened) {
			next.Close()
			return nil, fail("local directory changed: %s", name)
		}
		dir = next
	}
	return dir, nil
}
func localComponent(s string) bool {
	if !safeName(s) {
		return false
	}
	if runtime.GOOS == "windows" && (strings.ContainsAny(s, `<>:"|?*`) || strings.HasSuffix(s, ".") || strings.HasSuffix(s, " ")) {
		return false
	}
	_, e := filepath.Localize(s)
	return e == nil
}

// Keep the spelling of a case-folded component across directory pages.
type localTreeEntry struct {
	spelling string
	dir      bool
}
type localTreeIndex map[string]localTreeEntry

func (idx *localTreeIndex) check(p string) error {
	if p == "" {
		return nil
	}
	if *idx == nil {
		*idx = make(localTreeIndex)
	}
	var full string
	parts := strings.Split(strings.TrimSuffix(p, "/"), "/")
	for i, s := range parts {
		if !localComponent(s) {
			return fail("unsupported local path component %q", s)
		}
		full += s
		key := full
		if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
			key = cases.Fold().String(norm.NFD.String(full))
		}
		current := localTreeEntry{full, i < len(parts)-1 || strings.HasSuffix(p, "/")}
		if prev, ok := (*idx)[key]; ok && prev != current {
			return fail("remote names conflict on the destination filesystem: %q, %q", prev.spelling, full)
		}
		(*idx)[key] = current
		full += "/"
	}
	return nil
}
func checkLocalTree(paths []string) error {
	var idx localTreeIndex
	for _, p := range paths {
		if e := idx.check(p); e != nil {
			return e
		}
	}
	return nil
}
func openSource(p string) (*os.File, error) {
	info, e := os.Lstat(p)
	if e != nil {
		return nil, e
	}
	if !info.Mode().IsRegular() {
		return nil, fail("expected a regular file: %s", p)
	}
	f, e := os.OpenFile(p, os.O_RDONLY|nonblock|nofollow, 0)
	if e != nil {
		return nil, e
	}
	return checkedFile(f, info)
}
func checkedFile(f *os.File, before os.FileInfo) (*os.File, error) {
	after, e := f.Stat()
	if e != nil {
		f.Close()
		return nil, e
	}
	if !after.Mode().IsRegular() || !os.SameFile(before, after) {
		f.Close()
		return nil, fail("local file changed: %s", f.Name())
	}
	return f, nil
}
func openRegularAt(dir *os.Root, name string, flags int) (*os.File, error) {
	before, e := dir.Lstat(name)
	if e != nil {
		return nil, e
	}
	if !before.Mode().IsRegular() {
		return nil, fail("expected a regular file: %s", name)
	}
	f, e := dir.OpenFile(name, flags|nofollow|nonblock, 0)
	if e != nil {
		return nil, e
	}
	return checkedFile(f, before)
}
func pathIdentity(p string) (fileMark, error) {
	f, e := openSource(p)
	if e != nil {
		return fileMark{}, e
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil {
		return fileMark{}, e
	}
	return fileIdentity(f, st)
}
