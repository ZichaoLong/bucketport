package main

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
)

type registryBackup struct {
	Version int                `json:"version"`
	Realm   string             `json:"realm"`
	Members map[string]binding `json:"members"`
}

// The caller holds the station registry lock.
func readBindings(dir string) (map[string]binding, error) {
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	result := make(map[string]binding)
	for _, f := range files {
		key, ok := strings.CutSuffix(f.Name(), ".json")
		if !ok {
			continue
		}
		n, err := strconv.ParseUint(key, 10, 32)
		if err != nil || strconv.FormatUint(n, 10) != key {
			return nil, fail("invalid binding UID")
		}
		var b binding
		if err := readJSON(filepath.Join(dir, f.Name()), &b); err != nil {
			return nil, err
		}
		if !nameRE.MatchString(b.Name) || !validDigest(b.ID, 16) {
			return nil, fail("invalid member binding")
		}
		result[key] = b
	}
	return result, nil
}

func registry(a []string) (any, error) {
	if os.Geteuid() != 0 {
		return nil, rootRequired()
	}
	if len(a) != 2 {
		return nil, fail("usage: members export|recover|import FILE")
	}
	var site Site
	if e := readJSON(siteConfig, &site); e != nil {
		return nil, e
	}
	realm := digestID(site.Store.Region, site.Store.Bucket, site.Store.Prefix)
	if a[0] == "recover" {
		c, err := openCloud(site.Store, site.Identity, true)
		if err != nil {
			return nil, err
		}
		state, err := loadSnapshot(siteClient(c), realm)
		if err != nil {
			return nil, err
		}
		if state.Epoch == 0 {
			return nil, fail("找不到站点恢复记录")
		}
		if present(a[1]) {
			return nil, fail("恢复清单路径已存在")
		}
		if err := writeJSON(a[1], registryBackup{1, realm, state.Homes}); err != nil {
			return nil, err
		}
		return map[string]any{"bindings": len(state.Homes), "managed_roots": len(state.Roots), "shares": state.Shares, "epoch": state.Epoch, "pending_move": state.Pending != nil}, nil
	}
	dir := filepath.Join(siteState, "members", realm)
	// The daemon creates the directory with its own UID. Do not leave a root-owned registry.
	u, e := user.Lookup("bucketport")
	if e != nil {
		return nil, e
	}
	uid, e := strconv.Atoi(u.Uid)
	if e != nil {
		return nil, e
	}
	gid, e := strconv.Atoi(u.Gid)
	if e != nil {
		return nil, e
	}
	if a[0] == "import" {
		for _, p := range []string{siteState, filepath.Dir(dir), dir} {
			if !present(p) {
				if e = os.Mkdir(p, 0700); e != nil {
					return nil, e
				}
				if e = os.Chown(p, uid, gid); e != nil {
					return nil, e
				}
			}
		}
	}
	if !present(dir) && a[0] == "export" {
		return nil, writeJSON(a[1], registryBackup{1, realm, map[string]binding{}})
	}
	unlock, e := fileLock(filepath.Join(dir, "registry.lock"))
	if e != nil {
		return nil, e
	}
	defer unlock()
	if e = os.Chown(filepath.Join(dir, "registry.lock"), uid, gid); e != nil {
		return nil, e
	}
	records, e := readBindings(dir)
	if e != nil {
		return nil, e
	}
	existing := registryBackup{1, realm, records}
	ids := map[string]string{}
	for key, b := range records {
		ids[b.ID] = key
	}
	switch a[0] {
	case "export":
		return nil, writeJSON(a[1], existing)
	case "import":
		var in registryBackup
		if e = readJSON(a[1], &in); e != nil {
			return nil, e
		}
		if in.Version != 1 || in.Realm != realm {
			return nil, fail("different site root or binding format")
		}
		for key, b := range in.Members {
			n, er := strconv.ParseUint(key, 10, 32)
			if er != nil || strconv.FormatUint(n, 10) != key || !nameRE.MatchString(b.Name) || !validDigest(b.ID, 16) {
				return nil, fail("invalid binding")
			}
			name, er := loginName(uint32(n))
			if er != nil || name != b.Name {
				return nil, fail("Linux UID/name mismatch for %s", key)
			}
			if old, ok := existing.Members[key]; ok && old != b {
				return nil, fail("conflicting binding for %s", key)
			}
			if other, ok := ids[b.ID]; ok && key != other {
				return nil, fail("home ID already registered")
			}
			ids[b.ID] = key
		}
		for key, b := range in.Members {
			file := filepath.Join(dir, key+".json")
			if _, ok := existing.Members[key]; !ok {
				if e = writeJSON(file, b); e != nil {
					return nil, e
				}
			}
			if e = os.Chown(file, uid, gid); e != nil && !errors.Is(e, os.ErrNotExist) {
				return nil, e
			}
		}
		return map[string]int{"bindings": len(in.Members)}, nil
	}
	return nil, fail("unknown members action")
}
