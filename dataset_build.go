package main

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/zstd"
	bolt "go.etcd.io/bbolt"
)

type buildSpan struct {
	N        int
	At, Size int64
}
type dsInput struct {
	OBS    *Info `json:",omitempty"`
	File   dsFile
	Mark   *fileMark   `json:",omitempty"`
	Staged []buildSpan `json:",omitempty"`
}

// Keep at most three in-flight payloads. Results occupy their deterministic shard
// number regardless of the order OBS finishes the writes.
type shardUpload struct {
	index  int
	object dsObject
	buffer []byte
	err    error
}
type dsPacker struct {
	c        *Client
	root     string
	target   int
	data     []byte
	objects  []dsObject
	done     chan shardUpload
	inflight int
	err      error
}

func (p *dsPacker) receive() []byte {
	r := <-p.done
	p.inflight--
	p.objects[r.index] = r.object
	if r.err != nil && p.err == nil {
		p.err = r.err
	}
	return r.buffer[:0]
}
func (p *dsPacker) flush() error {
	if len(p.data) == 0 {
		return p.err
	}
	if p.done == nil {
		p.done = make(chan shardUpload, 3)
	}
	index := len(p.objects)
	p.objects = append(p.objects, dsObject{})
	buf := p.data
	p.data = nil
	p.inflight++
	go func() { o, e := p.c.dsPutBlob(p.root, "shards", buf); p.done <- shardUpload{index, o, buf, e} }()
	if p.inflight >= cap(p.done) {
		p.data = p.receive()
	} else {
		p.data = make([]byte, 0, p.target)
	}
	return p.err
}
func (p *dsPacker) drain() error {
	for p.inflight > 0 {
		p.receive()
	}
	return p.err
}
func (p *dsPacker) seal() error {
	if e := p.flush(); e != nil {
		return e
	}
	return p.drain()
}
func (p *dsPacker) append(r io.Reader, n int64) ([]buildSpan, string, error) {
	if cap(p.data) == 0 {
		p.data = make([]byte, 0, p.target)
	}
	// Keep an ordinary member in one extent whenever it fits in a shard.
	if n <= int64(p.target) && int64(len(p.data))+n > int64(p.target) {
		if e := p.flush(); e != nil {
			return nil, "", e
		}
	}
	h := sha256.New()
	var out []buildSpan
	for n > 0 {
		if len(p.data) == p.target {
			if e := p.flush(); e != nil {
				return nil, "", e
			}
		}
		pos := len(p.data)
		count := int(min(n, int64(p.target-pos)))
		p.data = p.data[:pos+count]
		if _, e := io.ReadFull(r, p.data[pos:]); e != nil {
			return nil, "", e
		}
		h.Write(p.data[pos:])
		out = append(out, buildSpan{len(p.objects), int64(pos), int64(count)})
		n -= int64(count)
	}
	return out, hex.EncodeToString(h.Sum(nil)), nil
}
func (p *dsPacker) extents(spans []buildSpan) ([]dsExtent, error) {
	var out []dsExtent
	for _, v := range spans {
		if v.N < 0 || v.N >= len(p.objects) {
			return nil, fail("unsealed bundle shard")
		}
		out = append(out, dsExtent{p.objects[v.N], v.At, v.Size})
	}
	return out, nil
}

var dsInputs = []byte("files")
var dsSort = []byte("order")
var dsResults = []byte("results")
var dsRanks = []byte("ranks")

type dsBuild struct {
	progress           *progress
	remote, snapshot   string
	base               *dsRead
	skipped            int64
	simulatedSizes     []int64
	explicit           int64
	roster             []byte
	report             layoutReport
	samples            bool
	c                  *Client
	db                 *bolt.DB
	layout             dsLayout
	tx                 *bolt.Tx
	pending            int
	root               string
	local              *os.Root
	source             *dsRead
	staging            *dsPacker
	packed             dsPacker
	files, dirs, bytes int64
}

func (b *dsBuild) start() error {
	tx, e := b.db.Begin(true)
	if e != nil {
		return e
	}
	b.tx = tx
	for _, key := range [][]byte{dsInputs, dsSort, dsResults, dsRanks, layoutKeys, groupSizes} {
		if _, e = tx.CreateBucketIfNotExists(key); e != nil {
			return e
		}
	}
	return nil
}
func (b *dsBuild) commit() error {
	if b.tx == nil {
		return nil
	}
	tx := b.tx
	b.tx = nil
	b.pending = 0
	return tx.Commit()
}
func (b *dsBuild) insert(in dsInput, implicit bool) error {
	f := &in.File
	if !safeRelative(f.Path) || len(f.Path) > 4096 {
		return fail("invalid bundle source path %q", f.Path)
	}
	if b.tx == nil {
		if e := b.start(); e != nil {
			return e
		}
	}
	key := []byte(dsKey(f.Path))
	files := b.tx.Bucket(dsInputs)
	old := files.Get(key)
	if old != nil {
		var v dsInput
		if e := json.Unmarshal(old, &v); e != nil {
			return e
		}
		if f.Dir && v.File.Dir {
			return nil
		}
		return fail("duplicate or conflicting entry %q", f.Path)
	}
	if !f.Dir {
		if b.staging == nil {
			b.progress.found(f.Bytes)
		}
		b.files++
		b.bytes += f.Bytes
	} else {
		b.dirs++
	}
	data, e := json.Marshal(in)
	if e != nil {
		return e
	}
	if e = files.Put(key, data); e != nil {
		return e
	}
	b.pending++
	if implicit && path.Dir(f.Path) != "." {
		if e = b.insert(dsInput{File: dsFile{Path: path.Dir(f.Path), Dir: true}}, true); e != nil {
			return e
		}
	}
	if b.pending >= 2048 {
		return b.commit()
	}
	return nil
}
func (b *dsBuild) scanDir(src string) error {
	root, e := os.OpenRoot(src)
	if e != nil {
		return e
	}
	b.local = root
	return fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		if d.IsDir() {
			return b.insert(dsInput{File: dsFile{Path: name, Dir: true}}, false)
		}
		st, e := d.Info()
		if e != nil {
			return e
		}
		if !st.Mode().IsRegular() {
			return fail("unsupported source entry %q (%s)", name, st.Mode().Type())
		}
		// fileIdentity on Unix uses stat data. Other platforms may also need the open handle.
		f, e := root.Open(name)
		if e != nil {
			return e
		}
		mark, e := fileIdentity(f, st)
		f.Close()
		if e != nil {
			return e
		}
		mode := uint32(st.Mode().Perm())
		return b.insert(dsInput{File: dsFile{Path: name, Bytes: st.Size(), Mode: &mode, SourceID: digestID(fmt.Sprint(mark))}, Mark: &mark}, false)
	})
}
func (b *dsBuild) scanTar(input io.Reader, compressed, dry bool) error {
	if compressed {
		z, e := zstd.NewReader(input, zstd.WithDecoderConcurrency(1))
		if e != nil {
			return e
		}
		defer z.Close()
		input = z
	}
	tr := tar.NewReader(input)
	for {
		h, e := tr.Next()
		if e == io.EOF {
			return nil
		}
		if e != nil {
			return e
		}
		name := strings.TrimSuffix(strings.TrimPrefix(h.Name, "./"), "/")
		if (name == "" || name == ".") && h.Typeflag == tar.TypeDir {
			continue
		}
		mode := uint32(h.Mode) & 0777
		f := dsInput{File: dsFile{Path: name, Bytes: h.Size, Mode: &mode}}
		switch h.Typeflag {
		case tar.TypeDir:
			f.File.Dir = true
			f.File.Bytes = 0
		case tar.TypeReg, tar.TypeRegA:
			if !dry {
				f.Staged, f.File.Hash, e = b.staging.append(tr, h.Size)
				if e != nil {
					return e
				}
			}
		default:
			return fail("unsupported tar entry %q type %d", name, h.Typeflag)
		}
		if e = b.insert(f, true); e != nil {
			return e
		}
	}
}
func (b *dsBuild) localMember(in dsInput, accept func(io.Reader) error) error {
	f, e := b.local.Open(in.File.Path)
	if e != nil {
		return e
	}
	defer f.Close()
	check := func() error {
		st, e := f.Stat()
		if e != nil {
			return e
		}
		m, e := fileIdentity(f, st)
		if e != nil {
			return e
		}
		if !st.Mode().IsRegular() || m != *in.Mark {
			return fail("source changed: %s", in.File.Path)
		}
		return nil
	}
	if e = check(); e != nil {
		return e
	}
	if e = accept(f); e != nil {
		return e
	}
	return check()
}

// The sort lives on metadata scratch. Only a bounded batch is held across transactions.
func scanBolt(db *bolt.DB, bucket []byte, fn func(k, v []byte) error) error {
	var after []byte
	for {
		type pair struct{ k, v []byte }
		var batch []pair
		e := db.View(func(tx *bolt.Tx) error {
			c := tx.Bucket(bucket).Cursor()
			var k, v []byte
			if after == nil {
				k, v = c.First()
			} else {
				k, v = c.Seek(after)
				if bytes.Equal(after, k) {
					k, v = c.Next()
				}
			}
			for ; k != nil && len(batch) < 256; k, v = c.Next() {
				batch = append(batch, pair{bytes.Clone(k), bytes.Clone(v)})
			}
			return nil
		})
		if e != nil {
			return e
		}
		if len(batch) == 0 {
			return nil
		}
		for _, p := range batch {
			if e = fn(p.k, p.v); e != nil {
				return e
			}
		}
		after = batch[len(batch)-1].k
	}
}
func (b *dsBuild) input(k []byte, in *dsInput) error {
	return b.db.View(func(tx *bolt.Tx) error { return json.Unmarshal(tx.Bucket(dsInputs).Get(k), in) })
}
func (b *dsBuild) makeData() error {
	label := "生成分片"
	if b.c.immutableDataset != "" {
		label = "比对已有分片"
	}
	b.progress.phase(label, byteUnit, b.bytes)
	var pending []struct{ key, val []byte }
	write := func() error {
		if len(pending) == 0 {
			return nil
		}
		e := b.db.Update(func(tx *bolt.Tx) error {
			bucket := tx.Bucket(dsResults)
			for _, v := range pending {
				if e := bucket.Put(v.key, v.val); e != nil {
					return e
				}
			}
			return nil
		})
		pending = pending[:0]
		return e
	}
	last := ""
	e := b.orderedInputs(func(item buildItem) error {
		seq, key, in := item.seq, item.key, item.in
		var e error
		group, _, _ := bytes.Cut(seq, []byte{0})
		if string(group) != last {
			last = string(group)
			g, err := b.groupInfo(group)
			if err != nil {
				return err
			}
			if g.Size <= int64(b.packed.target) && int64(len(b.packed.data))+g.Size > int64(b.packed.target) {
				if err = b.packed.flush(); err != nil {
					return err
				}
			}
		}
		var spans []buildSpan
		var h string
		accept := func(r io.Reader) error { var err error; spans, h, err = b.packed.append(r, in.File.Bytes); return err }
		if b.local != nil {
			e = b.localMember(in, accept)
		} else if b.remote != "" {
			if item.data != nil {
				e = accept(bytes.NewReader(item.data))
			} else {
				e = accept(&objectReader{c: b.c, name: path.Join(b.remote, in.File.Path), info: *in.OBS})
			}
		} else {
			f := in.File
			if b.staging != nil {
				f.Extents, e = b.staging.extents(in.Staged)
				if e != nil {
					return e
				}
			}
			reader := &dsMemberReader{d: b.source, f: f}
			e = accept(reader)
			if e == nil && h != f.Hash {
				e = fail("source digest mismatch: %s", f.Path)
			}
		}
		if e != nil {
			return e
		}
		v, e := json.Marshal(struct {
			Spans []buildSpan
			Hash  string
		}{spans, h})
		if e != nil {
			return e
		}
		pending = append(pending, struct{ key, val []byte }{key, v})
		if len(pending) >= 256 {
			return write()
		}
		return nil
	})
	if e != nil {
		return e
	}
	if e = write(); e != nil {
		return e
	}
	return b.packed.seal()
}

type dsMemberReader struct {
	d      *dsRead
	f      dsFile
	offset int64
}

func (r *dsMemberReader) Read(p []byte) (int, error) {
	if r.offset >= r.f.Bytes {
		return 0, io.EOF
	}
	n, e := r.d.readAt(r.f, p, r.offset)
	r.offset += int64(n)
	return n, e
}

func (b *dsBuild) makeIndex(shardMiB int) (dsManifest, error) {
	m := dsManifest{Format: datasetFormat, Files: b.files, Dirs: b.dirs, Bytes: b.bytes, Shards: len(b.packed.objects), ShardMiB: shardMiB}
	h := sha256.New()
	signature := json.NewEncoder(h)
	stats := folderTotals{}
	var num uint64
	tree := pageBuilder{client: b.c, root: b.root}
	if b.base != nil {
		old := b.base.m
		m.Format = appendFormat
		m.Parents = append(append([]string{}, old.Parents...), old.Generation)
		m.Files += old.Files
		m.Bytes += old.Bytes
		m.Dirs += old.Dirs
		m.Shards += old.Shards
	}
	b.progress.phase("构建索引", "项", m.Files+m.Dirs)
	e := b.merged(func(f dsFile) error {
		b.progress.advance(1)
		if e := f.validate(); e != nil {
			return e
		}
		if e := signature.Encode([]any{f.Path, f.Dir, f.Bytes, f.Hash}); e != nil {
			return e
		}
		if !f.Dir {
			num++
			f.Number = num
			f.Sample = ""
		}
		if e := stats.addFile(f); e != nil {
			return e
		}
		return tree.add(f)
	})
	if e != nil {
		return m, e
	}
	m.Root, e = tree.finish()
	if e != nil {
		return m, e
	}
	b.progress.phase("保存目录统计", "", 0)
	m.Statistics, e = stats.store(b.c, b.root)
	if e != nil {
		return m, e
	}
	m.Version = hex.EncodeToString(h.Sum(nil))
	if b.samples {
		e = b.makeSamples(&m)
	}
	return m, e
}
func (c *Client) buildDataset(src, dest string, o options, repack bool) (any, error) {
	if o.v["preview-index"] != "" && !o.b["dry-run"] {
		return nil, fail("--preview-index requires --dry-run")
	}
	if o.v["layout"] != "" && o.v["order"] != "" {
		return nil, fail("choose --order or --layout")
	}
	if o.b["append"] && (repack || o.b["overwrite"] || o.b["remove-source"] || o.b["samples"] || o.v["order"] != "" || o.v["preview-index"] != "") {
		return nil, fail("bundle append 只接受目录批次，不能与覆盖、删除源、采样或预览索引一起使用")
	}
	if o.b["samples"] && o.v["layout"] == "" {
		return nil, fail("--samples requires --layout")
	}
	root, e := c.path(dest)
	if e != nil {
		return nil, e
	}
	if hiddenDatasetPath(root) || c.h.space(root) || strings.Contains(root, "/"+datasetObjects+"/") {
		return nil, fail("choose a new bundle directory")
	}
	if _, e = c.s.Call(Request{Op: "allow-write", Path: root}); e != nil {
		return nil, e
	}
	if parent, _, err := c.findDataset(path.Dir(root)); err != nil {
		return nil, err
	} else if parent != nil {
		return nil, bundleReadOnly(parent.root)
	}
	if o.b["remove-source"] {
		st, err := os.Lstat(src)
		if repack || strings.HasPrefix(src, "obs:") || err != nil || !st.IsDir() {
			return nil, fail("--remove-source 仅适用于本地普通目录")
		}
	}
	if repack {
		src, e = c.path(src)
		if e != nil {
			return nil, e
		}
	} else if strings.HasPrefix(src, "obs:") {
		absolute, err := c.path(strings.TrimPrefix(src, "obs:"))
		if err != nil {
			return nil, err
		}
		if !o.b["abort"] {
			if absolute == "/" || absolute == "/home" || within(absolute, root) || within(root, absolute) || hiddenDatasetPath(absolute) || within(absolute, path.Join(c.h.Home, packSpace)) {
				return nil, fail("请选择互不重叠的普通目录和目标")
			}
			if d, _, err := c.findDataset(absolute); err != nil {
				return nil, err
			} else if d != nil {
				return nil, fail("已有 bundle 请用 bundle repack")
			}
		}
		src = "obs:" + absolute
	}
	var base *dsRead
	if o.b["append"] {
		base, e = openDataset(c, root, nil, newPageCache(32<<20))
		if isCode(e, "not_found") {
			return nil, fail("bundle append 需要已有 bundle，首批请直接 bundle create")
		}
		if e != nil {
			return nil, e
		}
		if base.m.Generation == "" || base.m.Samples != 0 || len(base.m.SamplePages) > 0 {
			return nil, fail("旧格式或带采样清单的 bundle 请先用 bundle repack 制作独立的无采样版本")
		}
	}
	var j buildJournal
	var finish func(bool) error
	if !o.b["dry-run"] {
		journalSource := src
		if repack {
			journalSource = "obs:" + src
		}
		j, finish, e = c.beginBuild(root, journalSource, o)
		defer finish(false)
		if e != nil {
			return nil, e
		}
		published, err := readPublication(c, root, j.Revision)
		if err != nil && !isCode(err, "not_found") {
			return nil, err
		}
		if o.b["abort"] {
			if err == nil && published.Generation == j.ID {
				if o.v["discard-id"] == j.ID {
					return map[string]bool{"published": true}, finish(true)
				}
				return nil, fail("该版本已经发布，保留其数据")
			}
			if _, err = c.removePrivateTree((dsManifest{Generation: j.ID}).storage(root)); err != nil {
				return nil, err
			}
			space, done, err := c.dsWork(src, root, o)
			if err == nil {
				defer done(false)
				if _, err = c.removePrivateTree(space); err != nil {
					return nil, err
				}
				if err = done(true); err != nil {
					return nil, err
				}
			} else if !isCode(err, "not_found") {
				return nil, err
			}
			return map[string]bool{"aborted": true}, finish(true)
		}
		if err == nil {
			if published.Generation != j.ID {
				return nil, fault("conflict", "已有其他用户发布了此版本，保留本地源。请用 bundle abort 清理未发布的构建。")
			}
			if base != nil {
				if published.id() != base.m.id() {
					return nil, fault("conflict", "原追加已经发布，当前版又有变化，请用 pending 核对")
				}
				// The original acknowledgement was lost. Rescan against the committed
				// version. Never report success for a fresh batch at the same local path.
				if e = finish(true); e != nil {
					return nil, e
				}
				return c.buildDataset(src, dest, o, repack)
			}
			if e = finish(true); e != nil {
				return nil, e
			}
			if o.b["overwrite"] {
				return c.buildDataset(src, dest, o, repack)
			}
			return nil, fault("exists", "上次构建已发布，本次没有覆盖。请核对 bundle info 后使用新路径或 bundle replace")
		}
	}
	if base != nil && !o.b["dry-run"] && base.m.Revision+1 != j.Revision {
		return nil, fault("conflict", "待追加的版本发生变化，请检查 pending")
	}
	storage := (dsManifest{Generation: j.ID}).storage(root)
	layout, e := readLayout(o.v["layout"])
	if e != nil {
		return nil, e
	}
	defaultShard := 128
	if base != nil {
		defaultShard = base.m.ShardMiB
	}
	shardMiB, e := intOpt(o, "shard-mib", defaultShard, 1, 512)
	if e != nil {
		return nil, e
	}
	scratch, e := c.datasetTemp("bucketport-index-")
	if e != nil {
		return nil, e
	}
	defer os.RemoveAll(scratch)
	db, e := bolt.Open(filepath.Join(scratch, "catalog.db"), 0600, &bolt.Options{NoSync: true, FreelistType: bolt.FreelistMapType})
	if e != nil {
		return nil, e
	}
	defer db.Close()
	b := dsBuild{progress: c.progress, base: base, samples: o.b["samples"], c: c, db: db, layout: layout, root: storage, packed: dsPacker{c: c, root: storage, target: shardMiB << 20}}
	defer func() {
		b.packed.drain()
		if b.staging != nil {
			b.staging.drain()
		}
		if b.tx != nil {
			b.tx.Rollback()
		}
		if b.local != nil {
			b.local.Close()
		}
	}()
	if e = b.start(); e != nil {
		return nil, e
	}
	var expected string
	if file := o.v["order"]; file != "" {
		c.progress.phase("读取采样清单", "条", 0)
		expected, e = loadDatasetOrder(c, file, func(i int, s dsSample) error {
			c.progress.advance(1)
			if b.tx == nil {
				if e := b.start(); e != nil {
					return e
				}
			}
			ranks := b.tx.Bucket(dsRanks)
			rank := []byte(fmt.Sprintf("%020d", i))
			set := func(key string) error {
				if ranks.Get([]byte(key)) == nil {
					return ranks.Put([]byte(key), rank)
				}
				return nil
			}
			if e := set("sample:" + s.ID); e != nil {
				return e
			}
			for _, p := range s.Paths {
				if e := set("path:" + p); e != nil {
					return e
				}
			}
			if i%2048 == 0 {
				return b.commit()
			}
			return nil
		})
		if e != nil {
			return nil, e
		}
	}
	dry := o.b["dry-run"]
	var cleanup func() error
	c.progress.phase("扫描源目录", "文件", 0)
	switch {
	case repack:
		source, e := c.path(src)
		if e != nil {
			return nil, e
		}
		if source == root || strings.HasPrefix(root, source+"/") || strings.HasPrefix(source, root+"/") {
			return nil, fail("source and destination overlap")
		}
		b.source, e = openDataset(c, source, newDatasetCache(128<<20), newPageCache(32<<20))
		if e != nil {
			return nil, e
		}
		b.source.reorder = true
		if expected != "" && b.source.m.Version != expected {
			return nil, fail("order belongs to another data version")
		}
		c.progress.phase("扫描原包", "文件", b.source.m.Files)
		e = b.source.walk("", "", func(f dsFile) error { return b.insert(dsInput{File: f}, false) })
		if e != nil {
			return nil, e
		}
	default:
		st, statErr := os.Stat(src)
		if !strings.HasPrefix(src, "obs:") && statErr == nil && st.IsDir() {
			e = b.scanDir(src)
		} else {
			var reader io.ReadCloser
			if strings.HasPrefix(src, "obs:") {
				k, er := c.path(strings.TrimPrefix(src, "obs:"))
				if er != nil {
					return nil, er
				}
				info, er := c.stat(k)
				if isCode(er, "not_found") {
					if er = b.scanRemote(k); er != nil {
						return nil, er
					}
					break
				}
				if er != nil {
					return nil, er
				}
				if pg, err := c.readPage(k, "", 1); err != nil {
					return nil, err
				} else if len(pg.Entries) != 0 || pg.Next != "" {
					return nil, fail("OBS 源路径同时存在普通文件和目录，请先消除歧义")
				}
				if base != nil {
					return nil, fail("bundle append 需要普通目录")
				}
				pr, pw := io.Pipe()
				go func() { pw.CloseWithError(c.readObject(k, info, pw)) }()
				reader = pr
			} else {
				if statErr != nil {
					return nil, statErr
				}
				if base != nil || !st.Mode().IsRegular() {
					return nil, fail("请指定普通目录，非追加模式也支持 tar")
				}
				reader, e = os.Open(src)
				if e != nil {
					return nil, e
				}
			}
			defer reader.Close()
			if !dry {
				space, finish, er := c.dsWork(src, root, o)
				if er != nil {
					return nil, er
				}
				defer finish(false)
				cleanup = func() error {
					if _, er := c.removePrivateTree(space); er != nil {
						return er
					}
					return finish(true)
				}
				c.progress.phase("暂存 tar 分片", byteUnit, 0)
				b.staging = &dsPacker{c: c, root: space, target: shardMiB << 20}
				b.source = &dsRead{reorder: true, root: space, client: c, scope: c.h.Realm, cache: newDatasetCache(256 << 20)}
			}
			if dry {
				c.progress.phase("扫描 tar", "文件", 0)
			}
			e = b.scanTar(reader, strings.HasSuffix(src, ".zst") || strings.HasSuffix(src, ".zstd"), dry)
			if e == nil && !dry {
				e = b.staging.seal()
			}
		}
		if e != nil {
			return nil, e
		}
	}
	if e = b.commit(); e != nil {
		return nil, e
	}
	if o.v["layout"] != "" && o.v["order"] != "" {
		return nil, fail("choose --order or --layout")
	}
	if base != nil {
		if e = b.filterAppend(); e != nil {
			return nil, e
		}
		if b.files == 0 && b.dirs == 0 && !dry {
			if e = b.checkRemote(); e != nil {
				return nil, e
			}
			current, err := latestPublication(c, root)
			if err != nil {
				return nil, err
			}
			if current.id() != base.m.id() {
				return nil, fault("conflict", "追加期间版本已变化")
			}
			if !j.fresh {
				if _, e = c.removePrivateTree(storage); e != nil {
					return nil, e
				}
			}
			v, err := c.completeBuild(root, src, base.m, o, finish)
			if err == nil {
				r := v.(map[string]any)
				r["unchanged"] = true
				r["skipped_files"] = b.skipped
				r["added_bytes"] = int64(0)
				r["added_files"] = int64(0)
				r["added_shards"] = 0
			}
			return v, err
		}
	}
	if e = b.arrange(); e != nil {
		return nil, e
	}
	if dry {
		if file := o.v["preview-index"]; file != "" {
			if e = b.exportPreview(file); e != nil {
				return nil, e
			}
		}
		temp := int64(0)
		stats := db.Stats()
		if !repack && b.local == nil && b.remote == "" {
			temp = b.bytes
		}
		var remoteBytes, previous int64
		if b.remote != "" || repack {
			remoteBytes = b.bytes
		}
		if base != nil {
			previous = base.m.Files
		}
		return map[string]any{"obs_directory": b.remote, "obs_source_payload_bytes": remoteBytes, "append": base != nil, "previous_files": previous, "skipped_files": b.skipped, "layout": b.report, "files": b.files, "directories": b.dirs, "bytes": b.bytes, "output_payload_bytes": b.bytes, "index_scratch_estimate_bytes": stats.TxStats.GetPageAlloc() + int64(b.files+b.dirs)*1024, "temporary_obs_payload_bytes": temp, "shard_mib": shardMiB, "destination": root}, nil
	}
	if j.fresh && j.Revision > 0 && o.b["overwrite"] {
		old, err := latestPublication(c, root)
		if err != nil {
			return nil, err
		}
		if old.Revision+1 != j.Revision {
			return nil, fault("conflict", "发布版本已变更，请重试")
		}
		same, err := b.samePublication(root, old, shardMiB)
		if err != nil {
			return nil, err
		}
		if same {
			if e = b.checkRemote(); e != nil {
				return nil, e
			}
			if expected != "" && expected != old.Version {
				return nil, fail("source contents differ from the sampling order")
			}
			if cleanup != nil {
				if err = cleanup(); err != nil {
					return nil, err
				}
			}
			v, err := c.completeBuild(root, src, old, o, finish)
			if err == nil {
				v.(map[string]any)["unchanged"] = true
			}
			return v, err
		}
	}
	c.progress.phase("检查发布条件", "", 0)
	probe := hexID()
	if e = c.probeCreateOnly(path.Join(storage, datasetObjects, "probes", probe), probe); e != nil {
		return nil, e
	}
	if e = b.makeData(); e != nil {
		return nil, e
	}
	m, e := b.makeIndex(shardMiB)
	if e != nil {
		return nil, e
	}
	if expected != "" && expected != m.Version {
		return nil, fail("source contents differ from the sampling order")
	}
	if e = b.checkRemote(); e != nil {
		return nil, e
	}
	m.Generation = j.ID
	m.Revision = j.Revision
	body, e := json.Marshal(m)
	if e != nil {
		return nil, e
	}
	c.progress.phase("发布 bundle", "", 0)
	if _, e = c.dsPut(publicationKey(root, j.Revision), body); e != nil {
		return nil, e
	}
	if cleanup != nil {
		if e = cleanup(); e != nil {
			return m, e
		}
	}
	v, err := c.completeBuild(root, src, m, o, finish)
	if err == nil && base != nil {
		r := v.(map[string]any)
		r["added_files"] = b.files
		r["added_bytes"] = b.bytes
		r["added_shards"] = len(b.packed.objects)
		r["skipped_files"] = b.skipped
	}
	return v, err
}

// A retry reuses immutable staged chunks. The private locked journal owns its temporary prefix.
func (c *Client) dsWork(src, root string, o options) (string, func(bool) error, error) {
	release, e := c.useCheckpoints()
	if e != nil {
		return "", nil, e
	}
	journal := c.state("dataset-builds", src, root, o.v["shard-mib"])
	unlock, e := checkpointLock(journal)
	if e != nil {
		release()
		return "", nil, e
	}
	var id string
	e = readJSON(journal, &id)
	if errors.Is(e, os.ErrNotExist) {
		if o.b["abort"] {
			unlock()
			release()
			return "", nil, fault("not_found", "no staging journal")
		}
		id = hexID()
		e = writeJSON(journal, id)
	}
	if e != nil || !validDigest(id, 16) {
		unlock()
		release()
		return "", nil, fail("invalid bundle build journal")
	}
	var once bool
	done := func(success bool) error {
		if once {
			return nil
		}
		once = true
		defer unlock()
		defer release()
		if success {
			return os.Remove(journal)
		}
		return nil
	}
	return path.Join(c.h.Home, ".bucketport-work", id), done, nil
}
