package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLegacyPrivateServiceDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires non-root permissions")
	}
	dir := filepath.Join(t.TempDir(), "service")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	config := filepath.Join(dir, "client.json")
	if err := os.Chmod(dir, 0600); err != nil {
		t.Fatal(err)
	}
	if root, err := checkpointRootFrom(config); root != "" || err != nil {
		t.Fatalf("private legacy site: root %q, err %v", root, err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte("{}"), 0000); err != nil {
		t.Fatal(err)
	}
	if _, err := checkpointRootFrom(config); err == nil {
		t.Fatal("silently ignored unreadable configured client file")
	}
}
