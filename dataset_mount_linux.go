package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

type dsMount struct {
	personal      *mountRecord
	session       *Client
	mountpoint    string
	timeMode      string
	homeMu        sync.Mutex
	homeOwners    map[string]uint32
	homesUntil    time.Time
	heads         metaCache[Info]
	dirs          metaCache[Page]
	bundles       metaCache[dsManifest]
	aheadSlots    chan struct{}
	prefetchSlots chan struct{}
	cache         *dsCache
	pages         *dsPageCache
	mu            sync.Mutex
	users         map[uint32]*Client
	hints         map[uint32]int
	jobs          chan func()
}

func (m *dsMount) client(id owner) (*Client, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.personal != nil {
		if id.uid != uint32(os.Getuid()) {
			return nil, syscall.EACCES
		}
		if m.session == nil {
			return nil, syscall.EIO
		}
		if err := m.session.refreshRights(); err != nil {
			return nil, err
		}
		v := *m.session
		v.pages = map[string]cachedPage{}
		v.delegate = nil
		return &v, nil
	}
	base := m.users[id.uid]
	if base != nil {
		w := base.s.(*wire)
		w.mu.Lock()
		dead := w.err != nil
		w.mu.Unlock()
		if dead {
			base.s.Close()
			base = nil
			delete(m.users, id.uid)
		}
	}
	if base == nil {
		conn, e := net.Dial("unix", runtimePath("mount-read.sock"))
		if e != nil {
			return nil, e
		}
		if _, e = conn.Write(binary.BigEndian.AppendUint32(nil, id.uid)); e != nil {
			conn.Close()
			return nil, e
		}
		session := newWire(conn, conn, conn.Close)
		base, e = client(session, entry{Profile: "system"})
		if e != nil {
			session.Close()
			return nil, e
		}
		m.users[id.uid] = base
	}
	// Each operation has its own mutable client state and is charged to the FUSE caller.
	if err := base.refreshRights(); err != nil {
		return nil, err
	}
	c := *base
	c.pages = map[string]cachedPage{}
	c.delegate = &id
	return &c, nil
}

// The member list is shared metadata. File operations still authorize the calling UID.
func (m *dsMount) homes(c *Client) (map[string]uint32, error) {
	m.homeMu.Lock()
	defer m.homeMu.Unlock()
	if time.Now().Before(m.homesUntil) {
		return m.homeOwners, nil
	}
	owners := make(map[string]uint32)
	cursor := ""
	for {
		page, err := c.list("/home", cursor, 1000, true)
		if err != nil {
			return nil, err
		}
		for _, entry := range page.Entries {
			if m.personal != nil {
				if path.Join("/home", entry.Key) == c.h.Home {
					owners[entry.Key] = uint32(os.Getuid())
				} else {
					owners[entry.Key] = 65534
				}
				continue
			}
			if entry.UID == nil {
				return nil, fail("station did not provide member ownership")
			}
			owners[entry.Key] = *entry.UID
		}
		if page.Next == "" {
			break
		}
		if page.Next == cursor {
			return nil, fail("repeated home directory cursor")
		}
		cursor = page.Next
	}
	m.homeOwners, m.homesUntil = owners, time.Now().Add(time.Second)
	return owners, nil
}

func mountScope(c *Client, p string) string {
	if c.h.Site && within(p, "/public") {
		return "site-public"
	}
	if g, ok := c.h.shared(p); ok {
		return "group:" + spaceName(p) + ":" + strconv.FormatUint(uint64(g.GID), 10)
	}
	return c.h.Realm
}
func privatePath(p string) bool { return strings.HasPrefix(p, "/home/") }
func mountAllowed(c *Client, p string) bool {
	_, ok := c.h.shared(p)
	return ok || p == "/" || p == "/home" || c.h.Site && within(p, "/public") || within(p, c.h.Home)
}
func hiddenComponent(n string) bool {
	return n == datasetMarker || n == orderMarker || n == datasetObjects || n == ".bucketport-work"
}
func mountErr(e error) syscall.Errno {
	switch {
	case e == nil:
		return 0
	case isCode(e, "not_found"):
		return syscall.ENOENT
	case isCode(e, "denied"):
		return syscall.EACCES
	default:
		log.Printf("mount read: %v", e)
		return syscall.EIO
	}
}
func caller(ctx context.Context) (owner, bool) {
	v, ok := fuse.FromContext(ctx)
	if !ok {
		return owner{}, false
	}
	return owner{v.Uid, int32(v.Pid)}, true
}

type mountNode struct {
	fs.Inode
	m        *dsMount
	p        string
	dir      bool
	uid      uint32
	gid      uint32
	group    bool
	root     string
	manifest *dsManifest
	file     dsFile
	raw      Info
	listed   bool
}

func (n *mountNode) auth(ctx context.Context) (*Client, syscall.Errno) {
	id, ok := caller(ctx)
	if !ok {
		return nil, syscall.EACCES
	}
	if privatePath(n.p) && id.uid != n.uid {
		return nil, syscall.EACCES
	}
	c, e := n.m.client(id)
	if e != nil {
		return nil, syscall.EACCES
	}
	if !mountAllowed(c, n.p) {
		return nil, syscall.EACCES
	}
	return c, 0
}
func (n *mountNode) reader(c *Client) *dsRead {
	scope := mountScope(c, n.p)
	return &dsRead{demand: true, root: n.root, m: *n.manifest, client: c, cache: n.m.cache, pages: n.m.pages, scope: scope}
}
func (n *mountNode) mode() uint32 {
	if n.group {
		if n.dir {
			return syscall.S_IFDIR | 0550
		}
		return syscall.S_IFREG | 0440
	}
	if n.dir {
		if privatePath(n.p) {
			return syscall.S_IFDIR | 0500
		}
		return syscall.S_IFDIR | 0555
	}
	if privatePath(n.p) {
		return syscall.S_IFREG | 0400
	}
	return syscall.S_IFREG | 0444
}
func (n *mountNode) attr(a *fuse.Attr, raw Info) {
	a.Mode = n.mode()
	a.Uid = n.uid
	a.Gid = n.gid
	a.Nlink = 1
	if n.dir {
		a.Nlink = 2
		return
	}
	a.Size = uint64(raw.Size)
	value := raw.Modified
	if n.manifest != nil {
		a.Size = uint64(n.file.Bytes)
		value = n.file.Mtime
	} else if n.m.timeMode == "original" {
		value = raw.fileTime()
	}
	if t, err := time.Parse(time.RFC3339Nano, value); err == nil {
		a.SetTimes(nil, &t, nil)
	}
	a.Blocks = (a.Size + 511) / 512
}
func (n *mountNode) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	raw := n.raw
	if n.dir && path.Dir(n.p) == "/home" {
		id, ok := caller(ctx)
		if !ok {
			return syscall.EACCES
		}
		c, err := n.m.client(id)
		if err != nil {
			return syscall.EACCES
		}
		homes, err := n.m.homes(c)
		if err != nil {
			return mountErr(err)
		}
		uid, present := homes[path.Base(n.p)]
		if !present || uid != n.uid {
			return syscall.ENOENT
		}
	} else if c, ec := n.auth(ctx); ec != 0 {
		return ec
	} else if !n.dir && n.manifest == nil {
		if h, ok := fh.(*mountHandle); ok {
			raw = h.raw
		} else {
			// The inode can outlive both kernel and userspace attribute TTLs.
			fresh, _, err := n.m.attributes(c, n.p)
			if err != nil {
				return mountErr(err)
			}
			raw = fresh
		}
	}
	n.attr(&out.Attr, raw)
	if n.manifest != nil && !n.group {
		out.SetTimeout(5 * time.Minute)
	}
	return 0
}
func (n *mountNode) Opendir(ctx context.Context) syscall.Errno { _, e := n.auth(ctx); return e }
func (n *mountNode) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	c, ec := n.auth(ctx)
	if ec != 0 {
		return nil, ec
	}
	if !safeName(name) || n.manifest == nil && hiddenComponent(name) {
		return nil, syscall.ENOENT
	}
	p := path.Join(n.p, name)
	if n.p != "/home" && !mountAllowed(c, p) {
		return nil, syscall.EACCES
	}
	if n.manifest != nil {
		if _, shared := c.h.shared(p); !shared {
			out.SetEntryTimeout(5 * time.Minute)
			out.SetAttrTimeout(5 * time.Minute)
		}
		if prev := n.GetChild(name); prev != nil {
			v := prev.Operations().(*mountNode)
			v.attr(&out.Attr, v.raw)
			return prev, 0
		}
	}
	v := &mountNode{m: n.m, p: p}
	if g, ok := c.h.shared(p); ok && n.m.personal == nil {
		v.gid = g.GID
		v.group = true
	}
	if privatePath(p) {
		if n.m.personal != nil {
			v.uid = uint32(os.Getuid())
		} else {
			v.uid = c.delegate.uid
		}
	}
	switch {
	case n.manifest != nil:
		f, e := n.reader(c).lookup(datasetRelative(n.root, p))
		if e != nil {
			return nil, mountErr(e)
		}
		v.file, v.dir, v.manifest, v.root = f, f.Dir, n.manifest, n.root
	case n.p == "/home":
		homes, err := n.m.homes(c)
		if err != nil {
			return nil, mountErr(err)
		}
		uid, present := homes[name]
		if !present {
			return nil, syscall.ENOENT
		}
		v.uid, v.dir = uid, true
	case n.p == "/":
		if !c.h.space(p) {
			return nil, syscall.ENOENT
		}
		v.dir = true
	default:
		i, listed, e := n.m.attributes(c, p)
		if e == nil {
			v.raw, v.listed = i, listed
			break
		}
		if !isCode(e, "not_found") {
			return nil, mountErr(e)
		}
		d, e := n.m.dataset(c, p)
		if e == nil {
			v.dir = true
			v.manifest = &d.m
			v.root = p
			break
		}
		if !isCode(e, "not_found") {
			return nil, mountErr(e)
		}
		pg, e := n.m.listing(c, p, "")
		if e != nil {
			return nil, mountErr(e)
		}
		if len(pg.Entries) == 0 && !pg.MarkerObject {
			return nil, syscall.ENOENT
		}
		v.dir = true
	}
	v.attr(&out.Attr, v.raw)
	if prev := n.GetChild(name); prev != nil {
		old := prev.Operations().(*mountNode)
		if old.sameLookup(v) {
			return prev, 0
		}
	}
	return n.NewInode(ctx, v, fs.StableAttr{Mode: v.mode() & syscall.S_IFMT}), 0
}
func (n *mountNode) sameLookup(v *mountNode) bool {
	if n.uid != v.uid || n.gid != v.gid || n.group != v.group || n.dir != v.dir || n.root != v.root {
		return false
	}
	if n.manifest != nil || v.manifest != nil {
		return n.manifest != nil && v.manifest != nil && n.manifest.Root == v.manifest.Root
	}
	// A LIST-only inode must still obtain a full identity at open.
	return n.dir || n.listed == v.listed && sameMountObject(n.raw, v.raw)
}

func (n *mountNode) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	c, ec := n.auth(ctx)
	if ec != 0 {
		return nil, ec
	}
	var ents []fuse.DirEntry
	add := func(name string, dir bool) {
		mode := uint32(syscall.S_IFREG)
		if dir {
			mode = syscall.S_IFDIR
		}
		ents = append(ents, fuse.DirEntry{Name: name, Mode: mode})
	}
	switch {
	case n.manifest != nil:
		e := n.reader(c).directory(datasetRelative(n.root, n.p), func(f dsFile) error { add(path.Base(f.Path), f.Dir); return nil })
		if e != nil {
			return nil, mountErr(e)
		}
	default:
		cursor := ""
		for {
			pg, e := n.m.listing(c, n.p, cursor)
			if e != nil {
				return nil, mountErr(e)
			}
			for _, v := range pg.Entries {
				if !hiddenComponent(v.Key) {
					add(v.Key, v.Dir)
				}
			}
			if pg.Next == "" {
				break
			}
			if cursor == pg.Next {
				return nil, syscall.EIO
			}
			cursor = pg.Next
		}
	}
	return fs.NewListDirStream(ents), 0
}

// Each open file tracks its own sequential stream. A seek outside the current
// window returns immediately to demand-sized reads.
type sequentialReads struct {
	mu                             sync.Mutex
	next, start, end, size, hinted int64
}

func (s *sequentialReads) windows(off, end, total int64) (int64, int64, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case off >= s.start && end <= s.end:
		// Includes out-of-order kernel reads of a window already in flight.
	case (off == s.next || off == s.end) && off != 0:
		s.size = min(8<<20, max(512<<10, 2*s.size, end-off))
		s.start, s.end = off, off+min(s.size, total-off)
	default:
		s.start, s.end, s.size, s.hinted, s.next = off, end, 0, 0, end
	}
	s.next = max(s.next, end)
	// Grow from one prediction to a rolling set of independent windows.
	// Once reservations are made the next kernel read starts at the first
	// unreserved byte. It never spends all lanes rejoining earlier requests.
	var bytes int64
	switch {
	case s.size >= block:
		bytes = 6 * block
	case s.size >= 4<<20:
		bytes = 4 * block
	case s.size >= 2<<20:
		bytes = 4<<20 + block
	case s.size > 0 && end >= s.end-s.size/2:
		bytes = 2 * s.size
	}
	return s.start, s.end, s.end + min(total-s.end, bytes)
}

func (s *sequentialReads) reserve(stop, until int64, submit func(int64, int64) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if stop != s.end {
		return
	}
	s.hinted = max(s.hinted, stop)
	for s.hinted < until {
		width := block
		if s.hinted == stop {
			width = min(width, s.size*2)
		}
		if width == 0 {
			return
		}
		end := s.hinted + min(width, until-s.hinted)
		if !submit(s.hinted, end) {
			return
		}
		s.hinted = end
	}
}

type mountHandle struct {
	n          *mountNode
	c          *Client
	stream     sequentialReads
	background atomic.Int32
	raw        Info
}

func sameMountObject(a, b Info) bool { return a.same(b) && a.Mtime == b.Mtime }

func (n *mountNode) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if flags&syscall.O_ACCMODE != syscall.O_RDONLY {
		return nil, 0, syscall.EROFS
	}
	c, ec := n.auth(ctx)
	if ec != 0 {
		return nil, 0, ec
	}
	var opts uint32
	if _, shared := c.h.shared(n.p); n.manifest != nil && !shared {
		opts = fuse.FOPEN_KEEP_CACHE
	}
	i := n.raw
	if n.manifest == nil {
		fresh, err := n.m.object(c, n.p)
		if err != nil {
			return nil, 0, mountErr(err)
		}
		if n.listed && !matchesListing(i, fresh) || !n.listed && !sameMountObject(i, fresh) {
			return nil, 0, syscall.ESTALE
		}
		i = fresh
	}
	return &mountHandle{n: n, c: c, raw: i}, opts, 0
}
func (h *mountHandle) Read(ctx context.Context, out []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	n, c := h.n, h.c
	if id, ok := caller(ctx); ok && id.pid != 0 {
		var ec syscall.Errno
		c, ec = n.auth(ctx)
		if ec != 0 {
			return nil, ec
		}
	}
	if n.manifest != nil {
		read, e := n.reader(c).readAt(n.file, out, off)
		if e != nil && !errors.Is(e, io.EOF) {
			return nil, mountErr(e)
		}
		return fuse.ReadResultData(out[:read]), 0
	}
	size := min(int64(len(out)), h.raw.Size-off)
	if size <= 0 {
		return fuse.ReadResultData(nil), 0
	}
	scope := mountScope(c, n.p)
	read := func(lo, hi int64) (fuse.ReadResult, syscall.Errno) {
		data, err := storedRange(c, n.m.cache, scope, n.p, h.raw, off, off+size, lo, hi)
		if err != nil {
			n.m.invalidateRead(c, n.p, h.raw)
			return nil, mountErr(err)
		}
		return fuse.ReadResultData(data), 0
	}
	end := off + size
	if n.m.cache.explicitRange(rangeIdentity(scope, n.p, h.raw), off, end, false) {
		return read(off, end)
	}
	// One GET for small objects accessed from the beginning. Explicit ranges and sparse reads above retain their bounds.
	if off == 0 && h.raw.Size <= 512<<10 && end >= min(h.raw.Size, 64<<10) {
		return read(0, h.raw.Size)
	}
	start, stop, ahead := h.stream.windows(off, end, h.raw.Size)
	if ahead > stop {
		budget := min(ahead-stop, n.m.cache.Budget/4)
		h.stream.reserve(stop, stop+budget, func(at, until int64) bool {
			if h.background.Load() >= 6 {
				return false
			}
			select {
			case n.m.aheadSlots <- struct{}{}:
			default:
				return false
			}
			select {
			case n.m.prefetchSlots <- struct{}{}:
			default:
				<-n.m.aheadSlots
				return false
			}
			h.background.Add(1)
			go func() {
				defer func() { h.background.Add(-1); <-n.m.prefetchSlots; <-n.m.aheadSlots }()
				if _, err := ranged(c, n.m.cache, scope, n.p, h.raw, at, until, at, until, true); err != nil {
					n.m.invalidateRead(c, n.p, h.raw)
				}
			}()
			return true
		})
	}
	return read(start, stop)
}
func (m *dsMount) listenHints(socket string) (net.Listener, error) {
	if e := os.MkdirAll(filepath.Dir(socket), 0755); e != nil {
		return nil, e
	}
	if st, e := os.Lstat(socket); e == nil {
		if st.Mode()&os.ModeSocket == 0 {
			return nil, fail("expected a Unix socket")
		}
		if e = os.Remove(socket); e != nil {
			return nil, e
		}
	}
	l, e := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if e != nil {
		return nil, e
	}
	perm := os.FileMode(0666)
	if m.personal != nil {
		perm = 0600
	}
	if e = os.Chmod(socket, perm); e != nil {
		l.Close()
		return nil, e
	}
	go func() {
		for {
			conn, e := l.AcceptUnix()
			if e != nil {
				return
			}
			go m.hint(conn)
		}
	}()
	return l, nil
}
func (m *dsMount) hint(conn *net.UnixConn) {
	defer conn.Close()
	result := dsHintResult{}
	defer func() { json.NewEncoder(conn).Encode(result) }()
	id, e := peerOwner(conn)
	if e != nil {
		return
	}
	c, e := m.client(id)
	if e != nil {
		result.Error = "access denied"
		return
	}
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var h dsHint
	if e = json.NewDecoder(io.LimitReader(conn, 1<<20)).Decode(&h); e != nil {
		result.Error = "invalid prefetch request"
		return
	}
	if !mountAllowed(c, h.Root) || path.Clean(h.Root) != h.Root || m.personal != nil && !covers(m.personal.Root, h.Root) {
		result.Error = "access denied"
		return
	}
	if h.Stats {
		s := m.cache.stats()
		result.Stats = &s
		result.Mountpoint = m.mountpoint
		result.TimeMode = m.timeMode
		return
	}
	count := len(h.Paths) + len(h.Ranges) + len(h.Directories)
	if count == 0 || count > 4096 {
		result.Error = "prefetch accepts 1..4096 files, directories or ranges"
		return
	}
	allowed := func(p string) bool {
		return safeRelative(p) && mountAllowed(c, path.Join(h.Root, p)) && !hiddenDatasetPath(path.Join(h.Root, p))
	}
	for _, p := range h.Paths {
		if !allowed(p) {
			result.Error = "invalid or inaccessible prefetch path"
			return
		}
	}
	for _, p := range h.Directories {
		if !allowed(p) {
			result.Error = "invalid or inaccessible prefetch directory"
			return
		}
	}
	for _, r := range h.Ranges {
		if !allowed(r.Path) || r.Offset < 0 || r.Length <= 0 {
			result.Error = "invalid or inaccessible prefetch range"
			return
		}
	}
	m.mu.Lock()
	if m.hints[id.uid] >= 8 {
		m.mu.Unlock()
		result.Error = "user prefetch queue full"
		return
	}
	m.hints[id.uid]++
	m.mu.Unlock()
	done := make(chan error, 1)
	work := func() {
		defer func() { m.mu.Lock(); m.hints[id.uid]--; m.mu.Unlock() }()
		plan, e := m.hintPlan(c, h)
		if e == nil {
			e = m.fetchPlan(c, plan, len(h.Ranges) > 0)
		}
		if e != nil {
			log.Printf("prefetch uid=%d: %v", id.uid, e)
		}
		done <- e
	}
	select {
	case m.jobs <- work:
		result.Accepted = count
	default:
		m.mu.Lock()
		m.hints[id.uid]--
		m.mu.Unlock()
		result.Error = "site prefetch queue full"
		return
	}
	if h.Wait {
		e = <-done
		if e != nil {
			result.Error = e.Error()
		} else {
			result.Complete = true
		}
	}
}

type hintSource struct {
	root string
	file dsFile
	raw  dsObject
}

// Every intermediate path is checked, including when the supplied root
// is a subdirectory inside a bundle. Metadata requests share in-flight work.
func (m *dsMount) hintSource(c *Client, full string, directory bool, direct *dsRead) (hintSource, error) {
	var src hintSource
	if !mountAllowed(c, full) || hiddenDatasetPath(full) {
		return src, fault("denied", "access denied")
	}
	d := direct
	if d == nil {
		prefix := ""
		parts := strings.Split(strings.TrimPrefix(full, "/"), "/")
		for i, name := range parts {
			prefix += "/" + name
			if i == len(parts)-1 && !directory {
				break
			}
			if c.h.space(prefix) {
				continue
			}
			var err error
			d, err = m.dataset(c, prefix)
			if err != nil && !isCode(err, "not_found") {
				return src, err
			}
			if d != nil {
				break
			}
		}
	}
	if d != nil {
		rel := datasetRelative(d.root, full)
		f, err := d.lookup(rel)
		if err != nil {
			return src, err
		}
		if f.Dir != directory {
			return src, fail("prefetch path type differs")
		}
		if directory {
			// Prime index pages without fetching member data or enumerating subtrees.
			return src, d.directory(rel, func(dsFile) error { return nil })
		}
		return hintSource{root: d.m.storage(d.root), file: f}, nil
	}
	if directory {
		pg, err := m.listing(c, full, "")
		if err == nil && len(pg.Entries) == 0 && !pg.MarkerObject {
			err = fault("not_found", "empty or missing directory")
		}
		return src, err
	}
	id, err := m.object(c, full)
	if err != nil {
		return src, err
	}
	src.raw = dsObject{Hash: id.SHA, ETag: id.ETag, Version: id.Version, Bytes: id.Size}
	return src, nil
}

func (m *dsMount) hintPlan(c *Client, h dsHint) ([]dsPlanned, error) {
	var direct *dsRead
	if !c.h.space(h.Root) && !hiddenDatasetPath(h.Root) {
		var err error
		direct, err = m.dataset(c, h.Root)
		if err != nil && !isCode(err, "not_found") {
			return nil, err
		}
	}
	dirs := map[string]bool{}
	files := map[string]int{}
	var names []string
	var items []dsHintRange
	seen := map[dsHintRange]bool{}
	add := func(r dsHintRange) error {
		if seen[r] {
			return nil
		}
		if dirs[r.Path] {
			return fail("file also requested as a directory")
		}
		if _, ok := files[r.Path]; !ok {
			files[r.Path] = len(names)
			names = append(names, r.Path)
		}
		seen[r] = true
		items = append(items, r)
		return nil
	}
	for _, p := range h.Directories {
		if !dirs[p] {
			dirs[p] = true
			names = append(names, p)
		}
	}
	for _, p := range h.Paths {
		if err := add(dsHintRange{Path: p}); err != nil {
			return nil, err
		}
	}
	for _, r := range h.Ranges {
		if err := add(r); err != nil {
			return nil, err
		}
	}
	resolved := make([]hintSource, len(names))
	worker := *c
	worker.jobs = min(8, max(1, cap(m.prefetchSlots)))
	if direct != nil {
		worker.jobs = min(worker.jobs, 4)
	}
	get := func(_ *Client, j int, _ *struct{}) error {
		p := names[j]
		m.prefetchSlots <- struct{}{}
		defer func() { <-m.prefetchSlots }()
		var err error
		resolved[j], err = m.hintSource(c, path.Join(h.Root, p), dirs[p], direct)
		return err
	}
	if err := pump(&worker, len(names), nil, get, nil); err != nil {
		return nil, err
	}
	var plan []dsPlanned
	var requested int64
	for _, r := range items {
		v := resolved[files[r.Path]]
		size := v.raw.Bytes
		if v.root != "" {
			size = v.file.Bytes
		}
		if r.Length == 0 {
			r.Length = size
		}
		if r.Offset < 0 || r.Length < 0 || r.Offset > size || r.Length > size-r.Offset {
			return nil, fail("prefetch range outside file")
		}
		if r.Length > m.cache.Budget-requested {
			return nil, fail("prefetch exceeds cache budget")
		}
		requested += r.Length
		if v.root != "" {
			plan = appendMemberRange(plan, v.root, v.file, r.Offset, r.Length)
		} else {
			plan = appendReadRange(plan, path.Join(h.Root, r.Path), v.raw, r.Offset, r.Length)
		}
	}
	if len(h.Ranges) > 0 {
		return mergeReadPlan(plan, 0), nil
	}
	return planHints(plan, m.cache.mergeGap(), m.cache.Budget), nil
}
func (m *dsMount) fetchPlan(c *Client, plan []dsPlanned, explicit bool) error {
	var wg sync.WaitGroup
	var mu sync.Mutex
	var first error
	next := 0
	for range min(cap(m.prefetchSlots), len(plan)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				if next == len(plan) || first != nil {
					mu.Unlock()
					return
				}
				r := plan[next]
				next++
				mu.Unlock()
				m.prefetchSlots <- struct{}{}
				_, e := ranged(c, m.cache, mountScope(c, r.key), r.key, r.object.info(), r.start, r.end, r.start, r.end, true)
				if explicit && e == nil {
					m.cache.explicitRange(rangeIdentity(mountScope(c, r.key), r.key, r.object.info()), r.start, r.end, true)
				}
				<-m.prefetchSlots
				if e != nil {
					mu.Lock()
					if first == nil {
						first = e
					}
					mu.Unlock()
					return
				}
			}
		}()
	}
	wg.Wait()
	return first
}
func runDatasetMount(args []string, o options) error { return serveMount(args, o, nil, nil, nil) }
func serveMount(args []string, o options, rec *mountRecord, remote *Client, report func() error) error {
	if len(args) != 1 || !filepath.IsAbs(args[0]) {
		return fail("use mount ABSOLUTE_DIRECTORY")
	}
	if rec == nil && os.Geteuid() != 0 {
		return rootRequired()
	}
	budget := 1024
	if rec != nil {
		budget = 256
	}
	mb, e := intOpt(o, "cache-mib", budget, 16, 1<<20)
	if e != nil {
		return e
	}
	workers, e := intOpt(o, "prefetch-jobs", 4, 1, 128)
	if e != nil {
		return e
	}
	ents, e := os.ReadDir(args[0])
	if e != nil {
		return e
	}
	if len(ents) > 0 {
		return fail("mount point must be empty")
	}
	m := &dsMount{mountpoint: filepath.Clean(args[0]), aheadSlots: make(chan struct{}, min(8, workers)), prefetchSlots: make(chan struct{}, workers), cache: newDatasetCache(int64(mb) << 20), pages: newPageCache(min(512<<20, max(8<<20, mb<<16))), users: map[uint32]*Client{}, hints: map[uint32]int{}, jobs: make(chan func(), 64)}
	m.timeMode = mountTime(o)
	r := &mountNode{m: m, p: "/", dir: true}
	name := "bucketport"
	if rec == nil {
		if _, err := m.client(owner{}); err != nil {
			return fail("station mount reader: %w", err)
		}
	} else {
		m.personal = rec
		m.session = remote
		name = rec.Name
		r.p = rec.Root
		r.uid = uint32(os.Getuid())
		if !remote.h.space(r.p) {
			d, rel, err := remote.findDataset(r.p)
			if err != nil {
				return err
			}
			if d != nil {
				if rel != "" {
					f, err := d.lookup(rel)
					if err != nil {
						return err
					}
					if !f.Dir {
						return fail("挂载源必须是目录")
					}
				}
				r.manifest = &d.m
				r.root = d.root
			} else {
				pg, err := remote.list(r.p, "", 1, true)
				if err != nil {
					return err
				}
				if len(pg.Entries) == 0 && !pg.MarkerObject {
					return fail("未找到可读的 OBS 目录")
				}
			}
		}
	}
	life := time.Second
	server, e := fs.Mount(args[0], r, &fs.Options{MountOptions: fuse.MountOptions{DisableReadDirPlus: true, AllowOther: rec == nil, Name: "bucketport", FsName: name, Options: []string{"ro", "nosuid", "nodev", "noexec", "default_permissions"}, DirectMount: rec == nil, MaxWrite: 128 << 10}, AttrTimeout: &life, EntryTimeout: &life, NullPermissions: true})
	if e != nil {
		return e
	}
	sock := o.v["socket"]
	if sock == "" {
		sock = hintSocket()
	}
	listener, e := m.listenHints(sock)
	if e != nil {
		server.Unmount()
		return e
	}
	defer listener.Close()
	if rec != nil {
		e = report()
	} else {
		e = notifyReady()
	}
	if e != nil {
		server.Unmount()
		return e
	}
	for range workers {
		go func() {
			for job := range m.jobs {
				job()
			}
		}()
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)
	go func() { <-signals; server.Unmount() }()
	server.Wait()
	return nil
}
