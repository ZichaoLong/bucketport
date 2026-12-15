package main

import (
	"fmt"
	"slices"
	"testing"
)

type homeListing struct {
	Session
	home string
}

func (s homeListing) Call(r Request) (Answer, error) {
	if r.Op == "ls" && r.Path == s.home {
		return Answer{Page: &Page{Entries: []Info{{Key: "own-file"}}}}, nil
	}
	return s.Session.Call(r)
}

func TestSiteHomeDirectory(t *testing.T) {
	names := map[uint32]string{11: "alice", 12: "bob", 13: "revoked", 14: "renamed", 15: "unused"}
	m := siteMembers{dir: t.TempDir(), lookup: func(uid uint32) (string, error) {
		name, ok := names[uid]
		if !ok {
			return "", fmt.Errorf("unknown uid %d", uid)
		}
		return name, nil
	}}
	cloud := testBackend().cloud
	for _, uid := range []uint32{11, 12, 13, 14} {
		if _, err := m.member(cloud, uid); err != nil {
			t.Fatal(err)
		}
	}
	names[14] = "different"
	m.allowed = []string{"alice", "bob", "renamed", "unused"}
	for _, uid := range []uint32{11, 12} {
		b, err := m.member(cloud, uid)
		if err != nil {
			t.Fatal(err)
		}
		var homes []string
		cursor := ""
		for {
			a, err := b.Call(Request{Op: "ls", Path: "/home", Limit: 1, Marker: cursor})
			if err != nil || len(a.Page.Entries) != 1 || !a.Page.Entries[0].Dir {
				t.Fatal(a, err)
			}
			entry := a.Page.Entries[0]
			if entry.UID == nil || names[*entry.UID] != entry.Key {
				t.Fatal("incorrect home owner", entry)
			}
			homes = append(homes, entry.Key)
			if a.Page.Next == "" {
				break
			}
			cursor = a.Page.Next
		}
		if !slices.Equal(homes, []string{"alice", "bob"}) {
			t.Fatal(homes)
		}
		other := "alice"
		if b.name == "alice" {
			other = "bob"
		}
		c, err := client(b, entry{Profile: "system"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = c.execute([]string{"cd", "/home/" + b.name}, options{}); err != nil {
			t.Fatal(err)
		}
		if _, err = c.execute([]string{"cd", "/home/" + other}, options{}); !isCode(err, "denied") {
			t.Fatal(err)
		}
		for _, op := range []string{"ls", "stat", "get", "put", "delete", "copy", "locate-write"} {
			if _, err := b.Call(Request{Op: op, Path: "/home/" + other + "/file"}); !isCode(err, "denied") {
				t.Fatal(op, err)
			}
		}
		if _, err := b.Call(Request{Op: "copy", Path: "/home/" + b.name + "/file", To: "/home/" + other + "/file"}); !isCode(err, "denied") {
			t.Fatal(err)
		}
		c.s = homeListing{b, b.home()}
		files, err := c.walk("/home")
		if err != nil || !slices.Equal(files, []string{b.home() + "/own-file"}) {
			t.Fatal("recursive traversal of /home", files, err)
		}
	}
}

func TestSequentialReadWindowResetsOnSeek(t *testing.T) {
	var stream sequentialReads
	const step = int64(128 << 10)
	const length = 32 << 20
	a, b, next := stream.windows(0, step, length)
	if a != 0 || b != step || next != b {
		t.Fatal(a, b, next)
	}
	a, b, _ = stream.windows(step, 2*step, length)
	if a != step || b <= 2*step {
		t.Fatal(a, b)
	}
	a, b, next = stream.windows(15<<20, (15<<20)+64, length)
	if a != 15<<20 || b != a+64 || next != b {
		t.Fatal(a, b, next)
	}
}
