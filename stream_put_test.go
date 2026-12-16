package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestOutputHelper(t *testing.T) {
	if os.Getenv("BP_TEST_PRODUCER") != "yes" {
		return
	}
	n, _ := strconv.ParseInt(os.Args[len(os.Args)-1], 10, 64)
	if n < 0 {
		_, _ = io.CopyN(os.Stdout, zeroFetchReader{}, -n)
		os.Exit(42)
	}
	if _, e := io.CopyN(os.Stdout, zeroFetchReader{}, n); e != nil {
		os.Exit(43)
	}
	os.Exit(0)
}
func streamCommand(c *Client, n int64, extra ...string) (any, error) {
	args := append([]string{"put", "--json", "--exec", "obs:dst"}, extra...)
	args = append(args, "--", os.Args[0], "-test.run=^TestOutputHelper$", "--", "--profile", "topsecret", strconv.FormatInt(n, 10))
	o, a, e := parse(args)
	if e != nil {
		return nil, e
	}
	return c.cmd(a, o)
}
func TestProducerCommitGate(t *testing.T) {
	t.Setenv("BP_TEST_PRODUCER", "yes")
	c, s := fetchFixture(t, block*2, 0, zeroSource(1))
	for _, n := range []int64{0, -1, -block, -block * 2} {
		if _, e := streamCommand(c, n); e == nil || s.finishes != 0 || s.active {
			t.Fatalf("%d: %v active=%v", n, e, s.active)
		}
	}
	if s.aborts < 1 {
		t.Fatal("no remote cleanup")
	}
	if _, e := streamCommand(c, block*2, "--dry-run"); e != nil || s.finishes > 0 {
		t.Fatal(e)
	}
	s.failOnce.Store(true)
	if _, e := streamCommand(c, block*2, "--verify"); e != nil || s.finishes != 1 || s.gets == 0 {
		t.Fatalf("publish %v", e)
	}
	if _, e := streamCommand(c, block*2); e == nil || s.finishes != 1 {
		t.Fatal("overwrote destination")
	}
	v, e := c.pending(nil)
	if e != nil || len(v.(pendingList)) != 0 {
		t.Fatal(v, e)
	}
}
func TestStreamDigestAndPending(t *testing.T) {
	n := int64(100)
	c, s := fetchFixture(t, n, 0, zeroSource(1))
	run := func(flags ...string) error {
		o, a, e := parse(append([]string{"put", "--json", "--stdin", "obs:dst"}, flags...))
		if e != nil {
			return e
		}
		_, e = c.streamPut(a[1:], o, io.LimitReader(zeroFetchReader{}, n))
		return e
	}
	if run() == nil || run("--sha256", fetchZeros(1)) == nil || s.finishes > 0 {
		t.Fatal("untrusted stream committed")
	}
	s.loseFinish = true
	if e := run("--sha256", fetchZeros(n)); e == nil || s.finishes != 1 {
		t.Fatal(e)
	}
	v, e := c.pending(nil)
	if e != nil || len(v.(pendingList)) != 1 {
		t.Fatal(v, e)
	}
	r := v.(pendingList)[0]
	other := *c
	other.h.Realm = "unrelated"
	v, e = other.pending(nil)
	if e != nil || len(v.(pendingList)) > 0 {
		t.Fatal("cross-realm journal")
	}
	if _, e = c.pending([]string{"show", r.ID}); e != nil {
		t.Fatal(e)
	}
	if e = run("--sha256", fetchZeros(n)); e != nil || s.finishes != 1 || s.gets == 0 {
		t.Fatal(e)
	}
	if _, e = c.pending([]string{"discard", r.ID}); e == nil {
		t.Fatal("discarded completed generation")
	}
	s.info = nil
	s.loseFinish = true
	if e = run("--trust-eof"); e == nil {
		t.Fatal("missing uncertain result")
	}
	v, e = c.pending(nil)
	if e != nil || len(v.(pendingList)) != 1 {
		t.Fatal(v, e)
	}
	if _, e = c.pending([]string{"discard", v.(pendingList)[0].ID}); e != nil || s.info == nil {
		t.Fatal(e)
	}
}

type shortSink struct{}

func (shortSink) Write(b []byte) (int, error) { return len(b) - 1, nil }
func TestCatPinnedAndShortWrite(t *testing.T) {
	c, s := fetchFixture(t, block+17, 0, zeroSource(1))
	s.info = &Info{Size: s.size, ETag: "0123456789abcdef-3", Version: "v1"}
	var out bytes.Buffer
	if e := c.catObject("/home/alice/dst", *s.info, &out); e != nil || int64(out.Len()) != s.size || hashString(out.Bytes()) != fetchZeros(s.size) {
		t.Fatal(e)
	}
	if e := c.catObject("/home/alice/dst", *s.info, shortSink{}); !errors.Is(e, io.ErrShortWrite) {
		t.Fatal(e)
	}
}
func TestStreamDryDoesNotLaunch(t *testing.T) {
	sh, e := exec.LookPath("sh")
	if e != nil {
		t.Skip("no shell")
	}
	c, _ := fetchFixture(t, 1, 0, zeroSource(1))
	p := filepath.Join(t.TempDir(), "probe")
	o, a, e := parse([]string{"put", "--exec", "--dry-run", "obs:dst", "--", sh, "-c", "touch " + p})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = c.cmd(a, o); e != nil || present(p) {
		t.Fatal(e)
	}
	if _, e = c.streamPut([]string{"obs:dst"}, options{b: map[string]bool{"stdin": true, "trust-eof": true}}, strings.NewReader("")); e == nil {
		t.Fatal("empty input accepted")
	}
}
