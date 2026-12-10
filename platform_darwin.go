package main

import (
	"os"
	"syscall"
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
