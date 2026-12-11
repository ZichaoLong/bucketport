package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPurgePreservesPopulatedWindowsGate(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, ".checkpoint-gate")
	payload := "personal data"
	if err := os.WriteFile(p, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
	for _, dry := range []bool{true, false} {
		release, err := checkpointPurgeLease(dir, dry)
		if err == nil {
			release()
			t.Fatal("acquired unmanaged gate")
		}
		data, err := os.ReadFile(p)
		if err != nil || string(data) != payload {
			t.Fatal("damaged pre-existing file", err)
		}
	}
}
