package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

const checkpointConfig = "/etc/bucketport/client.json"

var checkpointKinds = []string{"volume-exports", "volume-imports", "transfers", "transfer-index", "tar-runs", "tar-jobs", "streams", "fetches", "archives", "archive-cleanup", "downloads", "uploads", "moves", "tree-moves", "tree-progress", "dataset-builds", "bundle-builds"}

type checkpointLayout struct{ Pool, Active, Legacy string }

func checkpointLocations() (checkpointLayout, error) {
	legacy := stateDir()
	layout := checkpointLayout{Active: legacy, Legacy: legacy}
	if !linuxService {
		return layout, nil
	}
	cfg, err := clientSettingsFrom(checkpointConfig)
	if err != nil {
		return layout, err
	}
	mandatory := cfg.Managed && os.Getuid() != 0
	if !mandatory && filepath.IsAbs(os.Getenv("XDG_STATE_HOME")) {
		return layout, nil
	}
	if mandatory {
		account, e := user.LookupId(strconv.Itoa(os.Getuid()))
		if e != nil {
			return layout, e
		}
		layout.Legacy = filepath.Join(account.HomeDir, ".local", "state", "bucketport")
	}
	pool, err := checkpointRootFrom(checkpointConfig)
	if err != nil || pool == "" {
		return layout, err
	}
	dir := filepath.Join(pool, strconv.Itoa(os.Getuid()))
	if _, err = os.Lstat(dir); !mandatory && errors.Is(err, os.ErrNotExist) {
		return layout, nil
	}
	if err = checkAccountDir(dir, os.Getuid()); err != nil {
		return layout, err
	}
	if mandatory && cfg.RequireMount {
		if err = checkIsMount(dir); err != nil {
			return layout, err
		}
	}
	layout.Pool, layout.Active = pool, dir
	return layout, nil
}

func configuredPool() (string, error) {
	if !linuxService {
		return "", nil
	}
	return checkpointRootFrom(checkpointConfig)
}

type localClientSettings struct {
	Managed      bool `json:"managed"`
	RequireMount bool `json:"require_mounts"`

	Root          string `json:"checkpoint_root"`
	BundleScratch string `json:"bundle_scratch"`
	QuotaCommand  string `json:"quota_command"`
}

func clientSettingsFrom(config string) (localClientSettings, error) {
	var cfg localClientSettings
	err := readJSON(config, &cfg)
	if errors.Is(err, os.ErrPermission) {
		if _, parentErr := os.Stat(filepath.Dir(config) + string(os.PathSeparator) + "."); errors.Is(parentErr, os.ErrPermission) {
			return cfg, nil
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, fail("invalid %s: %v", config, err)
	}
	if cfg.Managed && (cfg.Root == "" || (filepath.Base(cfg.BundleScratch) != "{user}" && filepath.Base(cfg.BundleScratch) != "{uid}")) {
		return cfg, fail("managed storage requires checkpoint_root and a private bundle_scratch ending in {user} or {uid}")
	}
	for _, dir := range []string{cfg.Root, cfg.BundleScratch} {
		if dir != "" && (!filepath.IsAbs(dir) || dir != filepath.Clean(dir) || dir == "/") {
			return cfg, fail("invalid directory in %s", config)
		}
	}
	return cfg, nil
}
func checkpointRootFrom(config string) (string, error) {
	cfg, err := clientSettingsFrom(config)
	if err != nil || cfg.Root == "" {
		return "", err
	}
	if err = checkPool(cfg.Root); err != nil {
		return "", err
	}
	return cfg.Root, nil
}
func (c *Client) datasetTemp(prefix string) (string, error) {
	base := os.Getenv("BUCKETPORT_BUNDLE_TMPDIR")
	if linuxService {
		cfg, e := clientSettingsFrom(checkpointConfig)
		if e != nil {
			return "", e
		}
		managed := cfg.Managed && os.Getuid() != 0
		if managed || base == "" && c != nil && c.target.Profile == "system" && !cfg.Managed {
			base = cfg.BundleScratch
			if filepath.Base(base) == "{user}" || filepath.Base(base) == "{uid}" {
				parent := filepath.Dir(base)
				uid := strconv.Itoa(os.Getuid())
				name := uid
				if filepath.Base(base) == "{user}" {
					u, err := user.LookupId(uid)
					if err != nil {
						return "", err
					}
					name = u.Username
					if name == "" || name == "." || name == ".." || name != filepath.Base(name) {
						return "", fail("invalid account name")
					}
				}
				base = filepath.Join(parent, name)
				if managed {
					if e = checkPool(parent); e != nil {
						return "", e
					}
					if e = checkAccountDir(base, os.Getuid()); e != nil {
						return "", e
					}
					if cfg.RequireMount {
						if e = checkIsMount(parent); e != nil {
							return "", e
						}
					}
				}
			}
		}
	}
	if base != "" && !filepath.IsAbs(base) {
		return "", fail("bundle scratch must be an absolute directory")
	}
	dir, err := newScratch(base, prefix)
	return dir, spaceError(indexSpace, base, err)
}

// Only known journal files and the bounded lock set belong to Bucketport.
// Locate download partials through their ownership receipts when actually cleaning.
func checkpointFiles(dir string, locks bool) ([]string, error) {
	return scanCheckpointFiles(dir, locks, nil)
}

// Purge and migration require a complete inventory. An interactive cleanup
// can report individual unreadable entries and continue with healthy ones.
func scanCheckpointFiles(dir string, locks bool, retain func(string)) ([]string, error) {
	var out []string
	for _, kind := range checkpointKinds {
		sub := filepath.Join(dir, kind)
		st, err := os.Lstat(sub)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err == nil && !st.IsDir() {
			err = fail("expected checkpoint directory: %s", sub)
		}
		var entries []os.DirEntry
		if err == nil {
			entries, err = os.ReadDir(sub)
		}
		if err != nil {
			if retain != nil {
				retain(sub)
				continue
			}
			return nil, err
		}
		for _, entry := range entries {
			name := entry.Name()
			isLock := strings.HasPrefix(name, ".lock-") && validDigest(strings.TrimPrefix(name, ".lock-"), 1)
			if !checkpointFile.MatchString(name) && !(locks && isLock) {
				continue
			}
			if !entry.Type().IsRegular() {
				if retain != nil {
					retain(filepath.Join(sub, name))
					continue
				}
				return nil, fail("unexpected checkpoint entry: %s", name)
			}
			out = append(out, filepath.Join(sub, name))
		}
	}
	return out, nil
}

func migrateCheckpoints(layout checkpointLayout) error {
	files, err := checkpointFiles(layout.Legacy, false)
	if err != nil || len(files) == 0 {
		return err
	}
	unlock, err := checkpointLease(layout.Active, true)
	if err != nil {
		return err
	}
	defer unlock()
	release, err := checkpointLease(layout.Legacy, true)
	if err != nil {
		return err
	}
	defer release()
	files, err = checkpointFiles(layout.Legacy, false)
	if err != nil {
		return err
	}
	for _, old := range files {
		data, err := os.ReadFile(old)
		if err != nil {
			return err
		}
		dest := filepath.Join(layout.Active, filepath.Base(filepath.Dir(old)), filepath.Base(old))
		saved, err := os.ReadFile(dest)
		switch {
		case errors.Is(err, os.ErrNotExist):
			err = writeAtomic(dest, data, 0600)
		case err == nil && !bytes.Equal(saved, data):
			return fail("conflicting checkpoints at %s and %s", old, dest)
		}
		if err != nil {
			return err
		}
		if err = os.Remove(old); err != nil {
			return err
		}
	}
	return nil
}

func needsCheckpoint(args []string, o options) bool {
	_, checking := o.v["check-record"]
	return !o.b["dry-run"] && !checking && (args[0] == "cp" || args[0] == "mv" || args[0] == "sync")
}
func (c *Client) checkpointBase() string {
	if c.checkpoints != "" {
		return c.checkpoints
	}
	return stateDir()
}

func (c *Client) useCheckpoints() (func(), error) {
	if c.checkpoints != "" {
		return func() {}, nil
	}
	layout, err := checkpointLocations()
	if err != nil {
		return nil, err
	}
	unlockPool := func() {}
	if layout.Pool != "" {
		unlockPool, err = checkpointPoolLease(false)
		if err != nil {
			return nil, err
		}
		if err = migrateCheckpoints(layout); err != nil {
			unlockPool()
			return nil, spaceError(checkpointSpace, layout.Active, err)
		}
	} else if err = os.MkdirAll(layout.Active, 0700); err != nil {
		return nil, spaceError(checkpointSpace, layout.Active, err)
	}
	release, err := checkpointLease(layout.Active, false)
	if err != nil {
		unlockPool()
		return nil, spaceError(checkpointSpace, layout.Active, err)
	}
	c.checkpoints = layout.Active
	return func() { c.checkpoints = ""; release(); unlockPool() }, nil
}

// Clean checkpoint state only. The caller holds the exclusive scope lease.
func checkpointCleanup(dir string, dry bool) ([]string, error) {
	files, err := checkpointFiles(dir, true)
	if err != nil || dry {
		return files, err
	}
	for _, p := range files {
		if err = guardFetchJournal(p, filepath.Base(filepath.Dir(p))); err != nil {
			return nil, err
		}
	}
	for _, p := range files {
		if err = cleanCheckpoint(p, filepath.Base(filepath.Dir(p))); err != nil {
			return nil, err
		}
	}
	for _, kind := range checkpointKinds {
		removeEmpty(filepath.Join(dir, kind))
	}
	return files, nil
}

// Keep every existing scope leased until uninstall and checkpoint cleanup finish.
func cleanUserScopes(dirs []string, dry bool) (paths []string, release func(), err error) {
	var held []func()
	release = func() {
		for i := len(held) - 1; i >= 0; i-- {
			held[i]()
		}
	}
	for _, dir := range dirs {
		if _, e := os.Stat(dir); errors.Is(e, os.ErrNotExist) {
			continue
		} else if e != nil {
			release()
			return nil, nil, e
		}
		done, e := checkpointPurgeLease(dir, dry)
		if e != nil {
			release()
			return nil, nil, e
		}
		held = append(held, done)
	}
	for _, dir := range dirs {
		files, e := checkpointCleanup(dir, dry)
		if e != nil {
			release()
			return nil, nil, e
		}
		paths = append(paths, files...)
	}
	return paths, release, nil
}

func purgeCommand(system, only, dry bool) ([]string, error) {
	var out []string
	var scopeRelease, poolRelease func()
	defer func() {
		if scopeRelease != nil {
			scopeRelease()
		}
		if poolRelease != nil {
			poolRelease()
		}
		if !system && !only && !dry && scopeRelease != nil {
			removeEmpty(stateDir())
		}
	}()
	var pool string
	clean := func() error {
		var err error
		var files []string
		if system {
			if !dry && os.Geteuid() != 0 {
				return rootRequired()
			}
			pool, err = configuredPool()
			if err != nil || pool == "" {
				return err
			}
			poolRelease, err = checkpointPoolLease(true)
			if err != nil {
				return err
			}
			files, err = purgeManagedPool(pool, dry)
		} else {
			layout, e := checkpointLocations()
			if e != nil {
				return e
			}
			if layout.Pool != "" {
				poolRelease, err = checkpointPoolLease(false)
				if err != nil {
					return err
				}
			}
			dirs := []string{layout.Active}
			if layout.Legacy != layout.Active {
				dirs = append(dirs, layout.Legacy)
			}
			files, scopeRelease, err = cleanUserScopes(dirs, dry)
		}
		out = append(out, files...)
		return err
	}
	if only || dry {
		if err := clean(); err != nil {
			return nil, err
		}
	} else if err := uninstallWithCleanup(system, true, clean); err != nil {
		return nil, err
	}
	if !only {
		out = append(out, removalPaths(system, true)...)
		if pool != "" {
			out = append(out, checkpointConfig)
			if !dry {
				if err := safeRemove(checkpointConfig); err != nil {
					return nil, err
				}
				removeEmpty(filepath.Dir(checkpointConfig))
			}
		}
	}
	slices.Sort(out)
	if out == nil {
		out = []string{}
	}
	return out, nil
}

func busyCheckpoint(dir string, err error) error {
	if isSpaceError(err) {
		return err
	}
	return fmt.Errorf("checkpoint scope %s is busy or unavailable: %w", dir, err)
}

// On Unix an open file survives unlink, including during a database remap.
// Never recursively remove a path that someone could have recreated.
func detachIndex(dir, file string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	if e := os.Remove(file); e != nil {
		return e
	}
	return os.Remove(dir)
}
func closeScratch(dir, name string) {
	if runtime.GOOS == "windows" {
		if v, ok := scratchLocks.LoadAndDelete(dir); ok {
			_ = os.Remove(filepath.Join(dir, name))
			_ = v.(*os.File).Close()
			_ = os.Remove(filepath.Join(dir, ownerMarker))
		} else {
			return
		}
		_ = os.Remove(dir)
	}
}
