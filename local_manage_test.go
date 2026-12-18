package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/rivo/uniseg"
)

func manageArg(t *testing.T, c *Client, args ...string) (any, error) {
	t.Helper()
	o, pos, err := parse(append([]string{"--json"}, args...))
	if err != nil {
		return nil, err
	}
	return c.cmd(pos, o)
}

func TestManageLocalFiles(t *testing.T) {
	base := t.TempDir()
	c := &Client{localDir: base, cwd: "/home/alice"}
	run := func(a ...string) any {
		t.Helper()
		out, err := manageArg(t, c, a...)
		if err != nil {
			t.Fatal(a, err)
		}
		return out
	}
	refuse := func(a ...string) {
		t.Helper()
		if _, e := manageArg(t, c, a...); e == nil {
			t.Fatal("unexpected success", a)
		}
	}
	dir := "本地 文件"
	d := filepath.Join(base, dir)
	src := "local:" + dir
	refuse("mkdir", "local:missing/child")
	run("mkdir", src)
	refuse("mkdir", src)
	run("mkdir", src+"/empty")
	run("mkdir", src+"/nested")
	data := filepath.Join(d, "nested", "data #.txt")
	if e := os.WriteFile(data, []byte("1234"), 0600); e != nil {
		t.Fatal(e)
	}
	refuse("rmdir", src)
	refuse("rmdir", src+"/nested/data #.txt")
	refuse("rm", src+"/nested/data #.txt/")
	refuse("rm", src+"/empty")
	refuse("rm", src)
	run("rmdir", src+"/empty")
	for _, name := range []string{"./empty", "上级 样例"} {
		if e := os.WriteFile(filepath.Join(d, name), nil, 0600); e != nil {
			t.Fatal(e)
		}
	}
	plan := run("rm", "-r", src, "--dry-run").(removalPlan)
	if plan.Files != int64(3) || plan.Directories != int64(2) || plan.Bytes != int64(4) || !present(data) {
		t.Fatal(plan)
	}
	run("cd", src)
	if c.cwd != "/home/alice" {
		t.Fatal(c.cwd)
	}
	for _, op := range []string{"rm", "mkdir", "rmdir"} {
		for _, arg := range []string{"abc", "obs:abc"} {
			_, local, e := c.route([]string{op, arg}, options{})
			if e != nil || local {
				t.Fatalf("%s %q switched to local: %v", op, arg, e)
			}
		}
		if !slices.Equal(completions(c, []string{op}, ""), []string{"local:", "obs:"}) {
			t.Fatal(op)
		}
	}
	got := completions(c, []string{"rmdir"}, "local:")
	if !slices.Equal(got, []string{"local:nested" + string(filepath.Separator)}) {
		t.Fatal(got)
	}
	if !slices.Contains(completions(c, []string{"rm"}, "local:"), "local:上级 样例") {
		t.Fatal("file completion")
	}
	run("rm", "local:上级 样例")
	run("rm", "local:./empty")
	run("rm", "local:nested/data #.txt", "--dry-run")
	run("cd", "local:..")
	if ret := run("rm", "-r", src).(removalResult); ret.Removed != 3 || present(d) {
		t.Fatal(ret)
	}
}

func TestManageGuard(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "guard", "home")
	dir := filepath.Join(base, "session", "cwd")
	for _, p := range []string{home, dir} {
		if e := os.MkdirAll(p, 0700); e != nil {
			t.Fatal(e)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	c := &Client{localDir: dir}
	for _, target := range []string{home, filepath.Dir(home), dir, filepath.Dir(dir)} {
		for _, cmd := range [][]string{{"rmdir", "local:" + target}, {"rm", "-r", "local:" + target}, {"rm", "-r", "local:" + target, "--dry-run"}} {
			if _, e := manageArg(t, c, cmd...); e == nil || !present(target) {
				t.Fatal(cmd, e)
			}
		}
	}
	for _, raw := range []string{"", ".", "..", "nested/..", "nested/../sibling", "../dir/.", filepath.VolumeName(base) + string(filepath.Separator)} {
		// Exercise normalization only, never dispatch a real removal of a root.
		if _, e := c.changePath(raw); e == nil {
			t.Fatal("accepted", raw)
		}
	}
	cwd, e := os.Getwd()
	if e != nil {
		t.Fatal(e)
	}
	st, e := os.Stat(cwd)
	if e != nil {
		t.Fatal(e)
	}
	if e = c.guardLocalSelection(cwd, st); e == nil {
		t.Fatal("process cwd")
	}
	if runtime.GOOS == "linux" && guardDirectory("/proc", true) == nil {
		t.Fatal("mount point")
	}
}

func TestManageLinksAndReplacements(t *testing.T) {
	base := t.TempDir()
	c := &Client{localDir: base}
	target := filepath.Join(base, "outside")
	inner := filepath.Join(base, "inside")
	for _, p := range []string{inner, target} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	keep := filepath.Join(target, "safe")
	if e := os.WriteFile(keep, []byte("safe"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink(target, filepath.Join(inner, "out")); e != nil {
		t.Skip(e)
	}
	for key, dst := range map[string]string{"loop": inner, "missing": filepath.Join(base, "does-not-exist"), "outside-file": keep} {
		if e := os.Symlink(dst, filepath.Join(inner, key)); e != nil {
			t.Fatal(e)
		}
	}
	if _, e := manageArg(t, c, "rmdir", "local:inside/out"); e == nil {
		t.Fatal("rmdir followed link")
	}
	report, e := manageArg(t, c, "rm", "-r", "local:inside", "--dry-run")
	if e != nil || report.(removalPlan).Links != int64(4) || report.(removalPlan).Bytes != int64(0) {
		t.Fatal(report, e)
	}
	if _, e = manageArg(t, c, "rm", "local:inside/missing"); e != nil {
		t.Fatal(e)
	}
	if _, e = manageArg(t, c, "rm", "-r", "local:inside"); e != nil {
		t.Fatal(e)
	}
	if !present(keep) || present(inner) {
		t.Fatal("link target affected or incomplete removal")
	}
	if e = os.Symlink(target, inner); e != nil {
		t.Fatal(e)
	}
	if _, e = manageArg(t, c, "rm", "local:inside"); e != nil || !present(keep) {
		t.Fatal(e)
	}
}

func TestManageManyEntries(t *testing.T) {
	base := t.TempDir()
	c := &Client{localDir: base}
	if _, err := manageArg(t, c, "mkdir", "local:many"); err != nil {
		t.Fatal(err)
	}
	for i := range 545 {
		if err := os.WriteFile(filepath.Join(base, "many", fmt.Sprint(i)), []byte{0}, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if ret, e := manageArg(t, c, "rm", "-r", "local:many"); e != nil || ret.(removalResult).Removed != 546 {
		t.Fatal(ret, e)
	}
}

func TestWelcomeLayers(t *testing.T) {
	for _, width := range []int{40, 60, 80, 100, 120} {
		var b bytes.Buffer
		if e := renderWelcome(&b, width); e != nil {
			t.Fatal(e)
		}
		s := b.String()
		if strings.Contains(s, "pending") || strings.Count(s, "tar ") != 1 || strings.Index(s, "bundle ·") < strings.Index(s, "tar ") || !strings.Contains(s, "exit 或 Ctrl+D 退出") || !strings.Contains(s, "help bundle") {
			t.Fatal(s)
		}
		for _, line := range strings.Split(s, "\n") {
			if uniseg.StringWidth(line) > width {
				t.Errorf("%d: %s (%d)", width, line, uniseg.StringWidth(line))
			}
		}
	}
}

func TestManageLinkedHome(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "data", "home")
	alias := filepath.Join(base, "links", "user")
	if e := os.MkdirAll(real, 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.MkdirAll(filepath.Dir(alias), 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink(real, alias); e != nil {
		t.Skip(e)
	}
	t.Setenv("HOME", alias)
	t.Setenv("USERPROFILE", alias)
	c := &Client{localDir: base}
	for _, target := range []string{alias, real, filepath.Dir(alias), filepath.Dir(real)} {
		if _, e := manageArg(t, c, "rm", "-r", "local:"+target); e == nil {
			t.Fatal("unprotected path", target)
		}
		if !present(alias) {
			t.Fatal("removed linked home")
		}
	}
	// An unrelated link to a protected directory is still just a link.
	other := filepath.Join(base, "scratch-link")
	if e := os.Symlink(real, other); e != nil {
		t.Fatal(e)
	}
	if _, e := manageArg(t, c, "rm", "local:"+other); e != nil || !present(real) || present(other) {
		t.Fatal(e)
	}
}

func TestManagePreviewDoesNotAuthorizeChanges(t *testing.T) {
	base := t.TempDir()
	c := &Client{localDir: base}
	dir := filepath.Join(base, "target")
	if e := os.Mkdir(dir, 0700); e != nil {
		t.Fatal(e)
	}
	if _, e := manageArg(t, c, "rm", "-r", "local:target", "--dry-run"); e != nil {
		t.Fatal(e)
	}
	// Preview grants no lasting authority. Protect the new working directory.
	if _, e := manageArg(t, c, "cd", "local:target"); e != nil {
		t.Fatal(e)
	}
	if _, e := manageArg(t, c, "rm", "-r", "local:"+dir); e == nil || !present(dir) {
		t.Fatal("working directory removed")
	}
}
