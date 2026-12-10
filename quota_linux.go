package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

type diskQuota struct {
	Hard, Soft, Used, IHard, ISoft, IUsed, Grace, IGrace uint64
	Valid, Pad                                           uint32
}

func availableBytes(dir string) (uint64, bool, error) {
	var s syscall.Statfs_t
	if e := syscall.Statfs(dir, &s); e != nil {
		return 0, false, e
	}
	avail := s.Bavail * uint64(s.Bsize)
	q, ok := userDiskQuota(dir)
	if !ok {
		return avail, false, nil
	}
	limit := q.Hard
	if q.Soft > 0 && q.Grace > 0 && uint64(time.Now().Unix()) >= q.Grace && (limit == 0 || q.Soft < limit) {
		limit = q.Soft
	}
	if limit != 0 {
		n := limit * 1024
		if n < q.Used {
			n = q.Used
		}
		avail = min(avail, n-q.Used)
	}
	return avail, true, nil
}

func userDiskQuota(dir string) (diskQuota, bool) {
	abs, e := filepath.EvalSymlinks(dir)
	if e != nil {
		return diskQuota{}, false
	}
	abs, _ = filepath.Abs(abs)
	mounts, e := os.ReadFile("/proc/self/mountinfo")
	if e != nil {
		return diskQuota{}, false
	}
	device, best := "", 0
	for _, line := range strings.Split(string(mounts), "\n") {
		left, right, ok := strings.Cut(line, " - ")
		if !ok {
			continue
		}
		a, b := strings.Fields(left), strings.Fields(right)
		if len(a) < 5 || len(b) < 2 {
			continue
		}
		m := strings.ReplaceAll(a[4], `\040`, " ")
		if (abs == m || strings.HasPrefix(abs, strings.TrimSuffix(m, "/")+"/")) && len(m) > best {
			best = len(m)
			device = b[1]
		}
	}
	if !strings.HasPrefix(device, "/") {
		return diskQuota{}, false
	}
	d, _ := syscall.BytePtrFromString(device)
	var q diskQuota
	_, _, errno := syscall.Syscall6(syscall.SYS_QUOTACTL, 0x80000700, uintptr(unsafe.Pointer(d)), uintptr(os.Getuid()), uintptr(unsafe.Pointer(&q)), 0, 0)
	if errno != 0 {
		return diskQuota{}, false
	}
	return q, true
}
func allocationInfo(dir string) (uint64, *uint64) {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil {
		return 4096, nil
	}
	unit := uint64(st.Bsize)
	if unit == 0 {
		unit = 4096
	}
	var free *uint64
	if st.Files > 0 {
		n := uint64(st.Ffree)
		free = &n
	}
	if q, ok := userDiskQuota(dir); ok {
		limit := q.IHard
		if q.ISoft > 0 && q.IGrace > 0 && uint64(time.Now().Unix()) >= q.IGrace && (limit == 0 || q.ISoft < limit) {
			limit = q.ISoft
		}
		if limit > 0 {
			n := max(limit, q.IUsed) - q.IUsed
			if free == nil || n < *free {
				free = &n
			}
		}
	}
	return unit, free
}
