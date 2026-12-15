package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRestoreBelowLinkedHome(t *testing.T) {
	isolated(t)
	base := t.TempDir()
	realHome := filepath.Join(base, "private")
	if err := os.Mkdir(realHome, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "home")
	if err := os.Symlink(realHome, link); err != nil {
		t.Fatal(err)
	}
	realHome, err := filepath.EvalSymlinks(realHome)
	if err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "new/out"} {
		dest := filepath.Join(link, suffix)
		plan, err := newDownloadPlan(dest)
		if err != nil || plan.Destination != filepath.Join(realHome, filepath.FromSlash(suffix)) {
			t.Fatal(dest, plan.Destination, err)
		}
		if present(filepath.Join(dest, "sub")) {
			t.Fatal("preview created output")
		}
	}
	outside := t.TempDir()
	if err = os.Symlink(outside, filepath.Join(realHome, "sub")); err != nil {
		t.Fatal(err)
	}
	if _, err = openUnderMode(realHome, "sub", false); err == nil {
		t.Fatal("followed a link below the selected root")
	}
}
