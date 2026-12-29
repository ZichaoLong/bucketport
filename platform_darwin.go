package main

import (
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func fileIdentity(_ *os.File, info os.FileInfo) (fileMark, error) {
	s := info.Sys().(*syscall.Stat_t)
	return fileMark{info.Size(), info.ModTime().UnixNano(), s.Ctimespec.Nano(), uint64(s.Dev), s.Ino}, nil
}
func availableBytes(dir string) (uint64, bool, error) {
	var st syscall.Statfs_t
	e := syscall.Statfs(dir, &st)
	return st.Bavail * uint64(st.Bsize), false, e
}

func allocationInfo(dir string) (uint64, *uint64) {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil {
		return 4096, nil
	}
	n := uint64(st.Ffree)
	return max(1, uint64(st.Bsize)), &n
}

func downloadBirth(_ *os.File, info os.FileInfo) int64 {
	return info.Sys().(*syscall.Stat_t).Birthtimespec.Nano()
}

func memberTime(dir *os.Root, f *os.File, t time.Time) error {
	d, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	ts := []unix.Timespec{unix.NsecToTimespec(time.Now().UnixNano()), {Sec: t.Unix(), Nsec: int64(t.Nanosecond())}}
	return unix.UtimesNanoAt(int(d.Fd()), filepath.Base(f.Name()), ts, unix.AT_SYMLINK_NOFOLLOW)
}
