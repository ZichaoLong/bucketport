package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

type datasetSummary map[string]any

func (c *Client) datasetCommand(a []string, o options) (any, error) {
	if len(a) == 0 {
		return nil, fail("use help bundle")
	}
	switch a[0] {
	case "export", "import":
		if len(a) != 3 {
			return nil, fail("用法见 help bundle %s", a[0])
		}
		if a[0] == "export" {
			return c.exportVolumes(a[1], a[2], o)
		}
		return c.importVolumes(a[1], a[2], o)
	case "create", "append", "replace", "repack":
		if e := need(a, 3, "bundle "+a[0]+" SOURCE DEST"); e != nil {
			return nil, e
		}
		if o.b == nil {
			o.b = map[string]bool{}
		}
		if o.v == nil {
			o.v = map[string]string{}
		}
		if !o.b["abort"] {
			mode := a[0]
			root, e := c.path(a[2])
			if e != nil {
				return nil, e
			}
			if _, e = c.s.Call(Request{Op: "allow-write", Path: root}); e != nil {
				return nil, e
			}
			_, e = latestPublication(c, root)
			exists := e == nil
			if e != nil && !isCode(e, "not_found") {
				return nil, e
			}
			if exists && mode == "create" && interactive(o) {
				choice, e := c.ask("已有 bundle。追加新路径 [a]  完整替换，旧文件将不再可见 [r]  取消 [回车] ")
				if e != nil {
					return nil, e
				}
				switch choice {
				case "a":
					mode = "append"
				case "r":
					mode = "replace"
				default:
					return nil, fail("已取消")
				}
			}
			if exists && (mode == "create" || mode == "repack") {
				return nil, fault("exists", "已有 bundle。追加请用 bundle append，完整替换请用 bundle replace")
			}
			if !exists && (mode == "append" || mode == "replace") {
				return nil, fault("not_found", "目标需要已有 bundle，首批请用 bundle create")
			}
			if !exists {
				if _, e := c.stat(root); e == nil {
					return nil, fail("目标文件已存在")
				} else if !isCode(e, "not_found") {
					return nil, e
				}
				pg, e := c.readPage(root, "", 3)
				if e != nil {
					return nil, e
				}
				if pg.MarkerObject || pg.Next != "" {
					return nil, fail("目标目录已存在")
				}
				for _, x := range pg.Entries {
					if !x.Dir || x.Key != datasetObjects {
						return nil, fail("目标目录已存在")
					}
				}
			}
			o.v["build-kind"] = mode
			o.b["append"] = mode == "append"
			o.b["overwrite"] = mode == "replace"
		}
		return c.buildDataset(a[1], a[2], o, a[0] == "repack")
	case "retire":
		if len(a) != 2 {
			return nil, fail("use bundle retire ROOT --generation ID")
		}
		return c.retireBundle(a[1], o)
	case "info", "verify", "index", "reindex":
		if e := need(a, 2, "bundle "+a[0]+" ROOT"); e != nil {
			return nil, e
		}
		p, e := c.path(a[1])
		if e != nil {
			return nil, e
		}
		d, e := openDataset(c, p, nil, newPageCache(32<<20))
		if e != nil {
			return nil, e
		}
		if a[0] == "index" {
			return d.exportIndex(o)
		}
		if a[0] == "reindex" {
			return d.reindex(o.b["dry-run"])
		}
		if a[0] == "verify" {
			c.jobs = min(4, max(1, c.jobs))
			return d.verify(o.b["checksum-data"])
		}
		summary := datasetReport(p, d.m)
		if m, err := c.matchMount(p, ""); err == nil {
			summary["mount_path"] = filepath.Join(m.Dir, filepath.FromSlash(strings.TrimPrefix(p, m.Root)))
		}
		return datasetSummary(summary), nil
	case "samples", "save-order":
		if a[0] == "samples" && len(a) == 2 {
			return c.datasetSamples(a[1], "", o)
		}
		if a[0] == "save-order" && len(a) == 3 {
			return c.datasetSamples(a[1], a[2], o)
		}
		return nil, fail("use bundle samples ROOT or bundle save-order ROOT DEST")
	case "prefetch":
		if len(a) < 2 {
			return nil, fail("use prefetch ROOT PATH...")
		}
		root, e := c.path(a[1])
		if e != nil {
			return nil, e
		}
		m, e := c.matchMount(root, "")
		if e != nil {
			return nil, e
		}
		paths := append(append([]string{}, a[2:]...), o.paths...)
		if file, ok := o.v["files-from"]; ok {
			input, err := os.Open(file)
			if err != nil {
				return nil, err
			}
			defer input.Close()
			scanner := bufio.NewScanner(input)
			for scanner.Scan() {
				name := scanner.Text()
				if !safeRelative(strings.TrimSuffix(name, "/")) {
					return nil, fail("expected one relative file path per line")
				}
				paths = append(paths, name)
				if len(paths) > 4096 {
					return nil, fail("prefetch accepts up to 4096 paths")
				}
			}
			if err := scanner.Err(); err != nil {
				return nil, err
			}
			if len(paths) == 0 {
				return nil, fail("empty prefetch file list")
			}
		}
		if spec, ok := o.v["range"]; ok {
			a, b, found := strings.Cut(spec, ",")
			off, e1 := strconv.ParseInt(a, 10, 64)
			n, e2 := strconv.ParseInt(b, 10, 64)
			if !found || e1 != nil || e2 != nil || n <= 0 || off < 0 || len(paths) != 1 || !safeRelative(paths[0]) {
				return nil, fail("use prefetch ROOT FILE --range OFFSET,LENGTH")
			}
			return sendHintAt(m.Socket, dsHint{Root: root, Wait: o.b["wait"], Ranges: []dsHintRange{{Path: paths[0], Offset: off, Length: n}}})
		}
		return requestAt(m.Socket, root, paths, o.b["wait"])
	}
	return nil, fail("unknown bundle action %q", a[0])
}
func (d *dsRead) verify(data bool) (any, error) {
	prog := d.client.progress
	prog.phase("核验索引", "项", d.m.Files+d.m.Dirs)
	cached, err := d.cachedMap()
	if err != nil {
		return nil, err
	}
	exportHash := sha256.New()
	exportEncoder := json.NewEncoder(exportHash)
	objects := map[string]dsObject{}
	var count, dirs, size int64
	totals := folderTotals{}
	hash := sha256.New()
	enc := json.NewEncoder(hash)
	lastKey := ""
	e := d.walk("", "", func(f dsFile) error {
		prog.advance(1)
		if d.m.Format == portableFormat {
			key := dsKey(f.Path)
			if key <= lastKey {
				return fail("overlapping or unordered index pages")
			}
			lastKey = key
			if parent := path.Dir(f.Path); parent != "." {
				if _, ok := totals[parent]; !ok {
					return fail("missing parent directory %q", parent)
				}
			}
		}
		if e := totals.addFile(f); e != nil {
			return e
		}
		if e := enc.Encode([]any{f.Path, f.Dir, f.Bytes, f.Hash}); e != nil {
			return e
		}
		if f.Dir {
			dirs++
		} else {
			count++
			if cached != nil {
				if err := exportRow(exportEncoder, f, uint64(count)); err != nil {
					return err
				}
			}
			size += f.Bytes
		}
		for _, x := range f.Extents {
			if prev, ok := objects[x.Object.Owner+x.Object.Hash]; ok && prev != x.Object {
				return fail("inconsistent shard identity")
			}
			objects[x.Object.Owner+x.Object.Hash] = x.Object
		}
		return nil
	})
	if e != nil {
		return nil, e
	}
	if d.m.Format != portableFormat && hex.EncodeToString(hash.Sum(nil)) != d.m.Version {
		return nil, fail("logical data version differs from member index")
	}
	if count != d.m.Files || dirs != d.m.Dirs || size != d.m.Bytes {
		return nil, fail("inventory count differs from descriptor")
	}
	if cached != nil {
		actual := sha256.New()
		if e = d.streamMap(cached, actual); e != nil {
			return nil, e
		}
		if !bytes.Equal(exportHash.Sum(nil), actual.Sum(nil)) {
			return nil, fail("cached file map differs from index")
		}
	}
	prog.phase("核验目录统计", "", 0)
	if e = d.checkTotals(totals); e != nil {
		return nil, e
	}
	prog.phase("核验采样清单", "条", int64(d.m.Samples))
	if e = readSamplePages(d.client, d.m.storage(d.root), d.m.SamplePages, d.m.Samples, func(dsSample) error { prog.advance(1); return nil }); e != nil {
		return nil, e
	}
	queue := make(chan dsObject, len(objects))
	var bytes int64
	for _, obj := range objects {
		bytes += obj.Bytes
		queue <- obj
	}
	if data {
		prog.phase("回读校验分片", byteUnit, bytes)
	} else {
		prog.phase("核验分片", "片", int64(len(objects)))
	}
	close(queue)
	var wg sync.WaitGroup
	var once sync.Once
	var first error
	stop := make(chan struct{})
	for range min(max(d.client.jobs, 1), 8) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			worker := *d.client
			worker.progress = nil
			worker.activity = nil
			for obj := range queue {
				select {
				case <-stop:
					return
				default:
				}
				if err := d.verifyShard(&worker, obj, data); err != nil {
					once.Do(func() { first = err; close(stop) })
					return
				}
				if data {
					prog.shard(obj.Bytes, false)
				} else {
					prog.advance(1)
				}
			}
		}()
	}
	wg.Wait()
	if first != nil {
		return nil, first
	}
	return map[string]any{"verified_files": count, "verified_directories": dirs, "verified_bytes": size, "verified_unique_shards": len(objects), "checked_payload_sha256": data, "data_version": d.m.Version}, nil
}
func (d *dsRead) verifyShard(c *Client, o dsObject, data bool) error {
	key := shardKey(d.m.storage(d.root), o)
	a, err := c.s.Call(Request{Op: "stat", Path: key, Expected: &Info{Version: o.Version}})
	if err != nil {
		return err
	}
	if a.Info == nil || !verified(*a.Info, o.Hash, o.Bytes) || o.ETag != "" && (o.ETag != a.Info.ETag || objectVersion(a.Info.Version) != objectVersion(o.Version)) {
		return fail("shard identity differs: %s", key)
	}
	if data {
		h := sha256.New()
		if err := c.readIntervalIdentity(key, *a.Info, 0, o.Bytes, h, nil); err != nil {
			return err
		}
		if hex.EncodeToString(h.Sum(nil)) != o.Hash {
			return fail("shard digest differs: %s", key)
		}
	}
	return nil
}
func (c *Client) findDataset(p string) (*dsRead, string, error) {
	for cur := p; !c.h.space(cur); cur = path.Dir(cur) {
		d, e := openDataset(c, cur, nil, newPageCache(32<<20))
		if e == nil {
			return d, datasetRelative(cur, p), nil
		}
		if !isCode(e, "not_found") && !isCode(e, "path") {
			return nil, "", e
		}
	}
	return nil, "", nil
}
func (d *dsRead) ls(rel, cursor string, limit int) (Page, error) {
	var p Page
	after := ""
	if cursor != "" {
		b, e := base64.RawURLEncoding.DecodeString(cursor)
		if e != nil {
			return p, e
		}
		after = string(b)
		if e = dsCursor(after); e != nil {
			return p, e
		}
	}
	e := d.directory(rel, func(f dsFile) error {
		name := path.Base(f.Path)
		if name <= after {
			return nil
		}
		if len(p.Entries) == limit {
			p.Next = base64.RawURLEncoding.EncodeToString([]byte(p.Entries[limit-1].Key))
			return io.EOF
		}
		p.Entries = append(p.Entries, Info{Key: name, Size: f.Bytes, Dir: f.Dir, SHA: f.Hash, Mtime: f.Mtime})
		return nil
	})
	if errors.Is(e, io.EOF) {
		e = nil
	}
	return p, e
}
