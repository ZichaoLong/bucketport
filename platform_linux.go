package main

import (
	"golang.org/x/sys/unix"
	"os"
	"syscall"
)

const linuxService = true

func fileIdentity(_ *os.File, info os.FileInfo) (fileMark, error) {
	s := info.Sys().(*syscall.Stat_t)
	return fileMark{info.Size(), info.ModTime().UnixNano(), s.Ctim.Nano(), uint64(s.Dev), s.Ino}, nil
}

// Birth time, when available, distinguishes a freshly reused inode.
func downloadBirth(f *os.File, _ os.FileInfo) int64 {
	var st unix.Statx_t
	if err := unix.Statx(int(f.Fd()), "", unix.AT_EMPTY_PATH, unix.STATX_BTIME, &st); err == nil && st.Mask&unix.STATX_BTIME != 0 {
		return st.Btime.Sec*1e9 + int64(st.Btime.Nsec)
	}
	return 0
}
