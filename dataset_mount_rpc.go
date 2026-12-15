package main

import (
	"encoding/json"
	"net"
	"os"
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
	Ranges []dsHintRange `json:"ranges,omitempty"`
	Root   string        `json:"root"`
	Paths  []string      `json:"paths"`
	Wait   bool          `json:"wait"`
	Stats  bool          `json:"stats,omitempty"`
}
type dsHintResult struct {
	Mountpoint string           `json:"mountpoint,omitempty"`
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
func visibleDatasetMount(p string) bool {
	if !filepath.IsAbs(p) {
		return false
	}
	table, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, "\\")
	for _, line := range strings.Split(string(table), "\n") {
		left, right, ok := strings.Cut(line, " - ")
		fields := strings.Fields(left)
		if ok && strings.HasPrefix(right, "fuse.bucketport ") && len(fields) > 4 && unescape.Replace(fields[4]) == p {
			return true
		}
	}
	return false
}
func mountRequest(root string, paths []string, wait bool) (*dsHintResult, error) {
	c, e := net.DialTimeout("unix", hintSocket(), 2*time.Second)
	if e != nil {
		return nil, e
	}
	defer c.Close()
	if e = json.NewEncoder(c).Encode(dsHint{Root: root, Paths: paths, Wait: wait, Stats: len(paths) == 0}); e != nil {
		return nil, e
	}
	var out dsHintResult
	e = json.NewDecoder(c).Decode(&out)
	if e == nil && out.Error != "" {
		e = fail("%s", out.Error)
	}
	return &out, e
}
