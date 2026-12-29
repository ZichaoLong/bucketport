package main

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestTarSyntax(t *testing.T) {
	for _, tc := range []struct{ args, codec, prefix string }{
		{"-caf obs:a.tar local:./d", "tar", "d/"},
		{"-caf local:a.tzst obs:/public/d/", "zstd", "d/"},
		{"-caf local:a.tgz obs:d", "gzip", "d/"},
		{"-caf obs:a.txz -C obs:d .", "xz", ""},
		{"-caf obs:a.tbz local:d", "bzip2", "d/"},
		{"-caf obs:a.tbz2 local:d", "bzip2", "d/"},
		{"-c -a -f obs:a.tar.bz2 local:d", "bzip2", "d/"},
		{"-czf obs:a.tar.gz local:d", "gzip", "d/"},
		{"--create --xz --file=obs:a.tar.xz --directory=local:d .", "xz", ""},
		{"--zstd -cf - obs:d", "zstd", "d/"},
		{"-cjf - obs:d", "bzip2", "d/"},
		{"-xf obs:a.tar -C local:out", "", ""},
		{"--extract --file local:a.gz --directory obs:out --gzip", "gzip", ""},
		{"-xJf local:a -C obs:out", "xz", ""},
	} {
		o, a, e := parse(append([]string{"tar"}, strings.Fields(tc.args)...))
		if e != nil || o.tar.Codec != tc.codec || o.tar.Prefix != tc.prefix || validateFlags(a, o, true) != nil {
			t.Errorf("%s: %v %v %v", tc.args, o, a, e)
		}
	}
	for _, args := range []string{"obs:d obs:a.tar", "-x obs:a.tar local:d", "-xf obs:a.tar local:d", "-xf obs:a.tar", "-xf - -C obs:d", "-acf obs:a.zip local:d", "-caf obs:a.lz4 local:d", "-caf - obs:d", "-cxf a.tar b", "-caf --zstd obs:a.tar.zst local:d", "-cf a.tar.gz d", "--xz -cf a.tar.bz2 b", "-cjzf a b", "-cf a -C b c", "-C a -C b -cf dst .", "-caf obs:a.tar local:d extra", "-cf a b --stdout", "-xf -C obs:d", "--extract --file a --directory b extra"} {
		if _, _, e := parse(append([]string{"tar"}, strings.Fields(args)...)); e == nil {
			t.Errorf("accepted %s", args)
		}
	}
	o, a, e := parse([]string{"cp", "--exec", "obs:x", "--", "tar", "-zcf", "-", "."})
	if e != nil || !o.b["exec"] || !slices.Equal(a[3:], []string{"tar", "-zcf", "-", "."}) {
		t.Fatal(o, a, e)
	}
	for _, tc := range []struct{ cmd, word, want string }{
		{"tar", "-c", "-caf"}, {"tar -xf a.tar", "", "-C"}, {"tar -xf a.tar -C", "", "local:"}, {"tar -caf local:a.txz", "", "obs:"}, {"tar -caf obs:a.txz -C local:x", "", "."}, {"tar -caf", "", "obs:"}, {"tar --create --file=obs:a.tar -C", "", "local:"},
	} {
		if got := completions(nil, strings.Fields(tc.cmd), tc.word); !slices.Contains(got, tc.want) {
			t.Errorf("%s %q: %v", tc.cmd, tc.word, got)
		}
	}
}

type tarFailWriter struct{ err error }

func (w tarFailWriter) Write([]byte) (int, error) { return 0, w.err }

func TestTarCodecRoundTrip(t *testing.T) {
	for _, codec := range []string{"tar", "zstd", "gzip", "xz", "bzip2"} {
		t.Run(codec, func(t *testing.T) {
			task := unpackTestTask(t)
			plan := tarPlan{Revision: 1, Codec: codec, Prefix: "source/"}
			task.state.Plan = plan
			dir := t.TempDir()
			name := strings.Repeat("测", 40)
			payload := bytes.Repeat([]byte("abcd\n"), 5000)
			if e := os.WriteFile(filepath.Join(dir, name), payload, 0600); e != nil {
				t.Fatal(e)
			}
			if e := os.Mkdir(filepath.Join(dir, "empty"), 0700); e != nil {
				t.Fatal(e)
			}
			root, e := os.OpenRoot(dir)
			if e != nil {
				t.Fatal(e)
			}
			defer root.Close()
			dry, e := task.localArchive(root, nil)
			if e != nil {
				t.Fatal(e)
			}
			encode := func() []byte {
				var out bytes.Buffer
				if e := plan.encode(&out, func(w io.Writer) error {
					now, e := task.localArchive(root, w)
					if e == nil && now != dry {
						t.Fatal(now, dry)
					}
					return e
				}); e != nil {
					t.Fatal(e)
				}
				return out.Bytes()
			}
			raw := encode()
			if !bytes.Equal(raw, encode()) {
				t.Fatal("unstable encoding")
			}
			task.state.Plan = tarPlan{}
			unpack := func(b []byte, dry bool, sha string) error {
				task.result = tarReport{Dry: dry}
				return task.unpack(bytes.NewReader(b), int64(len(b)), sha, digestID("archive"), false, nil)
			}
			if e := unpack(raw, true, dsHash(raw)); e != nil || task.result.Compression != codec || task.result.StreamBytes != dry.TarBytes {
				t.Fatal(e, task.result)
			}
			if e := unpack(raw[:len(raw)-1], true, ""); e == nil {
				t.Fatal("accepted truncation")
			}
			if e := unpack(append(bytes.Clone(raw), 1), true, ""); e == nil {
				t.Fatal("accepted trailer")
			}
			bad := bytes.Clone(raw)
			bad[len(bad)-3] ^= 0x40
			if e := unpack(bad, true, ""); e == nil {
				t.Fatal("accepted corruption")
			}
			if e := unpack(raw, true, dsHash([]byte("wrong"))); e == nil {
				t.Fatal("accepted wrong digest")
			}
			task.state.Plan.Codec = "gzip"
			if codec == "gzip" {
				task.state.Plan.Codec = "xz"
			}
			if e := unpack(raw, true, ""); e == nil {
				t.Fatal("accepted wrong explicit format")
			}
			task.state.Plan.Codec = ""
			if e := unpack(raw, false, dsHash(raw)); e != nil {
				t.Fatal(e)
			}
			read, e := os.ReadFile(task.dst.name("source/" + name))
			if e != nil || !bytes.Equal(read, payload) || !present(task.dst.name("source/empty")) {
				t.Fatal("bad restore", e)
			}
			stop := errors.New("output failed")
			if e := plan.encode(tarFailWriter{stop}, func(w io.Writer) error { _, e := w.Write([]byte("short")); return e }); e == nil {
				t.Fatal("ignored output error")
			}
			if e := plan.encode(io.Discard, func(w io.Writer) error { return stop }); !errors.Is(e, stop) {
				t.Fatal(e)
			}
		})
	}
}

func TestTarReplayAndLastPart(t *testing.T) {
	f, e := os.CreateTemp(t.TempDir(), "partial")
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	if _, e = f.WriteString("abcdef"); e != nil {
		t.Fatal(e)
	}
	var got bytes.Buffer
	w := tarReplay{file: f, synced: 4, existing: 6, appendData: func(b []byte) error { _, e := got.Write(b); return e }}
	for _, p := range []string{"ab", "cde", "fgh", "ij"} {
		if _, e = w.Write([]byte(p)); e != nil {
			t.Fatal(e)
		}
	}
	if got.String() != "efghij" {
		t.Fatal(got.String())
	}
	w.at = 0
	if _, e := w.Write([]byte("abcdeg")); e == nil {
		t.Fatal("adopted changed prefix")
	}
	c := &Client{tarMeter: &tarMeter{}}
	sink := newTarParts(c, "dst", "id", 1024, true)
	sink.buf = make([]byte, 0, 4)
	for n, p := range []string{"abcd", "ef"} {
		sink.have[n+1] = Piece{Number: n + 1, Size: int64(len(p)), ETag: md5Hex(md5String([]byte(p)))}
	}
	if _, e := sink.Write([]byte("abcdef")); e != nil {
		t.Fatal(e)
	}
	if e := sink.complete(); e != nil || len(sink.parts) != 2 || c.tarMeter.reused.Load() != 6 {
		t.Fatal(e, sink.parts)
	}
	sink.parts = make([]Piece, 10000)
	if _, e := sink.Write([]byte("1234")); e == nil {
		t.Fatal("accepted excess part")
	}
}

func TestTarCompressedReplayFiles(t *testing.T) {
	for _, codec := range []string{"gzip", "xz", "bzip2", "zstd"} {
		var out bytes.Buffer
		raw := sampleTar(t, tar.Header{Name: "a", Size: 5}, tar.Header{Name: "b", Size: 1300})
		plan := tarPlan{Codec: codec}
		if e := plan.encode(&out, func(w io.Writer) error { _, e := w.Write(raw); return e }); e != nil {
			t.Fatal(e)
		}
		task := unpackTestTask(t)
		id := digestID("f")
		size := int64(out.Len())
		if e := task.unpack(bytes.NewReader(out.Bytes()), size, "", id, false, func() error { return io.ErrUnexpectedEOF }); e == nil {
			t.Fatal("unexpected success")
		}
		task.resume = true
		task.result = tarReport{}
		if e := task.unpack(bytes.NewReader(out.Bytes()), size, dsHash(out.Bytes()), id, true, nil); e != nil || task.result.Reused != 2 {
			t.Fatal(codec, e, task.result)
		}
	}
}

func TestTarFirstNameLooksCompressed(t *testing.T) {
	task := unpackTestTask(t)
	task.result.Dry = true
	raw := sampleTar(t, tar.Header{Name: "BZh91AY&SY/results", Size: 1})
	if e := task.unpack(bytes.NewReader(raw), int64(len(raw)), "", digestID("name"), false, nil); e != nil || task.result.Compression != "tar" {
		t.Fatal(e, task.result)
	}
}

func TestTarFailedProducerDoesNotSealPrefix(t *testing.T) {
	for _, codec := range []string{"zstd", "gzip", "xz", "bzip2"} {
		var out bytes.Buffer
		stop := errors.New("source interrupted")
		size := 0
		e := (tarPlan{Codec: codec}).encode(&out, func(w io.Writer) error {
			if _, e := w.Write([]byte("incomplete tar data")); e != nil {
				return e
			}
			size = out.Len()
			return stop
		})
		if !errors.Is(e, stop) || out.Len() != size {
			t.Fatal(codec, e, size, out.Len())
		}
	}
}
