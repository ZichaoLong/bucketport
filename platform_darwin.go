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
