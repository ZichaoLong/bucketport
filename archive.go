package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/term"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

type archiveMember struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA    string `json:"sha256"`
	Mode   int64  `json:"mode"`
	Shard  int    `json:"shard"`
	Offset int64  `json:"offset"`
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
	Revision             *int64 `json:",omitempty"`
	Publishing           bool   `json:",omitempty"`
	Snapshot, Generation string
	Parent               string
	Uploads              map[int]string
	Shards               map[int]shard
	Offsets              map[int][]int64
}

const archiveVersion = 2

func inventory(root string, target int64) (manifest, map[string]fileMark, error) {
	return scanInventory(root, target, nil)
}
func scanInventory(root string, target int64, progress *progress) (manifest, map[string]fileMark, error) {
	m := manifest{Version: archiveVersion}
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
		rel = filepath.ToSlash(rel)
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
		file, e := openSource(f)
		if e != nil {
			return e
		}
		defer file.Close()
		info, e := file.Stat()
		if e != nil {
			return e
		}
		progress.discover(info.Size())
		act := progress.start(rel, info.Size())
		act.stage("计算本地哈希")
		h := sha256.New()
		size, e := io.Copy(h, observe(file, act, true))
		act.end(false, false)
		sha := hex.EncodeToString(h.Sum(nil))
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
		m.Files = append(m.Files, archiveMember{rel, size, sha, int64(info.Mode().Perm() & 0777), n, 0})
		marks[rel], e = fileIdentity(file, info)
		if e != nil {
			return e
		}
		used += size + 512
		return nil
	})
	progress.scannedAll()
	return m, marks, e
}

type countedWriter struct {
	w io.Writer
	n int64
}

func (w *countedWriter) Write(b []byte) (int, error) {
	n, e := w.w.Write(b)
	w.n += int64(n)
	return n, e
}
func memberHeader(m archiveMember) *tar.Header {
	return &tar.Header{Name: m.Name, Size: m.Size, Mode: m.Mode, Typeflag: tar.TypeReg, Format: tar.FormatPAX}
}

func tarBytes(items []archiveMember) (int64, error) {
	out := &countedWriter{w: io.Discard}
	for _, m := range items {
		if e := tar.NewWriter(out).WriteHeader(memberHeader(m)); e != nil {
			return 0, e
		}
		out.n += (m.Size + 511) / 512 * 512
	}
	return out.n + 1024, nil
}
func writeTar(w io.Writer, root string, items []archiveMember, marks map[string]fileMark) error {
	out := &countedWriter{w: w}
	tw := tar.NewWriter(out)
	for index := range items {
		m := &items[index]
		f, e := openSource(filepath.Join(root, m.Name))
		if e != nil {
			return e
		}
		e = func() error {
			defer f.Close()
			i, e := f.Stat()
			if e != nil {
				return e
			}
			id, e := fileIdentity(f, i)
			if e != nil {
				return e
			}
			if id != marks[m.Name] {
				return fail("source changed: %s", m.Name)
			}
			if e = tw.WriteHeader(memberHeader(*m)); e != nil {
				return e
			}
			m.Offset = out.n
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
		} else {
			c.activity.credited(int64(n))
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
func (c *Client) readObject(p string, obj Info, w io.Writer) error {
	return c.readInterval(p, obj, 0, obj.Size, w)
}
func (c *Client) readInterval(p string, obj Info, from, until int64, w io.Writer) error {
	return c.readIntervalIdentity(p, obj, from, until, w, nil)
}
func (c *Client) readIntervalIdentity(p string, obj Info, from, until int64, w io.Writer, actual *checksumReceipt) error {
	var b sliceWriter
	for off := from; off < until; off += block {
		end := min(off+block, until) - 1
		var e error
		for k := 0; k < 3; k++ {
			b.data = b.data[:0]
			e = c.readIdentifiedRange(p, obj, off, end, &b, actual)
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
	if e = c.archiveJSON(p, obj, 128<<20, &m); e != nil {
		return m, e
	}
	return m, m.validate()
}
func (m manifest) validate() error {
	if m.Version != archiveVersion || !validDigest(m.Generation, 16) {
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
	ends := make([]int64, len(m.Shards))
	for _, f := range m.Files {
		if !safeRelative(f.Name) || seen[f.Name] || f.Shard < 1 || f.Shard > len(m.Shards) || f.Size < 0 || !validDigest(f.SHA, 32) {
			return fail("invalid archive member")
		}
		slot := f.Shard - 1
		if f.Offset < 512 || f.Offset%512 != 0 || f.Offset < ends[slot]+512 || f.Offset > m.Shards[slot].Size-f.Size {
			return fail("invalid archive data range")
		}
		ends[slot] = f.Offset + f.Size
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
	m, marks, e := scanInventory(root, int64(mib)<<20, c.progress)
	if e != nil {
		return nil, e
	}
	data, e := json.Marshal(m)
	if e != nil {
		return nil, e
	}
	snap := hashString(data)
	old, e := c.publication(p)
	if e != nil {
		return nil, e
	}
	var state archiveState
	e = readJSON(journal, &state)
	if errors.Is(e, os.ErrNotExist) {
		if old.Generation != "" && !o.b["overwrite"] {
			return nil, fault("exists", "archive manifest already exists")
		}
		state = archiveState{Snapshot: snap, Generation: hexID(), Parent: old.Generation,
			Uploads: map[int]string{}, Shards: map[int]shard{}, Offsets: map[int][]int64{}}
		if e = writeJSON(journal, state); e != nil {
			return nil, e
		}
	} else if e != nil {
		return nil, e
	} else if state.Snapshot != snap {
		return nil, fail("archive source or shard grouping changed; use archive-abort with the original paths")
	}
	m.Generation = state.Generation
	if state.Revision == nil {
		n := old.revision + 1
		if n > maxRevision {
			return nil, fail("archive revision limit reached")
		}
		state.Revision = &n
		if e = writeJSON(journal, state); e != nil {
			return nil, e
		}
	}
	checkParent := func(old publishedArchive) error {
		if old.Generation == m.Generation {
			return nil
		}
		if old.Generation != state.Parent || old.revision+1 != *state.Revision {
			return fault("conflict", "another generation was published; local sources retained")
		}
		if old.Generation != "" && !o.b["overwrite"] {
			return fault("exists", "archive manifest already exists")
		}
		return nil
	}
	if e = checkParent(old); e != nil {
		return nil, e
	}
	if old.Generation != m.Generation {
		if e = c.requireCreateOnly(p, state.Generation); e != nil {
			return nil, e
		}
	}
	for start := 0; start < len(m.Files); {
		i := m.Files[start].Shard
		end := start
		var logical int64
		for end < len(m.Files) && m.Files[end].Shard == i {
			logical += m.Files[end].Size
			end++
		}
		estimate, err := tarBytes(m.Files[start:end])
		if err != nil {
			return nil, err
		}
		if c.progress != nil {
			c.progress.mu.Lock()
			c.progress.bytes += estimate - logical
			c.progress.mu.Unlock()
		}
		rel := fmt.Sprintf(".bucketport-archives/%s/%06d.tar", state.Generation, i)
		key := path.Join(p, rel)
		v, done := state.Shards[i]
		if done {
			offsets := state.Offsets[i]
			if len(offsets) != end-start {
				return nil, fail("missing archive offsets")
			}
			for j, off := range offsets {
				m.Files[start+j].Offset = off
			}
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
			wrote := make(chan error, 1)
			go func() { err := writeTar(pw, root, items, marks); pw.CloseWithError(err); wrote <- err }()
			c.activity = c.progress.start(rel, estimate)
			v, e = c.streamUpload(key, state.Uploads[i], pr, estimate)
			pr.CloseWithError(e)
			writeErr := <-wrote
			c.activity.end(false, false)
			c.activity = nil
			if e == nil && writeErr != nil {
				return nil, writeErr
			}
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
			for _, f := range items {
				state.Offsets[i] = append(state.Offsets[i], f.Offset)
			}
			state.Shards[i] = v
			if e = writeJSON(journal, state); e != nil {
				return nil, e
			}
		}
		m.Shards = append(m.Shards, v)
		if c.progress != nil {
			c.progress.mu.Lock()
			c.progress.done += int64(end - start)
			if done {
				c.progress.reused += v.Size
			}
			c.progress.mu.Unlock()
		}
		start = end
	}
	data, e = json.Marshal(m)
	if e != nil {
		return nil, e
	}
	if e = m.validate(); e != nil {
		return nil, e
	}
	if len(data) > 128<<20 {
		return nil, fail("manifest exceeds 128 MiB; use smaller independent archives")
	}
	old, e = c.publication(p)
	if e != nil {
		return nil, e
	}
	if e = checkParent(old); e != nil {
		return nil, e
	}
	manifestPath := generationManifest(p, m.Generation)
	if old.Generation == m.Generation {
		manifestPath = old.manifestKey
	} else {
		if e = c.createMetadata(manifestPath, data); e != nil {
			return nil, e
		}
		if old.Generation != "" {
			if e = c.markRetired(p, old.manifest); e != nil {
				return nil, e
			}
		}
		revision := archiveRevision{Version: revisionFormat, Revision: *state.Revision, Generation: m.Generation, Parent: state.Parent, ManifestSHA: hashString(data)}
		record, er := json.Marshal(revision)
		if er != nil {
			return nil, er
		}
		state.Publishing = true
		if e = writeJSON(journal, state); e != nil {
			return nil, e
		}
		if e = c.createMetadata(revisionSlot(p, *state.Revision), record); e != nil {
			return nil, e
		}
	}
	clean := o.b["remove-source"]
	if !clean && !o.b["json"] && term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stderr.Fd())) {
		c.progress.close()
		fmt.Fprint(os.Stderr, "归档已发布，核验后清理本地源文件？ [y/N] ")
		answer, err := bufio.NewReader(os.Stdin).ReadString('\n')
		clean = err == nil && strings.EqualFold(strings.TrimSpace(answer), "y")
	}

	if clean {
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
	published, e := c.currentArchive(p)
	m, manifestPath := published.manifest, published.manifestKey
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
		id, e := pathIdentity(filepath.Join(root, f.Name))
		if errors.Is(e, os.ErrNotExist) {
			return false, nil
		}
		if e != nil {
			return false, e
		}
		if id != original {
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
	cleanup := c.state("archive-cleanup", root, p)
	if present(cleanup) {
		if e = safeRemove(journal); e != nil {
			return e
		}
		return safeRemove(cleanup)
	}
	var s archiveState
	if e = readJSON(journal, &s); e != nil {
		return e
	}
	m, e := c.publication(p)
	if e != nil {
		return e
	}
	if m.Generation == s.Generation {
		return safeRemove(journal)
	}
	if s.Publishing && s.Revision != nil {
		key := revisionSlot(p, *s.Revision)
		i, err := c.stat(key)
		if isCode(err, "not_found") {
			// A delayed PUT might still be in flight. Claim its slot with a
			// cancellation before removing any data that PUT could reference.
			if err = c.requireCreateOnly(p, s.Generation); err != nil {
				return err
			}
			b, _ := json.Marshal(archiveRevision{Version: revisionFormat, Revision: *s.Revision, Cancelled: s.Generation})
			if err = c.createMetadata(key, b); err != nil && !isCode(err, "conflict") {
				return err
			}
			i, err = c.stat(key)
		}
		if err != nil {
			return err
		}
		r, err := c.readRevision(key, *s.Revision, i, nil)
		if err != nil {
			return err
		}
		if r.Generation == s.Generation {
			return safeRemove(journal)
		}
	}
	_, err := c.stat(path.Join(p, ".bucketport-archives", s.Generation, "retired.json"))
	if err == nil {
		return safeRemove(journal)
	}
	if !isCode(err, "not_found") {
		return err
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
	if s.Revision != nil {
		if e = c.removeProbe(path.Join(p, ".bucketport-archives", s.Generation, "create-check"), []byte(s.Generation)); e != nil {
			return e
		}
		key := generationManifest(p, s.Generation)
		i, err := c.stat(key)
		if err == nil {
			if _, err = c.s.Call(Request{Op: "delete", Path: key, Expected: &i}); err != nil {
				return err
			}
		} else if !isCode(err, "not_found") {
			return err
		}
	}
	return os.Remove(journal)
}

// A verified existing file makes an interrupted restore retryable without extra quota.
func restoreExisting(dir *os.Root, dst string, v archiveMember, ow bool) (bool, error) {
	st, e := dir.Lstat(dst)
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
	f, e := openRegularAt(dir, dst, os.O_RDONLY)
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
	return extractMembers(r, root, sha, expected, ow, nil, stateDir())
}
func extractMembers(r io.Reader, root, sha string, expected map[string]archiveMember, ow bool, complete func(), checkpoints string) (int, error) {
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
		e = writeMember(root, v.Name, v, tr, ow, checkpoints)
		if e != nil {
			return count, e
		}
		if complete != nil {
			complete()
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

func writeMember(root, rel string, v archiveMember, r io.Reader, ow bool, checkpoints string) error {
	dir, e := openUnder(root, path.Dir(rel))
	if e != nil {
		return e
	}
	defer dir.Close()
	dst := path.Base(rel)
	if !localComponent(dst) {
		return fail("unsupported local name %q", dst)
	}
	skip, e := restoreExisting(dir, dst, v, ow)
	if e != nil {
		return e
	}
	if skip {
		sum := sha256.New()
		n, e := io.Copy(sum, r)
		if e != nil {
			return e
		}
		if n != v.Size || hex.EncodeToString(sum.Sum(nil)) != v.SHA {
			return fail("archive member checksum differs")
		}
		return nil
	}
	journal := filepath.Join(checkpoints, "downloads", digestID("restore", hexID())+".json")
	tmpName := ".bucketport-" + filepath.Base(journal) + ".part"
	tmp, e := dir.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if e != nil {
		return e
	}
	defer dir.Remove(tmpName)
	defer tmp.Close()
	real := filepath.Join(dir.Name(), tmpName)
	st, e := tmp.Stat()
	if e != nil {
		return e
	}
	identity, e := fileIdentity(tmp, st)
	if e != nil {
		return e
	}
	if e = writeJSON(journal, downloadState{Partial: real, Device: identity.Device, Inode: identity.Inode}); e != nil {
		return e
	}
	defer os.Remove(journal)
	sum := sha256.New()
	n, e := io.Copy(io.MultiWriter(tmp, sum), r)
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
	return publishFile(dir, tmpName, dst, ow)
}
