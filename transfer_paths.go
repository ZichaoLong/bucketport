package main

import (
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

func sshAliases() map[string]bool {
	names := map[string]bool{}
	h, e := os.UserHomeDir()
	if e != nil {
		return names
	}
	raw, _ := os.ReadFile(filepath.Join(h, ".ssh", "config"))
	for _, line := range strings.Split(string(raw), "\n") {
		line, _, _ = strings.Cut(line, "#")
		f := strings.Fields(strings.Replace(line, "=", " ", 1))
		if len(f) > 1 && strings.EqualFold(f[0], "host") {
			for _, v := range f[1:] {
				if validHost(v) && !strings.ContainsAny(v, "!*?[]/:") {
					names[v] = true
				}
			}
		}
	}
	return names
}
func qualified(s string) (string, string, bool) {
	n, p, ok := strings.Cut(s, ":")
	return n, p, ok && strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "//") && validHost(n) && !strings.ContainsAny(n, "/\\") && n != "local" && n != "obs"
}
func namedEntry(n string) (entry, error) {
	cfg, e := loadConfig()
	if e != nil {
		return entry{}, e
	}
	_, profile := cfg.Profiles[n]
	profile = profile || n == "system" || n == "user-service"
	host := sshAliases()[n]
	if host && profile {
		return entry{}, fail("SSH 别名与 profile 同名 %q，请先更名", n)
	}
	if profile {
		return entry{Profile: n}, nil
	}
	if host {
		return entry{Host: n}, nil
	}
	return entry{}, fail("未登记的入口 %q，请先配置 profile 或 SSH Host 别名", n)
}
func namedBrowsePosition(a []string) int {
	switch docKey(a) {
	case "ls", "du", "stat", "cat", "head", "tail", "less", "link", "checksum":
		if len(a) == 2 {
			return 1
		}
	case "bundle info", "bundle verify", "bundle index", "bundle samples":
		if len(a) >= 3 {
			return 2
		}
	case "pending show", "pending discard":
		if len(a) == 3 {
			return 2
		}
	case "bundle import":
		if len(a) == 4 {
			return 3
		}
	case "bundle export":
		if len(a) == 4 {
			return 2
		}
	}
	return 0
}
func defaultEndpoint(a []string) string {
	if pos := namedBrowsePosition(a); pos > 0 {
		if n, _, ok := qualified(a[pos]); ok {
			return n
		}
	}
	if len(a) == 3 && (a[0] == "cp" || a[0] == "mv" || a[0] == "sync") {
		candidate := ""
		for _, s := range a[1:] {
			if strings.HasPrefix(s, "local:") {
				continue
			}
			n, _, ok := qualified(s)
			if !ok {
				return ""
			}
			if candidate == "" {
				candidate = n
			}
		}
		return candidate
	}
	return ""
}
func (p *syncPlan) excluded(rel string) bool {
	if p.excludeBase != "" {
		rel = path.Join(p.excludeBase, rel)
	}
	for _, pat := range p.opts.excludes {
		name := rel
		if !strings.Contains(pat, "/") {
			name = path.Base(rel)
		}
		if match, _ := path.Match(strings.Trim(pat, "/"), name); match {
			return true
		}
	}
	return false
}

// A pinned, read-only view lets the regular sync scanner, deletion guards
// and checksums operate on logical files, including empty directories.
type memberSession struct{ *dsRead }

func (s memberSession) Close() error { return nil }
func (s memberSession) Call(r Request) (Answer, error) {
	if r.Op != "stat" && r.Op != "ls" {
		return Answer{}, bundleReadOnly(s.root)
	}
	rel := datasetRelative(s.root, r.Path)
	f, e := s.lookup(rel)
	if e != nil {
		if r.Op == "ls" && isCode(e, "not_found") {
			return Answer{Page: &Page{}}, nil
		}
		return Answer{}, e
	}
	if r.Op == "stat" {
		if f.Dir {
			return Answer{}, fault("not_found", "directory")
		}
		return Answer{Info: &Info{Key: path.Base(f.Path), Size: f.Bytes, SHA: f.Hash, Mtime: f.Mtime}}, nil
	}
	if !f.Dir {
		return Answer{Page: &Page{}}, nil
	}
	pg, e := s.ls(rel, r.Marker, r.Limit)
	pg.MarkerObject = true
	return Answer{Page: &pg}, e
}
func memberClient(d *dsRead) *Client {
	c := *d.client
	d.cache = newDatasetCache(128 << 20)
	c.s = memberSession{d}
	c.virtual = d
	c.pages = map[string]cachedPage{}
	return &c
}
func (c *Client) memberRange(k string, i Info, from, to int64, w io.Writer) error {
	d := c.virtual
	f, err := d.lookup(datasetRelative(d.root, k))
	if err != nil {
		return err
	}
	if f.Hash != i.SHA || f.Bytes != i.Size || from < 0 || to >= i.Size {
		return fail("bundle member changed")
	}
	_, err = io.CopyN(w, io.NewSectionReader(&dsMemberReader{d: d, f: f}, from, to-from+1), to-from+1)
	return err
}
