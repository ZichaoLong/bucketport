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

// A local system connection shares the station scheduler. For SSH, the
// machine running this client makes the HTTPS requests; personal profiles
// likewise use this client's settings, even on a managed Linux host.
type transferPolicy struct {
	Source  string       `json:"source"`
	Jobs    int          `json:"jobs"`
	Station *limitStatus `json:"station,omitempty"`
}

func (c *Client) transferPolicy(o options, stationStatus func() (limitStatus, bool, error)) (transferPolicy, error) {
	policy := transferPolicy{Source: "client"}
	if c.target.Profile == "system" {
		status, managed, err := stationStatus()
		if err != nil {
			return policy, err
		}
		if !managed {
			return policy, fail("local system transfer scheduler is unavailable")
		}
		policy = transferPolicy{Source: "local-site", Jobs: status.Limits.Jobs, Station: &status}
	} else {
		cfg, err := loadConfig()
		if err != nil {
			return policy, err
		}
		policy.Jobs = personalJobs(cfg)
	}
	jobs, err := intOpt(o, "jobs", policy.Jobs, 1, 256)
	if err != nil {
		return policy, err
	}
	if policy.Station != nil && jobs > policy.Station.Limits.Jobs {
		return policy, fail("requested --jobs %d exceeds local site limit %d", jobs, policy.Station.Limits.Jobs)
	}
	policy.Jobs = jobs
	return policy, nil
}

func (c *Client) cmd(args []string, o options) (any, error) {
	if len(args) == 0 {
		return nil, fail("command required")
	}
	if e := validateFlags(args, o, false); e != nil {
		return nil, e
	}
	op := args[0]
	if op == "tar" {
		args = slices.Clone(args)
		args[0] = "pack"
		op = "pack"
	}
	if op == "dataset" {
		return c.datasetCommand(args[1:], o)
	}
	if op == "object" {
		if len(args) != 3 {
			return nil, fail("use object stat|checksum KEY")
		}
		return c.execute(args[1:], o)
	}
	if needsCheckpoint(args, o) {
		release, err := c.useCheckpoints()
		if err != nil {
			return nil, err
		}
		defer release()
	}
	transfer := slices.Contains([]string{"put", "get", "archive", "restore", "verify", "checksum", "pack"}, op)
	if op == "put" || op == "get" || op == "status" || op == "pack" {
		policy, err := c.transferPolicy(o, hostStatus)
		if err != nil {
			return nil, err
		}
		c.jobs = policy.Jobs
		if op == "status" {
			if len(args) != 1 {
				return nil, fail("usage: status")
			}
			identity := "personal"
			if c.h.Site {
				identity = "site"
			}
			return map[string]any{"entry": c.target, "identity": identity, "home": c.h.Home, "path": c.cwd, "transfer": policy}, nil
		}
	}
	if transfer && !o.b["dry-run"] && !o.b["list"] && !o.b["abort"] {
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
	if op == "get" && len(args) == 3 && !o.b["recursive"] {
		result, err := c.execute(args, o)
		if !isCode(err, "not_found") && !isCode(err, "path") {
			return result, err
		}
		p, e := c.path(args[1])
		if e != nil {
			return nil, e
		}
		if value, ok, e := c.datasetMemberCommand(args, o, p); ok || e != nil {
			return value, e
		}
		return result, err
	}
	browse := (op == "ls" && len(args) <= 2) || (op == "cd" && len(args) == 2) || (op == "get" && len(args) == 3)
	if browse && !o.b["shards"] {
		p := c.cwd
		var e error
		if len(args) > 1 {
			p, e = c.path(args[1])
			if e != nil {
				return nil, e
			}
		}
		if p != "/" && p != "/public" && p != "/home" && p != c.h.Home {
			if result, ok, err := c.datasetMemberCommand(args, o, p); ok || err != nil {
				return result, err
			}
		}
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
