package main

import (
	"golang.org/x/sys/windows"
	"os"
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

func downloadBirth(f *os.File, _ os.FileInfo) int64 {
	var id windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &id); err != nil {
		return 0
	}
	return id.CreationTime.Nanoseconds()
}
