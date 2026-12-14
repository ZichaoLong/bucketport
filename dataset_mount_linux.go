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
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

type mountDescriptor struct {
	manifest dsManifest
	expires  time.Time
}
type dsMount struct {
	descriptors   map[string]mountDescriptor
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
	c := *base
	c.pages = map[string]cachedPage{}
	c.delegate = &id
	return &c, nil
}
func (m *dsMount) dataset(c *Client, root string) (*dsRead, error) {
	if !mountAllowed(c, root) {
		return nil, fault("denied", "access denied")
	}
	scope := c.h.Realm
	if within(root, "/public") {
		scope = "site-public"
	}
	key := scope + "\x00" + root
	m.mu.Lock()
	cached, ok := m.descriptors[key]
	m.mu.Unlock()
	if ok && time.Now().Before(cached.expires) {
		return &dsRead{root: root, m: cached.manifest, client: c, scope: scope, cache: m.cache, pages: m.pages}, nil
	}
	d, e := openDataset(c, root, m.cache, m.pages)
	if e != nil {
		return nil, e
	}
	// File reads only need the root of the member index. Large sampling catalogs
	// are streamed by dataset samples and never occupy the descriptor cache.
	d.m.SamplePages = nil
	m.mu.Lock()
	if len(m.descriptors) >= 256 {
		for k := range m.descriptors {
			delete(m.descriptors, k)
			break
		}
	}
	m.descriptors[key] = mountDescriptor{d.m, time.Now().Add(10 * time.Second)}
	m.mu.Unlock()
	return d, nil
}

func privatePath(p string) bool { return strings.HasPrefix(p, "/home/") }
func mountAllowed(c *Client, p string) bool {
	return p == "/" || p == "/home" || within(p, "/public") || within(p, c.h.Home)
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
	root     string
	manifest *dsManifest
	file     dsFile
	raw      Info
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
	scope := c.h.Realm
	if within(n.p, "/public") {
		scope = "site-public"
	}
	return &dsRead{demand: true, root: n.root, m: *n.manifest, client: c, cache: n.m.cache, pages: n.m.pages, scope: scope}
}
func (n *mountNode) mode() uint32 {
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
func (n *mountNode) attr(a *fuse.Attr) {
	a.Mode = n.mode()
	a.Uid = n.uid
	a.Nlink = 1
	if n.dir {
		a.Nlink = 2
		return
	}
	a.Size = uint64(n.raw.Size)
	if n.manifest != nil {
		a.Size = uint64(n.file.Bytes)
	}
	a.Blocks = (a.Size + 511) / 512
}
func (n *mountNode) Getattr(ctx context.Context, _ fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	if _, ec := n.auth(ctx); ec != 0 {
		return ec
	}
	n.attr(&out.Attr)
	if n.manifest != nil {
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
	if !mountAllowed(c, p) {
		return nil, syscall.EACCES
	}
	if n.manifest != nil {
		out.SetEntryTimeout(5 * time.Minute)
		out.SetAttrTimeout(5 * time.Minute)
		if prev := n.GetChild(name); prev != nil {
			v := prev.Operations().(*mountNode)
			v.attr(&out.Attr)
			return prev, 0
		}
	}
	v := &mountNode{m: n.m, p: p}
	if privatePath(p) {
		v.uid = c.delegate.uid
	}
	switch {
	case n.manifest != nil:
		f, e := n.reader(c).lookup(datasetRelative(n.root, p))
		if e != nil {
			return nil, mountErr(e)
		}
		v.file, v.dir, v.manifest, v.root = f, f.Dir, n.manifest, n.root
	case n.p == "/" || n.p == "/home":
		if p != "/public" && p != "/home" && p != c.h.Home {
			return nil, syscall.ENOENT
		}
		v.dir = true
	default:
		i, e := c.stat(p)
		if e == nil {
			v.raw = i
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
		pg, e := c.list(p, "", 1, true)
		if e != nil {
			return nil, mountErr(e)
		}
		if len(pg.Entries) == 0 && !pg.MarkerObject {
			return nil, syscall.ENOENT
		}
		v.dir = true
	}
	v.attr(&out.Attr)
	if prev := n.GetChild(name); prev != nil {
		old := prev.Operations().(*mountNode)
		if old.uid == v.uid && old.dir == v.dir && old.root == v.root && ((v.manifest != nil && old.manifest != nil && v.manifest.Root == old.manifest.Root) || (v.manifest == nil && old.manifest == nil && (v.dir || v.raw.same(old.raw)))) {
			return prev, 0
		}
	}
	return n.NewInode(ctx, v, fs.StableAttr{Mode: v.mode() & syscall.S_IFMT}), 0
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
	case n.p == "/home":
		add(path.Base(c.h.Home), true)
	case n.manifest != nil:
		e := n.reader(c).directory(datasetRelative(n.root, n.p), func(f dsFile) error { add(path.Base(f.Path), f.Dir); return nil })
		if e != nil {
			return nil, mountErr(e)
		}
	default:
		cursor := ""
		for {
			pg, e := c.list(n.p, cursor, 1000, true)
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

type mountHandle struct {
	n *mountNode
	c *Client
}

func (n *mountNode) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if flags&syscall.O_ACCMODE != syscall.O_RDONLY {
		return nil, 0, syscall.EROFS
	}
	c, ec := n.auth(ctx)
	if ec != 0 {
		return nil, 0, ec
	}
	var opts uint32
	if n.manifest != nil {
		opts = fuse.FOPEN_KEEP_CACHE
	}
	return &mountHandle{n, c}, opts, 0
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
	size := min(int64(len(out)), n.raw.Size-off)
	if size <= 0 {
		return fuse.ReadResultData(nil), 0
	}
	scope := c.h.Realm
	if within(n.p, "/public") {
		scope = "site-public"
	}
	data, e := n.m.cache.read(scope+"\x00"+n.p+"\x00"+n.raw.ETag+"\x00"+n.raw.Version, off, off+size, func(lo, hi int64) ([]byte, error) {
		p := make([]byte, hi-lo)
		return p, c.readBlockInto(n.p, n.raw, lo, p, nil)
	})
	if e != nil {
		return nil, mountErr(e)
	}
	return fuse.ReadResultData(data), 0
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
	if e = os.Chmod(socket, 0666); e != nil {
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
	if !mountAllowed(c, h.Root) || path.Clean(h.Root) != h.Root {
		result.Error = "access denied"
		return
	}
	if h.Stats {
		s := m.cache.stats()
		result.Stats = &s
		return
	}
	if len(h.Paths) == 0 || len(h.Paths) > 4096 {
		result.Error = "prefetch accepts 1..4096 relative paths"
		return
	}
	for _, p := range h.Paths {
		if !safeRelative(p) {
			result.Error = "invalid relative path"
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
		d, e := m.dataset(c, h.Root)
		if e == nil {
			var files []dsFile
			var requested int64
			seen := map[string]bool{}
			for _, p := range h.Paths {
				if seen[p] {
					continue
				}
				seen[p] = true
				f, err := d.lookup(p)
				if err != nil {
					e = err
					break
				}
				if f.Dir {
					e = fail("prefetch requires files")
					break
				}
				if f.Bytes > max(m.cache.Budget, 64<<20)-requested {
					e = fail("prefetch request exceeds cache budget")
					break
				}
				requested += f.Bytes
				files = append(files, f)
			}
			if e == nil {
				e = m.fetchPlan(d, planDatasetReads(files, m.cache.mergeGap()))
			}
		}
		if e != nil {
			log.Printf("prefetch uid=%d: %v", id.uid, e)
		}
		done <- e
	}
	select {
	case m.jobs <- work:
		result.Accepted = len(h.Paths)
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
func (m *dsMount) fetchPlan(d *dsRead, plan []dsPlanned) error {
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
				_, e := d.span(dsExtent{Object: r.object, At: r.start, Bytes: r.end - r.start}, 0, r.end-r.start)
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
func runDatasetMount(args []string, o options) error {
	if len(args) != 1 || !filepath.IsAbs(args[0]) {
		return fail("use mount ABSOLUTE_DIRECTORY")
	}
	if os.Geteuid() != 0 {
		return rootRequired()
	}
	mb, e := intOpt(o, "cache-mib", 1024, 16, 1<<20)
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
	m := &dsMount{descriptors: map[string]mountDescriptor{}, prefetchSlots: make(chan struct{}, workers), cache: newDatasetCache(int64(mb) << 20), pages: newPageCache(min(512<<20, max(8<<20, mb<<16))), users: map[uint32]*Client{}, hints: map[uint32]int{}, jobs: make(chan func(), 64)}
	if _, err := m.client(owner{}); err != nil {
		return fail("station mount reader: %w", err)
	}
	r := &mountNode{m: m, p: "/", dir: true}
	life := time.Second
	server, e := fs.Mount(args[0], r, &fs.Options{MountOptions: fuse.MountOptions{AllowOther: true, Name: "bucketport", FsName: "bucketport", Options: []string{"ro", "nosuid", "nodev", "noexec", "default_permissions"}, DirectMount: true, MaxWrite: 128 << 10}, AttrTimeout: &life, EntryTimeout: &life, NullPermissions: true})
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
	if e = notifyReady(); e != nil {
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
