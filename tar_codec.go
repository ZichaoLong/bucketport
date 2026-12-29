package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"io"

	bzip "github.com/dsnet/compress/bzip2"
	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
)

func (p tarPlan) compressed() bool { return p.Codec != "" && p.Codec != "tar" }

// A failed producer must not append a footer to an interrupted prefix.
// Still close the encoder to release its resources.
type tarOutput struct {
	dst io.Writer
	err error
}

func (out *tarOutput) Write(p []byte) (int, error) {
	if out.err != nil {
		return 0, out.err
	}
	n, err := out.dst.Write(p)
	out.err = err
	return n, err
}

// Close is part of production. A trailer or buffered write error must stop
// publication, even if the last tar block was successfully written.
func (p tarPlan) encode(dst io.Writer, produce func(io.Writer) error) error {
	if !p.compressed() {
		return produce(dst)
	}
	out := &tarOutput{dst: dst}
	var w io.WriteCloser
	var e error
	switch p.Codec {
	case "zstd":
		w, e = zstd.NewWriter(out, zstd.WithEncoderConcurrency(1), zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderCRC(true))
	case "gzip":
		w = gzip.NewWriter(out)
	case "xz":
		w, e = xz.NewWriter(out)
	case "bzip2":
		w, e = bzip.NewWriter(out, nil)
	default:
		return fail("不支持的压缩格式")
	}
	if e != nil {
		return e
	}
	e = produce(w)
	if e != nil {
		out.err = e
	}
	closeErr := w.Close()
	if e != nil {
		return e
	}
	return closeErr
}

func archiveReader(src *bufio.Reader, name, expected string) (io.Reader, string, error) {
	magic, e := src.Peek(6)
	if e != nil {
		return nil, "", e
	}
	format := "tar"
	switch {
	case bytes.HasPrefix(magic, []byte{0x28, 0xb5, 0x2f, 0xfd}):
		format = "zstd"
	case bytes.HasPrefix(magic, []byte{0x1f, 0x8b}):
		format = "gzip"
	case bytes.Equal(magic, []byte{0xfd, '7', 'z', 'X', 'Z', 0}):
		format = "xz"
	case bytes.HasPrefix(magic, []byte("BZh")):
		// A tar stream starts with the first member name. A "BZh" name
		// is valid, so prefer a valid tar header over this ASCII prefix.
		format = "bzip2"
		if block, err := src.Peek(512); err == nil {
			if _, err := tar.NewReader(bytes.NewReader(block)).Next(); err == nil {
				format = "tar"
			}
		}
	}
	if expected != "" && format != expected {
		return nil, "", fail("归档内容与指定的 %s 格式不符", expected)
	}
	if format == "tar" && endsCompressed(name) {
		return nil, "", fail("压缩归档头不符，请检查文件内容和后缀")
	}
	var body io.Reader = src
	switch format {
	case "zstd":
		body, e = zstd.NewReader(src, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(256<<20))
	case "gzip":
		body, e = gzip.NewReader(src)
	case "xz":
		body, e = (xz.ReaderConfig{DictCap: 128 << 20}).NewReader(src)
	case "bzip2":
		body = bzip2.NewReader(src)
	}
	return body, format, e
}

// tar.Reader can consume the last bytes of a block with ReadFull, which
// drops an error paired with the final byte. Return it again on the tail read.
type tarDecoded struct {
	reader io.Reader
	err    error
}

func (r *tarDecoded) Read(p []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	n, err := r.reader.Read(p)
	r.err = err
	return n, err
}
