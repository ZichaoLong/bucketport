package main

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestEntryOptions(t *testing.T) {
	isolated(t)
	for _, line := range []string{
		"--host remote purge --user --dry-run", "install --user --profile personal",
		"--host remote config jobs 1", "service status --user --profile x", "service enable --system --profile x",
		"service stop --user --profile x", "serve --system --profile x", "--host site --profile mine pwd",
	} {
		if err := run(strings.Fields(line)); err == nil || !strings.Contains(err.Error(), "--") {
			t.Fatalf("%s: %v", line, err)
		}
	}
	for _, line := range []string{"shell --host remote", "ls --profile mine", "service enable --user --profile x", "service start --user --profile x", "service restart --user --profile x", "serve --user --profile x"} {
		o, a, err := parse(strings.Fields(line))
		if err != nil {
			t.Fatal(err)
		}
		if err := validateFlags(a, o, true); err != nil {
			t.Fatal(line, err)
		}
		if err := validateFlags(a, o, false); err == nil {
			t.Fatalf("in-shell selection accepted: %s", line)
		}
	}
	for _, cmd := range []string{"purge", "profile list", "service status --user", "service start --system"} {
		for _, flag := range completions(nil, strings.Fields(cmd), "--") {
			if flag == "--profile" || flag == "--host" {
				t.Fatal(cmd, flag)
			}
		}
	}
	if !slices.Contains(completions(nil, []string{"service", "enable", "--user"}, "--pr"), "--profile") ||
		slices.Contains(completions(&Client{}, []string{"ls"}, "--"), "--host") {
		t.Fatal("wrong completion context")
	}
}

func TestUTF8BeforeRemovalAndSerialization(t *testing.T) {
	isolated(t)
	root := t.TempDir()
	c, err := client(testBackend(), entry{Profile: "test"})
	if err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(root, "a-保留")
	if err = os.WriteFile(good, []byte("safe"), 0600); err != nil {
		t.Fatal(err)
	}
	if !safeName("中文") || !safeName("真�字符") {
		t.Fatal("valid UTF-8 refused")
	}
	for _, b := range []byte{0xfe, 0xff} {
		name := "x" + string([]byte{b})
		if _, _, err := parse([]string{"rm", name}); err == nil {
			t.Fatal("CLI converted invalid input")
		}
		if _, err := words("put " + name + " target"); err == nil {
			t.Fatal("tokenizer converted invalid input")
		}
		if _, err := c.path(name); err == nil || safeName(name) {
			t.Fatal("accepted invalid path")
		}
		if _, err := (&wire{}).Call(Request{Op: "stat", Path: name}); !isCode(err, "path") {
			t.Fatal(err)
		}
		if err := (dsFile{Path: name, Dir: true}).validate(); err == nil {
			t.Fatal("bad inventory")
		}
		if runtime.GOOS != "windows" {
			if err = os.WriteFile(filepath.Join(root, name), nil, 0600); err != nil {
				if runtime.GOOS == "darwin" {
					continue
				} // some volumes require UTF-8
				t.Fatal(err)
			}
			if _, err := v4run(c, "cp", "local:"+filepath.Join(root, name), "obs:dest/"); err == nil || !strings.Contains(err.Error(), "UTF-8") {
				t.Fatal(err)
			}
		}
	}
	if entries, _ := os.ReadDir(root); len(entries) > 1 {
		if err := (syncEnd{nil, root}).batches("", func([]Info) error { return nil }); err == nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(good); err != nil || string(b) != "safe" {
			t.Fatal("source removed", err)
		}
	}
}

func TestInstallRecoveryAtEachManagedFile(t *testing.T) {
	isolated(t)
	t.Setenv("PATH", t.TempDir()) // no host systemd or PowerShell profiles
	t.Setenv("ZDOTDIR", t.TempDir())
	root := t.TempDir()
	bin, unit, receipt := filepath.Join(root, "bin", "app"), filepath.Join(root, "unit", "test.service"), filepath.Join(root, "receipt.json")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	old := []byte("previous managed contents")
	targets := map[string][]byte{bin: data, unit: []byte(unitText(false, bin))}
	before := installRecord{Hash: hashString(old), UnitHash: hashString(old), Completions: map[string]string{}}
	next := installRecord{Hash: hashString(data), UnitHash: hashString(targets[unit]), Completions: map[string]string{}}
	for p, body := range completionFiles(false) {
		targets[p] = []byte(body)
		before.Completions[p] = hashString(old)
		next.Completions[p] = hashString(targets[p])
	}
	before.Pending = &next
	order := slices.Sorted(maps.Keys(targets))
	for i := 0; i <= len(order); i++ {
		for j, p := range order {
			body := targets[p]
			if j >= i {
				body = old
			}
			if err = writeAtomic(p, body, 0644); err != nil {
				t.Fatal(err)
			}
		}
		if err = writeJSON(receipt, before); err != nil {
			t.Fatal(err)
		}
		if err = installTo(false, bin, unit, receipt); err != nil {
			t.Fatal(i, err)
		}
		var got installRecord
		if err = readJSON(receipt, &got); err != nil || got.Pending != nil || got.Hash != next.Hash {
			t.Fatal(i, err)
		}
		for p, want := range targets {
			h, err := fileHash(p)
			if err != nil || h != hashString(want) {
				t.Fatal("mixed install", p, err)
			}
		}
	}
	if err = writeJSON(receipt, before); err != nil {
		t.Fatal(err)
	}
	for p, body := range targets {
		if err = os.WriteFile(p, []byte("external edit"), 0644); err != nil {
			t.Fatal(err)
		}
		if err = installTo(false, bin, unit, receipt); err == nil {
			t.Fatal("overwrote external edit", p)
		}
		got, _ := os.ReadFile(p)
		if string(got) != "external edit" {
			t.Fatal(p)
		}
		if err = writeAtomic(p, body, 0644); err != nil {
			t.Fatal(err)
		}
	}
}

type probeFixture struct {
	*Backend
	url  string
	info *Info
}

func (s *probeFixture) Call(r Request) (Answer, error) {
	switch r.Op {
	case "stat":
		if s.info == nil {
			return Answer{}, fault("not_found", "empty")
		}
		return Answer{Info: s.info}, nil
	case "put":
		return Answer{Ticket: &Ticket{URL: s.url, Headers: map[string]string{"x-obs-forbid-overwrite": "true"}}}, nil
	case "delete":
		s.info = nil
		return Answer{}, nil
	}
	return s.Backend.Call(r)
}
func TestBundleRefusesBucketIgnoringCreateOnly(t *testing.T) {
	// This fixture always accepts a second PUT, including the signed condition.
	s := &probeFixture{Backend: testBackend()}
	requests := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		s.info = &Info{SHA: hashString(body), Size: int64(len(body)), ETag: "abc"}
		requests++
	}))
	defer server.Close()
	s.url = server.URL
	old := directHTTP
	directHTTP = server.Client()
	defer func() { directHTTP = old }()
	c, err := client(s, entry{Profile: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if err = c.probeCreateOnly("/home/alice/test", hexID()); !isCode(err, "unsupported") || requests != 2 || s.info != nil {
		t.Fatal(err, requests)
	}
}
func TestDownloadPartialOwnership(t *testing.T) {
	isolated(t)
	root := t.TempDir()
	dir, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	journal := filepath.Join(stateDir(), "downloads", digestID("fixture")+".json")
	part := ".bucketport-" + filepath.Base(journal) + ".part"
	side := part + ".resume"
	cp := downloadState{ObjectID: digestID("object"), Partial: filepath.Join(root, part), Target: filepath.Join(root, "out")}
	if err = os.WriteFile(cp.Partial, []byte("older orphan"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = prepareDownload(dir, part, side, journal, cp); err == nil {
		t.Fatal("adopted unproven orphan")
	}
	b, _ := os.ReadFile(cp.Partial)
	if !bytes.Equal(b, []byte("older orphan")) {
		t.Fatal("orphan was changed")
	}
	if err = dir.Remove(part); err != nil {
		t.Fatal(err)
	}
	if _, err = prepareDownload(dir, part, side, journal, cp); err != nil {
		t.Fatal(err)
	}
	if err = safeRemove(journal); err != nil {
		t.Fatal(err)
	}
	if err = dir.Rename(part, "original"); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(cp.Partial, []byte("another file"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = prepareDownload(dir, part, side, journal, cp); err == nil {
		t.Fatal("adopted replacement")
	}
	if b, err = os.ReadFile(cp.Partial); err != nil || string(b) != "another file" {
		t.Fatal(err)
	}
	if err = dir.Remove(part); err != nil {
		t.Fatal(err)
	}
	if err = dir.Rename("original", part); err != nil {
		t.Fatal(err)
	}
	if _, err = prepareDownload(dir, part, side, journal, cp); err != nil {
		t.Fatal(err)
	}
	if err = cleanState(stateDir()); err != nil {
		t.Fatal(err)
	}
	if _, err = dir.Lstat(part); !errors.Is(err, os.ErrNotExist) || present(filepath.Join(root, side)) {
		t.Fatal("purge left partial or receipt", err)
	}
}

func TestPendingInstallPreservesChangedAssets(t *testing.T) {
	isolated(t)
	p := filepath.Join(t.TempDir(), "guide")
	old := hashString([]byte("previous"))
	next := installRecord{Assets: map[string]string{p: hashString([]byte("intended"))}}
	before := installRecord{Pending: &next, Assets: map[string]string{p: old}}
	for _, text := range []string{"previous", "intended", "operator edit"} {
		if err := os.WriteFile(p, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		actual, err := installedFiles("", "", before, next)
		if (err != nil) != (text == "operator edit") {
			t.Fatalf("unexpected recovery decision for %q: %v", text, err)
		}
		if err == nil && actual.Assets[p] != hashString([]byte(text)) {
			t.Fatal("mismatched installation fingerprint")
		}
		if got, err := os.ReadFile(p); err != nil || string(got) != text {
			t.Fatal("preflight modified the installation")
		}
	}
}
