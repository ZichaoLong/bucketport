package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"golang.org/x/term"
)

type tarExport struct {
	job     packJob
	summary packSummary
	pages   [][32]byte
}

// Keep only a SHA-256 per LIST page. Check it before writing any byte
// from that page, so even an interrupted export cannot splice inventories.
func (x *tarExport) localInventory(build bool, yield func(Info, []byte) error) (packSummary, error) {
	return x.job.withRoot(build, yield, x.scanLocal)
}
func (x *tarExport) scanLocal(build bool, yield func(Info, []byte) error) (packSummary, error) {
	j := x.job
	if len(j.tarBundles) > 0 {
		return j.mixedInventory(build, yield)
	}
	if j.tarSource != nil {
		return j.bundleInventory(build, yield)
	}
	s := packSummary{TarBytes: 1024}
	n := 0
	check := func(p *Page) error {
		if e := j.pinTarPage(p); e != nil {
			return e
		}
		body, e := json.Marshal(p)
		if e != nil {
			return e
		}
		h := sha256.Sum256(body)
		if build {
			x.pages = append(x.pages, h)
		} else if n >= len(x.pages) || x.pages[n] != h {
			return fault("conflict", "导出期间 OBS 目录已变化，请检查源目录和 pending")
		}
		n++
		return nil
	}
	digest, e := j.scanSnapshot(j.Source, check, func(i Info) error {
		header, err := j.memberHeader(i)
		if err != nil {
			return err
		}
		s.TarBytes += int64(len(header)) + i.Size + packPadding(i.Size)
		if s.TarBytes < 1024 {
			return fail("tar size overflow")
		}
		if !strings.HasSuffix(i.Key, "/") {
			s.Files++
			s.Bytes += i.Size
			if build {
				j.progress.discover(i.Size)
			}
		}
		if yield != nil {
			return yield(i, header)
		}
		return nil
	})
	s.Digest = digest
	return s, e
}

// Read in a fixed-size ring, preserving tar order. Skipped regions never
// request source payload. Split a large member before dispatch to bound RAM.
type tarChunk struct {
	i           Info
	header      []byte
	off, n      int64
	first, last bool
	data        []byte
}

func (j packJob) orderedTar(inventory func(bool, func(Info, []byte) error) (packSummary, error), start int64, output func([]byte) error) (packSummary, error) {
	var batch []tarChunk
	var offset int64
	var zeros [1024]byte
	var digest hash.Hash
	var act *activity
	defer func() { act.end(false, false) }()
	emit := func(buf []byte) error {
		n := min(int64(len(buf)), max(int64(0), start-offset))
		offset += int64(len(buf))
		if int64(len(buf)) == n {
			return nil
		}
		return output(buf[n:])
	}
	flush := func() error {
		err := pump(j.Client, len(batch), func(n int, v *tarChunk) error {
			*v = batch[n]
			return nil
		}, func(c *Client, _ int, v *tarChunk) error {
			i := v.i
			key := j.Source + "/" + i.Key
			v.data = make([]byte, v.n)
			if i.Bundle != "" && len(j.tarBundles) > 0 {
				if v.n == 0 {
					return nil
				}
				d := j.tarBundles[i.Bundle]
				if d == nil {
					return fail("missing bundle")
				}
				f, e := d.lookup(datasetRelative(i.Bundle, i.Key))
				if e != nil {
					return e
				}
				n, e := d.readAt(f, v.data, v.off)
				if e == nil && n != len(v.data) {
					return io.ErrUnexpectedEOF
				}
				return e
			}
			if j.tarSource != nil {
				if i.Size == 0 {
					return nil
				}
				f, e := j.tarSource.lookup(path.Join(j.tarRelative, i.Key))
				if e != nil {
					return e
				}
				n, e := j.tarSource.readAt(f, v.data, v.off)
				if e == nil && n != len(v.data) {
					return io.ErrUnexpectedEOF
				}
				return e
			}
			if i.Size == 0 {
				return c.readIdentifiedRange(key, i, 0, -1, io.Discard, nil)
			}
			if e := c.readBlockInto(key, i, v.off, v.data, nil); e != nil {
				return packSourceError(key, e)
			}
			return nil
		}, func(_ int, v *tarChunk) error {
			if v.first {
				if !strings.HasSuffix(v.i.Key, "/") {
					act = j.progress.start(v.i.Key, v.i.Size)
				}
				if v.i.SHA != "" {
					digest = sha256.New()
				}
				if e := emit(v.header); e != nil {
					return e
				}
			}
			if digest != nil {
				digest.Write(v.data)
			}
			if e := emit(v.data); e != nil {
				return e
			}
			act.commit(v.n)
			if v.last {
				if digest != nil && hex.EncodeToString(digest.Sum(nil)) != v.i.SHA {
					return fail("bundle member digest mismatch %s", v.i.Key)
				}
				digest = nil
				if e := emit(zeros[:packPadding(v.i.Size)]); e != nil {
					return e
				}
				act.end(true, false)
				act = nil
			}
			return nil
		})
		batch = nil
		return err
	}
	root, err := j.rootHeader()
	if err != nil {
		return packSummary{}, err
	}
	if err = emit(root); err != nil {
		return packSummary{}, err
	}
	planned := int64(len(root))
	s, e := inventory(false, func(i Info, h []byte) error {
		for off := int64(0); ; {
			n := min(block, i.Size-off)
			v := tarChunk{i: i, off: off, n: n, first: off == 0, last: off+n == i.Size}
			if v.first {
				v.header = h
				planned += int64(len(h))
			}
			planned += n
			if v.last {
				planned += packPadding(i.Size)
			}
			if planned <= start {
				offset = planned
				if v.last && !strings.HasSuffix(i.Key, "/") {
					a := j.progress.start(i.Key, i.Size)
					a.credited(i.Size)
					a.end(true, true)
				}
			} else {
				batch = append(batch, v)
				if len(batch) >= 128 {
					if e := flush(); e != nil {
						return e
					}
				}
			}
			if v.last {
				break
			}
			off += n
		}
		return nil
	})
	if e == nil {
		e = flush()
	}
	if e == nil && offset != s.TarBytes-1024 {
		e = fail("incomplete tar inventory")
	}
	return s, e
}
func (x *tarExport) stream(start int64, write func([]byte) error) error {
	j := x.job
	j.progress.transfer("生成 tar", true)
	s, e := j.orderedTar(x.localInventory, start, write)
	if e != nil {
		return e
	}
	if s != x.summary {
		return fault("conflict", "目录清单已变化，未完成导出。请检查源和 pending")
	}
	if j.tarSource == nil && len(j.tarBundles) == 0 {
		j.progress.phase("复查源目录", "项", 0)
		latest, e := j.scanSnapshot(j.Source, j.pinTarPage, func(Info) error { j.progress.advance(1); return nil })
		if e != nil {
			return e
		}
		if latest != s.Digest {
			return fault("conflict", "目录内容已变化，未完成导出")
		}
	}
	return write(make([]byte, min(int64(1024), s.TarBytes-start)))
}
func (c *Client) exportTar(src, target string, o options) (any, error) {
	stdout := o.b["stdout"]
	if stdout && (o.b["abort"] || o.b["json"] || c.shellScanner != nil || c.shellEditor != nil || term.IsTerminal(int(os.Stdout.Fd()))) {
		return nil, fail("请在系统终端用 tar -cf - obs:目录 接管道或重定向，不可配合 --json 或 --abort")
	}
	if src == "/" || src == "/home" || within(src, path.Join(c.h.Home, packSpace)) {
		return nil, fail("请选择普通目录或 bundle")
	}
	var dir *os.Root
	var name string
	id := "tar:" + src
	if !stdout {
		if target == "" || strings.HasSuffix(target, "/") {
			return nil, fail("请指定本地 tar 文件名")
		}
		done, e := c.useCheckpoints()
		if e != nil {
			return nil, e
		}
		defer done()
		dest, e := filepath.Abs(target)
		if e != nil {
			return nil, e
		}
		name = filepath.Base(dest)
		if !o.b["abort"] {
			if e = os.MkdirAll(filepath.Dir(dest), 0700); e != nil {
				return nil, fileSpaceError(destinationSpace, dest, e)
			}
		}
		parent, e := filepath.EvalSymlinks(filepath.Dir(dest))
		if e != nil {
			return nil, e
		}
		if o.b["abort"] {
			p := c.state("downloads", id, filepath.Join(parent, name), "", "", "")
			r, err := c.inspectPending(p)
			if err != nil {
				return nil, err
			}
			if r.ID == "" || r.Kind != "tar-local" {
				return nil, fail("未找到对应的本地 tar 断点")
			}
			if r.plan == nil || *r.plan != o.tar {
				return nil, fail("tar 断点的版本、格式或目录层级不同，请核对 pending")
			}
			return "已放弃本地 tar 断点", c.discardPending(r)
		}
		dir, e = os.OpenRoot(parent)
		if e != nil {
			return nil, e
		}
		defer dir.Close()
	}
	d, rel, e := c.findDataset(src)
	if e != nil {
		return nil, e
	}
	reader := *c
	reader.tarSource, reader.tarRelative = d, rel
	if d == nil {
		reader.tarBundles, e = c.nestedBundles(src)
		if e != nil {
			return nil, e
		}
	}
	j := packJob{Client: &reader, packRun: packRun{Source: src, Plan: o.tar}}
	x := tarExport{job: j}
	c.progress.transfer("扫描目录", true)
	s, e := x.localInventory(true, nil)
	if e != nil {
		return nil, e
	}
	c.progress.scannedAll()
	x.summary = s
	if stdout {
		return streamedOutput{}, x.encode(os.Stdout)
	}
	r, e := c.downloadAt(id, dir, name, Info{Size: s.TarBytes}, false, &x)
	if e != nil {
		return nil, e
	}
	r.Path = target
	r.Route = "obs-to-local-tar"
	stats := tarStats{Compression: o.tar.Codec, StreamBytes: s.TarBytes}
	stats.finish(c.tarMeter, r.Size)
	return tarExportReceipt{receipt: r, tarStats: stats, Files: s.Files, SourceBytes: s.Bytes}, nil
}
func (x *tarExport) encode(out io.Writer) error {
	return x.job.Plan.encode(out, func(w io.Writer) error {
		return x.stream(0, func(p []byte) error { _, e := w.Write(p); return e })
	})
}
func (x *tarExport) checkSpace(dir string, have int64) error {
	space, _, err := availableBytes(dir)
	if err != nil {
		return err
	}
	return checkSpace(destinationSpace, uint64(x.summary.TarBytes-have), space, 0, nil)
}

// Re-encode from byte zero. No codec-specific seek state is stored. The
// on-disk prefix (including any unsynced tail) must match before appending.
type tarReplay struct {
	file                 *os.File
	at, synced, existing int64
	appendData           func([]byte) error
}

func (w *tarReplay) Write(data []byte) (int, error) {
	n := len(data)
	if k := min(int64(n), w.existing-w.at); k > 0 {
		b := make([]byte, k)
		if _, e := w.file.ReadAt(b, w.at); e != nil {
			return 0, e
		}
		if !bytes.Equal(b, data[:k]) {
			return 0, fail("重新压缩的内容与本地断点不同，保留原文件")
		}
	}
	skip := max(int64(0), min(w.synced-w.at, int64(n)))
	if skip < int64(n) {
		if e := w.appendData(data[skip:]); e != nil {
			return 0, e
		}
	}
	w.at += int64(n)
	return n, nil
}

func (x *tarExport) replay(f *os.File, synced, existing int64, commit func([]byte) error) error {
	dst := tarReplay{file: f, synced: synced, existing: existing, appendData: commit}
	buf := bufio.NewWriterSize(&dst, 256<<10)
	if e := x.encode(buf); e != nil {
		return e
	}
	if e := buf.Flush(); e != nil {
		return e
	}
	if dst.at < existing {
		return fail("压缩归档短于本地断点，未发布")
	}
	return nil
}
