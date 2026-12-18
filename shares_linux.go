package main

import (
	"context"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Static builds need the system's NSS providers (including initgroups).
func getent(db, key string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	raw, e := exec.CommandContext(ctx, "/usr/bin/getent", db, key).Output()
	return strings.TrimSpace(string(raw)), e
}
func lookupGroup(name string) (uint32, error) {
	row, e := getent("group", name)
	fields := strings.SplitN(row, ":", 4)
	if e != nil || len(fields) != 4 || strings.Contains(row, "\n") || fields[0] != name {
		return 0, fail("无法解析共享组 %q", name)
	}
	n, e := strconv.ParseUint(fields[2], 10, 32)
	return uint32(n), e
}
func validateShares(cfg map[string]Share) error {
	for p, s := range cfg {
		if !strings.HasPrefix(p, "/") || !nameRE.MatchString(p[1:]) || p == "/home" || p == "/public" || p == "/users" || p == "/shares" || !nameRE.MatchString(s.Group) || (s.Access != "rw" && s.Access != "ro") {
			return fail("invalid shared root or access for %q", p)
		}
		if _, e := lookupGroup(s.Group); e != nil {
			return e
		}
	}
	return nil
}
func groupIDs(uid uint32, name string) (map[uint32]bool, error) {
	// Some NSS implementations list only supplementary groups under
	// initgroups. Always bind the primary group to the authenticated UID.
	id := strconv.FormatUint(uint64(uid), 10)
	line, e := getent("passwd", id)
	user := strings.Split(line, ":")
	if e != nil || strings.Contains(line, "\n") || len(user) < 7 || user[0] != name || user[2] != id {
		return nil, fail("cannot resolve primary group")
	}
	raw, e := getent("initgroups", name)
	fields := strings.Fields(raw)
	if e != nil || len(fields) < 1 || fields[0] != name || strings.Contains(raw, "\n") {
		return nil, fail("cannot resolve group membership")
	}
	ids := make(map[uint32]bool)
	for _, s := range append(fields[1:], user[3]) {
		n, e := strconv.ParseUint(s, 10, 32)
		if e != nil {
			return nil, e
		}
		ids[uint32(n)] = true
	}
	return ids, nil
}

// Return immutable snapshots. Expiration also applies to long-lived shells
// and per-UID mount connections. Never reuse stale grants on lookup failure.
func (m siteMembers) rights(uid uint32, name string) func() map[string]shareGrant {
	if len(m.shares) == 0 {
		return nil
	}
	var mu sync.Mutex
	var until time.Time
	var result map[string]shareGrant
	return func() map[string]shareGrant {
		mu.Lock()
		defer mu.Unlock()
		if time.Now().Before(until) {
			return result
		}
		until = time.Now().Add(3 * time.Second)
		result = nil
		if current, err := m.lookup(uid); err != nil || current != name || !m.admits(uid, name) {
			return nil
		}
		ids, err := groupIDs(uid, name)
		if err != nil && uid != 0 {
			return nil
		}
		result = make(map[string]shareGrant)
		for root, share := range m.shares {
			gid, err := lookupGroup(share.Group)
			if err == nil && (uid == 0 || ids[gid]) {
				result[root] = shareGrant{gid, uid == 0 || share.Access == "rw"}
			}
		}
		return result
	}
}

// Read existing bindings only. Resolving a directory for root must never
// provision an account or reassign a previous user's objects.
func (m siteMembers) managedHomes() func(string) (string, error) {
	var mu sync.Mutex
	var until time.Time
	var ids map[string]string
	return func(who string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if !time.Now().Before(until) {
			release, e := fileLock(filepath.Join(m.dir, "registry.lock"))
			if e != nil {
				return "", e
			}
			rows, e := readBindings(m.dir)
			release()
			if e != nil {
				return "", e
			}
			ids = map[string]string{}
			for id, b := range rows {
				n, e := strconv.ParseUint(id, 10, 32)
				if e != nil {
					return "", e
				}
				uid := uint32(n)
				if !m.admits(uid, b.Name) {
					continue
				}
				if name, e := m.lookup(uid); e == nil && name == b.Name {
					if _, dup := ids[name]; dup {
						return "", fail("duplicate member binding")
					}
					ids[name] = b.ID
				}
			}
			until = time.Now().Add(2 * time.Second)
		}
		if id, ok := ids[who]; ok {
			return id, nil
		}
		return "", fault("denied", "账户未绑定或不可用")
	}
}
