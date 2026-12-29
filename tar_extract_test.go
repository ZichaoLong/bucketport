package main

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func sampleTar(t *testing.T, headers ...tar.Header) []byte {
	t.Helper()
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	for _, h := range headers {
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			if _, err := tw.Write(bytes.Repeat([]byte{7}, int(h.Size))); err != nil {
				t.Fatal(err)
			}
		}
	}
	if e := tw.Close(); e != nil {
		t.Fatal(e)
	}
	return out.Bytes()
}
func unpackTestTask(t *testing.T) *tarTask {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(base, "new")
	c := &Client{checkpoints: base}
	target := "local:" + dest
	return &tarTask{c: c, src: syncEnd{c, "/home/alice/test.tar"}, dst: syncEnd{nil, dest},
		result: tarReport{Target: target}, journal: c.state("tar-jobs", "tar-extract", target),
		state: tarState{ID: hexID(), Source: "obs:/home/alice/test.tar", Target: target, Action: "tar-extract"}}
}

func TestTarInvalidPathsAndTruncation(t *testing.T) {
	file := tar.Header{Name: "p", Typeflag: tar.TypeReg, Size: 3}
	child := tar.Header{Name: "p/child", Size: 1}
	dir := tar.Header{Name: "p/", Typeflag: tar.TypeDir}
	cases := [][]tar.Header{{file, file}, {file, child}, {child, file}, {dir, file}, {dir, dir}, {file, {Name: "./p"}}}
	for _, name := range []string{"../outside", "p/../out", "/outside", "p//a", "C:/test", "p\\a", packSpace + "/file", "././child"} {
		cases = append(cases, []tar.Header{{Name: name}})
	}
	for _, kind := range []byte{tar.TypeLink, tar.TypeSymlink, tar.TypeFifo, tar.TypeBlock, tar.TypeChar} {
		cases = append(cases, []tar.Header{{Name: "special", Typeflag: kind}})
	}
	task := unpackTestTask(t)
	task.result.Dry = true
	test := func(data []byte) error {
		return task.unpack(bytes.NewReader(data), int64(len(data)), "", digestID("src"), false, nil)
	}
	for _, headers := range cases {
		if e := test(sampleTar(t, headers...)); e == nil {
			t.Fatalf("accepted %+v", headers)
		}
	}
	good := sampleTar(t, child, dir)
	if e := test(good); e != nil {
		t.Fatal(e)
	}
	for _, n := range []int{0, 80, 512, len(good) - 1024, len(good) - 512, len(good) - 1} {
		if e := test(good[:n]); e == nil {
			t.Fatalf("accepted %d bytes", n)
		}
	}
	if e := test(append(good, 1)); e == nil {
		t.Fatal("nonzero tail")
	}
	if present(task.dst.root) || present(task.journal) {
		t.Fatal("dry run wrote a target or state")
	}
}

func TestTarStreamReplay(t *testing.T) {
	data := sampleTar(t, tar.Header{Name: "./", Typeflag: tar.TypeDir}, tar.Header{Name: "./x/短", Size: 11},
		tar.Header{Name: "./empty/", Typeflag: tar.TypeDir}, tar.Header{Name: "large", Size: 2 << 20})
	task := unpackTestTask(t)
	id := digestID("test")
	retry := func(r io.Reader, key string, exists bool) error {
		task.result = tarReport{}
		return task.unpack(r, int64(len(data)), dsHash(data), key, exists, nil)
	}
	if e := retry(bytes.NewReader(data[:50000]), id, false); e == nil {
		t.Fatal("partial stream succeeded")
	}
	if !present(task.journal) || !present(task.dst.name("x/短")) || present(task.dst.name("large")) {
		t.Fatal("partial publication")
	}
	if e := readJSON(task.journal, &task.state); e != nil {
		t.Fatal(e)
	}
	task.resume = true
	if e := retry(bytes.NewReader(data), digestID("changed"), true); e == nil {
		t.Fatal("accepted changed input")
	}
	if e := retry(bytes.NewReader(data), id, true); e != nil {
		t.Fatal(e)
	}
	if task.result.Reused != 1 || task.result.Files != 2 || task.result.Bytes != 2<<20+11 {
		t.Fatal(task.result)
	}
	if e := retry(bytes.NewReader(data), id, true); e != nil || task.result.Reused != 2 {
		t.Fatal(e, task.result)
	}
	if e := os.WriteFile(task.dst.name("x/短"), make([]byte, 11), 0600); e != nil {
		t.Fatal(e)
	}
	if e := retry(bytes.NewReader(data), id, true); e == nil {
		t.Fatal("accepted wrong content")
	}
	if e := os.Rename(task.dst.root, task.dst.root+"-old"); e != nil {
		t.Fatal(e)
	}
	if e := os.Mkdir(task.dst.root, 0700); e != nil {
		t.Fatal(e)
	}
	if e := retry(bytes.NewReader(data), id, true); e == nil {
		t.Fatal("accepted directory replacement")
	}
}

func TestTarZstdAndIndexPages(t *testing.T) {
	headers := make([]tar.Header, 4099)
	for n := range headers {
		headers[n].Name = fmt.Sprintf("data/%05d", n)
	}
	zw, e := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if e != nil {
		t.Fatal(e)
	}
	packed := zw.EncodeAll(sampleTar(t, headers...), nil)
	zw.Close()
	task := unpackTestTask(t)
	task.result.Dry = true
	task.src.root += ".zst"
	for _, input := range [][]byte{packed[:len(packed)-2], packed} {
		task.result = tarReport{Dry: true}
		e = task.unpack(bytes.NewReader(input), int64(len(input)), dsHash(input), digestID("src"), false, nil)
		if (e == nil) != (len(input) == len(packed)) {
			t.Fatal(e)
		}
	}
	if task.result.Files != int64(len(headers)) || task.result.SHA != dsHash(packed) {
		t.Fatal(task.result)
	}
}

func TestTarLocalPacking(t *testing.T) {
	task := unpackTestTask(t)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "empty"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data"), []byte("text"), 0600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	dry, err := task.localArchive(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	s, err := task.localArchive(root, &out)
	if err != nil || s != dry || s.Bytes != 4 || s.Files != 1 || s.TarBytes != int64(out.Len()) {
		t.Fatal(err, s, dry)
	}
	data := out.Bytes()
	if e := task.unpack(&out, s.TarBytes, dsHash(data), digestID("src"), false, nil); e != nil {
		t.Fatal(e)
	}
	got, e := os.ReadFile(task.dst.name("data"))
	if e != nil || string(got) != "text" || !present(task.dst.name("empty")) {
		t.Fatal(e)
	}
	if e := os.Symlink(filepath.Join(dir, "data"), filepath.Join(dir, "link")); e == nil {
		if _, e = task.localArchive(root, nil); e == nil {
			t.Fatal("followed symlink")
		}
	}
}

func TestTarFlags(t *testing.T) {
	c := &Client{}
	for _, flag := range []string{"-xf", "-xzf", "-xJf", "-xjf"} {
		opts, pos, e := parse([]string{"tar", flag, "local:test.tar", "-C", "obs:dest"})
		if e != nil || !opts.b["extract"] || !slices.Equal(pos, []string{"tar", "local:test.tar", "obs:dest"}) {
			t.Fatal(opts, pos, e)
		}
		if _, _, e = c.route(pos, opts); e != nil || !opts.b["tar-source-local"] || opts.b["local-tar"] {
			t.Fatal(e, opts)
		}
		if v := completions(c, []string{"tar", flag, "local:test.tar", "-C"}, ""); !slices.Equal(v, []string{"obs:"}) {
			t.Fatal(v)
		}
	}
	if !slices.Contains(completions(c, []string{"tar"}, "-"), "-xf") {
		t.Fatal("missing -x")
	}
}

func TestTarReuseParts(t *testing.T) {
	p := &progress{}
	p.phase("打包上传", byteUnit, 9)
	c := &Client{progress: p, tarMeter: &tarMeter{}}
	// There is no backend in this test. Only exact parts may short circuit PUT.
	w := &tarParts{c: c, total: 9, buf: make([]byte, 0, 4), have: map[int]Piece{}}
	for n, chunk := range []string{"abcd", "efgh", "i"} {
		w.have[n+1] = Piece{Number: n + 1, Size: int64(len(chunk)), ETag: md5Hex(md5String([]byte(chunk)))}
	}
	for _, chunk := range []string{"ab", "cdefghi"} {
		if _, e := w.Write([]byte(chunk)); e != nil {
			t.Fatal(e)
		}
	}
	if len(w.parts) != 3 || w.written != 9 || c.tarMeter.reused.Load() != 9 {
		t.Fatal(w.parts, p.step)
	}
	if _, e := w.Write([]byte("j")); e == nil {
		t.Fatal("excess data accepted")
	}
}

func TestTarStateScope(t *testing.T) {
	s := tarState{ID: hexID(), Identity: digestID("src"), Source: "local:example.tar", Target: "obs:/home/user/new", Action: "tar-extract", Upload: hexID(), Key: "/home/user/new/file"}
	if !s.valid() {
		t.Fatal("rejected in-scope upload")
	}
	for _, key := range []string{"/home/user/new", "/home/user/new2/file", "/home/user/new/../file", "/home/user/new/" + packSpace + "/file"} {
		s.Key = key
		if s.valid() {
			t.Fatal(key)
		}
	}
}
