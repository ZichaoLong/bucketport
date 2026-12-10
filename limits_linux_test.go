package main

import (
	"encoding/json"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"
)

func TestLeaseSocketReclaimsWaitingAndActive(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "limit.sock")
	limits := Limits{1, 1, 1, 1, 2}
	l, err := startAdmission(socket, limits, newPool(1, 1, 2))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	open := func(op byte) net.Conn {
		t.Helper()
		c, e := net.Dial("unix", socket)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { c.Close() })
		c.SetDeadline(time.Now().Add(4 * time.Second))
		if _, e = c.Write([]byte{op}); e != nil {
			t.Fatal(e)
		}
		return c
	}
	read := func(c net.Conn) {
		t.Helper()
		var b [1]byte
		if _, e := io.ReadFull(c, b[:]); e != nil || b[0] != '+' {
			t.Fatal("missing lease", e)
		}
	}
	expect := func(active, waiting int) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			c := open('?')
			var s limitStatus
			e := json.NewDecoder(c).Decode(&s)
			c.Close()
			if e != nil {
				t.Fatal(e)
			}
			if s.Active == active && s.User == active && s.Waiting == waiting {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("scheduler did not reach", active, waiting)
	}
	first := open('+')
	read(first)
	dropped := open('+')
	next := open('+')
	expect(1, 2)
	dropped.Close()
	expect(1, 1)
	first.Close()
	read(next)
	expect(1, 0)
	next.Close()
	expect(0, 0)
}
