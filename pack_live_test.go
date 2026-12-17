package main

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"testing"
)

// Opt-in real OBS regression. Use a writable test profile or an SSH site
// account. Only the random fixture prefix and its private job records are removed.
type packIntercept struct {
	Session
	call func(Request) (Answer, error)
}

func (s packIntercept) Call(r Request) (Answer, error) { return s.call(r) }

func TestLiveOBSPack(t *testing.T) {
	target := entry{Profile: os.Getenv("BUCKETPORT_LIVE_PACK_PROFILE"), Host: os.Getenv("BUCKETPORT_LIVE_PACK_HOST")}
	if target == (entry{}) {
		t.Skip("set BUCKETPORT_LIVE_PACK_PROFILE or BUCKETPORT_LIVE_PACK_HOST")
	}
	newClient := func(t *testing.T) *Client {
		t.Helper()
		c, err := openClient(target)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.s.Close() })
		return c
	}
	c := newClient(t)
	root := path.Join(c.h.Home, "bp-pack-live-"+hexID())
	t.Cleanup(func() {
		if _, err := c.remove(root, true); err != nil {
			t.Error(err)
		}
	})
	send := func(t *testing.T, key string, data []byte, ow bool) {
		t.Helper()
		_, err := c.send(Request{Op: "put", Path: key, SHA: hashString(data), MD5: md5String(data), Overwrite: ow}, bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
	}
	newJob := func(t *testing.T, name string) (string, string, string) {
		src, dst := path.Join(root, name, "src"), path.Join(root, name, "out.tar")
		base := path.Join(c.h.Home, packSpace, digestID(dst))
		t.Cleanup(func() {
			if page, err := c.list(path.Join(base, "runs"), "", 1, true); err != nil {
				t.Error(err)
			} else if len(page.Entries) > 0 {
				var job packRun
				if found, err := c.packRecord(path.Join(base, "runs", page.Entries[0].Key), &job); err != nil || !found {
					t.Error("could not read test job", err)
				} else if _, err = c.pack(job.Source, dst, true); err != nil {
					t.Error(err)
				}
			}
			if _, err := c.remove(base, true); err != nil {
				t.Error(err)
			}
		})
		return src, dst, base
	}
	t.Run("resume across clients and lost publication response", func(t *testing.T) {
		src, dst, base := newJob(t, "resume")
		first := bytes.Repeat([]byte{0x39}, int(block)-512)
		rest := bytes.Repeat([]byte{0x84}, 1<<20)
		long := "dir/" + strings.Repeat("文件", 27)
		for key, data := range map[string][]byte{"00.bin": first, "directory/": nil, "empty": nil, long: rest} {
			send(t, src+"/"+key, data, false)
		}
		interrupted := newClient(t)
		original := interrupted.s
		interrupted.s = packIntercept{original, func(r Request) (Answer, error) {
			if r.Op == "part" && r.Path == dst && r.Number == 2 {
				return Answer{}, fail("simulated interruption")
			}
			return original.Call(r)
		}}
		if _, err := interrupted.pack(src, dst, false); err == nil || !strings.Contains(err.Error(), "simulated interruption") {
			t.Fatalf("first run: %v", err)
		}
		if _, err := c.stat(dst); !isCode(err, "not_found") {
			t.Fatalf("premature publication: %v", err)
		}
		if _, err := c.remove(src+"/00.bin", false); err != nil {
			t.Fatal(err)
		}
		resume := newClient(t)
		original2 := resume.s
		completed := false
		resume.s = packIntercept{original2, func(r Request) (Answer, error) {
			if r.Op == "get" && r.Path == src+"/00.bin" {
				return Answer{}, fail("retry reread acknowledged bytes")
			}
			if completed && r.Op == "stat" && r.Path == dst {
				return Answer{}, fail("simulated disconnect")
			}
			a, e := original2.Call(r)
			if e == nil && r.Op == "pack-finish" && r.Path == dst {
				completed = true
				return Answer{}, fail("lost completion response")
			}
			return a, e
		}}
		if _, err := resume.pack(src, dst, false); !completed || err == nil {
			t.Fatalf("lost response: %v", err)
		}
		value, err := newClient(t).pack(src, dst, false)
		if err != nil {
			t.Fatal(err)
		}
		r := value.(packReceipt)
		if r.Files != 3 || r.Bytes != int64(len(first)+len(rest)) {
			t.Fatal(r)
		}
		retry, err := c.pack(src, dst, false)
		if !isCode(err, "exists") || retry != nil {
			t.Fatalf("a new command must not reuse a completed receipt: %v %v", retry, err)
		}
		if p, e := c.list(path.Join(base, "work"), "", 1, true); e != nil || len(p.Entries) != 0 {
			t.Fatal("retained scratch inventory", e)
		}
		i, err := c.stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err = c.readObject(dst, i, &out); err != nil || int64(out.Len()) != r.TarBytes {
			t.Fatal("tar size", err)
		}
		expected := map[string][]byte{"00.bin": first, long: rest, "empty": nil, "directory/": nil}
		tr := tar.NewReader(&out)
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			b, err := io.ReadAll(tr)
			want, ok := expected[h.Name]
			if err != nil || !ok || !bytes.Equal(want, b) || (h.Typeflag == tar.TypeDir) != strings.HasSuffix(h.Name, "/") {
				t.Fatal("bad member", h.Name, err)
			}
			delete(expected, h.Name)
		}
		if len(expected) != 0 {
			t.Fatal("missing members")
		}
	})
	t.Run("source changes and cancellation", func(t *testing.T) {
		src, dst, base := newJob(t, "changed")
		key := src + "/changed"
		send(t, key, []byte("initial"), false)
		old, err := c.stat(key)
		if err != nil {
			t.Fatal(err)
		}
		hooked := newClient(t)
		original := hooked.s
		changed := false
		hooked.s = packIntercept{original, func(r Request) (Answer, error) {
			if !changed && r.Op == "get" && r.Path == key {
				changed = true
				send(t, key, []byte("updated"), true)
			}
			return original.Call(r)
		}}
		_, err = hooked.pack(src, dst, false)
		if !changed {
			t.Fatal("did not reach conditional GET", err)
		}
		if objectVersion(old.Version) != "" {
			if err != nil {
				t.Fatal("historical version unavailable", err)
			}
			return
		}
		if err == nil || !strings.Contains(err.Error(), key) {
			t.Fatalf("missing changed member: %v", err)
		}
		var run packRun
		found, err := c.packRecord(path.Join(base, "runs", "9999999999999999"), &run)
		if !found || err != nil {
			t.Fatal(found, err)
		}
		v, err := c.pack(src, dst, true)
		if err != nil || !v.(packReceipt).Aborted {
			t.Fatal(v, err)
		}
		if _, err := c.s.Call(Request{Op: "parts", Path: dst, ID: run.Upload}); !isCode(err, "not_found") {
			t.Fatal("upload still active", err)
		}
		if _, err := c.stat(dst); !isCode(err, "not_found") {
			t.Fatal("unexpected output", err)
		}
		if _, err := c.pack(src, dst, false); err != nil {
			t.Fatal("new run after abort", err)
		}
	})
	t.Run("competing clients claim one target", func(t *testing.T) {
		src, dst, _ := newJob(t, "claim")
		send(t, src+"/file", []byte("original source"), false)
		other := src + "-other"
		send(t, other+"/file", []byte("second source"), false)
		// These clients represent distinct machines. Give the losing writer its
		// own checkpoint directory, otherwise the local lock prevents the OBS race.
		loser := newClient(t)
		loser.checkpoints = t.TempDir()
		original := loser.s
		var lostID string
		var winner packReceipt
		loser.s = packIntercept{original, func(r Request) (Answer, error) {
			if r.Op == "put" && strings.Contains(r.Path, "/runs/") {
				v, err := newClient(t).pack(other, dst, false)
				if err != nil {
					return Answer{}, err
				}
				winner = v.(packReceipt)
			}
			a, err := original.Call(r)
			if r.Op == "start" && r.Path == dst {
				lostID = a.ID
			}
			return a, err
		}}
		if _, err := loser.pack(src, dst, false); !isCode(err, "conflict") {
			t.Fatal(err)
		}
		if lostID == "" {
			t.Fatal("missing losing upload")
		}
		if _, err := c.s.Call(Request{Op: "parts", Path: dst, ID: lostID}); !isCode(err, "not_found") {
			t.Fatal("losing initiation retained", err)
		}
		i, err := c.stat(dst)
		if err != nil || i.ETag != winner.ETag || winner.Bytes != int64(len("second source")) {
			t.Fatal("unexpected winner", err)
		}
	})
	t.Run("paginated small files", func(t *testing.T) {
		src, dst, _ := newJob(t, "pages")
		for n := 0; n < packPageSize+1; n++ {
			send(t, fmt.Sprintf("%s/%04d", src, n), []byte{byte(n)}, false)
		}
		v, err := c.pack(src, dst, false)
		if err != nil {
			t.Fatal(err)
		}
		r := v.(packReceipt)
		if r.Files != packPageSize+1 || r.Bytes != packPageSize+1 {
			t.Fatal(r)
		}
		i, err := c.stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		if err = c.readObject(dst, i, &b); err != nil {
			t.Fatal(err)
		}
		tr := tar.NewReader(&b)
		for n := 0; n < packPageSize+1; n++ {
			h, err := tr.Next()
			if err != nil || h.Name != fmt.Sprintf("%04d", n) {
				t.Fatal(n, err)
			}
			data, err := io.ReadAll(tr)
			if err != nil || !bytes.Equal(data, []byte{byte(n)}) {
				t.Fatal(n, err)
			}
		}
		if _, err = tr.Next(); err != io.EOF {
			t.Fatal(err)
		}
	})
	t.Run("concurrent destination writer", func(t *testing.T) {
		src, dst, _ := newJob(t, "conflict")
		send(t, src+"/a", []byte("file"), false)
		hooked := newClient(t)
		original := hooked.s
		winner := []byte("independent writer")
		hooked.s = packIntercept{original, func(r Request) (Answer, error) {
			if r.Op == "pack-finish" && r.Path == dst {
				send(t, dst, winner, false)
			}
			return original.Call(r)
		}}
		if _, err := hooked.pack(src, dst, false); !isCode(err, "exists") {
			t.Fatal(err)
		}
		if _, err := c.pack(src, dst, true); err != nil {
			t.Fatal(err)
		}
		i, err := c.stat(dst)
		if err != nil || !verified(i, hashString(winner), int64(len(winner))) {
			t.Fatal("winner altered", err)
		}
	})
}
