package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

type datasetSummary map[string]any

func (c *Client) datasetCommand(a []string, o options) (any, error) {
	if len(a) == 0 {
		return nil, fail("use dataset create, show, samples, save-order, repack, prefetch or verify")
	}
	switch a[0] {
	case "create", "repack":
		if e := need(a, 3, "dataset "+a[0]+" SOURCE DEST"); e != nil {
			return nil, e
		}
		return c.buildDataset(a[1], a[2], o, a[0] == "repack")
	case "show", "verify":
		if e := need(a, 2, "dataset "+a[0]+" ROOT"); e != nil {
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
		if a[0] == "verify" {
			return d.verify(o.b["checksum-data"])
		}
		summary := datasetReport(p, d.m)
		if c.target.Profile == "system" && c.target.Host == "" {
			if status, err := mountRequest(p, nil, false); err == nil && visibleDatasetMount(status.Mountpoint) {
				summary["mount_path"] = filepath.Join(status.Mountpoint, filepath.FromSlash(p))
			}
		}
		return datasetSummary(summary), nil
	case "samples", "save-order":
		if a[0] == "samples" && len(a) == 2 {
			return c.datasetSamples(a[1], "", o)
		}
		if a[0] == "save-order" && len(a) == 3 {
			return c.datasetSamples(a[1], a[2], o)
		}
		return nil, fail("use dataset samples ROOT or dataset save-order ROOT DEST")
	case "prefetch":
		if len(a) < 2 {
			return nil, fail("use dataset prefetch ROOT PATH...")
		}
		if c.target.Profile != "system" {
			return nil, fail("prefetch requires the local system mount")
		}
		root, e := c.path(a[1])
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
				if !safeRelative(name) {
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
		return mountRequest(root, paths, o.b["wait"])
	}
	return nil, fail("unknown dataset action %q", a[0])
}
func (d *dsRead) verify(data bool) (any, error) {
	objects := map[string]dsObject{}
	var count, dirs, size int64
	hash := sha256.New()
	enc := json.NewEncoder(hash)
	e := d.walk("", "", func(f dsFile) error {
		if e := enc.Encode([]any{f.Path, f.Dir, f.Bytes, f.Hash}); e != nil {
			return e
		}
		if f.Dir {
			dirs++
		} else {
			count++
			size += f.Bytes
		}
		for _, x := range f.Extents {
			if prev, ok := objects[x.Object.Hash]; ok && prev != x.Object {
				return fail("inconsistent shard identity")
			}
			objects[x.Object.Hash] = x.Object
		}
		return nil
	})
	if e != nil {
		return nil, e
	}
	if hex.EncodeToString(hash.Sum(nil)) != d.m.Version {
		return nil, fail("logical data version differs from member index")
	}
	if count != d.m.Files || dirs != d.m.Dirs || size != d.m.Bytes {
		return nil, fail("inventory count differs from descriptor")
	}
	if e = readSamplePages(d.client, d.root, d.m.SamplePages, d.m.Samples, func(dsSample) error { return nil }); e != nil {
		return nil, e
	}
	for _, o := range objects {
		key := dsBlobPath(d.root, "shards", o.Hash)
		a, e := d.client.s.Call(Request{Op: "stat", Path: key, Expected: &Info{Version: o.Version}})
		if e != nil {
			return nil, e
		}
		if a.Info == nil || !verified(*a.Info, o.Hash, o.Bytes) || o.ETag != a.Info.ETag || objectVersion(a.Info.Version) != objectVersion(o.Version) {
			return nil, fail("shard identity differs: %s", key)
		}
		if data {
			opts := options{v: map[string]string{"etag": o.ETag}}
			if objectVersion(o.Version) != "" {
				opts.v["version-id"] = o.Version
			}
			v, e := d.client.objectChecksum(key, opts)
			if e != nil {
				return nil, e
			}
			if v.SHA != o.Hash {
				return nil, fail("shard digest differs")
			}
		}
	}
	return map[string]any{"verified_files": count, "verified_directories": dirs, "verified_bytes": size, "verified_unique_shards": len(objects), "checked_payload_sha256": data, "data_version": d.m.Version}, nil
}
func (c *Client) findDataset(p string) (*dsRead, string, error) {
	for cur := p; cur != "/" && cur != "/home" && cur != "/public" && cur != c.h.Home; cur = path.Dir(cur) {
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
		p.Entries = append(p.Entries, Info{Key: name, Size: f.Bytes, Dir: f.Dir, SHA: f.Hash})
		return nil
	})
	if errors.Is(e, io.EOF) {
		e = nil
	}
	return p, e
}
func (c *Client) datasetMemberCommand(a []string, o options, p string) (any, bool, error) {
	d, rel, e := c.findDataset(p)
	if e != nil || d == nil {
		return nil, false, e
	}
	f, e := d.lookup(rel)
	if e != nil {
		return nil, true, e
	}
	switch a[0] {
	case "cd":
		if !f.Dir {
			return nil, true, fail("expected a directory")
		}
		c.cwd = p
		return p, true, nil
	case "ls":
		if !f.Dir {
			return Page{Entries: []Info{{Key: path.Base(rel), Size: f.Bytes, SHA: f.Hash}}}, true, nil
		}
		limit, e := intOpt(o, "limit", 500, 1, 1000)
		if e != nil {
			return nil, true, e
		}
		result, e := d.ls(rel, o.v["cursor"], limit)
		return result, true, e
	case "get":
		local := a[2]
		if f.Dir != o.b["recursive"] {
			return nil, true, fail("use get for a file and get -r for a directory")
		}
		write := func(root, name string, f dsFile) error {
			return writeMember(root, name, archiveMember{Size: f.Bytes, SHA: f.Hash, Mode: 0644}, &dsMemberReader{d: d, f: f}, o.b["overwrite"], c.checkpointBase())
		}
		if !f.Dir {
			if st, er := os.Stat(local); er == nil && st.IsDir() {
				local = filepath.Join(local, path.Base(rel))
			}
			e = write(filepath.Dir(local), filepath.Base(local), f)
		} else {
			dst, _, er := resolveLocalRoot(local)
			if er != nil {
				return nil, true, er
			}
			if er = os.MkdirAll(dst, 0700); er != nil {
				return nil, true, er
			}
			e = d.walk("", "", func(v dsFile) error {
				if v.Path == rel || rel != "" && !strings.HasPrefix(v.Path, rel+"/") {
					return nil
				}
				name := datasetRelative(rel, v.Path)
				if v.Dir {
					dir, er := openUnder(dst, name)
					if er == nil {
						er = dir.Close()
					}
					return er
				}
				return write(dst, name, v)
			})
		}
		if !f.Dir {
			return receipt{Path: local, Size: f.Bytes, SHA: f.Hash, Route: "dataset-to-client"}, true, e
		}
		return map[string]string{"path": p, "local": local}, true, e
	}
	return nil, false, nil
}
