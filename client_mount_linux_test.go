package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestClientMountBoundary(t *testing.T) {
	site := &Client{h: Hello{Site: true, Home: "/home/me"}, target: entry{Host: "site"}}
	m := dsMount{personal: &mountRecord{Root: "/"}, session: site}
	uid := uint32(os.Getuid())
	if _, e := m.client(owner{uid: uid + 1}); e != syscall.EACCES {
		t.Fatal(e)
	}
	c, e := m.client(owner{uid: uid})
	if e != nil || c.delegate != nil {
		t.Fatal("delegated UID on client mount", e)
	}
	if mountAllowed(c, "/home/other") || mountAllowed(c, "/home/me-2") || !mountAllowed(c, "/public") || !mountAllowed(c, "/home/me/data") {
		t.Fatal("wrong member scope")
	}
	c.h.Site = false
	if mountAllowed(c, "/public") {
		t.Fatal("personal profile public")
	}
	r := mountRecord{Root: "/home/me/data", Dir: filepath.Join(t.TempDir(), "data")}
	if r.virtual(r.Dir) != "/home/me/data" || r.virtual(r.Dir+"-other") != "" || r.virtual(r.Dir+"/x") != "/home/me/data/x" {
		t.Fatal(r)
	}
	if covers(r.Root, r.Root+"-suffix/file") {
		t.Fatal("bad subtree")
	}
}
func TestEmptyDirectoryGuard(t *testing.T) {
	d := t.TempDir()
	f := filepath.Join(d, "keep")
	if e := os.WriteFile(f, []byte("keep"), 0600); e != nil {
		t.Fatal(e)
	}
	e := serveMount([]string{d}, options{}, &mountRecord{Root: "/"}, nil, nil)
	if e == nil || !strings.Contains(e.Error(), "empty") || !present(f) {
		t.Fatal(e)
	}
}
