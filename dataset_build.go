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
	"regexp"
	"strings"

	"github.com/klauspost/compress/zstd"
	bolt "go.etcd.io/bbolt"
)

type dsRule struct {
	Match  string `json:"match"`
	Group  string `json:"group"`
	Sample string `json:"sample,omitempty"`
	re     *regexp.Regexp
}
type dsLayout struct {
	Rules []dsRule `json:"rules"`
}

func readLayout(file string) (dsLayout, error) {
	var l dsLayout
	if file == "" {
		return l, nil
	}
	b, e := os.ReadFile(file)
	if e != nil {
		return l, e
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if e = dec.Decode(&l); e != nil {
		return l, e
	}
	for i := range l.Rules {
		r := &l.Rules[i]
		if r.Match == "" || r.Group == "" {
			return l, fail("layout rule requires match and group")
		}
		r.re, e = regexp.Compile(r.Match)
		if e != nil {
			return l, e
		}
	}
	return l, nil
}
func (l dsLayout) group(name, defaultSample string) (string, string, error) {
	if defaultSample == "" {
		defaultSample = name
	}
	for _, r := range l.Rules {
		m := r.re.FindStringSubmatchIndex(name)
		if m == nil {
			continue
		}
		g := string(r.re.ExpandString(nil, r.Group, name, m))
		s := defaultSample
		if r.Sample != "" {
			s = string(r.re.ExpandString(nil, r.Sample, name, m))
		}
		if !safeRelative(g) || !safeRelative(s) {
			return "", "", fail("invalid layout expansion for %q", name)
		}
		return g, s, nil
	}
	return name, defaultSample, nil
}

type buildSpan struct {
	N        int
	At, Size int64
}
type dsInput struct {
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
var dsSampleKeys = []byte("sample-ranks")
var dsSamplePaths = []byte("sample-paths")

type dsBuild struct {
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
	for _, key := range [][]byte{dsInputs, dsSort, dsResults, dsRanks, dsSampleKeys, dsSamplePaths} {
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
		group, sample, e := b.layout.group(f.Path, f.Sample)
		if e != nil {
			return e
		}
		f.Sample = sample
		ranks := b.tx.Bucket(dsRanks)
		rank := ranks.Get([]byte("path:" + f.Path))
		if rank == nil {
			rank = ranks.Get([]byte("sample:" + sample))
		}
		if rank != nil {
			group = "0" + string(rank) + "\x00" + group
		} else {
			group = "1" + group
		}
		seq := group + "\x00" + f.Path
		samples := b.tx.Bucket(dsSampleKeys)
		old := samples.Get([]byte(sample))
		if old == nil || bytes.Compare([]byte(seq), old) < 0 {
			if e = samples.Put([]byte(sample), []byte(seq)); e != nil {
				return e
			}
		}
		if e = b.tx.Bucket(dsSamplePaths).Put([]byte(sample+"\x00"+f.Path), []byte{1}); e != nil {
			return e
		}
		if e = b.tx.Bucket(dsSort).Put([]byte(group+"\x00"+f.Path), key); e != nil {
			return e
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
func (b *dsBuild) makeData() error {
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
	e := scanBolt(b.db, dsSort, func(_, key []byte) error {
		var in dsInput
		e := b.db.View(func(tx *bolt.Tx) error { return json.Unmarshal(tx.Bucket(dsInputs).Get(key), &in) })
		if e != nil {
			return e
		}
		var spans []buildSpan
		var h string
		accept := func(r io.Reader) error { var err error; spans, h, err = b.packed.append(r, in.File.Bytes); return err }
		if b.local != nil {
			e = b.localMember(in, accept)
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
	rows := []dsFile{}
	var edges []dsEdge
	pageBytes := 0
	page := func(v dsPage) (dsObject, error) {
		data, e := json.Marshal(v)
		if e != nil {
			return dsObject{}, e
		}
		if len(data) > datasetPageMax {
			return dsObject{}, fail("bundle index record exceeds page capacity")
		}
		return b.c.dsPutBlob(b.root, "pages", data)
	}
	flush := func() error {
		o, e := page(dsPage{Rows: rows})
		if e != nil {
			return e
		}
		first := "\x00"
		if len(rows) > 0 {
			first = dsKey(rows[0].Path)
		}
		edges = append(edges, dsEdge{first, o})
		rows = nil
		pageBytes = 0
		return nil
	}
	e := scanBolt(b.db, dsInputs, func(key, val []byte) error {
		var in dsInput
		if e := json.Unmarshal(val, &in); e != nil {
			return e
		}
		f := in.File
		if !f.Dir {
			var finished struct {
				Spans []buildSpan
				Hash  string
			}
			if e := b.db.View(func(tx *bolt.Tx) error { return json.Unmarshal(tx.Bucket(dsResults).Get(key), &finished) }); e != nil {
				return e
			}
			var e error
			f.Extents, e = b.packed.extents(finished.Spans)
			if e != nil {
				return e
			}
			f.Hash = finished.Hash
		}
		if e := f.validate(); e != nil {
			return e
		}
		if e := signature.Encode([]any{f.Path, f.Dir, f.Bytes, f.Hash}); e != nil {
			return e
		}
		estimate := len(f.Path) + len(f.Sample) + len(f.Extents)*256 + 180
		if len(rows) >= datasetPageRows || len(rows) > 0 && pageBytes+estimate > 1<<20 {
			if e := flush(); e != nil {
				return e
			}
		}
		rows = append(rows, f)
		pageBytes += estimate
		return nil
	})
	if e != nil {
		return m, e
	}
	if len(rows) > 0 || len(edges) == 0 {
		if e := flush(); e != nil {
			return m, e
		}
	}
	for len(edges) > 1 {
		var next []dsEdge
		for start := 0; start < len(edges); start += datasetBranch {
			children := edges[start:min(start+datasetBranch, len(edges))]
			obj, e := page(dsPage{Children: children})
			if e != nil {
				return m, e
			}
			next = append(next, dsEdge{children[0].First, obj})
		}
		edges = next
	}
	m.Root = edges[0].Object
	m.Version = hex.EncodeToString(h.Sum(nil))
	e = b.makeSamples(&m)
	return m, e
}
func (c *Client) buildDataset(src, dest string, o options, repack bool) (any, error) {
	root, e := c.path(dest)
	if e != nil {
		return nil, e
	}
	if hiddenDatasetPath(root) || root == "/" || root == "/public" || root == c.h.Home || strings.Contains(root, "/"+datasetObjects+"/") {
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
		src = "obs:" + absolute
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
				return nil, fail("该版本已经发布，保留其数据")
			}
			if _, err = c.remove((dsManifest{Generation: j.ID}).storage(root), true); err != nil {
				return nil, err
			}
			space, done, err := c.dsWork(src, root, o)
			if err == nil {
				defer done(false)
				if _, err = c.remove(space, true); err != nil {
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
			return c.completeBuild(root, src, published, o, finish)
		}
	}
	storage := (dsManifest{Generation: j.ID}).storage(root)
	layout, e := readLayout(o.v["layout"])
	if e != nil {
		return nil, e
	}
	shardMiB, e := intOpt(o, "shard-mib", 128, 1, 512)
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
	b := dsBuild{c: c, db: db, layout: layout, root: storage, packed: dsPacker{c: c, root: storage, target: shardMiB << 20}}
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
		expected, e = loadDatasetOrder(c, file, func(i int, s dsSample) error {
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
				if er != nil {
					return nil, er
				}
				pr, pw := io.Pipe()
				go func() { pw.CloseWithError(c.readObject(k, info, pw)) }()
				reader = pr
			} else {
				if statErr != nil {
					return nil, statErr
				}
				if !st.Mode().IsRegular() {
					return nil, fail("expected a directory or tar")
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
					if _, er := c.remove(space, true); er != nil {
						return er
					}
					return finish(true)
				}
				b.staging = &dsPacker{c: c, root: space, target: shardMiB << 20}
				b.source = &dsRead{reorder: true, root: space, client: c, scope: c.h.Realm, cache: newDatasetCache(256 << 20)}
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
	if dry {
		temp := int64(0)
		stats := db.Stats()
		if !repack && b.local == nil {
			temp = b.bytes
		}
		return map[string]any{"files": b.files, "directories": b.dirs, "bytes": b.bytes, "output_payload_bytes": b.bytes, "index_scratch_estimate_bytes": stats.TxStats.GetPageAlloc() + int64(b.files+b.dirs)*1024, "temporary_obs_payload_bytes": temp, "shard_mib": shardMiB, "destination": root}, nil
	}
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
	m.Generation = j.ID
	m.Revision = j.Revision
	body, e := json.Marshal(m)
	if e != nil {
		return nil, e
	}
	if _, e = c.dsPut(publicationKey(root, j.Revision), body); e != nil {
		return nil, e
	}
	if cleanup != nil {
		if e = cleanup(); e != nil {
			return m, e
		}
	}
	return c.completeBuild(root, src, m, o, finish)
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
