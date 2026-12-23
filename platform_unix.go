//go:build linux || darwin

package main

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

const executableName = "bucketport"
const nonblock = syscall.O_NONBLOCK
const nofollow = syscall.O_NOFOLLOW

func checkpointLease(dir string, exclusive bool) (func(), error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	mode := syscall.LOCK_SH
	if exclusive {
		mode = syscall.LOCK_EX
	}
	if err = syscall.Flock(int(f.Fd()), mode|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, busyCheckpoint(dir, err)
	}
	current, err := os.Stat(dir)
	held, stErr := f.Stat()
	if err != nil || stErr != nil || !os.SameFile(current, held) {
		f.Close()
		return nil, fail("checkpoint directory changed")
	}
	return func() { f.Close() }, nil
}
func checkpointPurgeLease(dir string, dry bool) (func(), error) {
	return checkpointLease(dir, true)
}

func tryLockFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}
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

// A bounded wait notices terminal resizes without a second reader consuming
// input intended for a foreground task or pager.
func terminalReady(fd int) bool {
	events := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	n, err := unix.Poll(events, 250)
	return n > 0 || err != nil && err != unix.EINTR
}

func diskFailure(err error) string {
	switch {
	case errors.Is(err, syscall.EDQUOT):
		return "quota"
	case errors.Is(err, syscall.ENOSPC):
		return "no_space"
	}
	return ""
}
