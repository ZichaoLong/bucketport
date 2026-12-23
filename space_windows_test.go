package main

import (
	"golang.org/x/sys/windows"
	"testing"
)

func TestSpaceErrno(t *testing.T) {
	for _, code := range []error{windows.ERROR_DISK_FULL, windows.ERROR_HANDLE_DISK_FULL} {
		checkDiskCodes(t, windows.ERROR_DISK_QUOTA_EXCEEDED, code)
	}
}
