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
	"slices"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

type archiveMember struct {
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	SHA   string `json:"sha256"`
	Mode  int64  `json:"mode"`
	Shard int    `json:"shard"`
}
type shard struct {
	ETag          string `json:"etag"`
	ObjectVersion string `json:"object_version,omitempty"`
	Name          string `json:"name"`
	Size          int64  `json:"bytes"`
	SHA           string `json:"sha256"`
}
type manifest struct {
	Version     int             `json:"version"`
	Generation  string          `json:"generation"`
	Directories []string        `json:"directories"`
	Files       []archiveMember `json:"files"`
	Shards      []shard         `json:"shards"`
}
type archiveState struct {
	Snapshot, Generation string
	Uploads              map[int]string
	Shards               map[int]shard
}

func inventory(root string, target int64) (manifest, map[string]fileMark, error) {
	m := manifest{Version: 1}
	marks := map[string]fileMark{}
	var used int64
	n := 1
	st, e := os.Lstat(root)
	if e != nil {
		return m, marks, e
	}
	if !st.IsDir() {
		return m, marks, fail("archive expects a directory")
	}
	e = filepath.WalkDir(root, func(f string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if f == root {
			return nil
		}
		rel, e := filepath.Rel(root, f)
		if e != nil || !safeRelative(rel) {
			return fail("unsupported archive pathname")
		}
		if d.IsDir() {
			m.Directories = append(m.Directories, rel)
			return nil
		}
		if !d.Type().IsRegular() {
			return fail("unsupported archive entry %s", rel)
		}
		file, e := os.OpenFile(f, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if e != nil {
			return e
		}
		defer file.Close()
		info, e := file.Stat()
		if e != nil {
			return e
		}
		sha, _, size, e := checksum(file)
		if e != nil {
			return e
		}
		if size != info.Size() {
			return fail("source changed")
		}
		if used > 0 && used+size+512 > target {
			n++
			used = 0
		}
		m.Files = append(m.Files, archiveMember{rel, size, sha, int64(info.Mode().Perm() & 0777), n})
		marks[rel] = mark(info)
		used += size + 512
		return nil
	})
	return m, marks, e
}
func writeTar(w io.Writer, root string, items []archiveMember, marks map[string]fileMark) error {
	tw := tar.NewWriter(w)
	for _, m := range items {
		f, e := os.OpenFile(filepath.Join(root, m.Name), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if e != nil {
			return e
		}
		e = func() error {
			defer f.Close()
			i, e := f.Stat()
			if e != nil {
				return e
			}
			if mark(i) != marks[m.Name] {
				return fail("source changed: %s", m.Name)
			}
			if e = tw.WriteHeader(&tar.Header{Name: m.Name, Size: m.Size, Mode: m.Mode, Typeflag: tar.TypeReg, Format: tar.FormatPAX}); e != nil {
				return e
			}
			h := sha256.New()
			if _, e = io.CopyN(io.MultiWriter(tw, h), f, m.Size); e != nil {
				return e
			}
			if hex.EncodeToString(h.Sum(nil)) != m.SHA {
				return fail("source changed: %s", m.Name)
			}
			return nil
		}()
		if e != nil {
			return e
		}
	}
	return tw.Close()
}
func (c *Client) streamUpload(p, id string, r io.Reader, estimate int64) (shard, error) {
	result := shard{}
	existing, e := c.s.Call(Request{Op: "parts", Path: p, ID: id})
	if e != nil {
		return result, e
	}
	have := map[int]Piece{}
	for _, v := range existing.Pieces {
		have[v.Number] = v
	}
	h := sha256.New()
	buf := make([]byte, partSize(estimate))
	var pieces []Piece
	for {
		n, e := io.ReadFull(r, buf)
		if e == io.EOF {
			break
		}
		if e != nil && e != io.ErrUnexpectedEOF {
			return result, e
		}
		data := buf[:n]
		h.Write(data)
		result.Size += int64(n)
		num := len(pieces) + 1
		md := md5String(data)
		v, ok := have[num]
		if !ok || v.Size != int64(n) || !strings.EqualFold(v.ETag, md5Hex(md)) {
			et, e := c.send(Request{Op: "part", Path: p, ID: id, Number: num, MD5: md}, bytes.NewReader(data), int64(n))
			if e != nil {
				return result, e
			}
			v = Piece{num, et, int64(n)}
		}
		pieces = append(pieces, v)
		if e == io.ErrUnexpectedEOF {
			break
		}
	}
	result.SHA = hex.EncodeToString(h.Sum(nil))
	_, e = c.s.Call(Request{Op: "finish", Path: p, ID: id, Pieces: pieces})
	if e != nil {
		return result, e
	}
	obj, e := c.stat(p)
	if e != nil {
		return result, e
	}
	if obj.Size != result.Size {
		return result, fail("archive shard size mismatch")
	}
	result.ETag = obj.ETag
	result.ObjectVersion = obj.Version
	return result, nil
}
func (c *Client) writeBytes(p string, b []byte, ow bool) error {
	sha := hashString(b)
	_, e := c.send(Request{Op: "put", Path: p, SHA: sha, MD5: md5String(b), Overwrite: ow}, bytes.NewReader(b), int64(len(b)))
	if e != nil {
		return e
	}
	s, e := c.stat(p)
	if e != nil {
		return e
	}
	if !verified(s, sha, int64(len(b))) {
		return fail("metadata object verification failed")
	}
	return nil
}
func (c *Client) readObject(p string, obj Info, w io.Writer) error {
	for off := int64(0); off < obj.Size; off += block {
		end := min(off+block, obj.Size) - 1
		var b sliceWriter
		var e error
		for k := 0; k < 3; k++ {
			b.data = b.data[:0]
			e = c.readRange(p, obj, off, end, &b)
			if e == nil || !retryData(e) {
				break
			}
		}
		if e != nil {
			return e
		}
		if _, e = w.Write(b.data); e != nil {
			return e
		}
	}
	return nil
}
func (c *Client) readManifest(p string) (manifest, error) {
	var m manifest
	obj, e := c.stat(p)
	if e != nil {
		return m, e
	}
	if obj.Size > 128<<20 {
		return m, fail("manifest exceeds 128 MiB")
	}
	var b bytes.Buffer
	if e = c.readObject(p, obj, &b); e != nil {
		return m, e
	}
	if obj.SHA != "" && obj.SHA != hashString(b.Bytes()) {
		return m, fail("manifest digest mismatch")
	}
	if e = json.Unmarshal(b.Bytes(), &m); e != nil {
		return m, e
	}
	return m, m.validate()
}
func (m manifest) validate() error {
	if m.Version != 1 || !validDigest(m.Generation, 16) {
		return fail("unsupported archive manifest")
	}
	seen := map[string]bool{}
	for _, d := range m.Directories {
		if !safeRelative(d) || seen[d] {
			return fail("invalid archive directory")
		}
		seen[d] = true
	}
	for j, s := range m.Shards {
		want := fmt.Sprintf(".bucketport-archives/%s/%06d.tar", m.Generation, j+1)
		if s.Name != want || s.Size < 0 || !validDigest(s.SHA, 32) {
			return fail("invalid archive shard")
		}
	}
	for _, f := range m.Files {
		if !safeRelative(f.Name) || seen[f.Name] || f.Shard < 1 || f.Shard > len(m.Shards) || f.Size < 0 || !validDigest(f.SHA, 32) {
			return fail("invalid archive member")
		}
		seen[f.Name] = true
	}
	return nil
}
func (c *Client) archive(local, p string, o options) (any, error) {
	root, e := filepath.Abs(local)
	if e != nil {
		return nil, e
	}
	mib, e := intOpt(o, "shard-mib", 128, 1, 65536)
	if e != nil {
		return nil, e
	}
	journal := c.state("archives", root, p)
	unlock, e := checkpointLock(journal)
	if e != nil {
		return nil, e
	}
	defer unlock()
	cleanup := c.state("archive-cleanup", root, p)
	if present(cleanup) {
		if !o.b["remove-source"] {
			return nil, fail("published archive has pending local cleanup; rerun with --remove-source or use archive-abort to retain remaining local files")
		}
		return c.finishArchiveCleanup(root, p, journal, cleanup)
	}
	m, marks, e := inventory(root, int64(mib)<<20)
	if e != nil {
		return nil, e
	}
	data, e := json.Marshal(m)
	if e != nil {
		return nil, e
	}
	snap := hashString(data)
	state := archiveState{}
	e = readJSON(journal, &state)
	if e == nil && state.Snapshot != snap {
		return nil, fail("archive source or shard grouping changed; use archive-abort with the original paths")
	}
	if errors.Is(e, os.ErrNotExist) {
		state = archiveState{snap, hexID(), map[int]string{}, map[int]shard{}}
		if e = writeJSON(journal, state); e != nil {
			return nil, e
		}
	} else if e != nil {
		return nil, e
	}
	m.Generation = state.Generation
	manifestPath := path.Join(p, "manifest.json")
	old, er := c.readManifest(manifestPath)
	if er == nil && old.Generation != m.Generation && !o.b["overwrite"] {
		return nil, fault("exists", "archive manifest already exists")
	}
	if er != nil && !isCode(er, "not_found") {
		return nil, er
	}
	for start := 0; start < len(m.Files); {
		i := m.Files[start].Shard
		end := start
		var estimate int64
		for end < len(m.Files) && m.Files[end].Shard == i {
			estimate += m.Files[end].Size + 4096
			end++
		}
		rel := fmt.Sprintf(".bucketport-archives/%s/%06d.tar", state.Generation, i)
		key := path.Join(p, rel)
		v, done := state.Shards[i]
		if done {
			remote, er := c.stat(key)
			if er != nil {
				return nil, er
			}
			if remote.Size != v.Size || remote.ETag != v.ETag || remote.Version != v.ObjectVersion {
				return nil, fail("completed shard changed")
			}
		} else {
			if state.Uploads[i] == "" {
				a, er := c.s.Call(Request{Op: "start", Path: key})
				if er != nil {
					return nil, er
				}
				state.Uploads[i] = a.ID
				if e = writeJSON(journal, state); e != nil {
					_, _ = c.s.Call(Request{Op: "abort", Path: key, ID: a.ID})
					return nil, e
				}
			}
			pr, pw := io.Pipe()
			items := m.Files[start:end]
			go func() { pw.CloseWithError(writeTar(pw, root, items, marks)) }()
			v, e = c.streamUpload(key, state.Uploads[i], pr, estimate)
			pr.CloseWithError(e)
			if e != nil {
				if !isCode(e, "not_found") {
					return nil, e
				}
				remote, er := c.stat(key)
				if er != nil {
					return nil, e
				}
				h := sha256.New()
				if er = c.readObject(key, remote, h); er != nil {
					return nil, er
				}
				want := sha256.New()
				if er = writeTar(want, root, items, marks); er != nil {
					return nil, er
				}
				v = shard{Size: remote.Size, SHA: hex.EncodeToString(h.Sum(nil)), ETag: remote.ETag, ObjectVersion: remote.Version}
				if v.SHA != hex.EncodeToString(want.Sum(nil)) {
					return nil, fail("recovered archive shard differs")
				}
			}
			v.Name = rel
			state.Shards[i] = v
			if e = writeJSON(journal, state); e != nil {
				return nil, e
			}
		}
		m.Shards = append(m.Shards, v)
		start = end
	}
	data, e = json.Marshal(m)
	if e != nil {
		return nil, e
	}
	if old.Generation != m.Generation {
		if e = c.writeBytes(manifestPath, data, o.b["overwrite"]); e != nil {
			return nil, e
		}
	}
	if o.b["remove-source"] {
		if e = writeJSON(cleanup, cleanupRecord{m.Generation, hashString(data), marks}); e != nil {
			return nil, e
		}
		return c.finishArchiveCleanup(root, p, journal, cleanup)
	}
	if e = os.Remove(journal); e != nil {
		return nil, e
	}
	clear(c.pages)
	return map[string]any{"manifest": manifestPath, "files": len(m.Files), "shards": len(m.Shards), "generation": m.Generation}, nil
}

type cleanupRecord struct {
	Generation  string
	ManifestSHA string
	Marks       map[string]fileMark
}

func (c *Client) finishArchiveCleanup(root, p, journal, cleanup string) (any, error) {
	var record cleanupRecord
	if e := readJSON(cleanup, &record); e != nil {
		return nil, e
	}
	manifestPath := path.Join(p, "manifest.json")
	m, e := c.readManifest(manifestPath)
	if e != nil {
		return nil, e
	}
	canonical, e := json.Marshal(m)
	if e != nil {
		return nil, e
	}
	if m.Generation != record.Generation || hashString(canonical) != record.ManifestSHA || len(record.Marks) != len(m.Files) {
		return nil, fail("published archive identity changed; retaining sources")
	}
	for _, s := range m.Shards {
		remote, e := c.stat(path.Join(p, s.Name))
		if e != nil {
			return nil, e
		}
		if remote.Size != s.Size || remote.ETag != s.ETag || remote.Version != s.ObjectVersion {
			return nil, fail("published shard changed; retaining sources")
		}
	}
	check := func(f archiveMember) (bool, error) {
		original, ok := record.Marks[f.Name]
		if !ok {
			return false, fail("missing source identity")
		}
		st, e := os.Lstat(filepath.Join(root, f.Name))
		if errors.Is(e, os.ErrNotExist) {
			return false, nil
		}
		if e != nil {
			return false, e
		}
		if !st.Mode().IsRegular() || mark(st) != original {
			return false, fail("source changed; retaining %s", f.Name)
		}
		return true, nil
	}
	for _, f := range m.Files {
		if _, e = check(f); e != nil {
			return nil, e
		}
	}
	for _, f := range m.Files {
		exists, er := check(f)
		if er != nil {
			return nil, er
		}
		if exists {
			if er = os.Remove(filepath.Join(root, f.Name)); er != nil {
				return nil, er
			}
		}
	}
	for _, d := range slices.Backward(m.Directories) {
		removeEmpty(filepath.Join(root, d))
	}
	removeEmpty(root)
	if e = safeRemove(journal); e != nil {
		return nil, e
	}
	if e = safeRemove(cleanup); e != nil {
		return nil, e
	}
	clear(c.pages)
	return map[string]any{"manifest": manifestPath, "files": len(m.Files), "shards": len(m.Shards), "generation": m.Generation, "local_cleanup": "complete"}, nil
}
func (c *Client) abortArchive(local, p string) error {
	root, e := filepath.Abs(local)
	if e != nil {
		return e
	}
	journal := c.state("archives", root, p)
	unlock, e := checkpointLock(journal)
	if e != nil {
		return e
	}
	defer unlock()
	var s archiveState
	if e = readJSON(journal, &s); e != nil {
		return e
	}
	m, e := c.readManifest(path.Join(p, "manifest.json"))
	if e != nil && !isCode(e, "not_found") {
		return e
	}
	if m.Generation == s.Generation {
		if e = safeRemove(c.state("archive-cleanup", root, p)); e != nil {
			return e
		}
		return safeRemove(journal) // abandon only the local receipt
	}
	for num, id := range s.Uploads {
		key := path.Join(p, fmt.Sprintf(".bucketport-archives/%s/%06d.tar", s.Generation, num))
		_, e = c.s.Call(Request{Op: "abort", Path: key, ID: id})
		if e != nil && !isCode(e, "not_found") {
			return e
		}
		v, e := c.stat(key)
		if e == nil {
			if _, e = c.s.Call(Request{Op: "delete", Path: key, Expected: &v}); e != nil {
				return e
			}
		} else if !isCode(e, "not_found") {
			return e
		}
	}
	return os.Remove(journal)
}

type diskQuota struct {
	Hard, Soft, Used, IHard, ISoft, IUsed, Grace, IGrace uint64
	Valid, Pad                                           uint32
}

func availableBytes(dir string) (uint64, bool, error) {
	var s syscall.Statfs_t
	if e := syscall.Statfs(dir, &s); e != nil {
		return 0, false, e
	}
	avail := s.Bavail * uint64(s.Bsize)
	abs, e := filepath.EvalSymlinks(dir)
	if e != nil {
		return 0, false, e
	}
	abs, _ = filepath.Abs(abs)
	mounts, e := os.ReadFile("/proc/self/mountinfo")
	if e != nil {
		return avail, false, nil
	}
	device, best := "", 0
	for _, line := range strings.Split(string(mounts), "\n") {
		left, right, ok := strings.Cut(line, " - ")
		if !ok {
			continue
		}
		a, b := strings.Fields(left), strings.Fields(right)
		if len(a) < 5 || len(b) < 2 {
			continue
		}
		m := strings.ReplaceAll(a[4], `\040`, " ")
		if (abs == m || strings.HasPrefix(abs, strings.TrimSuffix(m, "/")+"/")) && len(m) > best {
			best = len(m)
			device = b[1]
		}
	}
	if !strings.HasPrefix(device, "/") {
		return avail, false, nil
	}
	d, _ := syscall.BytePtrFromString(device)
	var q diskQuota
	_, _, errno := syscall.Syscall6(syscall.SYS_QUOTACTL, 0x80000700, uintptr(unsafe.Pointer(d)), uintptr(os.Getuid()), uintptr(unsafe.Pointer(&q)), 0, 0)
	if errno != 0 {
		return avail, false, nil
	}
	limit := q.Hard
	if q.Soft > 0 && q.Grace > 0 && uint64(time.Now().Unix()) >= q.Grace && (limit == 0 || q.Soft < limit) {
		limit = q.Soft
	}
	if limit != 0 {
		n := limit * 1024
		if n < q.Used {
			n = q.Used
		}
		avail = min(avail, n-q.Used)
	}
	return avail, true, nil
}
func (c *Client) restore(p, local string, o options) (any, error) {
	m, e := c.readManifest(path.Join(p, "manifest.json"))
	if e != nil {
		return nil, e
	}
	selected, e := intOpt(o, "shard", 0, 1, len(m.Shards))
	if e != nil {
		return nil, e
	}
	root, e := filepath.Abs(local)
	if e != nil {
		return nil, e
	}
	f, e := openUnder(root, ".")
	if e != nil {
		return nil, e
	}
	f.Close()
	available, q, e := availableBytes(root)
	if e != nil {
		return nil, e
	}
	var required uint64
	for _, v := range m.Files {
		if selected != 0 && selected != v.Shard {
			continue
		}
		dir, er := openUnder(root, path.Dir(v.Name))
		if er != nil {
			return nil, er
		}
		skip, er := restoreExisting(fdPath(dir, path.Base(v.Name)), v, o.b["overwrite"])
		dir.Close()
		if er != nil {
			return nil, er
		}
		if !skip {
			required += uint64(v.Size)
		}
	}
	if required > available {
		return nil, fail("restore needs %d bytes; %d available (user quota queried: %t)", required, available, q)
	}
	for _, d := range m.Directories {
		f, e := openUnder(root, d)
		if e != nil {
			return nil, e
		}
		f.Close()
	}
	total := 0
	for i, s := range m.Shards {
		if selected != 0 && selected != i+1 {
			continue
		}
		key := path.Join(p, s.Name)
		obj, e := c.stat(key)
		if e != nil {
			return nil, e
		}
		if obj.Size != s.Size {
			return nil, fail("shard length differs")
		}
		expected := map[string]archiveMember{}
		for _, v := range m.Files {
			if v.Shard == i+1 {
				expected[v.Name] = v
			}
		}
		pr, pw := io.Pipe()
		go func() { pw.CloseWithError(c.readObject(key, obj, pw)) }()
		n, er := extractShard(pr, root, s.SHA, expected, o.b["overwrite"])
		pr.CloseWithError(er)
		if er != nil {
			return nil, er
		}
		total += n
	}
	return map[string]any{"files": total, "path": root, "quota_checked": q}, nil
}

// A verified existing file makes an interrupted restore retryable without extra quota.
func restoreExisting(dst string, v archiveMember, ow bool) (bool, error) {
	st, e := os.Lstat(dst)
	if errors.Is(e, os.ErrNotExist) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	if !st.Mode().IsRegular() {
		return false, fail("restore destination is not a regular file")
	}
	if ow {
		return false, nil
	}
	f, e := os.OpenFile(dst, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if e != nil {
		return false, e
	}
	defer f.Close()
	h := sha256.New()
	n, e := io.Copy(h, f)
	if e != nil {
		return false, e
	}
	if n == v.Size && hex.EncodeToString(h.Sum(nil)) == v.SHA {
		return true, nil
	}
	return false, fault("exists", "different restore target exists")
}
func extractShard(r io.Reader, root, sha string, expected map[string]archiveMember, ow bool) (int, error) {
	h := sha256.New()
	data := io.TeeReader(r, h)
	tr := tar.NewReader(data)
	count := 0
	for {
		hdr, e := tr.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return count, e
		}
		v, ok := expected[hdr.Name]
		if !ok || !safeRelative(hdr.Name) || hdr.Typeflag != tar.TypeReg || hdr.Size != v.Size {
			return count, fail("unexpected archive member")
		}
		delete(expected, hdr.Name)
		dir, e := openUnder(root, path.Dir(hdr.Name))
		if e != nil {
			return count, e
		}
		e = func() error {
			defer dir.Close()
			dst := fdPath(dir, path.Base(v.Name))
			skip, e := restoreExisting(dst, v, ow)
			if e != nil {
				return e
			}
			if skip {
				sum := sha256.New()
				n, e := io.Copy(sum, tr)
				if e != nil {
					return e
				}
				if n != v.Size || hex.EncodeToString(sum.Sum(nil)) != v.SHA {
					return fail("archive member checksum differs")
				}
				return nil
			}
			journal := filepath.Join(stateDir(), "downloads", digestID("restore", hexID())+".json")
			tmp, e := os.OpenFile(fdPath(dir, ".bucketport-"+filepath.Base(journal)+".part"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
			if e != nil {
				return e
			}
			defer tmp.Close()
			defer os.Remove(tmp.Name())
			real, e := filepath.EvalSymlinks(tmp.Name())
			if e != nil {
				return e
			}
			st, e := tmp.Stat()
			if e != nil {
				return e
			}
			identity := mark(st)
			if e = writeJSON(journal, downloadState{Partial: real, Device: identity.Device, Inode: identity.Inode}); e != nil {
				return e
			}
			defer os.Remove(journal)
			sum := sha256.New()
			n, e := io.Copy(io.MultiWriter(tmp, sum), tr)
			if e != nil {
				return e
			}
			if n != v.Size || hex.EncodeToString(sum.Sum(nil)) != v.SHA {
				return fail("archive member checksum differs")
			}
			if e = tmp.Chmod(os.FileMode(v.Mode) & 0777); e != nil {
				return e
			}
			if e = tmp.Sync(); e != nil {
				return e
			}
			if e = tmp.Close(); e != nil {
				return e
			}
			return publishFile(tmp.Name(), dst, ow)
		}()
		if e != nil {
			return count, e
		}
		count++
	}
	if _, e := io.Copy(io.Discard, data); e != nil {
		return count, e
	}
	if len(expected) > 0 || hex.EncodeToString(h.Sum(nil)) != sha {
		return count, fail("archive shard checksum or inventory mismatch")
	}
	return count, nil
}
