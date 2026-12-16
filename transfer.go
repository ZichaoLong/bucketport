package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/term"
)

const block int64 = 8 << 20
const downloadSync = 4 * block

func partSize(size int64) int64 { return max(block, ((size+9999)/10000+block-1)/block*block) }

type Client struct {
	shellScanner     *bufio.Scanner
	shellEditor      *term.Terminal
	fetchContext     context.Context
	fetchVerified    *atomic.Int64
	immutableDataset string
	localDir         string
	bundleRoot       string
	shardView        bool
	tarSource        *dsRead
	tarRelative      string
	delegate         *owner
	checkpoints      string
	s                Session
	h                Hello
	target           entry
	cwd              string
	pages            map[string]cachedPage
	jobs             int
	slots            chan struct{}
	progress         *progress
	activity         *activity
}
type cachedPage struct {
	p       Page
	expires time.Time
}

func client(s Session, target entry) (*Client, error) {
	a, e := s.Call(Request{Op: "hello"})
	if e != nil {
		return nil, e
	}
	if a.Hello == nil || a.Hello.Version != protocol {
		return nil, fail("incompatible control protocol")
	}
	return &Client{s: s, h: *a.Hello, target: target, cwd: a.Hello.Home, pages: map[string]cachedPage{}, jobs: 1}, nil
}
func (c *Client) path(p string) (string, error) { return absolute(c.cwd, p) }
func (c *Client) stat(p string) (Info, error) {
	r, e := c.s.Call(Request{Op: "stat", Path: p})
	if e != nil {
		return Info{}, e
	}
	if r.Info == nil {
		return Info{}, fail("missing object identity")
	}
	return *r.Info, nil
}
func (c *Client) state(kind string, stringsToHash ...string) string {
	return filepath.Join(c.checkpointBase(), kind, digestID(append([]string{c.h.Realm}, stringsToHash...)...)+".json")
}

// A fixed set of locks per operation keeps successful transfers from consuming one inode per file.
func checkpointLock(journal string) (func(), error) {
	return fileLock(lockPath(journal))
}
func lockPath(journal string) string {
	return filepath.Join(filepath.Dir(journal), ".lock-"+filepath.Base(journal)[:2])
}
func checksum(r io.Reader) (sha, md string, n int64, err error) {
	a := sha256.New()
	b := md5.New()
	n, err = io.Copy(io.MultiWriter(a, b), r)
	return hex.EncodeToString(a.Sum(nil)), base64.StdEncoding.EncodeToString(b.Sum(nil)), n, err
}
func md5String(b []byte) string { m := md5.Sum(b); return base64.StdEncoding.EncodeToString(m[:]) }
func md5Hex(s string) string {
	b, _ := base64.StdEncoding.DecodeString(s)
	return hex.EncodeToString(b)
}
func verified(i Info, sha string, size int64) bool { return i.Size == size && i.SHA == sha }
func retryData(e error) bool {
	return isCode(e, "data_transport") || isCode(e, "data_http") || errors.Is(e, io.ErrUnexpectedEOF)
}
func (c *Client) send(r Request, body io.ReaderAt, n int64) (string, error) {
	var last error
	for attempt := 0; attempt < 3; attempt++ {
		// A retry gets an independent cursor even if the HTTP transport
		// is still closing a failed request body.
		et, e := c.sendOnce(r, io.NewSectionReader(body, 0, n), n)
		if e == nil {
			return et, nil
		}
		last = e
		if !retryData(e) {
			break
		}
		time.Sleep(time.Duration(attempt+1) * 150 * time.Millisecond)
	}
	return "", last
}

func (c *Client) sendOnce(r Request, body io.Reader, n int64) (string, error) {
	ctx, release, e := c.permit()
	if e != nil {
		return "", e
	}
	defer release()
	c.activity.stage("等待站点授权")
	a, e := c.s.Call(r)
	if e != nil {
		return "", e
	}
	if a.Ticket == nil {
		return "", fail("missing upload ticket")
	}
	c.activity.stage("上传")
	upload, finish := c.activity.track(io.LimitReader(body, n))
	res, e := doData(ctx, *a.Ticket, "PUT", upload, n, nil)
	if e == nil {
		_, e = io.Copy(io.Discard, res.Body)
		res.Body.Close()
	}
	finish(e == nil)
	if e != nil {
		var f *Fault
		if r.Op == "put" && !r.Overwrite && errors.As(e, &f) && f.Code == "data_http" && (f.Message == "409" || f.Message == "412") {
			// A second writer may have won after the authorization-time HEAD.
			if _, err := c.stat(r.Path); err == nil {
				return "", fault("exists", "destination exists")
			}
		}
		return "", e
	}
	return strings.Trim(res.Header.Get("ETag"), "\""), nil
}

type fileMark struct {
	Size, ModTime, Ctime int64
	Device, Inode        uint64
}

type uploadState struct {
	ID, SHA   string
	Size      int64
	Overwrite bool
}
type receipt struct {
	Path  string `json:"path"`
	Size  int64  `json:"bytes"`
	SHA   string `json:"sha256,omitempty"`
	Route string `json:"route"`
}

func (c *Client) put(local, p string, overwrite, remove bool) (receipt, error) {
	result := receipt{Path: p, Route: "client-to-obs"}
	lp, e := filepath.Abs(local)
	if e != nil {
		return result, e
	}
	f, e := openSource(lp)
	if e != nil {
		return result, e
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil {
		return result, e
	}
	if !st.Mode().IsRegular() {
		return result, fail("expected a regular file")
	}
	original, e := fileIdentity(f, st)
	if e != nil {
		return result, e
	}
	c.activity.stage("计算本地哈希")
	var sha, md string
	var n int64
	if original.Size > 2*block {
		h := sha256.New()
		n, e = io.Copy(h, observeHash(f, c.activity))
		sha = hex.EncodeToString(h.Sum(nil))
	} else {
		sha, md, n, e = checksum(observeHash(f, c.activity))
	}
	if e != nil {
		return result, e
	}
	result.Size = n
	result.SHA = sha
	if n != original.Size {
		return result, fail("source size changed")
	}
	if n <= 2*block {
		_, e = c.send(Request{Op: "put", Path: p, SHA: sha, MD5: md, Overwrite: overwrite}, f, n)
	} else {
		if c.checkpoints == "" {
			release, err := c.useCheckpoints()
			if err != nil {
				return result, err
			}
			defer release()
		}
		e = c.uploadMulti(f, lp, p, sha, n, overwrite, &original)
	}
	if e != nil {
		return result, e
	}
	c.activity.stage("最终核验")
	remote, e := c.stat(p)
	if e != nil {
		return result, e
	}
	if !verified(remote, sha, n) {
		return result, fail("uploaded object verification failed")
	}
	if remove {
		if er := f.Close(); er != nil {
			return result, er
		}
		after, er := pathIdentity(lp)
		if er != nil {
			return result, er
		}
		if after != original {
			return result, fail("source changed; retained")
		}
		if er = os.Remove(lp); er != nil {
			return result, er
		}
	}
	clear(c.pages)
	return result, nil
}
func (c *Client) uploadMulti(f io.ReaderAt, lp, p, sha string, n int64, overwrite bool, original *fileMark) error {
	journal := c.state("uploads", lp, p)
	unlock, e := checkpointLock(journal)
	if e != nil {
		return e
	}
	defer unlock()
	var saved uploadState
	e = readJSON(journal, &saved)
	if e == nil {
		if saved.SHA != sha || saved.Size != n || saved.Overwrite != overwrite {
			return fail("upload checkpoint differs; use abort-put before replacing it")
		}
		if final, er := c.stat(p); er == nil && verified(final, sha, n) {
			_, _ = c.s.Call(Request{Op: "abort", Path: p, ID: saved.ID})
			c.activity.credited(n)
			return os.Remove(journal)
		}
	} else if errors.Is(e, os.ErrNotExist) {
		r, er := c.s.Call(Request{Op: "start", Path: p, SHA: sha, Overwrite: overwrite})
		if er != nil {
			return er
		}
		saved = uploadState{r.ID, sha, n, overwrite}
		if er = writeJSON(journal, saved); er != nil {
			_, _ = c.s.Call(Request{Op: "abort", Path: p, ID: r.ID})
			return er
		}
	} else {
		return e
	}
	existing, e := c.s.Call(Request{Op: "parts", Path: p, ID: saved.ID})
	if e != nil {
		return e
	}
	have := map[int]Piece{}
	for _, part := range existing.Pieces {
		have[part.Number] = part
	}
	step := partSize(n)
	pieces := make([]Piece, (n+step-1)/step)
	sentHash := sha256.New()
	type sourcePart struct {
		data   []byte
		reader io.ReaderAt
		size   int64
		md     string
	}
	prepare := func(j int, s *sourcePart) error {
		start := int64(j) * step
		length := min(step, n-start)
		r := io.NewSectionReader(f, start, length)
		s.size = length
		if length <= block {
			// Each PUT (including retries) reads an immutable snapshot. The HTTP
			// transport may still have the body after returning a transport error.
			s.data = make([]byte, length)
			if _, err := io.ReadFull(r, s.data); err != nil {
				return err
			}
			sentHash.Write(s.data)
			s.reader = bytes.NewReader(s.data)
			return nil
		}
		// Files requiring larger OBS parts still use bounded working memory.
		m := md5.New()
		count, err := io.Copy(io.MultiWriter(m, sentHash), r)
		if err != nil {
			return err
		}
		if count != length {
			return fail("source shortened during upload")
		}
		s.md = base64.StdEncoding.EncodeToString(m.Sum(nil))
		s.reader = r
		return nil
	}
	send := func(worker *Client, j int, s *sourcePart) error {
		number := j + 1
		md := s.md
		if s.data != nil {
			md = md5String(s.data)
		}
		part, found := have[number]
		if !found || part.Size != s.size || !strings.EqualFold(part.ETag, md5Hex(md)) {
			et, err := worker.send(Request{Op: "part", Path: p, ID: saved.ID, Number: number, MD5: md}, s.reader, s.size)
			if err != nil {
				return err
			}
			part = Piece{number, et, s.size}
		} else {
			worker.activity.credited(s.size)
		}
		pieces[j] = part
		return nil
	}
	if e = pump(c, len(pieces), prepare, send, nil); e != nil {
		return e
	}
	if hex.EncodeToString(sentHash.Sum(nil)) != sha {
		return fail("source changed; multipart was not committed")
	}
	if original != nil {
		after, err := pathIdentity(lp)
		if err != nil {
			return err
		}
		if *original != after {
			return fail("source changed; multipart was not committed")
		}
	}
	_, e = c.s.Call(Request{Op: "finish", Path: p, ID: saved.ID, Pieces: pieces, Overwrite: overwrite})
	if e != nil {
		return e
	}
	i, e := c.stat(p)
	if e != nil {
		return e
	}
	if !verified(i, sha, n) {
		return fail("multipart verification failed")
	}
	return os.Remove(journal)
}
func (c *Client) abortPut(local, p string) error {
	lp, e := filepath.Abs(local)
	if e != nil {
		return e
	}
	file := c.state("uploads", lp, p)
	unlock, e := checkpointLock(file)
	if e != nil {
		return e
	}
	defer unlock()
	var u uploadState
	if e = readJSON(file, &u); e != nil {
		return e
	}
	_, e = c.s.Call(Request{Op: "abort", Path: p, ID: u.ID})
	if e != nil && !isCode(e, "not_found") {
		return e
	}
	return os.Remove(file)
}

// Retry a single range in place. A partial response is overwritten before
// the caller can hash, publish or advance past this block.
func (c *Client) readBlockInto(p string, i Info, from int64, dst []byte, actual *checksumReceipt) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		out := sliceWriter(dst)
		err = c.readIdentifiedRange(p, i, from, from+int64(len(dst))-1, &out, actual)
		if err == nil || !retryData(err) {
			return err
		}
	}
	return err
}

func (c *Client) readIdentifiedRange(p string, i Info, from, to int64, w io.Writer, actual *checksumReceipt) error {
	ctx, release, e := c.permit()
	if e != nil {
		return e
	}
	defer release()
	c.activity.stage("等待站点授权")
	a, e := c.s.Call(Request{Op: "get", Path: p, Expected: &i})
	if e != nil {
		return e
	}
	if a.Ticket == nil {
		return fail("missing download ticket")
	}
	c.activity.stage("下载")
	headers := map[string]string{}
	if i.Size > 0 {
		headers["Range"] = fmt.Sprintf("bytes=%d-%d", from, to)
	}
	res, e := doData(ctx, *a.Ticket, "GET", nil, 0, headers)
	if e != nil {
		return e
	}
	defer res.Body.Close()
	etag := strings.Trim(res.Header.Get("ETag"), "\"")
	if etag != i.ETag || (i.Size > 0 && (res.StatusCode != 206 || res.Header.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", from, to, i.Size))) {
		return fail("OBS returned a different range or identity")
	}
	if objectVersion(i.Version) != "" && objectVersion(res.Header.Get("x-obs-version-id")) != objectVersion(i.Version) {
		return fault("conflict", "GET returned a different object version")
	}
	if actual != nil {
		version := res.Header.Get("x-obs-version-id")
		if !actual.listed && objectVersion(version) != objectVersion(i.Version) {
			return fault("conflict", "GET returned a different object version")
		}
		actual.ETag, actual.Version = etag, version
	}
	if i.Size == 0 {
		var one [1]byte
		n, err := io.ReadFull(res.Body, one[:])
		if res.StatusCode != 200 || n != 0 || err != io.EOF {
			return fail("expected empty object response")
		}
		return nil
	}
	download, finish := c.activity.track(res.Body)
	n, e := io.CopyN(w, download, to-from+1)
	if c.fetchVerified != nil && e == nil {
		c.fetchVerified.Add(n)
	}
	finish(e == nil && n == to-from+1)
	if e == io.EOF || n != to-from+1 && e == nil {
		return io.ErrUnexpectedEOF
	}
	return e
}
func publishFile(dir *os.Root, part, local string, overwrite bool) error {
	if overwrite {
		return dir.Rename(part, local)
	}
	if e := dir.Link(part, local); e != nil {
		return e
	}
	return dir.Remove(part)
}

type downloadState struct {
	Birth         int64  `json:",omitempty"`
	ObjectID      string `json:",omitempty"`
	Target        string `json:",omitempty"`
	Staging       string `json:",omitempty"`
	Size          int64
	PrefixSHA     string
	Partial       string
	Device, Inode uint64
}

func (c *Client) get(p, local string, overwrite bool) (receipt, error) {
	result := receipt{Path: local, Route: "obs-to-client"}
	i, e := c.stat(p)
	if e != nil {
		return result, e
	}
	c.progress.discover(i.Size)
	c.progress.scannedAll()
	c.activity = c.progress.start(local, i.Size)
	var success bool
	defer func() { c.activity.end(success, false) }()
	lp, e := filepath.Abs(local)
	if e != nil {
		return result, e
	}
	if e = os.MkdirAll(filepath.Dir(lp), 0700); e != nil {
		return result, e
	}
	canonicalParent, e := filepath.EvalSymlinks(filepath.Dir(lp))
	if e != nil {
		return result, e
	}
	dir, e := os.OpenRoot(canonicalParent)
	if e != nil {
		return result, e
	}
	defer dir.Close()
	result, e = c.getAt(p, dir, filepath.Base(lp), i, overwrite)
	result.Path = local
	success = e == nil
	return result, e
}
func (c *Client) getAt(p string, dir *os.Root, name string, i Info, overwrite bool) (receipt, error) {
	canonicalTarget := filepath.Join(dir.Name(), name)
	result := receipt{Path: canonicalTarget, Route: "obs-to-client"}
	journal := c.state("downloads", p, canonicalTarget, i.ETag, i.Version, i.Modified)
	unlock, e := downloadLock(dir, name)
	if e != nil {
		return result, e
	}
	defer unlock()
	part := ".bucketport-" + filepath.Base(journal) + ".part"
	side := part + ".resume"
	expected := downloadState{ObjectID: digestID(filepath.Base(journal), fmt.Sprint(i.Size), i.SHA), Partial: filepath.Join(dir.Name(), part), Target: canonicalTarget}
	// A crash can occur after publishing the verified payload and before removing
	// its receipt. Only finalize a file with the recorded identity and full digest.
	if _, err := dir.Lstat(name); err == nil {
		cp, er := readDownloadAt(dir, side)
		if er == nil && cp.ObjectID == expected.ObjectID && cp.Target == canonicalTarget && cp.Partial == expected.Partial && cp.Size == i.Size && validDigest(cp.PrefixSHA, 32) && partialIdentity(dir, name, cp) == nil {
			ok, er := localMatchesAt(dir, name, Info{Size: i.Size, SHA: cp.PrefixSHA})
			if er != nil {
				return result, er
			}
			if ok && (i.SHA == "" || i.SHA == cp.PrefixSHA) {
				if er = partialIdentity(dir, part, cp); er == nil {
					if er = dir.Remove(part); er != nil {
						return result, er
					}
				} else if !errors.Is(er, os.ErrNotExist) {
					return result, er
				}
				result.Size, result.SHA = i.Size, cp.PrefixSHA
				return result, finishDownload(dir, side, journal)
			}
		}
		if !overwrite {
			return result, fault("exists", "local destination exists")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return result, err
	}
	cp, e := prepareDownload(dir, part, side, journal, expected)
	if e != nil {
		return result, e
	}
	f, e := openRegularAt(dir, part, os.O_RDWR)
	if e != nil {
		return result, e
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil {
		return result, e
	}
	id, e := fileIdentity(f, st)
	if e != nil {
		return result, e
	}
	if cp.Device != id.Device || cp.Inode != id.Inode || cp.Birth != 0 && cp.Birth != downloadBirth(f, st) {
		return result, fail("partial download was replaced")
	}
	if cp.Size < 0 || st.Size() < cp.Size || cp.Size > i.Size || st.Size() > i.Size || st.Size()-cp.Size > downloadSync {
		return result, fail("invalid partial download")
	}
	sha := sha256.New()
	if _, e = io.CopyN(sha, f, cp.Size); e != nil {
		return result, e
	}
	if cp.Size > 0 && hex.EncodeToString(sha.Sum(nil)) != cp.PrefixSHA {
		return result, fail("local partial checksum mismatch: %s", part)
	}
	// A crash can leave data flushed before its receipt. Validate that tail
	// against the source before reusing the space, including on filesystems
	// without a persistent inode birth time.
	if tail := st.Size() - cp.Size; tail > 0 {
		local, remote := sha256.New(), sha256.New()
		if _, e = io.CopyN(local, io.NewSectionReader(f, cp.Size, tail), tail); e != nil {
			return result, e
		}
		if e = c.readInterval(p, i, cp.Size, st.Size(), remote); e != nil {
			return result, e
		}
		if !bytes.Equal(local.Sum(nil), remote.Sum(nil)) {
			return result, fail("unrecognized partial download tail; retaining %s", part)
		}
	}
	c.activity.credited(cp.Size)
	start := cp.Size
	last := start
	syncPrefix := func() error {
		if err := f.Sync(); err != nil {
			return err
		}
		cp.PrefixSHA = hex.EncodeToString(sha.Sum(nil))
		if err := saveDownloadAt(dir, side, cp); err != nil {
			return err
		}
		last = cp.Size
		return nil
	}
	read := func(worker *Client, j int, b *[]byte) error {
		at := start + int64(j)*block
		n := min(block, i.Size-at)
		if *b == nil {
			*b = make([]byte, n)
		}
		*b = (*b)[:n]
		return worker.readBlockInto(p, i, at, *b, nil)
	}
	commit := func(_ int, b *[]byte) error {
		if _, err := io.MultiWriter(f, sha).Write(*b); err != nil {
			return err
		}
		cp.Size += int64(len(*b))
		if cp.Size == i.Size || cp.Size-last >= downloadSync || c.jobs <= 1 {
			return syncPrefix()
		}
		return nil
	}
	if e = pump(c, int((i.Size-start+block-1)/block), nil, read, commit); e != nil {
		// Flush a contiguous prefix even when a later Range failed.
		if cp.Size > last {
			_ = syncPrefix()
		}
		return result, e
	}
	result.SHA = hex.EncodeToString(sha.Sum(nil))
	result.Size = i.Size
	if i.SHA != "" && i.SHA != result.SHA {
		return result, fail("download SHA-256 mismatch")
	}
	if e = f.Sync(); e != nil {
		return result, e
	}
	c.activity.stage("最终核验")
	current, e := c.stat(p)
	if e != nil {
		return result, e
	}
	if !i.same(current) {
		return result, fail("source changed during download")
	}
	if e = f.Close(); e != nil {
		return result, e
	}
	if e = partialIdentity(dir, part, cp); e != nil {
		return result, e
	}
	if i.Size == 0 {
		cp.PrefixSHA = result.SHA
		if e = saveDownloadAt(dir, side, cp); e != nil {
			return result, e
		}
	}
	if e = publishFile(dir, part, name, overwrite); e != nil {
		return result, e
	}
	return result, finishDownload(dir, side, journal)
}

type sliceWriter []byte

func (w *sliceWriter) Write(p []byte) (int, error) {
	n := copy(*w, p)
	*w = (*w)[n:]
	if n != len(p) {
		return n, io.ErrShortWrite
	}
	return n, nil
}
