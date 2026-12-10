package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

const unitName = "bucketport.service"

type installRecord struct {
	Completions    map[string]string      `json:"completion_sha256,omitempty"`
	Hooks          map[string]profileHook `json:"profile_hooks,omitempty"`
	UID            string                 `json:"created_uid,omitempty"`
	UnitHash       string                 `json:"unit_sha256,omitempty"`
	Hash           string                 `json:"binary_sha256"`
	CreatedAccount bool                   `json:"created_service_account"`
}

func installPaths(system bool) (bin, unit, receipt string) {
	if system {
		return exeSystem, "/etc/systemd/system/" + unitName, "/var/lib/bucketport-installer/install.json"
	}
	unit = ""
	if linuxService {
		unit = filepath.Join(userUnits(), unitName)
	}
	return userBin(), unit, filepath.Join(xdg("XDG_DATA_HOME", ".local/share"), "installer", "install.json")
}
func systemctl(system bool, args ...string) error {
	scope := "--user"
	if system {
		scope = "--system"
	}
	c := exec.Command("systemctl", append([]string{scope}, args...)...)
	c.Stdout = os.Stderr
	c.Stderr = os.Stderr
	return c.Run()
}
func managerReachable(system bool) bool {
	if system {
		return true
	}
	return exec.Command("systemctl", "--user", "show", "--property=Version", "--value").Run() == nil
}
func present(p string) bool { _, e := os.Lstat(p); return e == nil }
func fileHash(p string) (string, error) {
	f, e := os.Open(p)
	if e != nil {
		return "", e
	}
	defer f.Close()
	h := sha256.New()
	_, e = io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), e
}
func unitText(system bool, bin string) string {
	quoted := strconv.Quote(strings.ReplaceAll(bin, "%", "%%"))
	lines := []string{"# Managed by Bucketport", "[Unit]", "Description=Bucketport OBS control service", "After=network.target", "[Service]", "Type=notify", "UMask=0077", "Restart=on-failure", "RestartSec=3"}
	target := "default.target"
	if system {
		target = "multi-user.target"
		lines = append(lines, "User=bucketport", "Group=bucketport", "RuntimeDirectory=bucketport", "RuntimeDirectoryMode=0755", "StateDirectory=bucketport", "StateDirectoryMode=0700", "NoNewPrivileges=yes", "PrivateTmp=yes", "ProtectSystem=strict", "ProtectHome=yes", "LoadCredential=site.json:/etc/bucketport/site.json", "ExecStart="+quoted+" serve --system")
	} else {
		lines = append(lines, "ExecStart="+quoted+" serve --user")
	}
	lines = append(lines, "[Install]", "WantedBy="+target, "")
	return strings.Join(lines, "\n")
}
func install(system bool) error {
	if system && os.Geteuid() != 0 {
		return rootRequired()
	}
	bin, unit, receipt := installPaths(system)
	unlock, e := fileLock(receipt + ".lock")
	if e != nil {
		return e
	}
	defer unlock()
	var r installRecord
	if e = readJSON(receipt, &r); e != nil && !errors.Is(e, os.ErrNotExist) {
		return e
	}
	if present(bin) {
		actual, er := fileHash(bin)
		if er != nil {
			return er
		}
		if actual != r.Hash {
			return fail("existing unmanaged or modified executable: %s", bin)
		}
	}
	if present(unit) {
		b, er := os.ReadFile(unit)
		if er != nil || hashString(b) != r.UnitHash {
			return fail("existing unmanaged or modified unit: %s", unit)
		}
	}
	files := completionFiles(system)
	if e = verifyCompletions(files, r); e != nil {
		return e
	}
	hooks, e := completionHooks(files)
	if e != nil {
		return e
	}
	if system {
		exists := exec.Command("id", "-u", "bucketport").Run() == nil
		if exists && !r.CreatedAccount {
			return fail("service account bucketport already exists outside this installation")
		}
		if !exists {
			if out, er := exec.Command("useradd", "--system", "--user-group", "--home-dir", siteState, "--no-create-home", "--shell", "/usr/sbin/nologin", "bucketport").CombinedOutput(); er != nil {
				return fail("useradd: %s", out)
			}
			u, er := user.Lookup("bucketport")
			if er != nil {
				return er
			}
			r.UID = u.Uid
			r.CreatedAccount = true
			if e = writeJSON(receipt, r); e != nil {
				return e
			}
		}
	}
	self, e := os.Executable()
	if e != nil {
		return e
	}
	data, e := os.ReadFile(self)
	if e != nil {
		return e
	}
	if e = writeAtomic(bin, data, 0755); e != nil {
		return e
	}
	r.Hash = hashString(data)
	if linuxService {
		r.UnitHash = hashString([]byte(unitText(system, bin)))
	}
	if r.Completions == nil {
		r.Completions = map[string]string{}
	}
	for p, body := range files {
		r.Completions[p] = hashString([]byte(body))
	}
	if r.Hooks == nil {
		r.Hooks = map[string]profileHook{}
	}
	for p, line := range hooks {
		if _, ok := r.Hooks[p]; !ok {
			r.Hooks[p] = profileHook{line, !present(p)}
		}
	}
	if e = writeJSON(receipt, r); e != nil {
		return e
	}
	for p, body := range files {
		if system {
			if e = os.MkdirAll(filepath.Dir(p), 0755); e != nil {
				return e
			}
		}
		if e = writeAtomic(p, []byte(body), 0644); e != nil {
			return e
		}
	}
	for p := range hooks {
		if e = editProfile(p, r.Hooks[p], true); e != nil {
			return e
		}
	}
	if !linuxService {
		return nil
	}
	if e = writeAtomic(unit, []byte(unitText(system, bin)), 0644); e != nil {
		return e
	}
	// Direct personal mode also works on hosts without a user systemd manager.
	if !managerReachable(system) {
		return nil
	}
	return systemctl(system, "daemon-reload")
}
func safeRemove(p string) error {
	e := os.Remove(p)
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	return e
}
func removeEmpty(p string) { _ = syscall.Rmdir(p) }

var stateFile = regexp.MustCompile(`^([a-f0-9]{64}|[0-9]+)\.json(\.lock)?$`)

func cleanState(dir string) error {
	return filepath.WalkDir(dir, func(p string, d os.DirEntry, e error) error {
		if errors.Is(e, os.ErrNotExist) {
			return nil
		}
		if e != nil {
			return e
		}
		if d.IsDir() {
			return nil
		}
		rel, e := filepath.Rel(dir, p)
		if e != nil {
			return e
		}
		pieces := strings.Split(rel, string(filepath.Separator))
		if len(pieces) == 3 && pieces[0] == "members" && validDigest(pieces[1], 32) && (stateFile.MatchString(d.Name()) || d.Name() == "registry.lock") {
			return safeRemove(p)
		}
		if len(pieces) != 2 || !slices.Contains([]string{"archives", "archive-cleanup", "downloads", "uploads", "moves", "tree-moves", "tree-progress"}, pieces[0]) {
			return nil
		}
		if suffix, ok := strings.CutPrefix(d.Name(), ".lock-"); ok && validDigest(suffix, 1) {
			return safeRemove(p)
		}
		if !stateFile.MatchString(d.Name()) {
			return nil
		}
		if pieces[0] == "downloads" && strings.HasSuffix(p, ".json") {
			var cp downloadState
			if e = readJSON(p, &cp); e != nil {
				return e
			}
			if filepath.IsAbs(cp.Partial) && filepath.Base(cp.Partial) == ".bucketport-"+d.Name()+".part" {
				st, er := os.Lstat(cp.Partial)
				if er == nil && st.Mode().IsRegular() {
					m, err := pathIdentity(cp.Partial)
					if err != nil {
						return err
					}
					if m.Device == cp.Device && m.Inode == cp.Inode {
						if er = safeRemove(cp.Partial); er != nil {
							return er
						}
					}
				}
				if er != nil && !errors.Is(er, os.ErrNotExist) {
					return er
				}
			}
		}
		return safeRemove(p)
	})
}
func pruneEmpty(dir string) {
	if dir == siteState {
		members := filepath.Join(dir, "members")
		entries, _ := os.ReadDir(members)
		for _, entry := range entries {
			if entry.IsDir() && validDigest(entry.Name(), 32) {
				removeEmpty(filepath.Join(members, entry.Name()))
			}
		}
		removeEmpty(members)
	}
	if dir == stateDir() {
		for _, name := range []string{"archives", "archive-cleanup", "downloads", "uploads", "moves", "tree-moves", "tree-progress", "runtime/bucketport", "runtime"} {
			removeEmpty(filepath.Join(dir, name))
		}
	}
	removeEmpty(dir)
}
func removalPaths(system, purge bool) []string {
	bin, unit, receipt := installPaths(system)
	out := []string{bin}
	if unit != "" {
		out = append(out, unit)
	}
	var r installRecord
	if readJSON(receipt, &r) == nil {
		for p := range r.Completions {
			out = append(out, p)
		}
		for p := range r.Hooks {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	if purge {
		if system {
			out = append(out, siteState, filepath.Dir(siteConfig), filepath.Dir(receipt))
		} else {
			out = append(out, configDir(), stateDir(), cacheDir(), filepath.Dir(userSocket()), filepath.Dir(receipt))
		}
	}
	return out
}
func uninstall(system, purge bool) error {
	if system && os.Geteuid() != 0 {
		return rootRequired()
	}
	bin, unit, receipt := installPaths(system)
	release := func() {}
	if present(receipt) || present(receipt+".lock") {
		unlock, e := fileLock(receipt + ".lock")
		if e != nil {
			return e
		}
		release = sync.OnceFunc(unlock)
		defer release()
	}
	var r installRecord
	if e := readJSON(receipt, &r); e != nil && !errors.Is(e, os.ErrNotExist) {
		return e
	}
	if present(bin) {
		h, e := fileHash(bin)
		if e != nil {
			return e
		}
		if h != r.Hash {
			return fail("preserving unmanaged or modified executable")
		}
	}
	if e := verifyCompletions(r.Completions, r); e != nil {
		return e
	}
	if system && r.CreatedAccount {
		u, er := user.Lookup("bucketport")
		if er == nil && u.Uid != r.UID {
			return fail("service account identity changed; preserving it")
		}
	}
	if present(unit) {
		b, e := os.ReadFile(unit)
		if e != nil || hashString(b) != r.UnitHash {
			return fail("preserving unmanaged systemd unit")
		}
		if managerReachable(system) {
			if e = systemctl(system, "disable", "--now", unitName); e != nil {
				return e
			}
		}
		target := "default.target"
		if system {
			target = "multi-user.target"
		}
		link := filepath.Join(filepath.Dir(unit), target+".wants", unitName)
		if dest, er := filepath.EvalSymlinks(link); er == nil && dest == unit {
			if e = safeRemove(link); e != nil {
				return e
			}
		}
		if e = safeRemove(unit); e != nil {
			return e
		}
		if managerReachable(system) {
			if e = systemctl(system, "daemon-reload"); e != nil {
				return e
			}
		}
	}
	if present(bin) {
		h, e := fileHash(bin)
		if e != nil {
			return e
		}
		if h != r.Hash {
			return fail("preserving unmanaged or modified executable")
		}
		if e = safeRemove(bin); e != nil {
			return e
		}
	}
	for p, h := range r.Hooks {
		if e := editProfile(p, h, false); e != nil {
			return e
		}
	}
	for p := range r.Completions {
		if e := safeRemove(p); e != nil {
			return e
		}
	}
	if !purge {
		return nil
	}
	if system {
		for _, p := range []string{siteConfig, siteConfig + ".lock"} {
			if e := safeRemove(p); e != nil {
				return e
			}
		}
		removeEmpty("/etc/bucketport")
		if e := cleanState(siteState); e != nil {
			return e
		}
		pruneEmpty(siteState)
		if r.CreatedAccount && exec.Command("id", "-u", "bucketport").Run() == nil {
			if out, e := exec.Command("userdel", "bucketport").CombinedOutput(); e != nil {
				return fail("userdel: %s", out)
			}
		}
	} else {
		for _, p := range []string{"config.json", ".lock", "user-service.json"} {
			if e := safeRemove(filepath.Join(configDir(), p)); e != nil {
				return e
			}
		}
		pruneEmpty(configDir())
		if e := cleanState(stateDir()); e != nil {
			return e
		}
		pruneEmpty(stateDir())
		pruneEmpty(cacheDir())
		for _, p := range []string{userSocket(), userSocket() + ".lock"} {
			if e := safeRemove(p); e != nil {
				return e
			}
		}
		pruneEmpty(filepath.Dir(userSocket()))
	}
	if e := safeRemove(receipt); e != nil {
		return e
	}
	release()
	if e := safeRemove(receipt + ".lock"); e != nil {
		return e
	}
	removeEmpty(filepath.Dir(receipt))
	if !system {
		removeEmpty(filepath.Dir(filepath.Dir(receipt)))
	}
	return nil
}
func serviceCmd(action string, system bool, profile string) error {
	_, unit, _ := installPaths(system)
	if !present(unit) {
		return fail("install the corresponding service unit first")
	}
	if action == "enable" || action == "start" || action == "restart" {
		if system {
			if !present(siteConfig) {
				return fail("configure the system site first")
			}
		} else {
			p := filepath.Join(configDir(), "user-service.json")
			if profile == "" {
				_ = readJSON(p, &profile)
			}
			if profile == "" {
				return fail("select --profile for the personal service")
			}
			if _, e := personalBackend(profile); e != nil {
				return e
			}
			if e := writeJSON(p, profile); e != nil {
				return e
			}
		}
	}
	switch action {
	case "enable", "disable":
		return systemctl(system, action, "--now", unitName)
	case "start", "stop", "restart":
		return systemctl(system, action, unitName)
	case "status":
		return systemctl(system, "show", unitName, "--property=ActiveState,SubState,UnitFileState,MainPID")
	}
	return fail("unknown service action")
}

func serviceStatus(system bool) (map[string]string, error) {
	scope := "--user"
	if system {
		scope = "--system"
	}
	out, e := exec.Command("systemctl", scope, "show", unitName, "--property=LoadState,ActiveState,SubState,UnitFileState,MainPID").Output()
	if e != nil {
		return nil, e
	}
	result := map[string]string{}
	for line := range bytes.Lines(out) {
		k, v, ok := strings.Cut(strings.TrimSpace(string(line)), "=")
		if ok {
			result[k] = v
		}
	}
	return result, nil
}
