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
func serve(system bool, profile string) error {
	socket := userSocket()
	var c *Cloud
	var personal *Backend
	var admins, members []string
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
	if system {
		admission, err := startAdmission(limitSocket, limits, control)
		if err != nil {
			return err
		}
		defer admission.Close()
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
			id, err := peerOwner(conn)
			uid := id.uid
			b := personal
			if err == nil {
				if system {
					if len(members) > 0 && uid != 0 {
						name, er := loginName(uid)
						if er != nil || !slices.Contains(admins, name) && !slices.Contains(members, name) {
							err = fault("denied", "此账户无权访问该站点，请联系站点管理员。")
						}
					}
					if err == nil {
						b, err = member(c, uid, admins)
					}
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
