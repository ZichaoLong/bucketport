package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestSpaceRecordWrite(t *testing.T) {
	f, e := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if e != nil {
		t.Skip(e)
	}
	defer f.Close()
	b := batchLog{file: f, enc: json.NewEncoder(f)}
	err := b.add(filePair{Relative: "sample"})
	expectSpace(t, err, recordSpace)
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatal(err)
	}
}

// The harness supplies a disposable, byte-full tmpfs with spare inodes.
// Never fill a filesystem from the test, and use only a private child.
// All objects below live in the in-memory TLS fixture.
func TestSpaceFullFilesystem(t *testing.T) {
	base := os.Getenv("BUCKETPORT_TEST_FULL_DIR")
	if base == "" {
		t.Skip("requires a private full tmpfs")
	}
	var st syscall.Statfs_t
	if !filepath.IsAbs(base) || syscall.Statfs(base, &st) != nil || st.Type != 0x01021994 || st.Bavail != 0 || st.Ffree < 64 {
		t.Fatal("need a byte-full private tmpfs with spare inodes")
	}
	dir, e := os.MkdirTemp(base, "space-")
	if e != nil {
		t.Fatal(e)
	}
	defer os.RemoveAll(dir)
	m, c := testTransfers(t)
	const src = "/home/alice/src/file"
	m.data[src] = []byte("content")
	c.checkpoints = dir
	_, e = v4run(c, "mv", "obs:src", "obs:dest")
	expectSpace(t, e, checkpointSpace)
	if !errors.Is(e, syscall.ENOSPC) || string(m.data[src]) != "content" || m.writes != 0 {
		t.Fatal(e)
	}
	_, _, e = c.dsWork("tar", "dest", options{})
	expectSpace(t, e, checkpointSpace)
	c.checkpoints = t.TempDir()
	dest := filepath.Join(dir, "target")
	local := filepath.Join(dir, "local")
	if err := os.Mkdir(local, 0700); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(local, "keep")
	if err := os.WriteFile(keep, nil, 0600); err != nil {
		t.Fatal(err)
	}
	r, e := v4run(c, "sync", "obs:src/", "local:"+local+"/", "--delete")
	expectSpace(t, e, destinationSpace)
	if r.Failed == 0 || r.Deleted != 0 || present(filepath.Join(local, "file")) || !present(keep) {
		t.Fatal(r)
	}
	_, e = v4run(c, "sync", "obs:src/", "local:"+t.TempDir()+"/", "--record", "local:"+dest)
	expectSpace(t, e, recordSpace)
	t.Setenv("BUCKETPORT_BUNDLE_TMPDIR", dir)
	if cfg, e := clientSettingsFrom(checkpointConfig); e != nil || cfg.Managed && os.Getuid() != 0 {
		t.Fatal("needs a separate test scratch directory")
	}
	s := scratchSort{client: c}
	defer s.close()
	if e = s.add("one", []byte("two")); e != nil {
		t.Fatal(e)
	}
	expectSpace(t, s.flush(), indexSpace)
	_, e = v4run(c, "bundle", "create", "local:"+t.TempDir(), "obs:pack", "--dry-run")
	expectSpace(t, e, indexSpace)
	m.data["/home/alice/extra/keep"] = []byte("keep")
	_, e = v4run(c, "sync", "local:"+t.TempDir()+"/", "obs:extra/", "--delete")
	expectSpace(t, e, indexSpace)
	if string(m.data["/home/alice/extra/keep"]) != "keep" {
		t.Fatal("deleted after index failure")
	}
	t.Setenv("BUCKETPORT_BUNDLE_TMPDIR", t.TempDir())
	good := t.TempDir()
	_, e = v4run(c, "sync", "obs:src/", "local:"+good+"/")
	body, readErr := os.ReadFile(filepath.Join(good, "file"))
	if e != nil || readErr != nil || string(body) != "content" {
		t.Fatal(e, readErr)
	}
}
