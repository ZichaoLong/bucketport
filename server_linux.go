package main

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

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

type siteMembers struct {
	catalog         *siteCatalog
	shares          map[string]Share
	dir             string
	admins, allowed []string
	lookup          func(uint32) (string, error)
}

func (m siteMembers) admits(uid uint32, name string) bool {
	return uid == 0 || len(m.allowed) == 0 || slices.Contains(m.admins, name) || slices.Contains(m.allowed, name)
}

func (m siteMembers) homes() ([]Info, error) {
	unlock, err := fileLock(filepath.Join(m.dir, "registry.lock"))
	if err != nil {
		return nil, err
	}
	records, err := readBindings(m.dir)
	unlock()
	if err != nil {
		return nil, err
	}
	var homes []Info
	for key, b := range records {
		n, _ := strconv.ParseUint(key, 10, 32) // readBindings validated the UID.
		uid := uint32(n)
		if !m.admits(uid, b.Name) {
			continue
		}
		if name, err := m.lookup(uid); err == nil && name == b.Name {
			homes = append(homes, Info{Key: name, Dir: true, UID: &uid})
		}
	}
	slices.SortFunc(homes, func(a, b Info) int { return strings.Compare(a.Key, b.Key) })
	return homes, nil
}

func (m siteMembers) member(c *Cloud, uid uint32) (*Backend, error) {
	name, e := m.lookup(uid)
	if !m.admits(uid, name) {
		return nil, fault("denied", "此账户无权访问该站点，请联系站点管理员。")
	}
	if e != nil {
		return nil, e
	}
	file := filepath.Join(m.dir, strconv.FormatUint(uint64(uid), 10)+".json")
	unlock, e := fileLock(filepath.Join(filepath.Dir(file), "registry.lock"))
	if e != nil {
		return nil, e
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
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
	unlock()
	unlock = nil
	backend := &Backend{groupAccess: m.rights(uid, name), cloud: c, name: name, homePrefix: c.profile.Prefix + "users/" + b.ID + "/", admin: uid == 0 || slices.Contains(m.admins, name), site: true, memberHomes: m.homes}
	if m.catalog != nil {
		if err := m.catalog.bind(strconv.FormatUint(uint64(uid), 10), b); err != nil {
			return nil, err
		}
		backend.catalog = m.catalog
		backend.meter = m.catalog.meter
	}
	if uid == 0 {
		backend.rootHome = m.managedHomes()
	}
	return backend, nil
}
func serve(system bool, profile string) error {
	socket := userSocket()
	var c *Cloud
	var personal *Backend
	var registry siteMembers
	limits := defaultLimits()
	var control *fairPool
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
		if cfg.Limits != (Limits{}) {
			limits = cfg.Limits
		}
		if e = limits.validate(); e != nil {
			return e
		}
		control = newPool(limits.ControlUID, limits.ControlUID, limits.ControlTotal)
		realm := digestID(cfg.Store.Region, cfg.Store.Bucket, cfg.Store.Prefix)
		if err := validateShares(cfg.Shares); err != nil {
			return err
		}
		registry = siteMembers{dir: filepath.Join(siteState, "members", realm), admins: cfg.Admins, allowed: cfg.Members, lookup: loginName, shares: cfg.Shares}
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
	if system {
		registry.catalog, e = openCatalog(c, filepath.Base(registry.dir), registry.dir, registry.shares)
		if e != nil {
			return e
		}
		defer registry.catalog.db.Close()
		registry.catalog.meter = newMeter(filepath.Join(registry.dir, "usage.cache"), c.profile.Prefix)
		defer registry.catalog.meter.run()()
		defer registry.catalog.startCollector()()
	}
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
	if system {
		admission, err := startAdmission(limitSocket, limits, control)
		if err != nil {
			return err
		}
		defer admission.Close()
		mountReader, err := startMountReader(runtimePath("mount-read.sock"), registry, c, control)
		if err != nil {
			return err
		}
		defer mountReader.Close()
	}
	if e = notifyReady(); e != nil {
		return e
	}
	for {
		conn, er := l.AcceptUnix()
		if er != nil {
			return er
		}
		go func() {
			id, err := peerOwner(conn)
			uid := id.uid
			b := personal
			if err == nil {
				if system {
					b, err = registry.member(c, uid)
				} else if uid != uint32(os.Getuid()) {
					err = fault("denied", "个人服务只允许所属账户连接。")
				}
			}
			if err != nil {
				json.NewEncoder(conn).Encode(Answer{Error: asFault(err)})
				conn.Close()
				return
			}
			serveControl(conn, b, control, id)
		}()
	}
}

func notifyReady() error {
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
	return nil
}
