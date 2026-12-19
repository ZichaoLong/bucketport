package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// A shared read lock is sufficient for clients. Taking an exclusive lock
// requires write access to the site configuration, reserved for the admin.
func checkpointPoolLease(exclusive bool) (func(), error) {
	flags, kind := os.O_RDONLY, int16(unix.F_RDLCK)
	if exclusive {
		flags, kind = os.O_RDWR, unix.F_WRLCK
	}
	f, err := os.OpenFile(checkpointConfig, flags|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	lock := unix.Flock_t{Type: kind, Whence: 0, Len: 1}
	if err = unix.FcntlFlock(f.Fd(), unix.F_OFD_SETLK, &lock); err != nil {
		f.Close()
		return nil, busyCheckpoint(checkpointConfig, err)
	}
	return func() { f.Close() }, nil
}
func checkPool(dir string) error {
	for p := dir; ; p = filepath.Dir(p) {
		st, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if !st.IsDir() || st.Sys().(*syscall.Stat_t).Uid != 0 || st.Mode().Perm()&0022 != 0 {
			return fail("checkpoint pool must have a trusted owner and parents: %s", p)
		}
		if p == "/" {
			break
		}
	}
	return nil
}
func checkAccountDir(p string, uid int) error {
	st, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if !st.IsDir() || st.Sys().(*syscall.Stat_t).Uid != uint32(uid) || st.Mode().Perm() != 0700 {
		return fail("private checkpoint directory is not available: %s", p)
	}
	return nil
}

func managedCheckpointWorker(action string) error {
	if action != "list" && action != "clean" {
		return fail("unknown checkpoint action")
	}
	pool, err := configuredPool()
	if err != nil {
		return err
	}
	if pool == "" {
		return fail("missing checkpoint pool")
	}
	dir := filepath.Join(pool, strconv.Itoa(os.Getuid()))
	if err = checkAccountDir(dir, os.Getuid()); err != nil {
		return err
	}
	dirs := []string{dir}
	account, err := user.LookupId(strconv.Itoa(os.Getuid()))
	if err != nil {
		return err
	}
	if filepath.IsAbs(account.HomeDir) && account.HomeDir != "/" {
		dirs = append(dirs, filepath.Join(account.HomeDir, ".local", "state", "bucketport"))
	}
	files, release, err := cleanUserScopes(dirs, action == "list")
	if err != nil {
		return err
	}
	defer release()
	return json.NewEncoder(os.Stdout).Encode(files)
}

// User-controlled download receipts are interpreted only with their owner's credentials.
func purgeManagedPool(pool string, dry bool) ([]string, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	binary, err := os.Open(exe)
	if err != nil {
		return nil, err
	}
	defer binary.Close()
	entries, err := os.ReadDir(pool)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, entry := range entries {
		uid, er := strconv.ParseUint(entry.Name(), 10, 32)
		if er != nil || strconv.FormatUint(uid, 10) != entry.Name() {
			continue
		}
		dir := filepath.Join(pool, entry.Name())
		if er = checkAccountDir(dir, int(uid)); er != nil {
			return nil, er
		}
		st, er := os.Lstat(dir)
		if er != nil {
			return nil, er
		}
		action := "clean"
		if dry {
			action = "list"
		}
		cmd := exec.Command("/proc/self/fd/3", "__managed-checkpoint-cleanup", action)
		cmd.ExtraFiles = []*os.File{binary}
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/"}
		cmd.Dir = "/"
		if os.Geteuid() != int(uid) {
			cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: st.Sys().(*syscall.Stat_t).Gid, Groups: []uint32{}}}
		}
		raw, er := cmd.Output()
		if er != nil {
			if ex, ok := er.(*exec.ExitError); ok {
				return nil, fmt.Errorf("checkpoint UID %d: %s", uid, ex.Stderr)
			}
			return nil, er
		}
		var paths []string
		if er = json.Unmarshal(raw, &paths); er != nil {
			return nil, er
		}
		out = append(out, paths...)
	}
	return out, nil
}

func checkIsMount(p string) error {
	var a, b unix.Stat_t
	if e := unix.Stat(p, &a); e != nil {
		return e
	}
	if e := unix.Stat(filepath.Dir(p), &b); e != nil {
		return e
	}
	if a.Dev == b.Dev {
		return fail("managed storage is not mounted: %s", p)
	}
	return nil
}

// A privileged controller never interprets someone else's receipt, opens
// a receipt-supplied path, or executes a program from the user's directory.
func managedTasks(only, id string) (pendingList, error) {
	var r pendingList
	pool, e := configuredPool()
	if e != nil {
		return r, e
	}
	accounts := []string{"0"}
	if pool != "" {
		entries, er := os.ReadDir(pool)
		if er != nil {
			return r, er
		}
		for _, d := range entries {
			u, er := strconv.ParseUint(d.Name(), 10, 32)
			if er != nil || u == 0 || strconv.FormatUint(u, 10) != d.Name() {
				continue
			}
			accounts = append(accounts, d.Name())
		}
	}
	exe, e := os.Open("/proc/self/exe")
	if e != nil {
		return r, e
	}
	defer exe.Close()
	return combineManagedTasks(accounts, only, id, func(uid string) (pendingList, error) {
		var rows pendingList
		u, err := strconv.ParseUint(uid, 10, 32)
		if err != nil {
			return nil, err
		}
		if u != 0 {
			if err = checkAccountDir(filepath.Join(pool, uid), int(u)); err != nil {
				return nil, err
			}
		}
		a, err := user.LookupId(uid)
		if err != nil {
			return nil, err
		}
		g, err := strconv.ParseUint(a.Gid, 10, 32)
		if err != nil {
			return nil, err
		}
		cmd := exec.Command("/proc/self/fd/3", "__cleanup-tasks", id)
		cmd.ExtraFiles = []*os.File{exe}
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + a.HomeDir}
		cmd.Dir = "/"
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(u), Gid: uint32(g), Groups: []uint32{}}}
		raw, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("检查 UID %s 的本地任务失败，已保留未确认的断点: %w", uid, err)
		}
		var x []taskView
		if err = json.Unmarshal(raw, &x); err != nil {
			return nil, err
		}
		for _, item := range x {
			if !validDigest(item.ID, 6) || !validDigest(item.Group, 16) {
				return nil, fail("invalid task worker response")
			}
			rows = append(rows, pendingItem{worker: uid, ID: item.ID, group: item.Group, Kind: item.Kind, Busy: item.Busy, modified: item.Updated})
		}
		return rows, nil
	})
}

func combineManagedTasks(accounts []string, only, id string, inspect func(string) (pendingList, error)) (pendingList, error) {
	var r pendingList
	for _, uid := range accounts {
		if id != "" {
			if uid == only {
				return inspect(uid)
			}
			continue
		}
		rows, err := inspect(uid)
		if err != nil {
			r = append(r, pendingItem{worker: uid, ID: digestID("retained-account", uid)[:12], Kind: "retained"})
			continue
		}
		r = append(r, rows...)
	}
	if id != "" {
		return nil, fail("account changed")
	}
	return r, nil
}
