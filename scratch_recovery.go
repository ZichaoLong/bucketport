package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// Windows cannot reliably unlink an open mapped database. Keep a separate
// exclusive lock until close. Only reap directories with our exact marker,
// in the configured pool, never arbitrary files from the system temp folder.
var scratchLocks sync.Map

const ownerMarker = ".bucketport-index-v6"

func newScratch(base, prefix string) (string, error) {
	dir, e := os.MkdirTemp(base, prefix)
	if e != nil || runtime.GOOS != "windows" {
		return dir, e
	}
	p := filepath.Join(dir, ownerMarker)
	f, e := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if e == nil {
		e = tryLockFile(f)
	}
	if e != nil {
		if f != nil {
			f.Close()
			_ = os.Remove(p)
		}
		_ = os.Remove(dir)
		return "", e
	}
	scratchLocks.Store(dir, f)
	return dir, nil
}
func recoverWindowsScratch() {
	if runtime.GOOS != "windows" {
		return
	}
	base := os.Getenv("BUCKETPORT_BUNDLE_TMPDIR")
	if base == "" {
		base = os.TempDir()
	}
	if !filepath.IsAbs(base) {
		return
	}
	names := map[string]string{"bucketport-index-": "catalog.db", "bucketport-sort-": "run", "bucketport-tar-": "names.db", "bucketport-delete-": "queue"}
	items, e := os.ReadDir(base)
	if e != nil {
		return
	}
	for _, item := range items {
		if !item.IsDir() {
			continue
		}
		for prefix, name := range names {
			suffix, ok := strings.CutPrefix(item.Name(), prefix)
			if !ok || suffix == "" || strings.Trim(suffix, "0123456789") != "" {
				continue
			}
			dir := filepath.Join(base, item.Name())
			d, e := os.OpenRoot(dir)
			if e != nil {
				continue
			}
			owned := false
			f, e := openRegularAt(d, ownerMarker, os.O_RDWR)
			if e == nil {
				if tryLockFile(f) == nil {
					_ = d.Remove(name)
					f.Close()
					owned = d.Remove(ownerMarker) == nil
				} else {
					f.Close()
				}
			}
			d.Close()
			if owned {
				_ = os.Remove(dir)
			}
		}
	}
}
