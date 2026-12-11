package main

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func isolated(t *testing.T) {
	t.Helper()
	tmp := t.TempDir()
	for _, key := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR", "XDG_CACHE_HOME"} {
		t.Setenv(key, filepath.Join(tmp, key))
	}
}
func testBackend() *Backend {
	return &Backend{cloud: &Cloud{profile: Profile{Region: "cn-east-4", Bucket: "some-bucket", Prefix: "grant/", Home: "admin", Credential: "site"}}, name: "alice", homePrefix: "grant/users/123/", site: true}
}
func TestVirtualScope(t *testing.T) {
	b := testBackend()
	tests := []struct {
		p          string
		write, dir bool
		key        string
	}{
		{"/home/alice/x", true, false, "grant/users/123/x"}, {"/home/alice", false, true, "grant/users/123/"}, {"/public/X", false, false, "grant/public/X"}, {"/home/alice/marker/", true, false, "grant/users/123/marker/"},
		{"/", true, false, ""}, {"/home/alice", true, false, ""}, {"/home/bob/k", false, false, ""}, {"/home/aliceX/k", true, false, ""},
		{"/public/Y", true, false, ""}, {"/home/alice/../bob/k", false, false, ""}, {"/home/alice//a", true, false, ""}, {"/home/alice/a\\x", false, false, ""},
	}
	for _, v := range tests {
		k, e := b.resolve(v.p, v.write, v.dir)
		if k != v.key || (e == nil) != (v.key != "") {
			t.Errorf("%+v => %q %v", v, k, e)
		}
	}
	for _, op := range []string{"put", "start", "part", "finish", "abort", "delete", "locate-write", "allow-write"} {
		if _, e := b.Call(Request{Op: op, Path: "/public/x"}); !isCode(e, "denied") {
			t.Errorf("public %s: %v", op, e)
		}
	}
	for _, op := range []string{"ls", "get", "stat", "locate", "copy", "delete"} {
		if _, e := b.Call(Request{Op: op, Path: "/home/bob/same"}); !isCode(e, "denied") {
			t.Errorf("sibling %s: %v", op, e)
		}
	}
	if _, e := b.Call(Request{Op: "copy", Path: "/home/alice/source", To: "/public/dest"}); !isCode(e, "denied") {
		t.Fatal(e)
	}
}
func TestPersistentProtocol(t *testing.T) {
	left, right := net.Pipe()
	go serveLoop(right, testBackend())
	s := newWire(left, left, left.Close)
	defer s.Close()
	a, e := s.Call(Request{Op: "hello"})
	if e != nil || a.Hello.Home != "/home/alice" {
		t.Fatal(e)
	}
	a, e = s.Call(Request{Op: "ls", Path: "/home"})
	if e != nil || len(a.Page.Entries) != 1 || a.Page.Entries[0].Key != "alice" {
		t.Fatal(a, e)
	}
	if _, e = s.Call(Request{Op: "ls", Path: "/home/bob"}); !isCode(e, "denied") {
		t.Fatal(e)
	}
}
func TestPortableConfig(t *testing.T) {
	isolated(t)
	dir := t.TempDir()
	csv := filepath.Join(dir, "k.csv")
	if e := os.WriteFile(csv, []byte("\ufeffUser Name,Access Key Id,Secret Access Key\nx,test-id,test-secret\n"), 0600); e != nil {
		t.Fatal(e)
	}
	runOK := func(s ...string) {
		t.Helper()
		if e := run(s); e != nil {
			t.Fatal(e)
		}
	}
	runOK("credential", "bind", "team", "--file", csv)
	runOK("profile", "add", "east", "--region", "cn-east-4", "--root", "obs://demo/base/", "--home", "stable", "--credential", "team")
	runOK("config", "default", "--profile", "east")
	exp := filepath.Join(dir, "portable.json")
	runOK("profile", "export", exp)
	raw, _ := os.ReadFile(exp)
	if strings.Contains(string(raw), dir) || strings.Contains(string(raw), "test-secret") || strings.Contains(string(raw), "test-id") {
		t.Fatal("portable configuration leaked a secret or machine path")
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "second-machine"))
	runOK("profile", "import", exp)
	p, e := loadConfig()
	if e != nil || len(p.Credentials) != 0 || p.Profiles["east"].Home != "stable" || p.Default != nil {
		t.Fatal(p, e)
	}
	if _, e = openClient(entry{Profile: "east"}); e == nil {
		t.Fatal("missing credential must not change profile")
	}
	if _, e = parseCredentials(strings.NewReader("User Name,Access Key Id,Secret Access Key\nx,a,b\nx,c,d\n")); e == nil {
		t.Fatal("ambiguous credentials accepted")
	}
}
func TestCleanupOwnership(t *testing.T) {
	isolated(t)
	dest := t.TempDir()
	j := filepath.Join(stateDir(), "downloads", digestID("file")+".json")
	part := filepath.Join(dest, ".bucketport-"+filepath.Base(j)+".part")
	if e := os.WriteFile(part, []byte("partial"), 0600); e != nil {
		t.Fatal(e)
	}
	m, idErr := pathIdentity(part)
	if idErr != nil {
		t.Fatal(idErr)
	}
	if e := writeJSON(j, downloadState{Partial: part, Device: m.Device, Inode: m.Inode}); e != nil {
		t.Fatal(e)
	}
	external := filepath.Join(stateDir(), "other", filepath.Base(j))
	if e := writeJSON(external, "keep"); e != nil {
		t.Fatal(e)
	}
	if e := cleanState(stateDir()); e != nil {
		t.Fatal(e)
	}
	if present(part) || present(j) || !present(external) {
		t.Fatal("unexpected cleanup scope")
	}
}
func tarStream(t *testing.T, name string, kind byte, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	h := tar.Header{Name: name, Mode: 0644, Typeflag: kind, Size: int64(len(data))}
	if e := tw.WriteHeader(&h); e != nil {
		t.Fatal(e)
	}
	if _, e := tw.Write(data); e != nil {
		t.Fatal(e)
	}
	if e := tw.Close(); e != nil {
		t.Fatal(e)
	}
	return buf.Bytes()
}
func TestArchiveExtraction(t *testing.T) {
	isolated(t)
	dst := t.TempDir()
	outside := t.TempDir()
	if e := os.Symlink(outside, filepath.Join(dst, "link")); e != nil {
		t.Fatal(e)
	}
	for _, name := range []string{"../outside", "/absolute", "link/body"} {
		data := []byte("test")
		src := tarStream(t, name, tar.TypeReg, data)
		m := archiveMember{Name: name, SHA: hashString(data), Size: 4}
		_, e := extractShard(bytes.NewReader(src), dst, hashString(src), map[string]archiveMember{name: m}, false)
		if e == nil {
			t.Fatal("accepted", name)
		}
	}
	src := tarStream(t, "a/file", tar.TypeReg, []byte("hello"))
	m := archiveMember{Name: "a/file", Size: 5, SHA: hashString([]byte("hello")), Mode: 0640}
	for range 2 {
		n, e := extractShard(bytes.NewReader(src), dst, hashString(src), map[string]archiveMember{m.Name: m}, false)
		if e != nil || n != 1 {
			t.Fatal(n, e)
		}
	}
	if got, e := os.ReadFile(filepath.Join(dst, m.Name)); e != nil || string(got) != "hello" {
		t.Fatal(e)
	}
	m.SHA = fmt.Sprintf("%x", sha256.Sum256([]byte("other")))
	if _, e := extractShard(bytes.NewReader(src), dst, hashString(src), map[string]archiveMember{m.Name: m}, true); e == nil {
		t.Fatal("digest mismatch accepted")
	}
}
func TestManifestPaths(t *testing.T) {
	m := manifest{Version: archiveVersion, Generation: hexID()}
	m.Shards = []shard{{Name: "../../home/other", SHA: hashString(nil)}}
	if m.validate() == nil {
		t.Fatal("unconfined shard name")
	}
}
func TestShellAndEndpoints(t *testing.T) {
	items, e := words(`put "two words" '目录/a b'`)
	if e != nil || len(items) != 3 || items[1] != "two words" {
		t.Fatal(e, items)
	}
	if _, e := words("put 'bad"); e == nil {
		t.Fatal("unterminated quote")
	}
	b := testBackend()
	c, e := client(b, entry{Profile: "test"})
	if e != nil {
		t.Fatal(e)
	}
	o, _, _ := parse(nil)
	if _, e = c.cmd([]string{"cd", ".."}, o); e != nil || c.cwd != "/home" {
		t.Fatal(c.cwd, e)
	}
	if _, e = c.cmd([]string{"cd", "bob"}, o); !isCode(e, "denied") {
		t.Fatal(e)
	}
}

type memStore struct {
	*Backend
	items           map[string]Info
	copied, deleted int
	dropAfterDelete bool
}

func (m *memStore) Call(r Request) (Answer, error) {
	switch r.Op {
	case "stat":
		i, ok := m.items[r.Path]
		if !ok {
			return Answer{}, fault("not_found", "absent")
		}
		return Answer{Info: &i}, nil
	case "copy":
		i, ok := m.items[r.Path]
		if !ok {
			return Answer{}, fault("not_found", "absent")
		}
		m.copied++
		m.items[r.To] = i
		return Answer{}, nil
	case "delete":
		i, ok := m.items[r.Path]
		if !ok {
			return Answer{}, fault("not_found", "absent")
		}
		if !i.same(*r.Expected) {
			return Answer{}, fault("conflict", "changed")
		}
		delete(m.items, r.Path)
		m.deleted++
		if m.dropAfterDelete {
			m.dropAfterDelete = false
			return Answer{}, fail("lost response")
		}
		return Answer{}, nil
	}
	return m.Backend.Call(r)
}
func TestMoveLostDeleteResponse(t *testing.T) {
	isolated(t)
	src := "/home/alice/src"
	dst := "/home/alice/dst"
	s := &memStore{Backend: testBackend(), items: map[string]Info{src: {ETag: "etag-1", Size: 12}}, dropAfterDelete: true}
	c, e := client(s, entry{Profile: "test"})
	if e != nil {
		t.Fatal(e)
	}
	if e = copyOne(c, src, c, dst, true, false, ""); e == nil {
		t.Fatal("expected interrupted receipt")
	}
	if e = copyOne(c, src, c, dst, true, false, ""); e != nil {
		t.Fatal(e)
	}
	if s.copied != 1 || s.deleted != 1 {
		t.Fatal(s.copied, s.deleted)
	}
}
func TestManifestJSONRoundTrip(t *testing.T) {
	m := manifest{Version: archiveVersion, Generation: hexID(), Directories: []string{"empty"}}
	b, _ := json.Marshal(m)
	var m2 manifest
	if e := json.Unmarshal(b, &m2); e != nil || m2.validate() != nil {
		t.Fatal(e)
	}
}
