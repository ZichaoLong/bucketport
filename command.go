package main

import (
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

func personalJobs(c Config) int {
	if c.Jobs > 0 {
		return min(c.Jobs, 256)
	}
	return 4
}

func (c *Client) cmd(args []string, o options) (any, error) {
	if len(args) == 0 {
		return nil, fail("command required")
	}
	if e := validateFlags(args, o, false); e != nil {
		return nil, e
	}
	op := args[0]
	transfer := slices.Contains([]string{"put", "get", "archive", "restore", "verify"}, op)
	// These management commands can also read a manifest over direct HTTPS.
	if transfer || slices.Contains([]string{"ls", "view", "retire", "archive-abort"}, op) {
		cfg, e := loadConfig()
		if e != nil {
			return nil, e
		}
		status, managed, e := hostStatus()
		if e != nil {
			return nil, e
		}
		c.managed = managed
		def := personalJobs(cfg)
		if managed {
			def = status.Limits.Jobs
		}
		c.jobs, e = intOpt(o, "jobs", def, 1, 256)
		if e != nil {
			return nil, e
		}
		if managed {
			c.jobs = min(c.jobs, status.Limits.Jobs)
		}
	}
	if transfer && !o.b["dry-run"] && !o.b["list"] {
		c.progress = startProgress(!o.b["json"])
		defer func() { c.progress.close(); c.progress = nil; c.activity = nil }()
	}
	if op == "view" {
		return c.switchView(args[1:])
	}
	if c.filesView != nil {
		if result, handled, e := c.logicalCommand(args, o); handled {
			return result, e
		}
	}
	if op == "restore" || op == "verify" || op == "retire" {
		return c.archiveCommand(args, o)
	}
	if op == "ls" && len(args) <= 2 {
		p := c.cwd
		var e error
		if len(args) == 2 {
			p, e = c.path(args[1])
			if e != nil {
				return nil, e
			}
		}
		if p != "/" && p != "/home" {
			result, archive, e := c.inspectArchive(p, o)
			if e != nil || archive {
				return result, e
			}
		}
	}
	if op == "cd" {
		c.archiveRoot = ""
	}
	if op == "put" && len(args) == 3 && !o.b["recursive"] {
		size := int64(0)
		if st, e := os.Stat(args[1]); e == nil {
			size = st.Size()
		}
		c.progress.discover(size)
		c.progress.scannedAll()
		c.activity = c.progress.start(filepath.Base(args[1]), size)
		v, e := c.execute(args, o)
		c.activity.end(e == nil, false)
		return v, e
	}
	return c.execute(args, o)
}
func protectedShard(p string) bool {
	return slices.Contains(strings.Split(p, "/"), ".bucketport-archives")
}

// The reserved shard tree and published manifests are managed as one archive.
// Ordinary files named manifest.json remain ordinary objects.
func (c *Client) ordinaryObject(p string) error {
	if protectedShard(p) {
		return fail("归档分片由清单管理，请在归档根目录执行整档删除或 retire")
	}
	if path.Base(p) == "manifest.json" {
		i, e := c.stat(p)
		if e != nil && !isCode(e, "not_found") {
			return e
		}
		if i.Archive {
			return fail("归档清单由 archive 管理，请在归档根目录操作")
		}
	}
	return nil
}
