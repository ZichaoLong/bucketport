package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

type Request struct {
	Task      *taskRef `json:"task,omitempty"`
	Body      []byte   `json:"body,omitempty"`
	Mtime     string   `json:"mtime,omitempty"`
	After     string   `json:"after,omitempty"`
	MaxDepth  int      `json:"max_depth,omitempty"`
	PackID    string   `json:"pack_id,omitempty"`
	Seq       uint64   `json:"seq,omitempty"`
	V         int      `json:"v"`
	Op        string   `json:"op"`
	Path      string   `json:"path,omitempty"`
	To        string   `json:"to,omitempty"`
	Marker    string   `json:"marker,omitempty"`
	Limit     int      `json:"limit,omitempty"`
	Overwrite bool     `json:"overwrite,omitempty"`
	ArchiveV3 bool     `json:"archive_v3,omitempty"`
	Archive   bool     `json:"archive,omitempty"`
	SHA       string   `json:"sha256,omitempty"`
	MD5       string   `json:"md5,omitempty"`
	ID        string   `json:"upload,omitempty"`
	Number    int      `json:"number,omitempty"`
	Pieces    []Piece  `json:"parts,omitempty"`
	Expected  *Info    `json:"expected,omitempty"`
}
type Hello struct {
	Tasks          bool                  `json:"tasks,omitempty"`
	Registry       bool                  `json:"managed_bundles,omitempty"`
	Station        string                `json:"station,omitempty"`
	GroupSite      bool                  `json:"group_site,omitempty"`
	Shares         map[string]shareGrant `json:"shares,omitempty"`
	Manager        bool                  `json:"manager,omitempty"`
	DirectoryUsage bool                  `json:"directory_usage,omitempty"`
	Pack           bool                  `json:"pack,omitempty"`
	Home           string                `json:"home"`
	Realm          string                `json:"realm"`
	Admin          bool                  `json:"admin"`
	Site           bool                  `json:"site"`
	Version        int                   `json:"protocol"`
	DownloadLinks  bool                  `json:"download_links,omitempty"`
}
type Answer struct {
	Totals     usageReport   `json:"site_usage,omitempty"`
	Reclaiming int           `json:"reclaiming,omitempty"`
	Tasks      []taskView    `json:"tasks,omitempty"`
	Usage      *duPage       `json:"usage,omitempty"`
	Seq        uint64        `json:"seq,omitempty"`
	Location   *placement    `json:"location,omitempty"`
	Hello      *Hello        `json:"hello,omitempty"`
	Page       *Page         `json:"page,omitempty"`
	Info       *Info         `json:"object,omitempty"`
	Ticket     *Ticket       `json:"ticket,omitempty"`
	Link       *downloadLink `json:"link,omitempty"`
	ID         string        `json:"upload,omitempty"`
	Pieces     []Piece       `json:"parts,omitempty"`
	Error      *Fault        `json:"error,omitempty"`
}
type Session interface {
	Call(Request) (Answer, error)
	Close() error
}
type managedRegistry interface {
	resolveKey(string) (string, error)
	control(*Backend, Request) error
}
type Backend struct {
	meter            *siteMeter
	catalog          managedRegistry
	groupAccess      func() map[string]shareGrant
	rootHome         func(string) (string, error)
	mountReadOnly    bool
	cloud            *Cloud
	name, homePrefix string
	admin, site      bool
	memberHomes      func() ([]Info, error)
}

func (b *Backend) Close() error { return nil }
func (b *Backend) home() string { return "/home/" + b.name }
func (b *Backend) hello() Hello {
	_, tasks := b.catalog.(taskCoordinator)
	return Hello{
		Tasks:    tasks,
		Registry: b.catalog != nil, Station: digestID(b.cloud.profile.Region, b.cloud.profile.Bucket, b.cloud.profile.Prefix), Home: b.home(), Realm: digestID(locationID(b.cloud.profile), b.homePrefix),
		GroupSite: b.groupAccess != nil, Manager: b.manager(), Shares: b.grants(), Admin: b.admin, Site: b.site, Version: protocol, DownloadLinks: true, Pack: true, DirectoryUsage: true,
	}
}
func absolute(cwd, p string) (string, error) {
	if badChars(p) || len(p) > 4096 {
		return "", fail("invalid virtual path")
	}
	if p == "" {
		p = "."
	}
	if !strings.HasPrefix(p, "/") {
		p = path.Join(cwd, p)
	}
	return path.Clean(p), nil
}
func (b *Backend) resolve(p string, write, dir bool) (string, error) {
	marker := !dir && strings.HasSuffix(p, "/") && p != "/"
	if marker {
		p = strings.TrimSuffix(p, "/")
	}
	if !strings.HasPrefix(p, "/") || p != path.Clean(p) || badChars(p) {
		return "", fault("path", "expected canonical absolute virtual path")
	}
	base, logical := b.homePrefix, b.home()
	if b.site && (p == "/public" || strings.HasPrefix(p, "/public/")) {
		if write && !b.admin {
			return "", fault("denied", "公共目录 /public 仅管理员可写，请使用自己的目录 "+b.home()+"。")
		}
		base = b.cloud.profile.Prefix + "public/"
		logical = "/public"
	} else if b.site && b.manager() && strings.HasPrefix(p, "/home/") && !within(p, b.home()) {
		name, _, _ := strings.Cut(strings.TrimPrefix(p, "/home/"), "/")
		id, err := b.rootHome(name)
		if err != nil {
			return "", err
		}
		base = b.cloud.profile.Prefix + "users/" + id + "/"
		logical = "/home/" + name
	} else if b.site && spaceName(p) != "/home" {
		root := spaceName(p)
		if g, ok := b.grants()[root]; ok {
			if write && !g.Write {
				return "", fault("denied", "该共享目录只读")
			}
			base = b.cloud.profile.Prefix + "shares" + root + "/"
			logical = root
		}
	}
	if p != logical && !strings.HasPrefix(p, logical+"/") {
		return "", fault("denied", "该路径超出你的访问范围，请使用自己的目录 "+b.home()+"。")
	}
	suffix := strings.TrimPrefix(strings.TrimPrefix(p, logical), "/")
	if (!dir || marker) && suffix == "" {
		return "", fault("path", "expected an object below the directory")
	}
	key := base + suffix
	if (dir || marker) && suffix != "" {
		key += "/"
	}
	if b.catalog != nil {
		var e error
		key, e = b.catalog.resolveKey(key)
		if e != nil {
			return "", e
		}
	}
	if len(key) > 1024 {
		return "", fault("path", "OBS key exceeds 1024 bytes")
	}
	return key, nil
}
func (b *Backend) homesPage(r Request) (*Page, error) {
	homes := []Info{{Key: b.name, Dir: true}}
	if b.site && b.memberHomes != nil {
		var err error
		homes, err = b.memberHomes()
		if err != nil {
			return nil, fail("cannot list station members")
		}
	}
	return virtualPage(homes, r)
}
func virtualPage(homes []Info, r Request) (*Page, error) {
	start := 0
	if r.Marker != "" {
		raw, err := base64.RawURLEncoding.DecodeString(r.Marker)
		if err != nil || !nameRE.Match(raw) {
			return nil, fail("invalid home cursor")
		}
		index, found := slices.BinarySearchFunc(homes, string(raw), func(entry Info, name string) int { return strings.Compare(entry.Key, name) })
		start = index
		if found {
			start++
		}
	}
	limit := r.Limit
	if limit == 0 {
		limit = 500
	}
	if limit < 1 || limit > 1000 {
		return nil, fail("limit must be 1..1000")
	}
	stop := min(len(homes), start+limit)
	p := &Page{Entries: make([]Info, 0, stop-start)}
	p.Entries = append(p.Entries, homes[start:stop]...)
	if stop < len(homes) {
		p.Next = base64.RawURLEncoding.EncodeToString([]byte(homes[stop-1].Key))
	}
	return p, nil
}

func (b *Backend) Call(r Request) (a Answer, e error) {
	if b.mountReadOnly && !slices.Contains([]string{"hello", "stat", "ls", "get"}, r.Op) {
		return a, fault("denied", "read-only mount")
	}
	if r.V != 0 && r.V != protocol {
		return a, fail("unsupported protocol version")
	}
	if r.Op == "hello" {
		h := b.hello()
		a.Hello = &h
		return
	}
	if r.Op == "site-usage" || r.Op == "site-usage-refresh" {
		a.Totals, e = b.meter.report(b, r)
		return
	}
	if t, ok := b.catalog.(taskCoordinator); ok {
		if strings.HasPrefix(r.Op, "task-") {
			return t.action(b, r)
		}
		if e = t.guard(b, r); e != nil {
			return a, e
		}
		if r.Op == "start" || r.Op == "finish" || r.Op == "pack-finish" || r.Op == "abort" {
			defer func() {
				if e == nil || r.Op == "abort" && isCode(e, "not_found") {
					if err := t.multipart(b, r, a.ID); err != nil {
						if r.Op == "start" && a.ID != "" {
							if k, er := b.resolve(r.Path, true, false); er == nil {
								_ = b.cloud.abort(k, a.ID)
							}
						}
						e = err
					}
				}
			}()
		}
	}
	if r.Op == "ls" && r.Path == "/home" {
		a.Page, e = b.homesPage(r)
		return a, e
	}
	if r.Op == "ls" && r.Path == "/" {
		entries := []Info{{Key: "home", Dir: true}}
		if b.site {
			entries = append(entries, Info{Key: "public", Dir: true})
			for root := range b.grants() {
				entries = append(entries, Info{Key: strings.TrimPrefix(root, "/"), Dir: true})
			}
			slices.SortFunc(entries, func(a, b Info) int { return strings.Compare(a.Key, b.Key) })
		}
		a.Page, e = virtualPage(entries, r)
		return
	}
	if r.Op == "bundle-reserve" || r.Op == "bundle-release" || r.Op == "bundle-move" {
		if b.catalog == nil {
			return a, fail("no site registry")
		}
		return a, b.catalog.control(b, r)
	}
	if r.Op == "allow-write" {
		_, e = b.resolve(r.Path, true, true)
		return a, e
	}
	c := b.cloud
	write := slices.Contains([]string{"put", "start", "part", "parts", "finish", "pack-finish", "abort", "delete", "locate-write"}, r.Op)
	key, e := b.resolve(r.Path, write, r.Op == "ls" || r.Op == "pack-list" || r.Op == "du" || r.Op == "locate-dir")
	if e != nil {
		return a, e
	}
	if r.Mtime != "" && canonicalTime(r.Mtime) != r.Mtime {
		return a, fail("invalid modification time")
	}
	legacy := r.V != 0 && !r.ArchiveV3
	if legacy && (r.Archive || protectedShard(r.Path) && r.Op != "ls" || protectedShard(r.To)) {
		return a, fault("upgrade_required", "upgrade the client to Bucketport v0.4.0 or later to access archives")
	}
	if b.meter != nil && (r.Op == "put" || r.Op == "stat" || r.Op == "delete" || r.Op == "finish" || r.Op == "pack-finish") {
		defer func() { b.meter.observe(key, r, a, e) }()
	}
	switch r.Op {
	case "du":
		a.Usage, e = b.usagePage(key, r)
	case "locate", "locate-write", "locate-dir":
		a.Location = &placement{c.profile.Region, c.profile.Bucket, key}
	case "ls", "pack-list":
		marker := ""
		if r.Marker != "" {
			v, er := base64.RawURLEncoding.DecodeString(r.Marker)
			if er != nil {
				return a, fail("invalid cursor")
			}
			marker = string(v)
		}
		if r.After != "" {
			if r.Op != "ls" || marker != "" || !safeName(r.After) {
				return a, fail("invalid list start")
			}
			marker = key + r.After
		}
		delimiter := "/"
		if r.Op == "pack-list" {
			delimiter = ""
		}
		p, er := c.listKeys(key, marker, r.Limit, delimiter)
		if er != nil {
			return a, er
		}
		if legacy && protectedShard(r.Path) && (len(p.Entries) != 0 || p.Next != "") {
			return a, fault("upgrade_required", "upgrade the client to Bucketport v0.4.0 or later to access archives")
		}
		if p.Next != "" {
			p.Next = base64.RawURLEncoding.EncodeToString([]byte(p.Next))
		}
		a.Page = &p
	case "stat":
		var version string
		if r.Expected != nil {
			version = r.Expected.Version
		}
		i, er := c.headVersion(key, version)
		if er != nil {
			return a, er
		}
		if legacy && i.Archive {
			return a, fault("upgrade_required", "upgrade the client to Bucketport v0.4.0 or later to access archives")
		}
		a.Info = &i
	case "link":
		if _, shared := b.grants()[spaceName(r.Path)]; shared && !b.manager() {
			return a, fault("denied", "组共享文件不直接签发公开下载链接")
		}
		a.Link, e = c.downloadLink(key)
	case "get", "put", "part":
		h := map[string]string{}
		q := map[string]string{}
		method := "GET"
		if r.Op == "get" && r.Expected != nil {
			if !etagRE.MatchString(r.Expected.ETag) {
				return a, fail("invalid ETag")
			}
			h["If-Match"] = "\"" + r.Expected.ETag + "\""
			if r.Expected.Version != "" && r.Expected.Version != "null" {
				q["versionId"] = r.Expected.Version
			}
		}
		if r.Op != "get" {
			method = "PUT"
			h["Content-Type"] = "application/octet-stream"
			md, er := base64.StdEncoding.DecodeString(r.MD5)
			if er != nil || len(md) != 16 {
				return a, fail("invalid Content-MD5")
			}
			h["Content-MD5"] = r.MD5
			if r.Op == "put" {
				if !validDigest(r.SHA, 32) {
					return a, fail("invalid SHA-256")
				}
				if er = c.available(key, r.Overwrite); er != nil {
					return a, er
				}
				h["x-obs-meta-sha256"] = r.SHA
				if r.Mtime != "" {
					h["x-obs-meta-bucketport-mtime"] = r.Mtime
				}
				if r.Archive {
					h["x-obs-meta-bucketport-format"] = "indexed-tar-v2"
					if r.ArchiveV3 {
						h["x-obs-meta-bucketport-format"] = "archive-revisions-v3"
					}
				}
				if !r.Overwrite {
					h["x-obs-forbid-overwrite"] = "true"
				}
			}
			if r.Op == "part" {
				if !validID(r.ID) || r.Number < 1 || r.Number > 10000 {
					return a, fail("invalid multipart request")
				}
				q["uploadId"] = r.ID
				q["partNumber"] = strconv.Itoa(r.Number)
			}
		}
		url, _, er := c.signedURL(method, key, h, q, transferTicketTTL)
		if er != nil {
			return a, er
		}
		a.Ticket = &Ticket{URL: url, Headers: h}
	case "start":
		if r.SHA != "" && !validDigest(r.SHA, 32) {
			return a, fail("invalid SHA-256")
		}
		if r.PackID != "" && (!validDigest(r.PackID, 16) || r.SHA != "" || r.Overwrite) {
			return a, fail("invalid pack initiation")
		}
		a.ID, e = c.start(key, r.SHA, r.PackID, r.Overwrite, r.Mtime)
	case "parts", "finish", "pack-finish", "abort":
		if !validID(r.ID) {
			return a, fail("invalid upload ID")
		}
		switch r.Op {
		case "parts":
			a.Pieces, e = c.parts(key, r.ID)
		case "pack-finish":
			e = c.complete(key, r.ID, r.Pieces, false)
		case "finish":
			e = c.finish(key, r.ID, r.Pieces, r.Overwrite)
		default:
			e = c.abort(key, r.ID)
		}
	case "copy":
		dest, er := b.resolve(r.To, true, false)
		if er != nil {
			return a, er
		}
		if dest == key {
			return a, fail("source equals target")
		}
		i, er := c.head(key)
		if er != nil {
			return a, er
		}
		if r.Expected != nil && !i.same(*r.Expected) {
			return a, fault("conflict", "source changed")
		}
		e = c.copyFrom(c, key, dest, i, r.Overwrite)
		b.meter.observe(dest, r, Answer{Info: &i}, e)
	case "delete":
		e = c.del(key, r.Expected)
	default:
		return a, fail("unknown control operation")
	}
	return
}

func asFault(e error) *Fault {
	var f *Fault
	if errors.As(e, &f) {
		if f.Space != nil && e != f {
			// Preserve the affected member or task context in --json.
			copy := *f
			copy.Message = e.Error()
			return &copy
		}
		return f
	}
	return &Fault{Code: "error", Message: e.Error()}
}
func scanner(r io.Reader) *bufio.Scanner {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 8192), 8<<20)
	return s
}
func serveLoop(c io.ReadWriteCloser, b *Backend) { serveControl(c, b, nil, owner{}) }

func serveControl(c io.ReadWriteCloser, b *Backend, pool *fairPool, id owner) {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var write sync.Mutex
	defer func() { cancel(); wg.Wait(); c.Close() }()
	scan := scanner(c)
	enc := json.NewEncoder(c)
	outstanding := make(chan struct{}, 64)
	for scan.Scan() {
		var req Request
		if err := json.Unmarshal(scan.Bytes(), &req); err != nil || !utf8.Valid(scan.Bytes()) || req.V != protocol {
			return
		}
		outstanding <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-outstanding }()
			if pool != nil {
				release, e := pool.acquire(ctx, id)
				if e != nil {
					return
				}
				defer release()
			}
			a, e := b.Call(req)
			if e != nil {
				a = Answer{Error: asFault(e)}
			}
			a.Seq = req.Seq
			if b.site {
				result := "ok"
				if a.Error != nil {
					result = a.Error.Code
				}
				op := req.Op
				if len(op) > 20 || !nameRE.MatchString(op) {
					op = "invalid"
				}
				log.Printf("principal=%s op=%s path_id=%.16s result=%s", b.name, op, digestID(req.Path, req.To), result)
			}
			write.Lock()
			err := enc.Encode(a)
			write.Unlock()
			if err != nil {
				cancel()
				c.Close()
			}
		}()
	}
}
func personalBackend(alias string) (*Backend, error) {
	cfg, e := loadConfig()
	if e != nil {
		return nil, e
	}
	p, ok := cfg.Profiles[alias]
	if !ok {
		return nil, fail("unknown personal profile %q", alias)
	}
	file := cfg.Credentials[p.Credential]
	if file == "" {
		return nil, fail("bind credential reference %q on this machine", p.Credential)
	}
	k, e := readCredentials(file)
	if e != nil {
		return nil, e
	}
	c, e := openCloud(p, k, false)
	if e != nil {
		return nil, e
	}
	return &Backend{cloud: c, name: p.Home, homePrefix: p.Prefix, admin: true}, nil
}

// A single SSH stream carries concurrent control requests. Payloads travel over HTTPS.
type wire struct {
	in      io.WriteCloser
	closeFn func() error
	write   sync.Mutex
	mu      sync.Mutex
	next    uint64
	pending map[uint64]chan Answer
	err     error
}

func newWire(in io.WriteCloser, out io.Reader, closeFn func() error) *wire {
	w := &wire{in: in, closeFn: closeFn, pending: make(map[uint64]chan Answer)}
	go w.read(out)
	return w
}
func (w *wire) read(out io.Reader) {
	scan := scanner(out)
	var err error = fail("control connection ended")
	for scan.Scan() {
		var a Answer
		if !utf8.Valid(scan.Bytes()) || json.Unmarshal(scan.Bytes(), &a) != nil {
			err = fail("invalid control response")
			break
		}
		w.mu.Lock()
		ch := w.pending[a.Seq]
		delete(w.pending, a.Seq)
		w.mu.Unlock()
		if ch == nil {
			if a.Error != nil {
				err = a.Error
			}
			break
		}
		ch <- a
	}
	w.mu.Lock()
	w.err = err
	for k, ch := range w.pending {
		ch <- Answer{Error: asFault(err)}
		delete(w.pending, k)
	}
	w.mu.Unlock()
}
func (w *wire) ended() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err != nil
}
func (w *wire) Close() error { return w.closeFn() }
func (w *wire) Call(r Request) (Answer, error) {
	if !utf8.ValidString(r.Path) || !utf8.ValidString(r.To) {
		return Answer{}, fault("path", "virtual paths must be valid UTF-8")
	}
	w.mu.Lock()
	if w.err != nil {
		e := w.err
		w.mu.Unlock()
		return Answer{}, e
	}
	w.next++
	r.Seq = w.next
	r.V = protocol
	r.ArchiveV3 = true
	ch := make(chan Answer, 1)
	w.pending[r.Seq] = ch
	w.mu.Unlock()
	w.write.Lock()
	e := json.NewEncoder(w.in).Encode(r)
	w.write.Unlock()
	if e != nil {
		w.mu.Lock()
		delete(w.pending, r.Seq)
		w.mu.Unlock()
		return Answer{}, fail("control connection lost: %w", e)
	}
	a := <-ch
	if a.Error != nil {
		return a, a.Error
	}
	return a, nil
}
func socketSession(p string) (Session, error) {
	if !linuxService {
		return nil, clientOnly()
	}
	c, e := net.Dial("unix", p)
	if e != nil {
		return nil, e
	}
	return newWire(c, c, c.Close), nil
}
func remoteSession(host string) (Session, error) {
	cmd, e := sshCommand(host)
	if e != nil {
		return nil, e
	}
	return sshWire(cmd)
}
func validHost(host string) bool {
	return host != "" && !strings.HasPrefix(host, "-") && !strings.ContainsAny(host, " \t") && strings.IndexFunc(host, func(r rune) bool { return r < 32 || r == 127 }) < 0
}
func sshCommand(host string) (*exec.Cmd, error) {
	if !validHost(host) {
		return nil, fail("invalid SSH host alias")
	}
	return exec.Command("ssh", "-T", "-o", "ForwardAgent=no", "--", host, "/usr/local/bin/bucketport", "bridge"), nil
}
func sshWire(cmd *exec.Cmd) (Session, error) {
	cmd.Stderr = os.Stderr
	in, e := cmd.StdinPipe()
	if e != nil {
		return nil, e
	}
	out, e := cmd.StdoutPipe()
	if e != nil {
		return nil, e
	}
	if e = cmd.Start(); e != nil {
		return nil, e
	}
	return newWire(in, out, func() error { in.Close(); return cmd.Wait() }), nil
}
func bridge() error {
	c, e := net.DialUnix("unix", nil, &net.UnixAddr{Name: siteSocket, Net: "unix"})
	if e != nil {
		return e
	}
	defer c.Close()
	go func() { io.Copy(c, os.Stdin); c.CloseWrite() }()
	_, e = io.Copy(os.Stdout, c)
	return e
}
func selectedEntry(explicit entry, cfg Config, systemInstalled bool) (entry, error) {
	if explicit != (entry{}) {
		return explicit, explicit.validate()
	}
	if cfg.Default != nil {
		return *cfg.Default, cfg.Default.validate()
	}
	if systemInstalled {
		return entry{Profile: "system"}, nil
	}
	return entry{}, fail("请选择入口，运行 bucketport --host SSH_ALIAS 或 bucketport --profile NAME。保存默认入口见 bucketport help config default。")
}

func openClient(requested entry) (*Client, error) {
	target := requested
	if requested == (entry{}) {
		cfg, err := loadConfig()
		if err != nil {
			return nil, err
		}
		target, err = selectedEntry(requested, cfg, linuxService && present("/etc/systemd/system/bucketport.service"))
		if err != nil {
			return nil, err
		}
	} else if err := target.validate(); err != nil {
		return nil, err
	}

	var s Session
	var err error
	switch {
	case target.Host != "":
		s, err = remoteSession(target.Host)
	case target.Profile == "system":
		if !linuxService {
			err = clientOnly()
		} else {
			s, err = socketSession(siteSocket)
		}
	case target.Profile == "user-service":
		if !linuxService {
			err = clientOnly()
		} else {
			s, err = socketSession(userSocket())
		}
	default:
		s, err = personalBackend(target.Profile)
	}
	if err == nil {
		var c *Client
		c, err = client(s, target)
		if err == nil {
			return c, nil
		}
		s.Close()
	}
	return nil, fmt.Errorf("%s: %w", target.label(), err)
}
