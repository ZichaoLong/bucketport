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
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const block int64 = 8 << 20
const downloadSync = 4 * block

func partSize(size int64) int64 { return max(block, ((size+9999)/10000+block-1)/block*block) }

func (c *Client) cancelled() error {
	if c != nil && c.commandContext != nil && c.commandContext.Err() != nil {
		return fault("interrupted", "操作中断。重跑原命令可恢复，cleanup 可清理中断任务。")
	}
	return nil
}

type Client struct {
	tarMeter         *tarMeter
	taskGroup        string
	commandContext   context.Context
	virtual          *dsRead
	grantsUpdated    time.Time
	shellScanner     *bufio.Scanner
	shellEditor      *shellEditor
	fetchContext     context.Context
	fetchVerified    *atomic.Int64
	immutableDataset string
	localDir         string
	bundleRoot       string
	shardView        bool
	tarBundles       map[string]*dsRead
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
	dataWindow       chan struct{}
	buffers          chan []byte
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
	return &Client{grantsUpdated: time.Now(), s: s, h: *a.Hello, target: target, cwd: a.Hello.Home, pages: map[string]cachedPage{}, jobs: 1}, nil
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
	return lockCheckpoint(journal, lockFile)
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
	if isCode(e, "data_transport") || errors.Is(e, io.ErrUnexpectedEOF) {
		return true
	}
	var f *Fault
	if !errors.As(e, &f) || f.Code != "data_http" {
		return false
	}
	switch f.Message {
	case "408", "429", "500", "502", "503", "504":
		return true
	}
	return false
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
		if attempt == 2 || !retryData(e) {
			break
		}
		c.activity.stage("等待重试")
		time.Sleep(time.Duration(attempt+1) * 150 * time.Millisecond)
	}
	return "", last
}

// HTTP can close a failed request asynchronously. Disconnect its cursor
// before handing the same storage back to another PUT or stream chunk.
type uploadCursor struct {
	mu sync.Mutex
	r  io.Reader
}

func (b *uploadCursor) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.r == nil {
		return 0, io.ErrClosedPipe
	}
	return b.r.Read(p)
}
func (b *uploadCursor) detach() { b.mu.Lock(); b.r = nil; b.mu.Unlock() }
func newUploadBuffers(jobs int) chan []byte {
	pool := make(chan []byte, min(max(1, jobs), 8))
	for range cap(pool) {
		pool <- nil
	}
	return pool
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
	cursor := &uploadCursor{r: upload}
	defer cursor.detach()
	res, e := doData(ctx, *a.Ticket, "PUT", cursor, n, nil)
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
	c.tarMeter.record(r.Path, n, true)
	return strings.Trim(res.Header.Get("ETag"), "\""), nil
}

type fileMark struct {
	Size, ModTime, Ctime int64
	Device, Inode        uint64
}

const uploadWindow int64 = 32 << 20

func uploadStep(size int64) int64 {
	switch {
	case size >= 512<<20:
		return max(uploadWindow, partSize(size))
	case size >= 128<<20:
		return 16 << 20
	default:
		return partSize(size)
	}
}

// The journal, not the current default, chooses boundaries on resume.
// Releases before the Step field always used partSize.
func (u uploadState) layout(n int64) (int64, error) {
	if u.Step == 0 {
		return partSize(n), nil
	}
	if u.Step == partSize(n) || u.Step == uploadStep(n) {
		return u.Step, nil
	}
	return 0, fail("unsupported upload checkpoint part size")
}

// SHA-256 metadata must be known at initiation. Save the running hash state
// at part boundaries in memory only. Each sender independently checks that
// its exact bytes advance the matching prefix to the expected digest.
type uploadSpan struct {
	start hash.Hash
	end   []byte
}

func planUpload(h hash.Hash, r io.Reader, n, step int64) (int64, []uploadSpan, error) {
	buf := make([]byte, 512<<10)
	cl, ok := h.(hash.Cloner)
	if !ok {
		k, e := io.CopyBuffer(h, r, buf)
		return k, nil, e
	}
	var parts []uploadSpan
	var done int64
	for done < n {
		state, e := cl.Clone()
		if e != nil {
			return done, nil, e
		}
		length := min(step, n-done)
		k, e := io.CopyBuffer(h, io.LimitReader(r, length), buf)
		if e != nil {
			return done, nil, e
		}
		if k != length {
			return done + k, nil, io.ErrUnexpectedEOF
		}
		parts = append(parts, uploadSpan{state, h.Sum(nil)})
		done += k
	}
	return done, parts, nil
}

// Unlike downloads, confirmed parts can finish out of order. Never let a
// slow early PUT idle all other lanes. Only the coordinator writes the journal.
func parallelParts(c *Client, n int, send func(*Client, int) error) error {
	width, release := c.lanes(n)
	defer release()
	ctx := c.fetchContext
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	var next atomic.Int64
	for range width {
		wg.Go(func() {
			worker := *c
			worker.fetchContext = ctx
			for ctx.Err() == nil {
				j := int(next.Add(1)) - 1
				if j >= n {
					return
				}
				if e := send(&worker, j); e != nil {
					cancel(e)
					return
				}
			}
		})
	}
	wg.Wait()
	return context.Cause(ctx)
}

type uploadState struct {
	Group     string `json:",omitempty"`
	Mtime     string
	Pending   locator
	ID, SHA   string
	Size      int64
	Overwrite bool
	Step      int64
}
type receipt struct {
	source   *fileProof
	verified *Info
	Path     string `json:"path"`
	Size     int64  `json:"bytes"`
	SHA      string `json:"sha256,omitempty"`
	Route    string `json:"route"`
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
	return c.putOpened(f, lp, p, overwrite, remove)
}
func (c *Client) putOpened(f *os.File, lp, p string, overwrite, remove bool) (receipt, error) {
	result := receipt{Path: p, Route: "client-to-obs"}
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
	result.source = &fileProof{localInfo(st), &original}
	c.activity.stage("计算本地哈希")
	var sha, md string
	var spans []uploadSpan
	var source io.ReaderAt = f
	var n int64
	if original.Size > 2*block {
		if c.checkpoints == "" {
			release, err := c.useCheckpoints()
			if err != nil {
				return result, err
			}
			defer release()
		}
		step := uploadStep(original.Size)
		var prev uploadState
		if err := readJSON(c.state("uploads", lp, p), &prev); err == nil {
			step, e = prev.layout(original.Size)
			if e != nil {
				return result, e
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return result, err
		}
		h := sha256.New()
		n, spans, e = planUpload(h, commandReader{observeHash(f, c.activity), c}, original.Size, step)
		sha = hex.EncodeToString(h.Sum(nil))
	} else if original.Size <= 1<<20 {
		// Keep small PUTs and any retries independent of later writes.
		buf := make([]byte, original.Size)
		if _, e = io.ReadFull(observeHash(f, c.activity), buf); e != nil {
			return result, e
		}
		source = bytes.NewReader(buf)
		sha, md, n = dsHash(buf), md5String(buf), original.Size
	} else {
		sha, md, n, e = checksum(commandReader{observeHash(f, c.activity), c})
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
		st, err := f.Stat()
		if err != nil {
			return result, err
		}
		now, err := fileIdentity(f, st)
		if err != nil {
			return result, err
		}
		if now != original {
			return result, fail("source changed before upload")
		}
		_, e = c.send(Request{Op: "put", Path: p, Mtime: stamp(st.ModTime()), SHA: sha, MD5: md, Overwrite: overwrite}, source, n)
	} else {
		e = c.uploadMulti(f, lp, p, sha, n, overwrite, &original, spans, &result.verified)
	}
	if e != nil {
		return result, e
	}
	c.activity.stage("最终核验")
	if n <= 2*block {
		remote, err := c.stat(p)
		if err != nil {
			return result, err
		}
		if !verified(remote, sha, n) {
			return result, fail("uploaded object verification failed")
		}
		result.verified = &remote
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
func (c *Client) uploadMulti(f io.ReaderAt, lp, p, sha string, n int64, overwrite bool, original *fileMark, spans []uploadSpan, verifiedTarget **Info) error {
	mtime := ""
	switch x := f.(type) {
	case relayReader:
		mtime = x.i.fileTime()
	case *dsMemberReader:
		mtime = x.f.Mtime
	}
	if original != nil {
		mtime = stamp(time.Unix(0, original.ModTime))
	}
	journal := c.state("uploads", lp, p)
	unlock, e := checkpointLock(journal)
	if e != nil {
		return e
	}
	defer unlock()
	var saved uploadState
	e = readJSON(journal, &saved)
	if e == nil {
		if saved.Mtime != mtime || saved.SHA != sha || saved.Size != n || saved.Overwrite != overwrite {
			return fail("upload checkpoint differs; see bucketport pending")
		}
		if final, er := c.stat(p); er == nil && verified(final, sha, n) {
			if verifiedTarget != nil {
				*verifiedTarget = &final
			}
			_, _ = c.s.Call(Request{Op: "abort", Path: p, ID: saved.ID})
			c.activity.credited(n)
			return os.Remove(journal)
		}
	} else if errors.Is(e, os.ErrNotExist) {
		r, er := c.s.Call(Request{Op: "start", Path: p, Mtime: mtime, SHA: sha, Overwrite: overwrite})
		if er != nil {
			return er
		}
		saved = uploadState{Group: c.taskGroup, Mtime: mtime, Pending: locator{Source: lp, Target: p}, ID: r.ID, SHA: sha, Size: n, Overwrite: overwrite, Step: uploadStep(n)}
		if er = writeCheckpoint(journal, saved); er != nil {
			_, _ = c.s.Call(Request{Op: "abort", Path: p, ID: r.ID})
			return spaceState(er, "not_published", "本文件未发布，腾出空间后请重试。")
		}
	} else {
		return e
	}
	c.activity.watch(journal, saved.ID)
	existing, e := c.s.Call(Request{Op: "parts", Path: p, ID: saved.ID})
	if e != nil {
		return e
	}
	have := map[int]Piece{}
	for _, part := range existing.Pieces {
		have[part.Number] = part
	}
	step, e := saved.layout(n)
	if e != nil {
		return e
	}
	pieces := make([]Piece, (n+step-1)/step)
	sentHash := sha256.New()
	if spans != nil && len(spans) != len(pieces) {
		return fail("inconsistent part plan")
	}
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
		var h hash.Hash = sentHash
		if spans != nil {
			h = spans[j].start
		}
		if length <= max(block, uploadWindow) {
			// Each PUT (including retries) reads an immutable snapshot. The HTTP
			// transport may still have the body after returning a transport error.
			if int64(cap(s.data)) < length {
				s.data = make([]byte, length)
			} else {
				s.data = s.data[:length]
			}
			if _, err := io.ReadFull(r, s.data); err != nil {
				return err
			}
			h.Write(s.data)
			s.reader = bytes.NewReader(s.data)
			return nil
		}
		// Files requiring larger OBS parts still use bounded working memory.
		m := md5.New()
		count, err := io.Copy(io.MultiWriter(m, h), commandReader{r, c})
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
		if spans != nil {
			if err := prepare(j, s); err != nil {
				return err
			}
			if !bytes.Equal(spans[j].start.Sum(nil), spans[j].end) {
				return fail("source changed; multipart was not committed")
			}
		}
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
	if spans != nil {
		pool := c.buffers
		if pool == nil {
			pool = newUploadBuffers(min(c.jobs, len(pieces)))
		}
		e = parallelParts(c, len(pieces), func(w *Client, j int) error {
			if step > uploadWindow {
				return send(w, j, &sourcePart{})
			}
			select {
			case <-w.fetchContext.Done():
				return w.fetchContext.Err()
			case buf := <-pool:
				part := sourcePart{data: buf}
				defer func() { pool <- part.data[:0] }()
				return send(w, j, &part)
			}
		})
	} else {
		reader := *c
		reader.jobs = min(reader.jobs, 8)
		e = pump(&reader, len(pieces), prepare, send, nil)
	}
	if e != nil {
		return e
	}
	if spans == nil && hex.EncodeToString(sentHash.Sum(nil)) != sha {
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
	c.activity.stage("合并分段")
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
	if verifiedTarget != nil {
		*verifiedTarget = &i
	}
	return os.Remove(journal)
}
func (c *Client) readBlockInto(p string, i Info, from int64, dst []byte, actual *checksumReceipt) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		out := sliceWriter(dst)
		err = c.readIdentifiedRange(p, i, from, from+int64(len(dst))-1, &out, actual)
		if err == nil || !retryData(err) {
			return err
		}
		if attempt < 2 {
			c.activity.stage("等待重试")
			time.Sleep(100 * time.Millisecond << attempt)
		}
	}
	return err
}

func (c *Client) readIdentifiedRange(p string, i Info, from, to int64, w io.Writer, actual *checksumReceipt) error {
	if c.virtual != nil {
		return c.memberRange(p, i, from, to, w)
	}
	if i.ETag == "" && validDigest(i.SHA, 32) {
		identity, err := c.blobIdentity(p, i)
		if err != nil {
			return err
		}
		i = identity
	}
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
		actual.mtime = canonicalTime(res.Header.Get("x-obs-meta-bucketport-mtime"))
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
	if e == nil {
		c.tarMeter.record(p, n, false)
	}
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
	Plan          *tarPlan `json:",omitempty"`
	Encoded       bool     `json:",omitempty"`
	Group         string   `json:",omitempty"`
	Pending       locator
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
	return c.getKnown(p, local, i, overwrite)
}
func (c *Client) getKnown(p, local string, i Info, overwrite bool) (receipt, error) {
	result := receipt{Path: local, Route: "obs-to-client"}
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
		return result, fileSpaceError(destinationSpace, lp, e)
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
	return c.downloadAt(p, dir, name, i, overwrite, nil)
}
func (c *Client) downloadAt(p string, dir *os.Root, name string, i Info, overwrite bool, export *tarExport) (out receipt, failure error) {
	defer func() {
		if failure != nil {
			failure = spaceError(destinationSpace, dir.Name(), failure)
		}
	}()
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
	expected := downloadState{Group: c.taskGroup, Pending: locator{Source: p, Tag: i.ETag, Version: i.Version, Modified: i.Modified}, ObjectID: digestID(filepath.Base(journal), fmt.Sprint(i.Size), i.SHA), Partial: filepath.Join(dir.Name(), part), Target: canonicalTarget}
	variable := export != nil && export.job.Plan.compressed()
	if export != nil {
		plan := export.job.Plan
		expected.Plan = &plan
		expected.ObjectID = digestID(expected.ObjectID, "tar-v2", export.summary.Digest, plan.Prefix, plan.Codec, fmt.Sprint(plan.Revision))
	}
	// A crash can occur after publishing the verified payload and before removing
	// its receipt. Only finalize a file with the recorded identity and full digest.
	if _, err := dir.Lstat(name); err == nil {
		cp, er := readDownloadAt(dir, side)
		if er == nil && cp.ObjectID == expected.ObjectID && cp.Target == canonicalTarget && cp.Partial == expected.Partial && ((!variable && cp.Size == i.Size) || (variable && cp.Encoded && cp.Size > 0)) && validDigest(cp.PrefixSHA, 32) && partialIdentity(dir, name, cp) == nil {
			ok, er := localMatchesAt(dir, name, Info{Size: cp.Size, SHA: cp.PrefixSHA})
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
				result.Size, result.SHA = cp.Size, cp.PrefixSHA
				c.tarMeter.reuse(cp.Size)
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
	token := fmt.Sprint(cp.ObjectID, cp.Birth, cp.Device, cp.Inode)
	if export != nil {
		c.progress.watch(journal, token)
	} else {
		c.activity.watch(journal, token)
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
	if cp.Size < 0 || st.Size() < cp.Size || !variable && st.Size() > i.Size || st.Size()-cp.Size > downloadSync && (export == nil || st.Size()-cp.Size > downloadSync+block) {
		return result, fail("invalid partial download")
	}
	sha := sha256.New()
	var prefix io.Reader = f
	if cp.Size > 0 {
		if export != nil && c.progress != nil {
			c.progress.phase("核验本地断点", byteUnit, cp.Size)
			prefix = observedReader{f, c.progress.advance}
		} else if a := c.activity; a != nil {
			a.p.mu.Lock()
			a.checkSize = cp.Size
			a.p.mu.Unlock()
			a.stage("核验本地断点")
			prefix = observeHash(f, a)
		}
	}
	if _, e = io.CopyN(sha, commandReader{prefix, c}, cp.Size); e != nil {
		return result, e
	}
	if cp.Size > 0 && hex.EncodeToString(sha.Sum(nil)) != cp.PrefixSHA {
		return result, fail("local partial checksum mismatch: %s", part)
	}
	// A crash can leave data flushed before its receipt. Validate that tail
	// against the source before reusing the space, including on filesystems
	// without a persistent inode birth time.
	if tail := st.Size() - cp.Size; tail > 0 && export == nil {
		local, remote := sha256.New(), sha256.New()
		if _, e = io.CopyN(local, commandReader{io.NewSectionReader(f, cp.Size, tail), c}, tail); e != nil {
			return result, e
		}
		// Verification reads are separate from newly transferred bytes.
		c.activity.stage("核验断点尾部")
		check := *c
		check.activity = nil
		if e = check.readInterval(p, i, cp.Size, st.Size(), remote); e != nil {
			return result, e
		}
		if !bytes.Equal(local.Sum(nil), remote.Sum(nil)) {
			return result, fail("unrecognized partial download tail; retaining %s", part)
		}
	}
	c.activity.credited(cp.Size)
	c.tarMeter.reuse(cp.Size)
	cp.Encoded = false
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
			return spaceState(spaceError(destinationSpace, dir.Name(), err), "not_published", "本文件未发布，重跑原命令可核对已有下载进度。")
		}
		cp.Size += int64(len(*b))
		if !variable && cp.Size == i.Size || cp.Size-last >= downloadSync || (c.jobs <= 1 && export == nil) {
			return syncPrefix()
		}
		return nil
	}
	if export == nil {
		e = pump(c, int((i.Size-start+block-1)/block), nil, read, commit)
	} else if variable {
		e = export.replay(f, start, st.Size(), func(b []byte) error { return commit(0, &b) })
		if e == nil {
			i.Size = cp.Size
			cp.Encoded = true
			e = syncPrefix()
		}
	} else {
		if e = export.checkSpace(dir.Name(), st.Size()); e != nil {
			return result, e
		}
		e = export.stream(start, func(data []byte) error {
			if len(data) == 0 {
				return nil
			}
			if int64(len(data)) > i.Size-cp.Size {
				return fail("tar size changed")
			}
			if n := min(int64(len(data)), st.Size()-cp.Size); n > 0 {
				buf := make([]byte, n)
				if _, err := f.ReadAt(buf, cp.Size); err != nil {
					return err
				}
				if !bytes.Equal(buf, data[:n]) {
					return fail("无法核验中断时的 tar 尾部，保留原文件")
				}
			}
			return commit(0, &data)
		})
		if e == nil && cp.Size != i.Size {
			e = fail("incomplete tar stream")
		}
	}
	if e != nil {
		// Flush a contiguous prefix even when a later Range failed.
		if cp.Size > last {
			if saveErr := syncPrefix(); diskFailure(saveErr) != "" && diskFailure(e) == "" {
				return result, errors.Join(spaceError(destinationSpace, dir.Name(), saveErr), e)
			}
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
	if export == nil {
		current, e := c.stat(p)
		if e != nil {
			return result, e
		}
		if !i.same(current) {
			return result, fail("source changed during download")
		}
	} else {
		h := sha256.New()
		if _, e = io.Copy(h, commandReader{io.NewSectionReader(f, 0, i.Size), c}); e != nil {
			return result, e
		}
		if !bytes.Equal(h.Sum(nil), sha.Sum(nil)) {
			return result, fail("local tar checksum mismatch")
		}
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
	if e = applyStamp(dir, part, i); e != nil {
		return result, e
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

type commandReader struct {
	r io.Reader
	c *Client
}

func (r commandReader) Read(p []byte) (int, error) {
	if e := r.c.cancelled(); e != nil {
		return 0, e
	}
	return r.r.Read(p)
}
