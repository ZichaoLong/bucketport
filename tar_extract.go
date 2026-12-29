package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const (
	maxTarEntries  = 10_000_000
	maxTarExpanded = 8 << 40
	maxTarTail     = 16 << 20
)

// Use an expendable on-disk index, not one RAM entry per file. Implicit
// parents can be followed by one directory header, never a regular file.
type tarNames struct {
	db    *bolt.DB
	tx    *bolt.Tx
	names *bolt.Bucket
	local bool
	count int
	root  bool
}

func (x *tarNames) close() {
	if x.tx != nil {
		x.tx.Rollback()
	}
	x.db.Close()
}
func (x *tarNames) add(h *tar.Header) (string, bool, error) {
	x.count++
	if x.count > maxTarEntries {
		return "", false, fail("归档超过 %d 项，请分批", maxTarEntries)
	}
	dir := h.Typeflag == tar.TypeDir
	if !dir && h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeRegA || dir && h.Size != 0 || h.Size < 0 || h.Linkname != "" {
		return "", false, fail("只允许普通文件和目录 %q", h.Name)
	}
	for k := range h.PAXRecords {
		if strings.HasPrefix(k, "GNU.sparse") || k == "SCHILY.realsize" {
			return "", false, fail("不接受稀疏成员 %q", h.Name)
		}
	}
	if dir && (h.Name == "." || h.Name == "./") && !x.root {
		x.root = true
		return "", true, nil
	}
	name := strings.TrimPrefix(h.Name, "./")
	if dir {
		name = strings.TrimSuffix(name, "/")
	}
	if !validTarName(name) {
		return "", false, fail("不安全或不可表示的路径 %q", h.Name)
	}
	if x.tx == nil || x.count%2048 == 0 {
		if x.tx != nil {
			if e := x.tx.Commit(); e != nil {
				return "", false, scratchDBError(x.db, e)
			}
		}
		var e error
		x.tx, e = x.db.Begin(true)
		if e != nil {
			return "", false, scratchDBError(x.db, e)
		}
		x.names, e = x.tx.CreateBucketIfNotExists([]byte("paths"))
		if e != nil {
			return "", false, e
		}
	}
	for pos := 0; pos < len(name); {
		end := strings.IndexByte(name[pos:], '/')
		if end < 0 {
			end = len(name)
		} else {
			end += pos
		}
		if x.local && !localComponent(name[pos:end]) {
			return "", false, fail("无法还原本地路径 %q", name)
		}
		full := name[:end]
		key := full
		if x.local && (runtime.GOOS == "darwin" || runtime.GOOS == "windows") {
			key = cases.Fold().String(norm.NFD.String(full))
		}
		kind := byte('p')
		if end == len(name) {
			kind = 'f'
			if dir {
				kind = 'd'
			}
		}
		if old := x.names.Get([]byte(key)); old != nil {
			if string(old[1:]) != full || old[0] == 'f' || kind == 'f' || old[0] == 'd' && kind == 'd' {
				return "", false, fail("归档成员重复或目录冲突 %q", name)
			}
			if kind == 'p' {
				pos = end + 1
				continue
			}
		}
		if e := x.names.Put([]byte(key), append([]byte{kind}, full...)); e != nil {
			return "", false, e
		}
		pos = end + 1
	}
	return name, dir, nil
}

func (t *tarTask) extract(exists bool) error {
	s := t.src.root
	if t.src.c == nil {
		f, e := openSource(s)
		if e != nil {
			return e
		}
		defer f.Close()
		st, e := f.Stat()
		if e != nil {
			return e
		}
		mark, e := fileIdentity(f, st)
		if e != nil {
			return e
		}
		return t.unpack(f, mark.Size, "", digestID(fmt.Sprint(mark)), exists, func() error {
			got, e := pathIdentity(s)
			if e != nil {
				return e
			}
			if got != mark {
				return fault("conflict", "解包期间源文件发生变化")
			}
			return nil
		})
	}
	d, rel, e := t.c.findDataset(s)
	if e != nil {
		return e
	}
	if d != nil {
		f, e := d.lookup(rel)
		if e != nil {
			return e
		}
		if f.Dir {
			return fail("请选择一个 tar 文件")
		}
		return t.unpack(&dsMemberReader{d: d, f: f}, f.Bytes, f.Hash, digestID(d.m.id(), f.Hash), exists, nil)
	}
	i, e := t.c.stat(s)
	if e != nil {
		return e
	}
	if i.Archive || i.Dir || !etagRE.MatchString(i.ETag) {
		return fail("请选择普通 tar 文件")
	}
	return t.unpack(&objectReader{c: t.c, name: s, info: i}, i.Size, i.SHA, digestID(i.ETag, i.Version, i.Modified, fmt.Sprint(i.Size), i.SHA), exists, func() error {
		now, e := t.c.stat(s)
		if e != nil {
			return e
		}
		if !now.same(i) || i.SHA != now.SHA {
			return fault("conflict", "解包期间 OBS 源文件发生变化")
		}
		return nil
	})
}

type tarSmall struct {
	key         string
	data        []byte
	mtime       string
	dir, reused bool
}

func (t *tarTask) unpack(input io.Reader, size int64, sha, identity string, exists bool, check func() error) error {
	if size <= 0 {
		return io.ErrUnexpectedEOF
	}
	t.result.TarBytes = size
	label := "读取归档并解包"
	if t.result.Dry {
		label = "预演解包"
	}
	t.c.progress.phase(label, byteUnit, size)
	sum := sha256.New()
	var consumed int64
	raw := io.TeeReader(observedReader{input, func(n int64) { consumed += n; t.c.progress.advance(n) }}, sum)
	src := bufio.NewReaderSize(raw, int(min(block, max(size, 6))))
	body, codec, e := archiveReader(src, t.src.root, t.state.Plan.Codec)
	if e != nil {
		return e
	}
	switch z := body.(type) {
	case io.Closer:
		defer z.Close()
	case interface{ Close() }:
		defer z.Close()
	}
	t.result.Compression = codec
	scratch, e := t.c.datasetTemp("bucketport-tar-")
	if e != nil {
		return e
	}
	defer closeScratch(scratch, "names.db")
	db, e := bolt.Open(filepath.Join(scratch, "names.db"), 0600, &bolt.Options{NoSync: true, NoFreelistSync: true})
	if e != nil {
		_ = os.Remove(filepath.Join(scratch, "names.db"))
		_ = os.Remove(scratch)
		return fileSpaceError(indexSpace, scratch, e)
	}
	if e = detachIndex(scratch, db.Path()); e != nil {
		db.Close()
		return e
	}
	idx := tarNames{db: db, local: t.dst.c == nil}
	defer idx.close()

	// Go's tar.Reader also accepts bare EOF. Require the two end blocks and
	// consume the decoder trailer to detect truncation, corrupt frames and suffixes.
	limited := &io.LimitedReader{R: &tarDecoded{reader: body}, N: maxTarExpanded + 1}
	tr := tar.NewReader(limited)
	var pad int64
	started := false
	start := func() error {
		if started || t.result.Dry {
			return nil
		}
		if e := t.begin(identity); e != nil {
			return e
		}
		if t.dst.c != nil {
			if e := t.probe(); e != nil {
				return e
			}
		}
		if !exists {
			if e := t.makeRoot(); e != nil {
				return e
			}
		}
		if e := t.bindRoot(exists); e != nil {
			return e
		}
		started = true
		return nil
	}
	var batch []tarSmall
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := parallelParts(t.c, len(batch), func(c *Client, n int) error {
			item := &batch[n]
			return item.put(c, t.resume)
		})
		for _, item := range batch {
			if item.reused && !item.dir {
				t.result.Reused++
				t.c.tarMeter.reuse(int64(len(item.data)))
			}
		}
		batch = nil
		return err
	}
	for {
		before := limited.N
		h, err := tr.Next()
		if limited.N == 0 {
			return fail("归档展开超过 8 TiB，请分批")
		}
		if err == io.EOF {
			if before-limited.N != pad+1024 {
				return fail("tar 结束标记不完整")
			}
			break
		}
		if err != nil {
			return err
		}
		name, dir, err := idx.add(h)
		if err != nil {
			return err
		}
		pad = packPadding(h.Size)
		if name == "" {
			continue
		}
		if h.Size > limited.N-1024 {
			return fail("归档展开超过 8 TiB，请分批")
		}
		if t.dst.c != nil && h.Size > maxPackSize {
			return fail("单个 OBS 成员超过 625 GiB %q", name)
		}
		mtime := ""
		if !dir {
			if !h.ModTime.IsZero() {
				mtime = stamp(h.ModTime)
				if canonicalTime(mtime) == "" {
					return fail("无法表示归档修改时间 %q", name)
				}
			}
			t.result.Files++
			t.c.progress.tarFile()
			t.result.Bytes += h.Size
		}
		if t.result.Dry {
			if _, err = io.Copy(io.Discard, tr); err != nil {
				return err
			}
			continue
		}
		if err = start(); err != nil {
			return err
		}
		if t.dst.c == nil {
			if err = t.extractLocal(name, dir, h.Size, h.ModTime, tr); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			continue
		}
		key := t.dst.name(name)
		if h.Size <= 1<<20 {
			content := make([]byte, h.Size)
			if _, err = io.ReadFull(tr, content); err != nil {
				return err
			}
			if dir {
				key += "/"
			}
			batch = append(batch, tarSmall{key: key, data: content, mtime: mtime, dir: dir})
			if len(batch) >= min(max(1, t.c.jobs)*2, 16) {
				if err = flush(); err != nil {
					return err
				}
			}
			continue
		}
		if err = flush(); err != nil {
			return err
		}
		present := false
		if t.resume {
			_, err = t.c.stat(key)
			if err != nil && !isCode(err, "not_found") {
				return err
			}
			present = err == nil
		}
		if _, err = t.streamObject(key, h.Size, mtime, present, func(w io.Writer) error {
			n, e := io.Copy(w, tr)
			if e == nil && n != h.Size {
				return io.ErrUnexpectedEOF
			}
			return e
		}); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	if e = tarTail(limited); e != nil {
		return e
	}
	if limited.N == 0 || consumed != size {
		return fail("归档长度不符或展开超过 8 TiB")
	}
	t.result.StreamBytes = maxTarExpanded + 1 - limited.N
	t.c.progress.phase("核验归档", "", 0)
	t.result.SHA = hex.EncodeToString(sum.Sum(nil))
	if sha != "" && sha != t.result.SHA {
		return fail("归档 SHA-256 不符")
	}
	if check != nil {
		if e = check(); e != nil {
			return e
		}
	}
	if e = start(); e != nil {
		return e
	}
	if e = flush(); e != nil {
		return e
	}
	if !t.result.Dry {
		return t.bindRoot(true)
	}
	return nil
}

func tarTail(r io.Reader) error {
	var buf [32 << 10]byte
	total := 0
	for {
		n, e := r.Read(buf[:])
		total += n
		if total > maxTarTail || !allZero(buf[:n]) {
			return fail("tar 结束标记后有额外数据或过多填充")
		}
		if e == io.EOF {
			return nil
		}
		if e != nil {
			return e
		}
	}
}
func allZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

func (v *tarSmall) put(c *Client, resume bool) error {
	size := int64(len(v.data))
	sha := dsHash(v.data)
	if resume {
		i, e := c.stat(v.key)
		if e == nil {
			if i.Archive || i.Mtime != v.mtime || !verified(i, sha, size) {
				return fail("目标内容或修改时间不符 %q", v.key)
			}
			// Re-read the body as well: metadata alone can survive an external copy.
			sum := sha256.New()
			if size > 0 {
				if e = c.readObject(v.key, i, sum); e != nil {
					return e
				}
			}
			if sha != hex.EncodeToString(sum.Sum(nil)) {
				return fail("目标内容不符 %q", v.key)
			}
			v.reused = true
			return nil
		}
		if !isCode(e, "not_found") {
			return e
		}
	}
	_, e := c.send(Request{Op: "put", Path: v.key, Mtime: v.mtime, MD5: md5String(v.data), SHA: sha}, bytes.NewReader(v.data), size)
	if e != nil {
		return e
	}
	i, e := c.stat(v.key)
	if e != nil {
		return e
	}
	if i.Mtime != v.mtime || !verified(i, sha, size) {
		return fail("解包后对象核验失败 %q", v.key)
	}
	return nil
}

func (t *tarTask) extractLocal(name string, dir bool, size int64, tm time.Time, r io.Reader) error {
	if dir {
		d, e := openUnderMode(t.dst.root, name, true)
		if e != nil {
			return e
		}
		return d.Close()
	}
	d, leaf, e := t.dst.parent(name, true)
	if e != nil {
		return e
	}
	defer d.Close()
	if t.resume {
		st, err := d.Lstat(leaf)
		if err == nil {
			if !st.Mode().IsRegular() || st.Size() != size {
				return fail("目标类型或长度已变化")
			}
			if runtime.GOOS == "windows" {
				tm = tm.Truncate(100 * time.Nanosecond)
			}
			if !tm.IsZero() && !st.ModTime().Equal(tm) {
				return fail("目标修改时间已变化")
			}
			sum := sha256.New()
			n, err := io.Copy(sum, r)
			if err != nil {
				return err
			}
			if n != size {
				return io.ErrUnexpectedEOF
			}
			ok, err := restoreExisting(d, leaf, restoreMember{Size: size, SHA: hex.EncodeToString(sum.Sum(nil))}, false)
			if err != nil {
				return err
			}
			if !ok {
				return fail("核验时目标已消失")
			}
			t.result.Reused++
			t.c.tarMeter.reuse(size)
			return nil
		}
		if !os.IsNotExist(err) {
			return err
		}
	}
	return t.c.publishStreamMember(d, path.Base(name), restoreMember{Size: size, Mode: 0600, ModTime: tm}, r, false, false)
}
