package main

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

type Request struct {
	V         int     `json:"v"`
	Op        string  `json:"op"`
	Path      string  `json:"path,omitempty"`
	To        string  `json:"to,omitempty"`
	Marker    string  `json:"marker,omitempty"`
	Limit     int     `json:"limit,omitempty"`
	Overwrite bool    `json:"overwrite,omitempty"`
	SHA       string  `json:"sha256,omitempty"`
	MD5       string  `json:"md5,omitempty"`
	ID        string  `json:"upload,omitempty"`
	Number    int     `json:"number,omitempty"`
	Pieces    []Piece `json:"parts,omitempty"`
	Expected  *Info   `json:"expected,omitempty"`
}
type Hello struct {
	Home    string `json:"home"`
	Realm   string `json:"realm"`
	Admin   bool   `json:"admin"`
	Site    bool   `json:"site"`
	Version int    `json:"protocol"`
}
type Answer struct {
	Location *placement `json:"location,omitempty"`
	Hello    *Hello     `json:"hello,omitempty"`
	Page     *Page      `json:"page,omitempty"`
	Info     *Info      `json:"object,omitempty"`
	Ticket   *Ticket    `json:"ticket,omitempty"`
	ID       string     `json:"upload,omitempty"`
	Pieces   []Piece    `json:"parts,omitempty"`
	Error    *Fault     `json:"error,omitempty"`
}
type Session interface {
	Call(Request) (Answer, error)
	Close() error
}
type Backend struct {
	cloud            *Cloud
	name, homePrefix string
	admin, site      bool
}

func (b *Backend) Close() error { return nil }
func (b *Backend) home() string { return "/home/" + b.name }
func (b *Backend) hello() Hello {
	return Hello{b.home(), digestID(locationID(b.cloud.profile), b.homePrefix), b.admin, b.site, protocol}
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
			return "", fault("denied", "public space is read-only")
		}
		base = b.cloud.profile.Prefix + "public/"
		logical = "/public"
	}
	if p != logical && !strings.HasPrefix(p, logical+"/") {
		return "", fault("denied", "path is outside your namespace")
	}
	suffix := strings.TrimPrefix(strings.TrimPrefix(p, logical), "/")
	if !dir && suffix == "" {
		return "", fault("path", "expected an object below the directory")
	}
	key := base + suffix
	if (dir || marker) && suffix != "" {
		key += "/"
	}
	if len(key) > 1024 {
		return "", fault("path", "OBS key exceeds 1024 bytes")
	}
	return key, nil
}
func (b *Backend) Call(r Request) (a Answer, e error) {
	if r.V != 0 && r.V != protocol {
		return a, fail("unsupported protocol version")
	}
	if r.Op == "hello" {
		h := b.hello()
		a.Hello = &h
		return
	}
	if r.Op == "ls" && (r.Path == "/" || r.Path == "/home") {
		entries := []Info{{Key: b.name, Dir: true}}
		if r.Path == "/" {
			entries = []Info{{Key: "home", Dir: true}}
			if b.site {
				entries = append(entries, Info{Key: "public", Dir: true})
			}
		}
		a.Page = &Page{Entries: entries}
		return
	}
	if r.Op == "allow-write" {
		_, e = b.resolve(r.Path, true, true)
		return a, e
	}
	c := b.cloud
	write := slices.Contains([]string{"put", "start", "part", "parts", "finish", "abort", "delete", "locate-write"}, r.Op)
	key, e := b.resolve(r.Path, write, r.Op == "ls" || r.Op == "locate-dir")
	if e != nil {
		return a, e
	}
	switch r.Op {
	case "locate", "locate-write", "locate-dir":
		a.Location = &placement{c.profile.Region, c.profile.Bucket, key}
	case "ls":
		marker := ""
		if r.Marker != "" {
			v, er := base64.RawURLEncoding.DecodeString(r.Marker)
			if er != nil {
				return a, fail("invalid cursor")
			}
			marker = string(v)
		}
		p, er := c.list(key, marker, r.Limit)
		if er != nil {
			return a, er
		}
		if p.Next != "" {
			p.Next = base64.RawURLEncoding.EncodeToString([]byte(p.Next))
		}
		a.Page = &p
	case "stat":
		i, er := c.head(key)
		if er != nil {
			return a, er
		}
		a.Info = &i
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
		t, er := c.ticket(method, key, h, q)
		if er != nil {
			return a, er
		}
		a.Ticket = &t
	case "start":
		if r.SHA != "" && !validDigest(r.SHA, 32) {
			return a, fail("invalid SHA-256")
		}
		a.ID, e = c.start(key, r.SHA, r.Overwrite)
	case "parts", "finish", "abort":
		if !validID(r.ID) {
			return a, fail("invalid upload ID")
		}
		switch r.Op {
		case "parts":
			a.Pieces, e = c.parts(key, r.ID)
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
	case "delete":
		e = c.del(key, r.Expected)
	default:
		return a, fail("unknown control operation")
	}
	return
}

type binding struct {
	Name string `json:"name"`
	ID   string `json:"id"`
}

func loginName(uid uint32) (string, error) {
	id := strconv.FormatUint(uint64(uid), 10)
	if u, e := user.LookupId(id); e == nil && nameRE.MatchString(u.Username) {
		return u.Username, nil
	}
	// Static Linux binaries can still resolve NSS/LDAP identities through the host.
	b, e := exec.Command("/usr/bin/getent", "passwd", id).Output()
	if e != nil {
		return "", fail("unregistered Linux account")
	}
	fields := strings.Split(strings.TrimSpace(string(b)), ":")
	if len(fields) < 7 || fields[2] != id || !nameRE.MatchString(fields[0]) {
		return "", fail("invalid passwd record")
	}
	return fields[0], nil
}
func member(c *Cloud, uid uint32, admins []string) (*Backend, error) {
	name, e := loginName(uid)
	if e != nil {
		return nil, e
	}
	realm := digestID(c.profile.Region, c.profile.Bucket, c.profile.Prefix)
	file := filepath.Join(siteState, "members", realm, strconv.FormatUint(uint64(uid), 10)+".json")
	unlock, e := fileLock(filepath.Join(filepath.Dir(file), "registry.lock"))
	if e != nil {
		return nil, e
	}
	defer unlock()
	var b binding
	e = readJSON(file, &b)
	if errors.Is(e, os.ErrNotExist) {
		b = binding{name, hexID()}
		e = writeJSON(file, b)
	}
	if e != nil {
		return nil, e
	}
	if b.Name != name || !validDigest(b.ID, 16) {
		return nil, fail("account binding changed; administrator must rebind")
	}
	return &Backend{c, name, c.profile.Prefix + "users/" + b.ID + "/", uid == 0 || slices.Contains(admins, name), true}, nil
}
func peerUID(c *net.UnixConn) (uint32, error) {
	raw, e := c.SyscallConn()
	if e != nil {
		return 0, e
	}
	var id *syscall.Ucred
	var inner error
	e = raw.Control(func(fd uintptr) {
		id, inner = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	})
	if e != nil {
		return 0, e
	}
	if inner != nil {
		return 0, inner
	}
	return id.Uid, nil
}
func asFault(e error) *Fault {
	var f *Fault
	if errors.As(e, &f) {
		return f
	}
	return &Fault{"error", e.Error()}
}
func scanner(r io.Reader) *bufio.Scanner {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 8192), 8<<20)
	return s
}
func serveLoop(c io.ReadWriteCloser, b *Backend) {
	defer c.Close()
	scan := scanner(c)
	enc := json.NewEncoder(c)
	for scan.Scan() {
		var req Request
		var a Answer
		e := json.Unmarshal(scan.Bytes(), &req)
		if e == nil && req.V != protocol {
			e = fail("incompatible protocol version")
		}
		if e == nil {
			a, e = b.Call(req)
		}
		if e != nil {
			a = Answer{Error: asFault(e)}
		}
		if b.site {
			result := "ok"
			if a.Error != nil {
				result = a.Error.Code
			}
			sop := req.Op
			if len(sop) > 20 || !nameRE.MatchString(sop) {
				sop = "invalid"
			}
			log.Printf("principal=%s op=%s path_id=%.16s result=%s", b.name, sop, digestID(req.Path, req.To), result)
		}
		if enc.Encode(a) != nil {
			return
		}
	}
}
func serve(system bool, profile string) error {
	socket := userSocket()
	var c *Cloud
	var personal *Backend
	var admins, members []string
	if system {
		var cfg Site
		if e := readJSON(func() string {
			if d := os.Getenv("CREDENTIALS_DIRECTORY"); d != "" {
				return filepath.Join(d, "site.json")
			}
			return siteConfig
		}(), &cfg); e != nil {
			return e
		}
		if cfg.Identity.AK == "" || cfg.Identity.SK == "" {
			return fail("system credential bundle is incomplete")
		}
		var e error
		c, e = openCloud(cfg.Store, cfg.Identity, true)
		if e != nil {
			return e
		}
		admins = cfg.Admins
		members = cfg.Members
		socket = siteSocket
	} else {
		var e error
		personal, e = personalBackend(profile)
		if e != nil {
			return e
		}
	}
	if e := os.MkdirAll(filepath.Dir(socket), 0700); e != nil {
		return e
	}
	unlock, e := fileLock(socket + ".lock")
	if e != nil {
		return e
	}
	defer unlock()
	if st, er := os.Lstat(socket); er == nil {
		if st.Mode()&os.ModeSocket == 0 {
			return fail("existing socket path is not a socket")
		}
		if e = os.Remove(socket); e != nil {
			return e
		}
	}
	l, e := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if e != nil {
		return e
	}
	defer l.Close()
	mode := os.FileMode(0600)
	if system {
		mode = 0666
	}
	if e = os.Chmod(socket, mode); e != nil {
		return e
	}
	if notify := os.Getenv("NOTIFY_SOCKET"); notify != "" {
		n, er := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: notify, Net: "unixgram"})
		if er != nil {
			return er
		}
		_, er = n.Write([]byte("READY=1"))
		n.Close()
		if er != nil {
			return er
		}
	}
	for {
		conn, er := l.AcceptUnix()
		if er != nil {
			return er
		}
		go func() {
			uid, err := peerUID(conn)
			b := personal
			if err == nil {
				if system {
					if len(members) > 0 && uid != 0 {
						name, er := loginName(uid)
						if er != nil || !slices.Contains(admins, name) && !slices.Contains(members, name) {
							err = fault("denied", "not a member of this site")
						}
					}
					if err == nil {
						b, err = member(c, uid, admins)
					}
				} else if uid != uint32(os.Getuid()) {
					err = fail("different UID")
				}
			}
			if err != nil {
				json.NewEncoder(conn).Encode(Answer{Error: asFault(err)})
				conn.Close()
				return
			}
			serveLoop(conn, b)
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
	return &Backend{c, p.Home, p.Prefix, true, false}, nil
}

type wire struct {
	in      io.WriteCloser
	reader  *bufio.Scanner
	closeFn func() error
}

func (w *wire) Close() error { return w.closeFn() }
func (w *wire) Call(r Request) (Answer, error) {
	r.V = protocol
	var a Answer
	if e := json.NewEncoder(w.in).Encode(r); e != nil {
		return a, fail("control connection lost: %w", e)
	}
	if !w.reader.Scan() {
		return a, fail("control connection ended")
	}
	if e := json.Unmarshal(w.reader.Bytes(), &a); e != nil {
		return a, fail("invalid control response")
	}
	if a.Error != nil {
		return a, a.Error
	}
	return a, nil
}
func socketSession(p string) (Session, error) {
	c, e := net.Dial("unix", p)
	if e != nil {
		return nil, e
	}
	return &wire{c, scanner(c), c.Close}, nil
}
func remoteSession(host string) (Session, error) {
	if strings.HasPrefix(host, "-") || host == "" || strings.ContainsAny(host, " \t\r\n") {
		return nil, fail("invalid SSH host alias")
	}
	cmd := exec.Command("ssh", "-T", "-o", "ForwardAgent=no", "--", host, "/usr/local/bin/bucketport", "bridge")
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
	return &wire{in, scanner(out), func() error { in.Close(); return cmd.Wait() }}, nil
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
func openSession(alias, host string) (Session, string, error) {
	if host != "" {
		if alias != "" && alias != "system" {
			return nil, "", fail("--host selects the remote system service")
		}
		s, e := remoteSession(host)
		return s, "system@" + host, e
	}
	if alias == "" {
		c, e := loadConfig()
		if e != nil {
			return nil, "", e
		}
		alias = c.Default
		if alias == "" {
			if _, e = os.Stat("/etc/systemd/system/bucketport.service"); e == nil {
				alias = "system"
			} else if _, ok := c.Profiles["personal"]; ok {
				alias = "personal"
			} else if len(c.Profiles) == 1 {
				for k := range c.Profiles {
					alias = k
				}
			} else {
				alias = "system"
			}
		}
	}
	switch alias {
	case "system":
		s, e := socketSession(siteSocket)
		return s, alias, e
	case "user-service":
		s, e := socketSession(userSocket())
		return s, alias, e
	}
	s, e := personalBackend(alias)
	return s, alias, e
}
