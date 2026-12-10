package main

import (
	"os"
	"syscall"
)

const linuxService = true

func fileIdentity(_ *os.File, info os.FileInfo) (fileMark, error) {
	s := info.Sys().(*syscall.Stat_t)
	return fileMark{info.Size(), info.ModTime().UnixNano(), s.Ctim.Nano(), uint64(s.Dev), s.Ino}, nil
}
