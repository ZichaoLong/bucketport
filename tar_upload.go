package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"time"
)

// Stream one immutable input into deterministic parts. On replay, recompute
// the MD5 of each candidate part before adopting it. Never trust a byte count
// alone. Only finish after the producer and the final inventory check pass.
type tarParts struct {
	c              *Client
	upload         string
	variable       bool
	key            string
	total, written int64
	buf            []byte
	have           map[int]Piece
	parts          []Piece
}

// A compressed length is unknown until Close. Choose stable part boundaries
// from the raw tar size, with room for incompressible input. Enforce both
// the actual size and the OBS part count before sending any excess bytes.
func newTarParts(c *Client, key, upload string, raw int64, variable bool) *tarParts {
	total, step := raw, min(raw, partSize(raw))
	if variable {
		total = maxPackSize
		step = partSize(min(maxPackSize, 2*raw+block))
	}
	return &tarParts{c: c, key: key, upload: upload, variable: variable, total: total, buf: make([]byte, 0, step), have: map[int]Piece{}}
}

func (w *tarParts) complete() error {
	if w.written == 0 || !w.variable && w.written != w.total {
		return io.ErrUnexpectedEOF
	}
	if len(w.buf) > 0 {
		return w.flush()
	}
	return nil
}

func (w *tarParts) Write(b []byte) (int, error) {
	if int64(len(b)) > w.total-w.written {
		return 0, fail("归档超过计划长度或 625 GiB 上限")
	}
	n := 0
	for len(b) > 0 {
		k := min(len(b), cap(w.buf)-len(w.buf))
		w.buf = append(w.buf, b[:k]...)
		n += k
		w.written += int64(k)
		b = b[k:]
		if len(w.buf) == cap(w.buf) || w.written == w.total {
			if err := w.flush(); err != nil {
				return n, err
			}
		}
	}
	return n, nil
}
func (w *tarParts) flush() error {
	n := len(w.parts) + 1
	if n > 10000 {
		return fail("归档超过 OBS 的 10000 段上限，请分批")
	}
	size := int64(len(w.buf))
	md := md5String(w.buf)
	p := w.have[n]
	if p.Size != size || !strings.EqualFold(p.ETag, md5Hex(md)) {
		etag, e := w.c.send(Request{Op: "part", Path: w.key, Number: n, ID: w.upload, MD5: md}, bytes.NewReader(w.buf), size)
		if e != nil {
			return e
		}
		if !strings.EqualFold(etag, md5Hex(md)) {
			return fail("分段 %d 的 MD5 与 OBS 回执不同", n)
		}
		p = Piece{Number: n, ETag: etag, Size: size}
	} else {
		w.c.tarMeter.reuse(size)
	}
	w.parts = append(w.parts, p)
	w.buf = w.buf[:0]
	return nil
}
func (t *tarTask) openParts(key string, size int64, mtime string) (*tarParts, error) {
	s := &t.state
	if size <= 0 || size > maxPackSize {
		return nil, fail("单个 OBS 成品超过 625 GiB，请分批处理")
	}
	if s.Upload != "" && s.Key != key {
		return nil, fail("重试顺序与未完成分段不匹配。请核对源和 pending")
	}
	w := newTarParts(t.c, key, s.Upload, size, t.variable())
	if s.Upload != "" {
		a, e := t.c.s.Call(Request{Op: "parts", Path: key, ID: s.Upload})
		if e == nil {
			for _, p := range a.Pieces {
				w.have[p.Number] = p
			}
			return w, nil
		}
		if !isCode(e, "not_found") {
			return nil, e
		}
	}
	req := Request{Op: "start", Path: key, Mtime: mtime}
	if s.Action == "tar-upload" {
		req.PackID = s.ID
	}
	a, err := t.c.s.Call(req)
	if err != nil {
		return nil, err
	}
	if !validID(a.ID) {
		return nil, fail("缺少有效的分段上传标识")
	}
	s.Key, s.Upload = key, a.ID
	w.upload = a.ID
	if err = t.save(); err != nil {
		_, abortErr := t.c.s.Call(Request{Op: "abort", Path: key, ID: a.ID})
		if abortErr != nil {
			return nil, fmt.Errorf("%w。无法确认分段回收，请检查 OBS 未完成分段", err)
		}
		return nil, err
	}
	return w, nil
}
func (t *tarTask) clearPart() error {
	t.state.Upload, t.state.Key = "", ""
	return t.save()
}

func (t *tarTask) variable() bool { return t.state.Action == "tar-upload" && t.state.Plan.compressed() }

type byteCounter int64

func (n *byteCounter) Write(b []byte) (int, error) { *n += byteCounter(len(b)); return len(b), nil }

// Verify a potentially completed object on replay, including the case of
// an interrupted completion response. No overwrites or source deletion.
func (t *tarTask) streamObject(key string, size int64, mtime string, exists bool, produce func(io.Writer) error) (string, error) {
	h := sha256.New()
	if t.variable() {
		raw := produce
		produce = func(w io.Writer) error { return t.state.Plan.encode(w, raw) }
	}
	if exists {
		if !t.resume {
			return "", fault("exists", "目标已存在")
		}
		i, e := t.c.stat(key)
		if e != nil {
			return "", e
		}
		if i.Mtime != mtime || !t.variable() && i.Size != size || i.Archive || t.state.Action == "tar-upload" && i.PackID != t.state.ID {
			return "", fail("目标身份、时间或长度已变化 %q", key)
		}
		var written byteCounter
		if e = produce(io.MultiWriter(h, &written)); e != nil {
			return "", e
		}
		if int64(written) != i.Size {
			return "", fail("目标长度已变化 %q", key)
		}
		if t.variable() {
			t.result.TarBytes = i.Size
		}
		t.c.tarMeter.reuse(i.Size)
		sha := hex.EncodeToString(h.Sum(nil))
		if i.SHA != "" && i.SHA != sha {
			return "", fail("已写出的对象内容不同 %q", key)
		}
		check := sha256.New()
		if e = t.c.readObject(key, i, check); e != nil {
			return "", e
		}
		if !bytes.Equal(h.Sum(nil), check.Sum(nil)) {
			return "", fail("目标内容不符 %q", key)
		}
		if s := t.state; s.Key == key {
			if e = t.c.abortTarPart(s); e != nil {
				return "", e
			}
			if e = t.clearPart(); e != nil {
				return "", e
			}
		}
		t.result.Reused++
		return sha, nil
	}
	w, e := t.openParts(key, size, mtime)
	if e != nil {
		return "", e
	}
	if e = produce(io.MultiWriter(w, h)); e != nil {
		return "", e
	}
	if e = w.complete(); e != nil {
		return "", e
	}
	if t.variable() {
		size = w.written
		t.result.TarBytes = size
	}
	if t.state.Action == "tar-upload" {
		t.c.progress.phase("合并 tar 分段", "", 0)
	}
	_, e = t.c.s.Call(Request{Op: "finish", Path: key, ID: t.state.Upload, Pieces: w.parts})
	if e != nil {
		return "", e
	}
	i, e := t.c.stat(key)
	if e != nil {
		return "", e
	}
	if i.Mtime != mtime || i.Size != size || !etagRE.MatchString(i.ETag) || t.state.Action == "tar-upload" && i.PackID != t.state.ID {
		return "", fail("OBS 发布结果与本次上传不符")
	}
	return hex.EncodeToString(h.Sum(nil)), t.clearPart()
}

func validTarName(name string) bool {
	if !packName(name) || strings.HasSuffix(name, "/") {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if !ordinaryName(part) {
			return false
		}
	}
	return true
}

// Walk in deterministic name order. Only metadata and one directory listing
// per depth are needed. Never follow a symlink or store a copy of the tar.
func (t *tarTask) localArchive(root *os.Root, out io.Writer) (packSummary, error) {
	s := packSummary{TarBytes: 1024}
	h := sha256.New()
	enc := json.NewEncoder(h)
	buf := make([]byte, 256<<10)
	var zeros [1024]byte
	prefix := t.state.Plan.Prefix
	if prefix != "" {
		header, e := makeTarHeader(prefix, 0, time.Time{})
		if e != nil {
			return s, e
		}
		s.TarBytes += int64(len(header))
		if out != nil {
			if _, e = out.Write(header); e != nil {
				return s, e
			}
		}
	}
	err := fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if !validTarName(prefix + name) {
			return fail("不能打包此路径 %q", name)
		}
		st, e := root.Lstat(name)
		if e != nil {
			return e
		}
		if !st.IsDir() && !st.Mode().IsRegular() {
			return fail("仅支持普通文件和目录 %q", name)
		}
		k, n := prefix+name, st.Size()
		var mark fileMark
		var f *os.File
		if st.IsDir() {
			k += "/"
			n = 0
		} else {
			if n < 0 || n > maxPackSize {
				return fail("文件过大 %q", name)
			}
			f, e = openRegularAt(root, name, os.O_RDONLY)
			if e != nil {
				return e
			}
			defer f.Close()
			mark, e = fileIdentity(f, st)
			if e != nil {
				return e
			}
			s.Files++
			s.Bytes += n
		}
		tm := st.ModTime().UTC()
		head, e := makeTarHeader(k, n, tm)
		if e != nil {
			return e
		}
		if e = enc.Encode([]any{k, tm, mark}); e != nil {
			return e
		}
		s.TarBytes += int64(len(head)) + n + packPadding(n)
		if s.TarBytes > maxPackSize {
			return fail("tar 超过 OBS 打包上限 625 GiB，请按子目录分批")
		}
		if out == nil {
			if f != nil {
				t.c.progress.found(n)
			}
			return nil
		}
		if _, e = out.Write(head); e != nil {
			return e
		}
		if f != nil {
			count, e := io.CopyBuffer(out, commandReader{io.LimitReader(f, n), t.c}, buf)
			if e != nil {
				return e
			}
			if count != n {
				return io.ErrUnexpectedEOF
			}
			after, e := f.Stat()
			if e != nil {
				return e
			}
			current, e := fileIdentity(f, after)
			if e != nil {
				return e
			}
			if current != mark {
				return fail("打包期间文件发生变化 %q", name)
			}
			if pad := packPadding(n); pad > 0 {
				_, e = out.Write(zeros[:pad])
				if e != nil {
					return e
				}
			}
		}
		return nil
	})
	s.Digest = hex.EncodeToString(h.Sum(nil))
	if err == nil && out != nil {
		_, err = out.Write(zeros[:])
	}
	return s, err
}
func (t *tarTask) upload(exists bool) error {
	root, e := openUnderMode(t.src.root, "", false)
	if e != nil {
		return e
	}
	defer root.Close()
	p := t.c.progress
	p.phase("扫描本地目录", "文件", 0)
	s, e := t.localArchive(root, nil)
	if e != nil {
		return e
	}
	t.result.StreamBytes = s.TarBytes
	t.result.Bytes, t.result.Files, t.result.TarBytes = s.Bytes, s.Files, s.TarBytes
	if t.result.Dry {
		return nil
	}
	if e = t.begin(s.Digest); e != nil {
		return e
	}
	if !exists {
		p.phase("检查发布条件", "", 0)
		if e = t.probe(); e != nil {
			return e
		}
	}
	p.phase("打包上传", byteUnit, s.TarBytes)
	t.result.SHA, e = t.streamObject(t.dst.root, s.TarBytes, "", exists, func(out io.Writer) error {
		now, err := t.localArchive(root, io.MultiWriter(out, progressSink{p}))
		if err != nil {
			return err
		}
		if now != s {
			return fail("打包期间目录已变化，未合并")
		}
		return nil
	})
	return e
}
