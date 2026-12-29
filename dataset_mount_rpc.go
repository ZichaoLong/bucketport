package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

type dsHintRange struct {
	Path   string `json:"path"`
	Offset int64  `json:"offset"`
	Length int64  `json:"length"`
}
type dsHint struct {
	Directories []string      `json:"directories,omitempty"`
	Ranges      []dsHintRange `json:"ranges,omitempty"`
	Root        string        `json:"root"`
	Paths       []string      `json:"paths"`
	Wait        bool          `json:"wait"`
	Stats       bool          `json:"stats,omitempty"`
}
type dsHintResult struct {
	Mountpoint string           `json:"mountpoint,omitempty"`
	TimeMode   string           `json:"time,omitempty"`
	Accepted   int              `json:"accepted"`
	Complete   bool             `json:"complete"`
	Error      string           `json:"error,omitempty"`
	Stats      *dsCacheCounters `json:"cache,omitempty"`
}

func hintSocket() string {
	if s := os.Getenv("BUCKETPORT_PREFETCH_SOCKET"); s != "" {
		return s
	}
	return "/run/bucketport-mount/prefetch.sock"
}

type mountRecord struct {
	TimeMode string `json:"time,omitempty"`
	Name     string `json:"name"`
	Dir      string `json:"dir"`
	Target   entry  `json:"target"`
	Realm    string `json:"realm"`
	Root     string `json:"root"`
	Socket   string `json:"socket"`
}
type mountList []mountRecord

func (l mountList) print() {
	if len(l) == 0 {
		fmt.Println("没有个人挂载。示例  bucketport --host my-site mount obs:/ ~/obs")
	}
	for _, r := range l {
		mode := r.TimeMode
		if mode == "" {
			mode = "未知"
		}
		fmt.Printf("%s   obs:%s  →  %s  (只读，时间 %s)\n", r.Target.label(), r.Root, r.Dir, mode)
	}
}
func covers(root, p string) bool { return root == "/" || within(p, root) }
func (c *Client) matchMount(v, local string) (mountRecord, error) {
	var best mountRecord
	for _, m := range ownMounts() {
		if m.Target != c.target || m.Realm != c.h.Realm {
			continue
		}
		if local != "" {
			if covers(m.Dir, local) && len(m.Dir) > len(best.Dir) {
				best = m
			}
		} else if covers(m.Root, v) && len(m.Root) > len(best.Root) {
			best = m
		}
	}
	if best.Dir != "" {
		return best, nil
	}
	if c.target.Profile == "system" && c.target.Host == "" {
		s, e := mountRequest("/public", nil, false)
		if e == nil && visibleDatasetMount(s.Mountpoint) {
			return mountRecord{Dir: s.Mountpoint, Root: "/", Socket: hintSocket(), TimeMode: s.TimeMode}, nil
		}
	}
	return best, fail("没有匹配当前入口和路径的挂载，请用 bucketport mount 查看")
}
func (m mountRecord) virtual(local string) string {
	rel, err := filepath.Rel(m.Dir, local)
	if err != nil || !filepath.IsLocal(rel) {
		return ""
	}
	return path.Join(m.Root, filepath.ToSlash(rel))
}
func visibleDatasetMount(p string) bool { return mountedSource(p) != "" }
func mountedSource(p string) string     { return bucketportMountSource(p, false) }

// Match the mount itself or, for local writes, a path below any Bucketport
// mount. The selected CLI profile can differ from the mounted profile.
func bucketportMountSource(p string, descendants bool) string {
	if !filepath.IsAbs(p) {
		return ""
	}
	table, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return ""
	}
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, "\\")
	for _, line := range strings.Split(string(table), "\n") {
		left, right, ok := strings.Cut(line, " - ")
		fields := strings.Fields(left)
		if ok && strings.HasPrefix(right, "fuse.bucketport ") && len(fields) > 4 {
			root := unescape.Replace(fields[4])
			if root != p && !(descendants && covers(root, p)) {
				continue
			}
			if v := strings.Fields(right); len(v) > 1 {
				return v[1]
			}
		}
	}
	return ""
}
func mountRequest(root string, paths []string, wait bool) (*dsHintResult, error) {
	return requestAt(hintSocket(), root, paths, wait)
}
func requestAt(socket, root string, paths []string, wait bool) (*dsHintResult, error) {
	h := dsHint{Root: root, Wait: wait, Stats: len(paths) == 0}
	for _, name := range paths {
		if dir, ok := strings.CutSuffix(name, "/"); ok {
			h.Directories = append(h.Directories, dir)
		} else {
			h.Paths = append(h.Paths, name)
		}
	}
	return sendHintAt(socket, h)
}
func sendHint(h dsHint) (*dsHintResult, error) {
	return sendHintAt(hintSocket(), h)
}
func sendHintAt(socket string, h dsHint) (*dsHintResult, error) {
	c, e := net.DialTimeout("unix", socket, 2*time.Second)
	if e != nil {
		return nil, e
	}
	defer c.Close()
	if e = json.NewEncoder(c).Encode(h); e != nil {
		return nil, e
	}
	var out dsHintResult
	e = json.NewDecoder(c).Decode(&out)
	if e == nil && out.Error != "" {
		e = fail("%s", out.Error)
	}
	return &out, e
}
