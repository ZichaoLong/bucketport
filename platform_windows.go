package main

import (
	"errors"
	"golang.org/x/sys/windows"
	"os"
	"path/filepath"
	"time"
	"unsafe"
)

const executableName = "bucketport.exe"
const nonblock = 0
const nofollow = 0 // Open files are also checked against Lstat and their directory handle.

func fileIdentity(f *os.File, info os.FileInfo) (fileMark, error) {
	var id windows.ByHandleFileInformation
	h := windows.Handle(f.Fd())
	if e := windows.GetFileInformationByHandle(h, &id); e != nil {
		return fileMark{}, e
	}
	// FILE_BASIC_INFO contains four 64-bit timestamps followed by attributes.
	var basic struct {
		Creation, Access, Write, Change int64
		Attributes, Pad                 uint32
	}
	if e := windows.GetFileInformationByHandleEx(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))); e != nil {
		return fileMark{}, e
	}
	return fileMark{info.Size(), info.ModTime().UnixNano(), basic.Change, uint64(id.VolumeSerialNumber), uint64(id.FileIndexHigh)<<32 | uint64(id.FileIndexLow)}, nil
}
func checkpointLease(dir string, exclusive bool) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, ".checkpoint-gate"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = checkWindowsGate(windows.Handle(f.Fd())); err != nil {
		f.Close()
		return nil, err
	}
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if exclusive {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	if err = windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, &windows.Overlapped{}); err != nil {
		f.Close()
		return nil, busyCheckpoint(dir, err)
	}
	return func() { f.Close() }, nil
}

// A managed gate is an empty regular file. Preserve unrelated content.
func checkWindowsGate(h windows.Handle) error {
	var st windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &st); err != nil {
		return err
	}
	if st.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 || st.FileSizeHigh != 0 || st.FileSizeLow != 0 {
		return fail("preserving an unrecognized checkpoint gate")
	}
	return nil
}

// Use an exclusive Windows share while purging. Delete-on-close retires the
// gate before another transfer can acquire it. A preview never creates a file.
func checkpointPurgeLease(dir string, dry bool) (func(), error) {
	path, err := windows.UTF16PtrFromString(filepath.Join(dir, ".checkpoint-gate"))
	if err != nil {
		return nil, err
	}
	access, creation, flags := uint32(windows.GENERIC_READ|windows.DELETE), uint32(windows.OPEN_ALWAYS), uint32(windows.FILE_FLAG_OPEN_REPARSE_POINT)
	if dry {
		access, creation = windows.GENERIC_READ, windows.OPEN_EXISTING
	}
	h, err := windows.CreateFile(path, access, 0, nil, creation, flags, 0)
	if dry && errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return func() {}, nil
	}
	if err != nil {
		return nil, busyCheckpoint(dir, err)
	}
	if err = checkWindowsGate(h); err == nil && !dry {
		var remove byte = 1
		err = windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, &remove, 1)
	}
	if err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	return func() { windows.CloseHandle(h) }, nil
}

func tryLockFile(f *os.File) error {
	return windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})
}
func lockFile(f *os.File) error {
	return windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &windows.Overlapped{})
}
func replaceFile(src, dst string) error {
	a, e := windows.UTF16PtrFromString(src)
	if e != nil {
		return e
	}
	b, e := windows.UTF16PtrFromString(dst)
	if e != nil {
		return e
	}
	return windows.MoveFileEx(a, b, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}
func availableBytes(dir string) (uint64, bool, error) {
	p, e := windows.UTF16PtrFromString(dir)
	if e != nil {
		return 0, false, e
	}
	var avail uint64
	e = windows.GetDiskFreeSpaceEx(p, &avail, nil, nil)
	return avail, true, e
}
func terminalOutput() (func(), error) {
	h := windows.Handle(os.Stderr.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(h, &mode); err != nil {
		return nil, err
	}
	if err := windows.SetConsoleMode(h, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING); err != nil {
		return nil, err
	}
	return func() { _ = windows.SetConsoleMode(h, mode) }, nil
}

// Used only for the disk allocation estimate.
func allocationInfo(string) (uint64, *uint64) { return 4096, nil }

// Windows does not support fsync on a directory handle.
func syncDownloadDir(*os.Root) error { return nil }

// NTFS can inherit a recently deleted name's creation time on rename.
// Use the volume and file index from fileIdentity plus the content checkpoint.
func downloadBirth(*os.File, os.FileInfo) int64 { return 0 }

// Console input reports its new dimensions on the next key event.
func terminalReady(fd int) bool { return true }

func diskFailure(err error) string {
	switch {
	case errors.Is(err, windows.ERROR_DISK_QUOTA_EXCEEDED):
		return "quota"
	case errors.Is(err, windows.ERROR_DISK_FULL), errors.Is(err, windows.ERROR_HANDLE_DISK_FULL):
		return "no_space"
	}
	return ""
}

func memberTime(_ *os.Root, f *os.File, t time.Time) error {
	if t.Year() < 1601 {
		return fail("Windows 不支持该归档修改时间")
	}
	ticks := (t.Unix()+11644473600)*10_000_000 + int64(t.Nanosecond()/100)
	ft := windows.Filetime{LowDateTime: uint32(ticks), HighDateTime: uint32(ticks >> 32)}
	return windows.SetFileTime(windows.Handle(f.Fd()), nil, nil, &ft)
}
