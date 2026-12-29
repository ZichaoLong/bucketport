package main

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"strings"
	"time"
)

func (j packJob) pageKey(n int) string { return path.Join(j.work(), fmt.Sprintf("page-%09d", n)) }

func packName(k string) bool {
	k = strings.TrimSuffix(k, "/")
	drive := len(k) > 1 && k[1] == ':' && ((k[0] >= 'A' && k[0] <= 'Z') || (k[0] >= 'a' && k[0] <= 'z'))
	return !drive && len(k) <= 1024 && safeRelative(k)
}

// Keys are in OBS byte order. A previous file can still conflict with a
// descendant only while its name is a prefix of the current key. This also
// detects a, a.txt, a/child even when all three fall on different pages.
type packOrder struct {
	last     string
	possible []string
}

func (o *packOrder) add(key string) error {
	if !packName(key) || key <= o.last {
		return fail("invalid or out-of-order tar member %q", key)
	}
	o.last = key
	keep := o.possible[:0]
	for _, f := range o.possible {
		if strings.HasPrefix(key, f+"/") {
			return fail("OBS 文件 %q 与目录成员 %q 冲突", f, key)
		}
		if strings.HasPrefix(key, f) {
			keep = append(keep, f)
		}
	}
	o.possible = keep
	if !strings.HasSuffix(key, "/") {
		o.possible = append(o.possible, key)
	}
	return nil
}
func packHeader(i Info) ([]byte, error) {
	if !packName(i.Key) || i.Size < 0 || i.Size > 1<<60 || !etagRE.MatchString(i.ETag) ||
		i.Version != "" && (!validID(i.Version) || badChars(i.Version)) {
		return nil, fail("invalid OBS member %q", i.Key)
	}
	var tm time.Time
	if i.Mtime != "" || i.Modified != "" {
		t, err := time.Parse(time.RFC3339Nano, i.fileTime())
		if err != nil {
			return nil, fail("invalid OBS modification time for %q", i.Key)
		}
		tm = t
	}
	return makeTarHeader(i.Key, i.Size, tm)
}

func makeTarHeader(key string, size int64, tm time.Time) ([]byte, error) {
	h := tar.Header{Name: key, Size: size, Typeflag: tar.TypeReg, Mode: 0644, Format: tar.FormatPAX}
	if strings.HasSuffix(key, "/") {
		if size != 0 {
			return nil, fail("OBS 目录标记 %q 含有正文，无法表示为 tar 目录", key)
		}
		h.Typeflag, h.Mode = tar.TypeDir, 0755
	}
	h.ModTime = tm
	var b bytes.Buffer
	err := tar.NewWriter(&b).WriteHeader(&h)
	return b.Bytes(), err
}
func packPadding(n int64) int64 { return (512 - n%512) % 512 }

// Keep the member name in machine-readable faults as well as terminal errors.
func packSourceError(key string, err error) error {
	f := asFault(err)
	if f.Code == "not_found" || f.Code == "data_http" && (f.Message == "404" || f.Message == "412") {
		return fault("conflict", fmt.Sprintf("源对象 %s 在清单记录后已变化或消失。要按现有文件重新打包，请先用原命令加 --abort", key))
	}
	return fault(f.Code, key+": "+f.Message)
}

func (j packJob) capturePage(cursor string) (Page, error) {
	a, err := j.s.Call(Request{Op: "pack-list", Path: j.Source, Marker: cursor, Limit: packPageSize})
	if err != nil {
		return Page{}, err
	}
	if a.Page == nil || len(a.Page.Entries) > packPageSize {
		return Page{}, fail("invalid pack listing")
	}
	pg := *a.Page
	pg.Entries = nil
	for _, entry := range a.Page.Entries {
		if !packName(entry.Key) {
			return Page{}, fail("unsupported OBS member %q", entry.Key)
		}
		if within(strings.TrimSuffix(j.Source+"/"+entry.Key, "/"), path.Join(j.h.Home, packSpace)) {
			continue
		}
		pg.Entries = append(pg.Entries, entry)
	}
	if err := j.pinTarPage(&pg); err != nil {
		return Page{}, err
	}
	return pg, nil
}

// Pin version and timestamps together, before hashing or publishing a page.
// Never follow paths from a malformed listing outside the source tree.
func (j packJob) pinTarPage(pg *Page) error {
	return j.pinTarEntries(j.Source, pg.Entries)
}
func (j packJob) pinTarEntries(root string, entries []Info) error {
	return parallelParts(j.Client, len(entries), func(c *Client, n int) error {
		i := &entries[n]
		if i.Dir {
			return nil
		}
		if !packName(i.Key) || hiddenDatasetPath(i.Key) || within(strings.TrimSuffix(root+"/"+i.Key, "/"), path.Join(j.h.Home, packSpace)) {
			return fail("unsupported OBS member %q", i.Key)
		}
		key := root + "/" + i.Key
		info, err := c.headListed(key, *i)
		if err != nil {
			return packSourceError(key, err)
		}
		i.Version, i.Modified, i.Mtime = info.Version, info.Modified, info.Mtime
		return nil
	})
}

// Keep OBS source keys unchanged when prefixing tar member names.
// The synthetic root has no source object and is emitted before any ranges.
func (j packJob) memberHeader(i Info) ([]byte, error) {
	i.Key = j.Plan.Prefix + i.Key
	return packHeader(i)
}
func (j packJob) rootHeader() ([]byte, error) {
	if j.Plan.Prefix == "" {
		return nil, nil
	}
	return makeTarHeader(j.Plan.Prefix, 0, time.Time{})
}

type tarInventory func(bool, func(Info, []byte) error) (packSummary, error)

func (j packJob) withRoot(build bool, yield func(Info, []byte) error, scan tarInventory) (packSummary, error) {
	root, e := j.rootHeader()
	if e != nil {
		return packSummary{}, e
	}
	s, e := scan(build, yield)
	s.TarBytes += int64(len(root))
	if e == nil && (s.TarBytes < 1024 || j.Target != "" && s.TarBytes > maxPackSize) {
		e = fail("tar 超过打包上限，请分批")
	}
	return s, e
}

func (j packJob) walkInventory(build bool, yield func(Info, []byte) error) (packSummary, error) {
	return j.withRoot(build, yield, j.scanInventory)
}
func (j packJob) scanInventory(build bool, yield func(Info, []byte) error) (packSummary, error) {
	if len(j.tarBundles) > 0 {
		return j.mixedInventory(build, yield)
	}
	if j.tarSource != nil {
		return j.bundleInventory(build, yield)
	}
	s := packSummary{TarBytes: 1024}
	h := sha256.New()
	var order packOrder
	cursor := ""
	for {
		key := j.pageKey(s.Pages)
		var pg Page
		found, err := j.packRecord(key, &pg)
		if err != nil {
			return s, err
		}
		if !found {
			if !build {
				return s, fail("missing sealed inventory page %d", s.Pages)
			}
			pg, err = j.capturePage(cursor)
			if err != nil {
				return s, err
			}
			if s.Pages == 0 && !pg.MarkerObject && len(pg.Entries) == 0 && pg.Next == "" && !j.h.space(j.Source) {
				return s, fail("源目录在扫描期间消失: %s", j.Source)
			}
			if err = j.saveWork(key, pg); err != nil {
				return s, err
			}
		}
		if len(pg.Entries) > packPageSize {
			return s, fail("invalid inventory page length")
		}
		if pg.Next != "" {
			next, e := base64.RawURLEncoding.DecodeString(pg.Next)
			prev, _ := base64.RawURLEncoding.DecodeString(cursor)
			if e != nil || bytes.Compare(next, prev) <= 0 {
				return s, fail("invalid pack cursor")
			}
		}
		if err = json.NewEncoder(h).Encode(pg); err != nil {
			return s, err
		}
		s.Pages++
		for _, i := range pg.Entries {
			if hiddenDatasetPath(i.Key) {
				return s, fail("目录包含 bundle，请分别对 bundle 根目录导出 tar")
			}
			if within(strings.TrimSuffix(j.Source+"/"+i.Key, "/"), path.Join(j.h.Home, packSpace)) {
				return s, fail("inventory contains pack management state")
			}
			if err = order.add(i.Key); err != nil {
				return s, err
			}
			header, err := j.memberHeader(i)
			if err != nil {
				return s, err
			}
			s.TarBytes += int64(len(header)) + i.Size + packPadding(i.Size)
			if s.TarBytes > maxPackSize && j.Target != "" {
				return s, fail("单个 pack 的 tar 上限为 625 GiB，请按子目录分别打包")
			}
			if !strings.HasSuffix(i.Key, "/") {
				s.Files++
				s.Bytes += i.Size
				if build {
					j.progress.discover(i.Size)
				}
			}
			if yield != nil {
				if err = yield(i, header); err != nil {
					return s, err
				}
			}
		}
		cursor = pg.Next
		if cursor == "" {
			break
		}
	}
	s.Digest = hex.EncodeToString(h.Sum(nil))
	return s, nil
}
func (j packJob) inventory() (packSummary, error) {
	var s packSummary
	key := path.Join(j.work(), "summary")
	have, err := j.packRecord(key, &s)
	if err != nil {
		return s, err
	}
	if !have {
		s, err = j.walkInventory(true, nil)
		if err != nil {
			return s, err
		}
		if err = j.saveWork(key, s); err != nil {
			return s, err
		}
	}
	if s.TarBytes < 1024 || s.TarBytes > maxPackSize || s.Bytes < 0 || s.Bytes > s.TarBytes || s.Files < 0 || s.Pages < 1 || !validDigest(s.Digest, 32) {
		return s, fail("invalid pack summary")
	}
	if p := j.progress; p != nil {
		p.mu.Lock()
		p.files, p.bytes, p.scanned = s.Files, s.Bytes, true
		p.mu.Unlock()
	}
	return s, nil
}

type packParts struct {
	job                        packJob
	size, total, written, used int64
	have                       map[int]Piece
	pieces                     []Piece
	buffer                     []byte
	reuse                      bool
}

func (w *packParts) number() int   { return len(w.pieces) + 1 }
func (w *packParts) length() int64 { return min(w.size, w.total-w.written+w.used) }
func (w *packParts) key() string {
	return path.Join(w.job.work(), fmt.Sprintf("part-%05d", w.number()))
}

func (w *packParts) prepare() error {
	w.reuse = false
	if old, ok := w.have[w.number()]; ok && old.Size == w.length() && validDigest(old.ETag, 16) {
		var receipt Piece
		found, err := w.job.packRecord(w.key(), &receipt)
		if err != nil {
			return err
		}
		w.reuse = found && old == receipt
	}
	return nil
}
func (w *packParts) flush() error {
	n := w.number()
	piece := w.have[n]
	if !w.reuse {
		data := w.buffer[:w.used]
		md := md5String(data)
		if piece.Size == w.used && strings.EqualFold(piece.ETag, md5Hex(md)) {
			w.job.tarMeter.reuse(w.used)
		} else {
			et, err := w.job.send(Request{Op: "part", Path: w.job.Target, ID: w.job.Upload, Number: n, MD5: md}, bytes.NewReader(data), w.used)
			if err != nil {
				return err
			}
			if !strings.EqualFold(et, md5Hex(md)) {
				return fail("OBS 分段 %d 的 ETag 与已发送数据的 MD5 不同", n)
			}
			piece = Piece{n, et, w.used}
		}
		if err := w.job.saveWork(w.key(), piece); err != nil {
			return err
		}
	}
	w.pieces = append(w.pieces, piece)
	w.used = 0
	if w.written < w.total {
		return w.prepare()
	}
	return nil
}

// Feed a tar region into fixed-size parts. The callback never runs for already
// acknowledged ranges unless their saved digest differs from the OBS part.
func (w *packParts) feed(n int64, act *activity, fill func([]byte, int64) error) error {
	if n < 0 || n > w.total-w.written {
		return fail("tar exceeds sealed size")
	}
	for off := int64(0); off < n; {
		count := min(n-off, w.length()-w.used, block)
		if w.reuse {
			w.job.tarMeter.reuse(count)
			act.credited(count)
		} else {
			if err := fill(w.buffer[w.used:w.used+count], off); err != nil {
				return err
			}
		}
		w.used += count
		w.written += count
		off += count
		if w.used == w.length() {
			if err := w.flush(); err != nil {
				return err
			}
		}
	}
	return nil
}
func (w *packParts) literal(b []byte) error {
	return w.feed(int64(len(b)), nil, func(out []byte, off int64) error { copy(out, b[off:]); return nil })
}

func (j packJob) writeParts(s packSummary, have []Piece) ([]Piece, error) {
	w := packParts{job: j, total: s.TarBytes, size: partSize(s.TarBytes), have: map[int]Piece{}}
	w.buffer = make([]byte, min(w.size, w.total))
	for _, p := range have {
		w.have[p.Number] = p
	}
	if err := w.prepare(); err != nil {
		return nil, err
	}
	var zeros [1024]byte
	var got packSummary
	var err error
	if len(have) == 0 || len(j.tarBundles) > 0 {
		got, err = j.orderedTar(j.walkInventory, 0, w.literal)
	} else {
		root, e := j.rootHeader()
		if e != nil {
			return nil, e
		}
		if e = w.literal(root); e != nil {
			return nil, e
		}
		got, err = j.walkInventory(false, func(i Info, header []byte) error {
			remote := j.Source + "/" + i.Key
			reader := *j.Client
			if !strings.HasSuffix(i.Key, "/") {
				reader.activity = j.progress.start(i.Key, i.Size)
			}
			// Even a zero-length object must be conditionally read before accepting
			// its header. A reused part already contains the verified header.
			if j.tarSource == nil && i.Size == 0 && !w.reuse {
				if e := reader.readIdentifiedRange(remote, i, 0, -1, io.Discard, &checksumReceipt{}); e != nil {
					reader.activity.end(false, false)
					return packSourceError(remote, e)
				}
			}
			err := w.literal(header)
			if err == nil {
				err = w.feed(i.Size, reader.activity, func(out []byte, off int64) error {
					if j.tarSource != nil {
						f, e := j.tarSource.lookup(path.Join(j.tarRelative, i.Key))
						if e != nil {
							return e
						}
						n, e := j.tarSource.readAt(f, out, off)
						reader.activity.commit(int64(n))
						return e
					}
					err := reader.readBlockInto(remote, i, off, out, &checksumReceipt{})
					if err != nil {
						return packSourceError(remote, err)
					}
					return nil
				})
			}
			if err == nil {
				err = w.literal(zeros[:packPadding(i.Size)])
			}
			reader.activity.end(err == nil, false)
			if err != nil {
				return err
			}
			return nil
		})
	}
	if err != nil {
		return nil, err
	}
	if got != s {
		return nil, fail("sealed pack inventory changed")
	}
	if err = w.literal(zeros[:]); err != nil {
		return nil, err
	}
	if w.written != s.TarBytes || w.used != 0 || len(w.pieces) == 0 {
		return nil, fail("incomplete tar byte stream")
	}
	return w.pieces, nil
}

// Export logical members. Bind the resume digest to the immutable index,
// so an unfinished tar cannot silently join two bundle versions.
func (j packJob) bundleInventory(build bool, yield func(Info, []byte) error) (packSummary, error) {
	d := j.tarSource
	dir, err := d.lookup(j.tarRelative)
	if err != nil || !dir.Dir {
		return packSummary{}, fail("请指定 bundle 或其内部目录")
	}
	s := packSummary{Pages: 1, TarBytes: 1024, Digest: dsHash([]byte(d.m.Root.Hash + "\x00" + j.tarRelative))}
	d.reorder = true
	d.cache = newDatasetCache(256 << 20)
	err = d.subtree(j.tarRelative, func(f dsFile) error {
		if j.tarRelative != "" && !strings.HasPrefix(f.Path, j.tarRelative+"/") {
			return nil
		}
		i := Info{Key: datasetRelative(j.tarRelative, f.Path), Size: f.Bytes, ETag: d.m.Root.Hash, Dir: f.Dir, SHA: f.Hash, Mtime: f.Mtime}
		if f.Dir {
			i.Key += "/"
		} else {
			s.Files++
			s.Bytes += f.Bytes
			if build {
				j.progress.discover(i.Size)
			}
		}
		header, e := j.memberHeader(i)
		if e != nil {
			return e
		}
		s.TarBytes += int64(len(header)) + i.Size + packPadding(i.Size)
		if s.TarBytes > maxPackSize && j.Target != "" {
			return fail("tar 超过 625 GiB，请按子目录导出")
		}
		if yield != nil {
			return yield(i, header)
		}
		return nil
	})
	return s, err
}

// Seal the final compressed size and digest independently from the raw
// inventory, before requesting completion. A lost finish response can then
// be reconciled by a different client without re-reading the source.
type encodedArchive struct {
	Size int64  `json:"bytes"`
	SHA  string `json:"sha256"`
}

func (j packJob) writeCompressed(s packSummary, have []Piece) ([]Piece, error) {
	w := newTarParts(j.Client, j.Target, j.Upload, s.TarBytes, true)
	for _, p := range have {
		w.have[p.Number] = p
	}
	sum := sha256.New()
	err := j.Plan.encode(io.MultiWriter(w, sum), func(out io.Writer) error {
		got, e := j.orderedTar(j.walkInventory, 0, func(b []byte) error { _, e := out.Write(b); return e })
		if e != nil {
			return e
		}
		if got != s {
			return fail("打包清单变化，未合并")
		}
		_, e = out.Write(make([]byte, 1024))
		return e
	})
	if err != nil {
		return nil, err
	}
	if err = w.complete(); err != nil {
		return nil, err
	}
	seal := encodedArchive{Size: w.written, SHA: hex.EncodeToString(sum.Sum(nil))}
	k := path.Join(j.work(), "encoded")
	var previous encodedArchive
	if found, e := j.packRecord(k, &previous); e != nil {
		return nil, e
	} else if found {
		if previous != seal {
			return nil, fail("压缩结果与已有记录不符，未合并")
		}
	} else if e = j.saveWork(k, seal); e != nil {
		return nil, e
	}
	return w.parts, nil
}
