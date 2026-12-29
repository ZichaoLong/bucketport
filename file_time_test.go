package main

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const sampleOriginal = "2020-01-02T03:04:05.123456789Z"
const sampleModified = "2025-11-30T12:34:56Z"

func TestListTimeMode(t *testing.T) {
	var lists, heads, inFlight, peak atomic.Int32
	var changed atomic.Bool
	c := &Client{pages: map[string]cachedPage{}, h: Hello{Home: "/home/alice"}, s: packIntercept{call: func(r Request) (Answer, error) {
		switch r.Op {
		case "ls":
			lists.Add(1)
			if r.Marker != "cursor" || r.Limit != 25 {
				return Answer{}, fail("lost paging")
			}
			pg := Page{Next: "more"}
			for n := range 25 {
				pg.Entries = append(pg.Entries, Info{Key: fmt.Sprintf("f%02d", n), Size: 5, ETag: "abcd", Modified: sampleModified})
			}
			return Answer{Page: &pg}, nil
		case "stat":
			heads.Add(1)
			n := inFlight.Add(1)
			defer inFlight.Add(-1)
			for x := peak.Load(); n > x && !peak.CompareAndSwap(x, n); x = peak.Load() {
			}
			time.Sleep(time.Millisecond)
			i := Info{Size: 5, ETag: "abcd", Modified: sampleModified, Mtime: sampleOriginal}
			if strings.HasSuffix(r.Path, "00") {
				i.Mtime = ""
			}
			if changed.Load() {
				i.Modified = "2026-01-02T03:04:05Z"
			}
			return Answer{Info: &i}, nil
		default:
			return Answer{}, fail("unexpected operation")
		}
	}}}
	opts := options{v: map[string]string{"cursor": "cursor", "limit": "25"}, b: map[string]bool{}}
	for _, mode := range []string{"", "obs", "original", "both", "obs"} {
		opts.v["time"] = mode
		heads.Store(0)
		pg, err := c.ordinaryPage("/home/alice", opts)
		if err != nil || len(pg.Entries) != 25 || pg.Next != "more" {
			t.Fatal(pg, err)
		}
		extra := mode == "both" || mode == "original"
		if extra && heads.Load() != 25 || !extra && heads.Load() != 0 || lists.Load() != 1 || peak.Load() > 8 {
			t.Fatal(mode, lists.Load(), heads.Load(), peak.Load())
		}
		if pg.Entries[0].Mtime != "" || (pg.Entries[1].Mtime == sampleOriginal) != extra {
			t.Fatal(mode, pg.Entries[:2])
		}
		data, _ := json.Marshal(pg)
		if bytes.Contains(data, []byte(`"mtime"`)) != extra || !bytes.Contains(data, []byte(`"modified"`)) {
			t.Fatal(mode, string(data))
		}
		var b bytes.Buffer
		if err = printPage(&b, pg, mode); err != nil || strings.Contains(b.String(), sampleModified) != (mode == "obs" || mode == "both") || strings.Contains(b.String(), sampleOriginal) != extra || !strings.Contains(b.String(), "--cursor more") {
			t.Fatal(mode, b.String(), err)
		}
	}
	opts.b["refresh"] = true
	opts.v["time"] = "both"
	changed.Store(true)
	if _, err := c.ordinaryPage("/home/alice", opts); !isCode(err, "conflict") || lists.Load() != 2 {
		t.Fatal(err)
	}
	for _, v := range []string{"both", "original", "obs", "unknown", ""} {
		o, a, e := parse([]string{"ls", "--time=" + v})
		if e == nil {
			e = validateFlags(a, o, true)
		}
		if (e == nil) != (v != "unknown" && v != "") {
			t.Fatal(v, e)
		}
		if e == nil && !slices.Contains(completions(nil, []string{"ls", "--time"}, ""), v) {
			t.Fatal(v)
		}
	}
	var stat bytes.Buffer
	if err := printStat(&stat, Info{Modified: sampleModified, ETag: "abc"}); err != nil || !strings.Contains(stat.String(), "原始修改时间  -") || !strings.Contains(stat.String(), sampleModified) {
		t.Fatal(stat.String(), err)
	}
}

func TestTarTimePrecisionAndReplay(t *testing.T) {
	for _, v := range []string{sampleOriginal, "", "bad"} {
		i := Info{Key: "file", Size: 1, ETag: strings.Repeat("a", 32), Modified: sampleModified, Mtime: v}
		buf, err := packHeader(i)
		if err != nil {
			t.Fatal(err)
		}
		h, err := tar.NewReader(bytes.NewReader(buf)).Next()
		if err != nil || stamp(h.ModTime) != i.fileTime() {
			t.Fatal(h, err)
		}
		if v == sampleOriginal && h.Format != tar.FormatPAX {
			t.Fatal("missing PAX timestamp")
		}
	}
	task := unpackTestTask(t)
	tm, _ := time.Parse(time.RFC3339Nano, sampleOriginal)
	data := sampleTar(t, tar.Header{Name: "small", Format: tar.FormatPAX, ModTime: tm}, tar.Header{Name: "large", Size: 1<<20 + 5, Format: tar.FormatPAX, ModTime: tm})
	unpack := func() error {
		return task.unpack(bytes.NewReader(data), int64(len(data)), dsHash(data), digestID("test"), task.resume, nil)
	}
	if err := unpack(); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"small", "large"} {
		st, err := os.Stat(task.dst.name(n))
		if err != nil {
			t.Fatal(err)
		}
		expected := tm
		if runtime.GOOS == "windows" {
			expected = tm.Truncate(100 * time.Nanosecond)
		}
		if !st.ModTime().Equal(expected) {
			t.Fatal(n, st.ModTime(), expected)
		}
	}
	task.resume = true
	if err := unpack(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(task.dst.root, "small"), time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := unpack(); err == nil {
		t.Fatal("reused target with altered time")
	}
}

func TestTarRevisionGuard(t *testing.T) {
	o, _, err := parse([]string{"tar", "-xf", "obs:test.tar", "-C", "local:dst"})
	if err != nil || o.tar.Revision != 2 {
		t.Fatal(err, o.tar)
	}
	task := unpackTestTask(t)
	task.state.Plan = tarPlan{Revision: 1}
	task.state.Identity = digestID("source")
	if err := task.save(); err != nil {
		t.Fatal(err)
	}
	task.c.h = Hello{Home: "/home/alice"}
	task.c.cwd = task.c.h.Home
	o.b["local-tar"] = true
	_, err = task.c.tarCommand([]string{"tar", "/home/alice/test.tar", task.dst.root}, o)
	if err == nil || !strings.Contains(err.Error(), "断点的版本") || !present(task.journal) {
		t.Fatal(err)
	}
}
