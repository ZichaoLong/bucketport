package main

import (
	"golang.org/x/sys/unix"
	"os"
	"strconv"
	"syscall"
	"time"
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

// Link via procfs so unprivileged members need no CAP_DAC_READ_SEARCH.
func anonymousMember(dir *os.Root, name string) (*os.File, func() error, func()) {
	d, e := dir.Open(".")
	if e != nil {
		return nil, nil, nil
	}
	fd, e := unix.Openat(int(d.Fd()), ".", unix.O_TMPFILE|unix.O_RDWR|unix.O_CLOEXEC, 0600)
	if e != nil {
		d.Close()
		return nil, nil, nil
	}
	f := os.NewFile(uintptr(fd), "anonymous download")
	return f, func() error {
		return unix.Linkat(unix.AT_FDCWD, "/proc/self/fd/"+strconv.Itoa(int(f.Fd())), int(d.Fd()), name, unix.AT_SYMLINK_FOLLOW)
	}, func() { d.Close() }
}

func memberTime(_ *os.Root, f *os.File, t time.Time) error {
	ts := []unix.Timespec{{Nsec: unix.UTIME_OMIT}, {Sec: t.Unix(), Nsec: int64(t.Nanosecond())}}
	err := unix.UtimesNanoAt(int(f.Fd()), "", ts, unix.AT_EMPTY_PATH)
	if err == unix.EINVAL || err == unix.ENOENT {
		// AT_EMPTY_PATH for utimensat requires Linux 5.8.
		return unix.UtimesNano("/proc/self/fd/"+strconv.Itoa(int(f.Fd())), ts)
	}
	return err
}
