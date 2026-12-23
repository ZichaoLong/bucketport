//go:build linux || darwin

package main

import (
	"syscall"
	"testing"
)

func TestSpaceErrno(t *testing.T) { checkDiskCodes(t, syscall.EDQUOT, syscall.ENOSPC) }
