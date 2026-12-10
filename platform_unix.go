//go:build linux || darwin

package main

import (
	"os"
	"path/filepath"
	"syscall"
)

const executableName = "bucketport"
const nonblock = syscall.O_NONBLOCK
const nofollow = syscall.O_NOFOLLOW

func lockFile(f *os.File) error { return syscall.Flock(int(f.Fd()), syscall.LOCK_EX) }
func replaceFile(src, dst string) error {
	if err := os.Rename(src, dst); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(dst))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
func terminalOutput() (func(), error) { return func() {}, nil }

func syncDownloadDir(dir *os.Root) error {
	f, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
