package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckpointScopeAndPurge(t *testing.T) {
	isolated(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := stateDir()
	p := filepath.Join(dir, "uploads", digestID("payload")+".json")
	unknown := filepath.Join(filepath.Dir(p), "notes.txt")
	source := filepath.Join(t.TempDir(), "source")
	for _, f := range []string{p, unknown, source} {
		if err := writeAtomic(f, []byte("original"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	b := &Client{}
	release, err := b.useCheckpoints()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = purgeCommand(false, true, false); err == nil {
		t.Fatal("purged active scope")
	}
	release()
	paths, err := purgeCommand(false, true, true)
	if err != nil || len(paths) != 1 || paths[0] != p || !present(p) {
		t.Fatal(paths, err)
	}
	bin := userBin()
	if err = writeAtomic(bin, []byte("unmanaged"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = purgeCommand(false, false, false); err == nil || !present(p) {
		t.Fatal("damaged checkpoints before validating installation")
	}
	if _, err = purgeCommand(false, true, false); err != nil || present(p) || !present(unknown) || !present(source) || !present(bin) {
		t.Fatal("incorrect cleanup", err)
	}
	if present(filepath.Join(dir, ".checkpoint-gate")) {
		t.Fatal("retained Windows gate")
	}
	if _, err = purgeCommand(false, true, true); err != nil || present(filepath.Join(dir, ".checkpoint-gate")) {
		t.Fatal("preview created gate", err)
	}
}

func TestCheckpointMigrationAndConflict(t *testing.T) {
	dirs := checkpointLayout{Active: t.TempDir(), Legacy: t.TempDir()}
	name := filepath.Join("uploads", digestID("parts")+".json")
	old := filepath.Join(dirs.Legacy, name)
	dest := filepath.Join(dirs.Active, name)
	if err := writeAtomic(old, []byte("parts"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(dest, []byte("newer"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := migrateCheckpoints(dirs); err == nil || !present(old) {
		t.Fatal("lost conflicting receipt")
	}
	if err := os.Remove(dest); err != nil {
		t.Fatal(err)
	}
	if err := migrateCheckpoints(dirs); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(dest)
	if err != nil || string(data) != "parts" || present(old) {
		t.Fatal("migration", err)
	}
}
