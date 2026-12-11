package main

import (
	"archive/tar"
	"bytes"
	"io"
	"strings"
	"testing"
)

func TestPackMembersAndBoundaries(t *testing.T) {
	for _, name := range []string{"../outside", "a//b", "/absolute", "a/../b", "./file", "win\\name", "C:/tmp/file", "C:relative", string([]byte{255})} {
		if packName(name) {
			t.Errorf("accepted %q", name)
		}
	}
	var order packOrder
	for _, key := range []string{"pre", "pre long", "pre-t", "pre.tmp", "pre/child"} {
		if err := order.add(key); (err != nil) != (key == "pre/child") {
			t.Fatalf("%s: %v", key, err)
		}
	}
	var stream bytes.Buffer
	entries := []struct {
		name string
		data []byte
	}{
		{"dir/", nil}, {"dir/empty", nil}, {"file", bytes.Repeat([]byte{0xab}, 513)},
		{strings.Repeat("长", 80) + ".txt", []byte("unicode")},
	}
	var zeros [1024]byte
	for _, e := range entries {
		h, err := packHeader(Info{Key: e.name, Size: int64(len(e.data)), ETag: "0123456789abcdef", Modified: "2026-01-02T03:04:05Z"})
		if err != nil {
			t.Fatal(err)
		}
		stream.Write(h)
		stream.Write(e.data)
		stream.Write(zeros[:packPadding(int64(len(e.data)))])
	}
	stream.Write(zeros[:])
	tr := tar.NewReader(&stream)
	for _, e := range entries {
		h, err := tr.Next()
		if err != nil || h.Name != e.name || (h.Typeflag == tar.TypeDir) != strings.HasSuffix(e.name, "/") {
			t.Fatalf("header %v: %v", h, err)
		}
		b, err := io.ReadAll(tr)
		if err != nil || !bytes.Equal(b, e.data) {
			t.Fatalf("data for %s: %v", e.name, err)
		}
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Fatal(err)
	}
	if partSize(maxPackSize) != maxPackPart {
		t.Fatal("unbounded multipart buffer")
	}
	if _, err := packHeader(Info{Key: "marker/", Size: 1, ETag: "0123456789abcdef"}); err == nil {
		t.Fatal("non-empty marker")
	}
}

func TestPackSourceFaultNamesMember(t *testing.T) {
	f := asFault(packSourceError("sample/changed", fault("data_http", "412")))
	if f.Code != "conflict" || !strings.Contains(f.Message, "sample/changed") {
		t.Fatal(f)
	}
}

func TestPackRangeUsesPartBuffer(t *testing.T) {
	w := packParts{size: 2 * block, total: 2 * block, buffer: make([]byte, 2*block)}
	if err := w.literal([]byte("tar")); err != nil {
		t.Fatal(err)
	}
	var read int64
	err := w.feed(block+511, nil, func(dst []byte, off int64) error {
		if off != read || int64(len(dst)) != min(block, block+511-off) || &dst[0] != &w.buffer[3+off] {
			t.Fatal("range does not use its window in the upload part", off, len(dst))
		}
		dst[0] = 1
		read += int64(len(dst))
		return nil
	})
	if err != nil || read != block+511 || w.used != 3+read || w.buffer[3] != 1 || w.buffer[3+block] != 1 {
		t.Fatal(err, read, w.used)
	}
}

func TestPackScopeBeforeCloud(t *testing.T) {
	c, e := client(testBackend(), entry{Host: "site"})
	if e != nil {
		t.Fatal(e)
	}
	for _, a := range [][]string{{"/home/somebody/data", "output.tar"}, {"data", "/public/out.tar"}, {"data", "data/nested/out.tar"}, {"data", packSpace + "/out.tar"}, {packSpace, "output.tar"}, {"/", "output.tar"}, {"data", "target/"}} {
		if _, err := c.pack(a[0], a[1], false); err == nil {
			t.Errorf("accepted %v", a)
		}
	}
	c.h.Pack = false
	if _, err := c.pack("data", "file.tar", false); !isCode(err, "upgrade_required") {
		t.Fatal(err)
	}
	if needsCheckpoint([]string{"pack", "data", "file.tar"}, options{}) {
		t.Fatal("pack must work without local checkpoints")
	}
}
