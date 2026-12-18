package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStationSharesAndManagement(t *testing.T) {
	names := map[uint32]string{0: "root", 10: "alice", 11: "bob"}
	m := siteMembers{dir: t.TempDir(), admins: []string{"alice"}, lookup: func(id uint32) (string, error) {
		name, ok := names[id]
		if !ok {
			return "", fmt.Errorf("unknown")
		}
		return name, nil
	}}
	member := func(uid uint32) *Backend {
		v, e := m.member(testBackend().cloud, uid)
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	a, b, r := member(10), member(11), member(0)
	for _, x := range []*Backend{a, b} {
		other := "/home/alice"
		if x == a {
			other = "/home/bob"
		}
		if _, e := x.resolve(other+"/data", false, false); !isCode(e, "denied") {
			t.Fatal(e)
		}
	}
	if k, e := r.resolve("/home/bob/data", true, false); e != nil || k != b.homePrefix+"data" {
		t.Fatal(k, e)
	}
	if _, e := r.resolve("/home/unknown/data", true, false); !isCode(e, "denied") {
		t.Fatal(e)
	}
	r.mountReadOnly = true
	if _, e := r.resolve("/home/bob/data", false, false); !isCode(e, "denied") {
		t.Fatal(e)
	}
	r.mountReadOnly = false
	names[11] = "other"
	if _, e := member(0).resolve("/home/bob/file", false, false); !isCode(e, "denied") {
		t.Fatal(e)
	}
	grants := map[string]shareGrant{"/team": {31, true}, "/ref": {32, false}}
	b.groupAccess = func() map[string]shareGrant { return grants }
	for _, p := range []string{"/team", "/team/a", "/team/a/f"} {
		if _, e := b.resolve(p, true, true); e != nil {
			t.Fatal(p, e)
		}
		if _, e := a.resolve(p, false, true); !isCode(e, "denied") {
			t.Fatal(p, e)
		}
	}
	for _, p := range []string{"/teama/a", "/team/../home/alice", "/team/", "/ref/obj", "/team", "/public/data"} {
		if _, e := b.resolve(p, true, false); e == nil {
			t.Fatal(p)
		}
	}
	if _, e := b.resolve("/ref/file", false, false); e != nil {
		t.Fatal(e)
	}
	page, e := b.Call(Request{Op: "ls", Path: "/"})
	if e != nil || len(page.Page.Entries) != 4 {
		t.Fatal(page, e)
	}
	c, e := client(b, entry{Profile: "system"})
	if e != nil {
		t.Fatal(e)
	}
	if !mountAllowed(c, "/team/d") || mountAllowed(c, "/team-other") || mountAllowed(c, "/home/alice") {
		t.Fatal("mount scope")
	}
	if _, e := c.cmd([]string{"rm", "/team"}, options{b: map[string]bool{"recursive": true}}); e == nil {
		t.Fatal("root removal")
	}
	if _, e := b.Call(Request{Op: "copy", Path: "/team/f", To: "/ref/file"}); !isCode(e, "denied") {
		t.Fatal(e)
	}
	if _, e := b.Call(Request{Op: "link", Path: "/team/f"}); !isCode(e, "denied") {
		t.Fatal(e)
	}
	grants = nil
	c.grantsUpdated = time.Time{}
	if e := c.refreshRights(); e != nil || mountAllowed(c, "/team/d") {
		t.Fatal(e)
	}
	if _, e := b.resolve("/team/f", false, false); !isCode(e, "denied") {
		t.Fatal(e)
	}
	for _, p := range []string{"/", "/public", "/home", "/shares", "/users", "/a/b", "abc", "/.hidden", "/a/.."} {
		if validateShares(map[string]Share{p: {"root", "rw"}}) == nil {
			t.Fatal(p)
		}
	}
}
func TestLocalUsageAndLimits(t *testing.T) {
	d := t.TempDir()
	c := &Client{localDir: d}
	if e := os.Mkdir(filepath.Join(d, "child"), 0700); e != nil {
		t.Fatal(e)
	}
	for _, k := range []string{"a", "child/b"} {
		if e := os.WriteFile(filepath.Join(d, k), []byte("hello"), 0600); e != nil {
			t.Fatal(e)
		}
	}
	v, e := c.cmd([]string{"ls", "local:."}, options{v: map[string]string{"limit": "1"}})
	if e != nil || len(v.(Page).Entries) != 1 {
		t.Fatal(v, e)
	}
	v, e = c.cmd([]string{"du", "local:."}, options{v: map[string]string{"max-depth": "1"}})
	if e != nil || v.(localUsage).Files != 2 || len(v.(localUsage).Directories) != 1 || v.(localUsage).Directories[0].Bytes != 5 {
		t.Fatal(v, e)
	}
	if _, e = c.cmd([]string{"ls", "local:."}, options{b: map[string]bool{"shards": true}}); e == nil || !strings.Contains(e.Error(), "OBS") {
		t.Fatal(e)
	}
}

func TestPrimaryAndSupplementaryGroups(t *testing.T) {
	if _, err := os.Stat("/usr/bin/getent"); err != nil {
		t.Skip("requires NSS getent")
	}
	uid := uint32(os.Getuid())
	name, err := loginName(uid)
	if err != nil {
		t.Skip("no local NSS account")
	}
	ids, err := groupIDs(uid, name)
	if err != nil {
		t.Fatal(err)
	}
	if !ids[uint32(os.Getgid())] {
		t.Fatal("missing primary group", ids)
	}
	if _, err := groupIDs(uid, name+"-other"); err == nil {
		t.Fatal("name mismatch")
	}
}

func TestShareRootPagination(t *testing.T) {
	b := testBackend()
	b.groupAccess = func() map[string]shareGrant { return map[string]shareGrant{"/extra": {1, true}, "/team": {2, false}} }
	cursor := ""
	var names []string
	for {
		a, e := b.Call(Request{Op: "ls", Path: "/", Limit: 1, Marker: cursor})
		if e != nil || len(a.Page.Entries) != 1 {
			t.Fatal(a, e)
		}
		names = append(names, a.Page.Entries[0].Key)
		cursor = a.Page.Next
		if cursor == "" {
			break
		}
	}
	if strings.Join(names, ",") != "extra,home,public,team" {
		t.Fatal(names)
	}
}
