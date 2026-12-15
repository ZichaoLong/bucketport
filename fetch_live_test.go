package main

import (
	"bytes"
	"os"
	"path"
	"testing"
)

// Opt-in only. Link a synthetic object in an isolated prefix. Drop one
// response after the real station has handled it and retry with a fresh link.
type dropFetchReply struct {
	Session
	op      string
	dropped bool
}

func (d *dropFetchReply) Call(r Request) (Answer, error) {
	a, e := d.Session.Call(r)
	if !d.dropped && d.op == r.Op && (r.Op != "part" || r.Number == 2) && e == nil {
		d.dropped = true
		return Answer{}, fail("simulated disconnect")
	}
	return a, e
}

func TestLiveOBSFetch(t *testing.T) {
	target := entry{Profile: os.Getenv("BUCKETPORT_LIVE_FETCH_PROFILE"), Host: os.Getenv("BUCKETPORT_LIVE_FETCH_HOST")}
	if target == (entry{}) {
		t.Skip("select an isolated profile or SSH site explicitly")
	}
	c, e := openClient(target)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { c.s.Close() })
	root := path.Join(c.h.Home, "bp-fetch-live-"+hexID())
	src := path.Join(root, "input")
	data := make([]byte, block+141)
	for i := range data {
		data[i] = byte(i >> 7)
	}
	sha := hashString(data)
	remove := func(t *testing.T, p string) {
		t.Helper()
		i, err := c.stat(p)
		if err != nil || !verified(i, sha, int64(len(data))) {
			t.Error("could not identify test object", p)
			return
		}
		if _, err = c.s.Call(Request{Op: "delete", Path: p, Expected: &i}); err != nil {
			t.Error(err)
		}
	}
	if _, e = c.send(Request{Op: "put", Path: src, SHA: sha, MD5: md5String(data)}, bytes.NewReader(data), int64(len(data))); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { remove(t, src) })
	for _, op := range []string{"part", "finish", "get"} {
		t.Run(op, func(t *testing.T) {
			dst := path.Join(root, op)
			t.Cleanup(func() {
				if _, err := c.stat(dst); isCode(err, "not_found") {
					if _, e := fetchCmd(c, "--abort", "obs:"+dst); e != nil && !isCode(e, "not_found") {
						t.Error(e)
					}
				} else {
					remove(t, dst)
				}
			})
			d := &dropFetchReply{Session: c.s, op: op}
			c.s = d
			defer func() { c.s = d.Session }()
			run := func() (any, error) {
				a, e := c.s.Call(Request{Op: "link", Path: src})
				if e != nil || a.Link == nil {
					t.Fatal("could not sign source", e)
				}
				args := []string{a.Link.URL, "obs:" + dst, "--sha256", sha}
				if op != "finish" {
					args = append(args, "--verify")
				}
				return fetchCmd(c, args...)
			}
			if _, e := run(); e == nil || !d.dropped {
				t.Fatal("did not reach interruption point", e)
			}
			v, e := run()
			if e != nil {
				t.Fatal(e)
			}
			got := v.(fetchReceipt)
			wanted := int64(len(data))
			if op == "part" {
				wanted = block
			}
			if got.SHA != sha || !got.Verified || got.Reused != wanted || got.Downloaded != int64(len(data))-wanted || got.Uploaded != got.Downloaded {
				t.Fatal(got)
			}
		})
	}
}
