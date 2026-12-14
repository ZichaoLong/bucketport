package main

import (
	"encoding/json"
	"net"
	"os"
	"time"
)

type dsHint struct {
	Root  string   `json:"root"`
	Paths []string `json:"paths"`
	Wait  bool     `json:"wait"`
	Stats bool     `json:"stats,omitempty"`
}
type dsHintResult struct {
	Accepted int              `json:"accepted"`
	Complete bool             `json:"complete"`
	Error    string           `json:"error,omitempty"`
	Stats    *dsCacheCounters `json:"cache,omitempty"`
}

func hintSocket() string {
	if s := os.Getenv("BUCKETPORT_PREFETCH_SOCKET"); s != "" {
		return s
	}
	return "/run/bucketport-mount/prefetch.sock"
}
func mountRequest(root string, paths []string, wait bool) (any, error) {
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
	return out, e
}
