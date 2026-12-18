package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const version = "4.2.0"
const protocol = 3
const siteConfig = "/etc/bucketport/site.json"

func runtimePath(name string) string {
	base := os.Getenv("BUCKETPORT_RUNTIME_DIR")
	if base == "" {
		base = "/run/bucketport"
	}
	return filepath.Join(base, name)
}

var siteSocket = runtimePath("control.sock")

const siteState = "/var/lib/bucketport"
const exeSystem = "/usr/local/bin/bucketport"

var nameRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,95}$`)
var csvFieldRE = regexp.MustCompile(`[^a-zA-Z0-9]`)
var locationRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,100}$`)

type Profile struct {
	Region     string `json:"region"`
	Bucket     string `json:"bucket"`
	Prefix     string `json:"prefix"`
	Home       string `json:"home"`
	Credential string `json:"credential"`
}
type Config struct {
	Jobs        int                `json:"jobs,omitempty"`
	Profiles    map[string]Profile `json:"profiles"`
	Credentials map[string]string  `json:"credentials,omitempty"`
	Default     *entry             `json:"default,omitempty"`
}

// A saved selection belongs to this client. An SSH alias and a personal
// profile may have the same spelling.
type entry struct {
	Profile string `json:"profile,omitempty"`
	Host    string `json:"host,omitempty"`
}

func (e *entry) UnmarshalJSON(data []byte) error {
	// v0.4 saved only the profile name.
	var saved entry
	if len(data) > 0 && data[0] == '"' {
		if err := json.Unmarshal(data, &saved.Profile); err != nil {
			return err
		}
	} else {
		type plain entry
		if err := json.Unmarshal(data, (*plain)(&saved)); err != nil {
			return err
		}
	}
	*e = saved
	return nil
}

func (e entry) validate() error {
	if e.Host != "" && e.Profile == "" {
		if !validHost(e.Host) {
			return fail("invalid SSH host alias %q", e.Host)
		}
		return nil
	}
	if e.Host == "" && nameRE.MatchString(e.Profile) {
		return nil
	}
	return fail("choose exactly one of --profile NAME and --host SSH_ALIAS")
}

func (e entry) label() string {
	if e.Host != "" {
		return "system@" + e.Host
	}
	return e.Profile
}

type Site struct {
	Shares   map[string]Share `json:"shares,omitempty"`
	Limits   Limits           `json:"limits"`
	Identity Credentials      `json:"identity"`
	Store    Profile          `json:"store"`
	Admins   []string         `json:"admins"`
	Members  []string         `json:"members,omitempty"`
}
type Credentials struct{ AK, SK string }

func fail(f string, a ...any) error { return fmt.Errorf(f, a...) }
func homeDir() string {
	if h, err := os.UserHomeDir(); err == nil && filepath.IsAbs(h) {
		return h
	}
	if u, err := user.Current(); err == nil && filepath.IsAbs(u.HomeDir) {
		return u.HomeDir
	}
	fmt.Fprintln(os.Stderr, "bucketport: no home directory found for this account")
	os.Exit(1)
	return ""
}
func xdg(env, def string) string {
	p := os.Getenv(env)
	if !filepath.IsAbs(p) {
		p = filepath.Join(homeDir(), def)
	}
	return filepath.Join(p, "bucketport")
}
func configDir() string { return xdg("XDG_CONFIG_HOME", ".config") }
func stateDir() string  { return xdg("XDG_STATE_HOME", ".local/state") }
func cacheDir() string  { return xdg("XDG_CACHE_HOME", ".cache") }
func userBin() string   { return filepath.Join(homeDir(), ".local", "bin", executableName) }
func userUnits() string { return filepath.Join(filepath.Dir(configDir()), "systemd/user") }
func userSocket() string {
	p := os.Getenv("XDG_RUNTIME_DIR")
	if !filepath.IsAbs(p) {
		p = filepath.Join(stateDir(), "runtime")
	}
	return filepath.Join(p, "bucketport", "control.sock")
}
func currentName() string {
	u, e := user.Current()
	if e != nil {
		return strconv.Itoa(os.Getuid())
	}
	name := filepath.Base(u.Username)
	if !nameRE.MatchString(name) {
		return "personal"
	}
	return name
}
func hexID() string {
	var b [16]byte
	if _, e := rand.Read(b[:]); e != nil {
		panic(e)
	}
	return hex.EncodeToString(b[:])
}
func digestID(values ...string) string {
	b, _ := json.Marshal(values)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
func writeAtomic(p string, b []byte, mode os.FileMode) error {
	dir := filepath.Dir(p)
	if e := os.MkdirAll(dir, 0700); e != nil {
		return e
	}
	f, e := os.CreateTemp(dir, ".bp-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if e = f.Chmod(mode); e != nil {
		return e
	}
	if _, e = f.Write(b); e != nil {
		return e
	}
	if e = f.Sync(); e != nil {
		return e
	}
	if e = f.Close(); e != nil {
		return e
	}
	return replaceFile(f.Name(), p)
}
func writeJSON(p string, v any) error {
	b, e := json.MarshalIndent(v, "", "  ")
	if e != nil {
		return e
	}
	return writeAtomic(p, append(b, '\n'), 0600)
}
func readJSON(p string, v any) error {
	b, e := os.ReadFile(p)
	if e != nil {
		return e
	}
	if !utf8.Valid(b) {
		return fail("JSON file contains invalid UTF-8: %s", p)
	}
	return json.Unmarshal(b, v)
}
func fileLock(p string) (func(), error) { return fileLockWith(p, lockFile) }
func fileLockWith(p string, acquire func(*os.File) error) (func(), error) {
	if e := os.MkdirAll(filepath.Dir(p), 0700); e != nil {
		return nil, e
	}
	f, e := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	if e = acquire(f); e != nil {
		f.Close()
		return nil, e
	}
	return func() { f.Close() }, nil
}
func loadConfig() (Config, error) {
	c := Config{Profiles: map[string]Profile{}, Credentials: map[string]string{}}
	e := readJSON(filepath.Join(configDir(), "config.json"), &c)
	if errors.Is(e, os.ErrNotExist) {
		e = nil
	}
	if c.Profiles == nil {
		c.Profiles = map[string]Profile{}
	}
	if c.Credentials == nil {
		c.Credentials = map[string]string{}
	}
	return c, e
}
func editConfig(f func(*Config) error) error {
	unlock, e := fileLock(filepath.Join(configDir(), ".lock"))
	if e != nil {
		return e
	}
	defer unlock()
	c, e := loadConfig()
	if e != nil {
		return e
	}
	if e = f(&c); e != nil {
		return e
	}
	return writeJSON(filepath.Join(configDir(), "config.json"), c)
}
func (p Profile) validate() error {
	if !locationRE.MatchString(p.Region) || strings.Contains(p.Region, ".") || !locationRE.MatchString(p.Bucket) || strings.Contains(p.Bucket, "..") {
		return fail("invalid OBS region or bucket")
	}
	if !nameRE.MatchString(p.Home) || !nameRE.MatchString(p.Credential) {
		return fail("invalid home or credential alias")
	}
	if p.Prefix != "" && !strings.HasSuffix(p.Prefix, "/") {
		return fail("OBS prefix must end in /")
	}
	for _, s := range strings.Split(strings.TrimSuffix(p.Prefix, "/"), "/") {
		if p.Prefix != "" && (s == "" || s == "." || s == ".." || badChars(s)) {
			return fail("invalid base prefix")
		}
	}
	return nil
}
func badChars(s string) bool {
	return !utf8.ValidString(s) || strings.ContainsAny(s, "\\") || strings.IndexFunc(s, func(r rune) bool { return r < 32 || r == 127 }) >= 0
}
func parseRoot(uri string) (string, string, error) {
	v, ok := strings.CutPrefix(uri, "obs://")
	if !ok {
		return "", "", fail("root must be obs://bucket/prefix/")
	}
	bucket, prefix, _ := strings.Cut(v, "/")
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return bucket, prefix, nil
}
func parseCredentials(r io.Reader) (Credentials, error) {
	data, e := io.ReadAll(io.LimitReader(r, 1<<20))
	if e != nil {
		return Credentials{}, e
	}
	rows, e := csv.NewReader(strings.NewReader(strings.TrimPrefix(string(data), "\ufeff"))).ReadAll()
	if e != nil || len(rows) != 2 {
		return Credentials{}, fail("credential CSV must contain a header and one identity")
	}
	fields := map[string]string{}
	for i, k := range rows[0] {
		k = strings.ToLower(csvFieldRE.ReplaceAllString(k, ""))
		fields[k] = strings.TrimSpace(rows[1][i])
	}
	c := Credentials{fields["accesskeyid"], fields["secretaccesskey"]}
	if c.AK == "" || c.SK == "" {
		return c, fail("credential CSV requires Access Key Id and Secret Access Key")
	}
	return c, nil
}
func readCredentials(p string) (Credentials, error) {
	f, e := os.Open(p)
	if e != nil {
		return Credentials{}, e
	}
	defer f.Close()
	return parseCredentials(f)
}
