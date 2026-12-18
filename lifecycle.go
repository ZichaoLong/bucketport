package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"maps"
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
	Assets         map[string]string      `json:"assets_sha256,omitempty"`
	Pending        *installRecord         `json:"pending,omitempty"`
	AccountMarker  string                 `json:"account_marker,omitempty"`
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
	f, e := openSource(p)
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
	return installTo(system, bin, unit, receipt)
}
func installTo(system bool, bin, unit, receipt string) error {
	unlock, e := fileLock(receipt + ".lock")
	if e != nil {
		return e
	}
	defer unlock()
	var r installRecord
	if e = readJSON(receipt, &r); e != nil && !errors.Is(e, os.ErrNotExist) {
		return e
	}
	self, e := os.Executable()
	if e != nil {
		return e
	}
	data, e := os.ReadFile(self)
	if e != nil {
		return e
	}
	assets, e := assetFiles(system)
	if e != nil {
		return e
	}
	files := completionFiles(system)
	if r.Pending == nil {
		hooks, err := completionHooks(files)
		if err != nil {
			return err
		}
		next := r
		next.Assets = map[string]string{}
		for p, b := range assets {
			next.Assets[p] = hashString([]byte(b))
		}
		// Adopt only the byte-identical optional unit supplied with v1.
		if system && r.Assets == nil && r.CreatedAccount && present(mountUnitPath) {
			if h, err := fileHash(mountUnitPath); err == nil && h == next.Assets[mountUnitPath] {
				r.Assets = map[string]string{mountUnitPath: h}
			}
		}
		next.Hash = hashString(data)
		if unit != "" {
			next.UnitHash = hashString([]byte(unitText(system, bin)))
		}
		next.Completions = make(map[string]string)
		maps.Copy(next.Completions, r.Completions)
		for p, body := range files {
			next.Completions[p] = hashString([]byte(body))
		}
		next.Hooks = make(map[string]profileHook)
		maps.Copy(next.Hooks, r.Hooks)
		for p, line := range hooks {
			if _, ok := next.Hooks[p]; !ok {
				next.Hooks[p] = profileHook{line, !present(p)}
			}
		}
		if system && !next.CreatedAccount {
			next.AccountMarker = "Bucketport installer " + hexID()
		}
		// New paths must be unclaimed before the intent can authorize their contents.
		if _, e = installedFiles(bin, unit, r, next); e != nil {
			return e
		}
		if system && !next.CreatedAccount && exec.Command("id", "-u", "bucketport").Run() == nil {
			return fail("service account bucketport already exists outside this installation")
		}
		r.Pending = &next
		if e = writeJSON(receipt, r); e != nil {
			return e
		}
	}
	next := r.Pending
	if next.Hash != hashString(data) {
		return fail("installation is pending; retry with the same release package")
	}
	if _, e = installedFiles(bin, unit, r, *next); e != nil {
		return e
	}
	if system {
		if e = installAccount(next); e != nil {
			return e
		}
		if e = writeJSON(receipt, r); e != nil {
			return e
		}
	}
	if e = installAssets(assets, r, next, system); e != nil {
		return e
	}
	if e = writeAtomic(bin, data, 0755); e != nil {
		return e
	}
	bodies := map[string]string{}
	for _, body := range []string{bashCompletion, zshCompletion, psCompletion} {
		bodies[hashString([]byte(body))] = body
	}
	for p, digest := range next.Completions {
		body, ok := bodies[digest]
		if !ok {
			continue
		} // a retained completion from a previous shell
		if system {
			if e = os.MkdirAll(filepath.Dir(p), 0755); e != nil {
				return e
			}
		}
		if e = writeAtomic(p, []byte(body), 0644); e != nil {
			return e
		}
	}
	for p, h := range next.Hooks {
		if e = editProfile(p, h, true); e != nil {
			return e
		}
	}
	if unit != "" {
		if e = writeAtomic(unit, []byte(unitText(system, bin)), 0644); e != nil {
			return e
		}
		if managerReachable(system) {
			if e = systemctl(system, "daemon-reload"); e != nil {
				return e
			}
		}
	}
	return writeJSON(receipt, next)
}

// Return the exact hashes currently installed. During an interrupted install either
// the committed or the intended content can be present at each managed path.
func installedFiles(bin, unit string, committed, next installRecord) (installRecord, error) {
	out := next
	out.Completions = maps.Clone(next.Completions)
	check := func(p, before, after string) (string, error) {
		if p == "" {
			return after, nil
		}
		if _, err := os.Lstat(p); errors.Is(err, os.ErrNotExist) {
			return after, nil
		} else if err != nil {
			return "", err
		}
		actual, err := fileHash(p)
		if err != nil {
			return "", err
		}
		if actual != before && (committed.Pending == nil || actual != after) {
			return "", fail("preserving unmanaged or modified file: %s", p)
		}
		return actual, nil
	}
	var err error
	if out.Hash, err = check(bin, committed.Hash, next.Hash); err != nil {
		return out, err
	}
	if out.UnitHash, err = check(unit, committed.UnitHash, next.UnitHash); err != nil {
		return out, err
	}
	for p, h := range next.Completions {
		if out.Completions[p], err = check(p, committed.Completions[p], h); err != nil {
			return out, err
		}
	}
	out.Assets = maps.Clone(next.Assets)
	for p, h := range next.Assets {
		if out.Assets[p], err = check(p, committed.Assets[p], h); err != nil {
			return out, err
		}
	}
	for p, h := range committed.Assets {
		if _, ok := next.Assets[p]; !ok {
			if _, err = check(p, h, h); err != nil {
				return out, err
			}
		}
	}
	return out, nil
}

func installAccount(next *installRecord) error {
	u, err := user.Lookup("bucketport")
	if _, absent := err.(user.UnknownUserError); absent && !next.CreatedAccount {
		if out, e := exec.Command("useradd", "--system", "--user-group", "--home-dir", siteState, "--no-create-home", "--shell", "/usr/sbin/nologin", "--comment", next.AccountMarker, "bucketport").CombinedOutput(); e != nil {
			return fail("useradd: %s", out)
		}
		u, err = user.Lookup("bucketport")
	}
	if err != nil {
		return err
	}
	if next.CreatedAccount && u.Uid != next.UID || !next.CreatedAccount && (next.AccountMarker == "" || u.Name != next.AccountMarker) {
		return fail("service account identity differs from the installation receipt")
	}
	next.UID, next.CreatedAccount = u.Uid, true
	return nil
}
func safeRemove(p string) error {
	e := os.Remove(p)
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	return e
}
func removeEmpty(p string) { _ = syscall.Rmdir(p) }

var checkpointFile = regexp.MustCompile(`^[a-f0-9]{64}\.json(\.lock)?$`)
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
		if len(pieces) != 2 || !slices.Contains(checkpointKinds, pieces[0]) {
			return nil
		}
		if suffix, ok := strings.CutPrefix(d.Name(), ".lock-"); ok && validDigest(suffix, 1) {
			return safeRemove(p)
		}
		if !checkpointFile.MatchString(d.Name()) {
			return nil
		}
		return cleanCheckpoint(p, pieces[0])
	})
}
func guardFetchJournal(p, kind string) error {
	if (kind == "uploads" || kind == "bundle-builds" || kind == "tar-runs" || kind == "tar-jobs") && strings.HasSuffix(p, ".json") {
		var item struct{ ID, Generation string }
		if e := readJSON(p, &item); e != nil {
			return e
		}
		if item.ID != "" || item.Generation != "" {
			return fail("发现未完成任务，请在对应入口用 pending 处理")
		}
	}
	if (kind == "fetches" || kind == "streams") && strings.HasSuffix(p, ".json") {
		var cp fetchState
		if e := readJSON(p, &cp); e != nil {
			return e
		}
		if cp.ID != "" && cp.Published == nil {
			return fail("发现未完成的传输 obs:%s，请先恢复或用 pending 处理", cp.Path)
		}
	}
	return nil
}
func cleanCheckpoint(p, kind string) error {
	if err := guardFetchJournal(p, kind); err != nil {
		return err
	}
	var e error
	if kind == "downloads" && strings.HasSuffix(p, ".json") {
		var cp downloadState
		if e = readJSON(p, &cp); e != nil {
			return e
		}
		if cp.ObjectID != "" {
			if e = cleanDownloadLocator(filepath.Base(p), cp); e != nil {
				return e
			}
		} else if filepath.IsAbs(cp.Partial) && filepath.Base(cp.Partial) == ".bucketport-"+filepath.Base(p)+".part" {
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
		for _, name := range []string{"archives", "archive-cleanup", "downloads", "uploads", "moves", "tree-moves", "tree-progress", "dataset-builds", "bundle-builds", "runtime/bucketport", "runtime"} {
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
		if r.Pending != nil {
			r = *r.Pending
		}
		for p := range r.Assets {
			out = append(out, p)
		}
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
	return uninstallWithCleanup(system, purge, nil)
}

func uninstallWithCleanup(system, purge bool, clean func() error) error {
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
	committed := r
	if r.Pending != nil {
		r = *r.Pending
		if system && !r.CreatedAccount && r.AccountMarker != "" {
			if u, err := user.Lookup("bucketport"); err == nil && u.Name == r.AccountMarker {
				r.CreatedAccount, r.UID = true, u.Uid
			}
		}
	}
	actual, err := installedFiles(bin, unit, committed, r)
	if err != nil {
		return err
	}
	if system && r.CreatedAccount {
		u, er := user.Lookup("bucketport")
		if er == nil && u.Uid != r.UID {
			return fail("service account identity changed; preserving it")
		}
	}
	if clean != nil {
		if err := clean(); err != nil {
			return err
		}
	}
	if system && r.Assets[mountUnitPath] != "" && present(mountUnitPath) {
		if e := systemctl(true, "disable", "--now", "bucketport-mount.service"); e != nil {
			return e
		}
	}
	if present(unit) {
		b, e := os.ReadFile(unit)
		if e != nil || hashString(b) != actual.UnitHash {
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
		if h != actual.Hash {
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
	for p := range r.Assets {
		if e := safeRemove(p); e != nil {
			return e
		}
		root := resourceRoot(system)
		for dir := filepath.Dir(p); strings.HasPrefix(dir, root+string(filepath.Separator)); dir = filepath.Dir(dir) {
			removeEmpty(dir)
		}
	}
	if system && r.Assets[mountUnitPath] != "" {
		if e := systemctl(true, "daemon-reload"); e != nil {
			return e
		}
	}
	for p := range r.Completions {
		if e := safeRemove(p); e != nil {
			return e
		}
	}
	if !purge {
		if committed.Pending != nil {
			return writeJSON(receipt, r)
		}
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
