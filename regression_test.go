package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckpointLocksAndReplacedPartial(t *testing.T) {
	isolated(t)
	s := filepath.Join(stateDir(), "downloads")
	j := filepath.Join(s, digestID("data")+".json")
	lock, err := checkpointLock(j)
	if err != nil {
		t.Fatal(err)
	}
	lock()
	part := filepath.Join(t.TempDir(), ".bucketport-"+filepath.Base(j)+".part")
	if err = os.WriteFile(part, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	m, idErr := pathIdentity(part)
	if idErr != nil {
		t.Fatal(idErr)
	}
	if err = writeJSON(j, downloadState{Partial: part, Device: m.Device, Inode: m.Inode + 1}); err != nil {
		t.Fatal(err)
	}
	if err = cleanState(stateDir()); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(s)
	if err != nil || len(entries) != 0 || !present(part) {
		t.Fatal(entries, err)
	}
}

func TestExplicitSelectionAndDryRun(t *testing.T) {
	c, err := client(testBackend(), entry{Host: "some-site"})
	if err != nil {
		t.Fatal(err)
	}
	ep, p, close, err := c.endpoint("system:/public/entry")
	if err != nil {
		t.Fatal(err)
	}
	defer close()
	if ep != c || p != "/public/entry" {
		t.Fatal(p)
	}
	if err = run([]string{"stat", "example", "--dry-run"}); err == nil || !strings.Contains(err.Error(), "--dry-run does not apply to stat") {
		t.Fatal(err)
	}
	profile := testBackend().cloud.profile
	profile.Prefix = "unterminated"
	if profile.validate() == nil {
		t.Fatal("unsafe prefix accepted")
	}
}
