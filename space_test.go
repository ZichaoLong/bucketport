package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

func expectSpace(t *testing.T, err error, code string) *Fault {
	t.Helper()
	if !isCode(err, code) || !isSpaceError(err) {
		t.Fatalf("want %s, got %v", code, err)
	}
	f := asFault(err)
	raw, e := json.Marshal(f)
	if e != nil {
		t.Fatal(e)
	}
	var got Fault
	if e = json.Unmarshal(raw, &got); e != nil || got.Space == nil || got.Space.Reason == "" || got.Code != code || got.Message != err.Error() {
		t.Fatalf("%v %#v", e, got)
	}
	if strings.Contains(got.Message, "cleanup --yes") {
		t.Fatal("unsafe cleanup hint")
	}
	return &got
}

func TestSpacePreflight(t *testing.T) {
	p := downloadPlan{Disk: 8192, Available: 4096, Inodes: 2}
	f := expectSpace(t, p.fits(), destinationSpace)
	if f.Space.Reason != "bytes" || *f.Space.Required != 8192 || *f.Space.Available != 4096 || !strings.Contains(f.Message, "KiB") {
		t.Fatal(f)
	}
	free := uint64(0)
	p.Free = &free
	p.Available = p.Disk
	f = expectSpace(t, p.fits(), destinationSpace)
	if f.Space.Reason != "inodes" || *f.Space.Inodes != 2 || *f.Space.Free != 0 || !strings.Contains(f.Message, "inode") {
		t.Fatal(f)
	}
	free = p.Inodes
	if err := p.fits(); err != nil {
		t.Fatal(err)
	}
	err := checkSpace(checkpointSpace, 128<<10, 0, 0, nil)
	f = expectSpace(t, fmt.Errorf("batch: %w", err), checkpointSpace)
	if !strings.Contains(f.Message, "pending") || !strings.Contains(f.Message, "cleanup --dry-run") || *f.Space.Available != 0 {
		t.Fatal(f)
	}
}

func TestSpaceFaultBoundaries(t *testing.T) {
	for _, e := range []error{nil, os.ErrPermission, os.ErrExist, errors.New("no space left on device"), fault("obs", "disk quota exceeded"), fault("interrupted", "stopped")} {
		if spaceError(destinationSpace, "", e) != e {
			t.Fatalf("rewrote unrelated error %v", e)
		}
	}
	f := asFault(fault("denied", "no"))
	b, _ := json.Marshal(f)
	if string(b) != `{"code":"denied","message":"no"}` {
		t.Fatalf("unrelated fault changed: %s", b)
	}
	if !quotaCommandPattern.MatchString("site quota --details") {
		t.Fatal("simple site hint rejected")
	}
	for _, bad := range []string{"", "quota; rm", "foo\nbar", "$(id)", "a | b", "quota\x1b[0m"} {
		if quotaCommandPattern.MatchString(bad) {
			t.Fatal(bad)
		}
	}
}

func checkDiskCodes(t *testing.T, quota, full error) {
	t.Helper()
	for _, code := range []string{checkpointSpace, indexSpace, destinationSpace, recordSpace} {
		for reason, sys := range map[string]error{"quota": quota, "no_space": full} {
			cause := &os.PathError{Op: "write", Path: "private", Err: sys}
			err := spaceError(code, "", cause)
			err = spaceError(destinationSpace, "", fmt.Errorf("member: %w", err))
			err = spaceState(err, "published", "核对结果。")
			f := expectSpace(t, spaceState(err, "not_published", "no"), code)
			if f.Space.Reason != reason || f.Space.State != "published" || !strings.HasPrefix(f.Message, "member: ") || !errors.Is(err, sys) || strings.Contains(f.Message, "private") {
				t.Fatal(err)
			}
			if code == indexSpace && (strings.Contains(f.Message, "cleanup") || !strings.Contains(f.Message, "分批")) {
				t.Fatal(err)
			}
		}
	}
}
