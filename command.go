package main

import (
	"os"
	"path"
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

func (c *Client) dispatch(args []string, o options) (any, error) {
	if len(args) == 0 {
		return nil, fail("command required")
	}
	if e := validateFlags(args, o, false); e != nil {
		return nil, e
	}
	if o.b == nil {
		o.b = map[string]bool{}
	}
	if o.v == nil {
		o.v = map[string]string{}
	}
	if c.shellEditor != nil || c.shellScanner != nil {
		if err := c.refreshRights(); err != nil {
			return nil, err
		}
	}
	if pos := namedBrowsePosition(args); pos > 0 {
		if name, k, ok := qualified(args[pos]); ok {
			e, err := namedEntry(name)
			if err != nil {
				return nil, err
			}
			other := c
			if e != c.target {
				other, err = openClient(e)
				if err != nil {
					return nil, err
				}
				defer other.s.Close()
				other.localDir = c.localDir
			}
			next := slices.Clone(args)
			next[pos] = "obs:" + k
			return other.cmd(next, o)
		}
	}
	if len(args) == 4 && args[0] == "bundle" && (args[1] == "export" && !strings.HasPrefix(args[3], "local:") || args[1] == "import" && !strings.HasPrefix(args[2], "local:")) {
		return nil, fail("迁移卷目录请写 local: 前缀")
	}
	if args[0] == "cleanup" {
		if len(args) != 1 {
			return nil, fail("用法 cleanup [--dry-run | --yes]")
		}
		return c.cleanup(o)
	}
	if args[0] == "pending" {
		return c.pending(args[1:])
	}
	if args[0] == "cp" {
		if o.b["exec"] || o.b["stdin"] {
			return c.streamPut(args[1:], o, os.Stdin)
		}
		if _, ok := o.v["sha256"]; ok || o.b["trust-eof"] || o.b["verify"] {
			return nil, fail("流式选项需要 --exec 或 --stdin")
		}
	}
	if args[0] == "fetch" {
		return c.fetch(args[1:], o)
	}
	var local bool
	var e error
	if args[0] != "sync" && args[0] != "cp" && args[0] != "mv" {
		args, local, e = c.route(args, o)
	}
	if e != nil {
		return nil, e
	}
	if label := progressLabel(args, o); label != "" {
		c.progress = startProgress(!o.b["json"])
		if args[0] == "tar" {
			c.tarMeter = &tarMeter{}
			c.progress.mu.Lock()
			c.progress.tarMeter = c.tarMeter
			c.progress.mu.Unlock()
			defer func() { c.tarMeter = nil }()
		}
		c.progress.phase(label, "", 0)
		defer func() { c.progress.close(); c.progress = nil; c.activity = nil }()
	}
	if local {
		return c.localCommand(args, o)
	}
	op := args[0]
	if op == "pwd" {
		if len(args) != 1 {
			return nil, fail("use pwd")
		}
		return c.here()
	}
	if op == "bundle" {
		if len(args) > 1 && (args[1] == "create" || args[1] == "append" || args[1] == "replace" || args[1] == "repack") {
			policy, err := c.transferPolicy(o, hostStatus)
			if err != nil {
				return nil, err
			}
			c.jobs = policy.Jobs
		}
		if len(args) > 1 && args[1] == "verify" {
			c.jobs = 4
		}
		return c.datasetCommand(args[1:], o)
	}
	if op == "prefetch" {
		return c.datasetCommand(args, o)
	}
	if op == "tar" {
		args[0] = "pack"
		op = "pack"
	}
	if op == "object" {
		if len(args) != 3 || (args[1] != "stat" && args[1] != "checksum") {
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
	if op == "sync" || op == "cat" || op == "mv" || op == "rm" || op == "status" || op == "pack" || op == "cp" {
		policy, err := c.transferPolicy(o, hostStatus)
		if err != nil {
			return nil, err
		}
		c.jobs = policy.Jobs
		c.buffers = newUploadBuffers(c.jobs)
		defer func() { c.buffers = nil }()
		if op == "status" {
			if len(args) != 1 {
				return nil, fail("usage: status")
			}
			identity := "personal"
			if c.h.Site {
				identity = "site"
			}
			status := map[string]any{"entry": c.target, "identity": identity, "home": c.h.Home, "path": c.cwd, "transfer": policy}
			if c.h.Manager {
				status["manage_homes"] = true
			}
			if len(c.h.Shares) > 0 {
				grants := map[string]string{}
				for k, v := range c.h.Shares {
					grants[k] = "ro"
					if v.Write {
						grants[k] = "rw"
					}
				}
				status["shares"] = grants
			}
			return status, nil
		}
	}
	if op == "pack" {
		if o.b["stdout"] && (o.b["extract"] || o.b["tar-source-local"] || o.b["dry-run"]) || o.b["dry-run"] && o.b["abort"] {
			return nil, fail("管道仅用于导出 OBS 目录。预演不能与管道或 --abort 合用")
		}
		if o.b["tar-source-local"] || o.b["extract"] || o.b["dry-run"] {
			return c.tarCommand(args, o)
		}
	}
	if op == "pack" && (o.b["local-tar"] || o.b["stdout"]) {
		if o.b["stdout"] && len(args) != 2 || !o.b["stdout"] && len(args) != 3 {
			return nil, fail("用法 tar -caf local:文件.tar obs:目录 或 tar -cf - obs:目录")
		}
		src, err := c.path(args[1])
		if err != nil {
			return nil, err
		}
		target := ""
		if len(args) == 3 {
			target = args[2]
		}
		return c.exportTar(src, target, o)
	}
	if op == "sync" || op == "cp" || op == "mv" {
		return c.transferCommand(args, o)
	}
	if result, handled, e := c.files(args, o); handled || e != nil {
		return result, e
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
		return fail("此路径属于旧格式。请先使用原版本导出数据")
	}
	if path.Base(p) == "manifest.json" {
		i, e := c.stat(p)
		if e != nil && !isCode(e, "not_found") {
			return e
		}
		if i.Archive {
			return fail("此对象属于旧格式。请先使用原版本导出数据")
		}
	}
	return nil
}
