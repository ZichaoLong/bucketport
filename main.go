package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/term"
)

const usage = `Bucketport ` + version + `   ·   OBS 文件管理

  bucketport [--host SSH_ALIAS | --profile ALIAS]    进入交互终端
  bucketport ls obs:.                       查看个人目录
  bucketport cp  local:./file obs:file      上传文件
  bucketport cp  obs:file local:./copy      下载文件
  bucketport help cp                        查看示例

  local: 客户端路径   obs: 当前 OBS 空间   上传下载目录加 -r
  help all      完整命令        help stream   直接上传程序输出
  help mount    只读挂载        help bundle   存放大量小文件
  help pending  中断与恢复      help training 训练读取与 Python
  help skill    查看随包 AI Skill 和注册方法
`

type options struct {
	tar      tarPlan
	excludes []string
	v        map[string]string
	b        map[string]bool
	paths    []string
}

func parse(args []string) (options, []string, error) {
	return parseFlags(args, nil)
}

func parseFlags(args []string, partial *tarArgs) (options, []string, error) {
	o := options{v: map[string]string{}, b: map[string]bool{}}
	for _, arg := range args {
		if !utf8.ValidString(arg) {
			return o, nil, fail("argument contains an invalid UTF-8 name")
		}
	}
	var pos []string
	var ta tarArgs
	values := " " + valueFlags + " "
	bools := " yes include-imports all expand checksum allow-relay size-only ignore-existing delete exec stdin trust-eof verify url-stdin json system user dry-run recursive overwrite remove-source refresh help version list shards checkpoints-only abort wait samples checksum-data "
	for i := 0; i < len(args); i++ {
		s := args[i]
		if s == "--" {
			if o.b["exec"] {
				pos = append(pos, "--")
			}
			pos = append(pos, args[i+1:]...)
			break
		}
		if len(pos) > 0 && pos[0] == "tar" {
			if used, e := ta.option(args, &i); e != nil {
				return o, nil, e
			} else if used {
				continue
			}
		}
		if s == "-r" {
			s = "--recursive"
		}
		if s == "-n" {
			s = "--lines"
		}
		if s == "-h" {
			s = "--help"
		}
		if !strings.HasPrefix(s, "--") {
			pos = append(pos, s)
			continue
		}
		name, val, eq := strings.Cut(s[2:], "=")
		switch {
		case strings.Contains(values, " "+name+" ") && name != "":
			if !eq {
				if i+1 >= len(args) {
					return o, nil, fail("missing --%s value", name)
				}
				i++
				val = args[i]
			}
			if name == "exclude" {
				o.excludes = append(o.excludes, val)
			}
			if name == "path" {
				o.paths = append(o.paths, val)
			}
			o.v[name] = val
		case strings.Contains(bools, " "+name+" ") && name != "" && !eq:
			o.b[name] = true
		default:
			return o, nil, fail("unknown option %s", s)
		}
	}
	if partial != nil {
		*partial = ta
		return o, pos, nil
	}
	if len(pos) > 0 && pos[0] == "tar" && !o.b["help"] && !o.b["version"] {
		a, e := ta.resolve(pos, &o)
		return o, a, e
	}
	return o, pos, nil
}
func need(a []string, n int, syntax string) error {
	if len(a) != n {
		return fail("usage: %s", syntax)
	}
	return nil
}
func scope(o options) (bool, error) {
	if o.b["system"] == o.b["user"] {
		return false, fail("choose exactly one of --system and --user")
	}
	return o.b["system"], nil
}
func configCmd(a []string, o options) (any, error) {
	if len(a) < 2 {
		return nil, fail("choose a %s action", a[0])
	}
	key := docKey(a)
	args := a[len(strings.Fields(key)):]
	switch key {
	case "config jobs":
		if len(args) == 0 {
			cfg, err := loadConfig()
			return personalJobs(cfg), err
		}
		if err := need(args, 1, "config jobs [N]"); err != nil {
			return nil, err
		}
		n, err := strconv.Atoi(args[0])
		if err != nil || n < 1 || n > 256 {
			return nil, fail("jobs must be 1..256")
		}
		return n, editConfig(func(c *Config) error { c.Jobs = n; return nil })
	case "config default":
		if len(args) != 0 {
			return nil, fail("usage: config default [--profile NAME | --host SSH_ALIAS]")
		}
		e := entry{Profile: o.v["profile"], Host: o.v["host"]}
		if e == (entry{}) {
			cfg, err := loadConfig()
			return cfg.Default, err
		}
		if err := e.validate(); err != nil {
			return nil, err
		}
		return e, editConfig(func(c *Config) error {
			if e.Profile != "" && e.Profile != "system" && e.Profile != "user-service" {
				if _, ok := c.Profiles[e.Profile]; !ok {
					return fail("unknown personal profile %q", e.Profile)
				}
			}
			c.Default = &e
			return nil
		})
	case "credential bind":
		if err := need(args, 1, "credential bind REF --file CSV"); err != nil {
			return nil, err
		}
		if !nameRE.MatchString(args[0]) || o.v["file"] == "" {
			return nil, fail("credential alias and file required")
		}
		p, err := filepath.Abs(o.v["file"])
		if err != nil {
			return nil, err
		}
		if _, err = readCredentials(p); err != nil {
			return nil, err
		}
		return nil, editConfig(func(c *Config) error { c.Credentials[args[0]] = p; return nil })
	case "profile list", "profile show":
		cfg, err := loadConfig()
		if err != nil {
			return nil, err
		}
		if key == "profile list" && len(args) == 0 {
			return cfg.Profiles, nil
		}
		if key == "profile show" && len(args) == 1 {
			if p, ok := cfg.Profiles[args[0]]; ok {
				return p, nil
			}
			return nil, fail("unknown personal profile %q", args[0])
		}
		return nil, fail("usage: profile list | profile show NAME")
	case "profile add", "site configure":
		bucket, prefix, err := parseRoot(o.v["root"])
		if err != nil {
			return nil, err
		}
		home := o.v["home"]
		if home == "" {
			home = currentName()
		}
		ref := o.v["credential"]
		if key == "site configure" {
			ref = "site"
		}
		p := Profile{o.v["region"], bucket, prefix, home, ref}
		if err = p.validate(); err != nil {
			return nil, err
		}
		if key == "site configure" {
			if len(args) != 0 {
				return nil, fail("unexpected site configure argument")
			}
			return configureSite(p, o)
		}
		if len(args) != 1 || !validAlias(args[0]) || sshAliases()[args[0]] {
			return nil, fail("invalid or reserved profile alias")
		}
		return nil, editConfig(func(c *Config) error { c.Profiles[args[0]] = p; return nil })
	case "site usage", "site usage refresh":
		return siteUsage(args, key == "site usage refresh")
	case "site limits":
		if len(args) != 0 {
			return nil, fail("usage: site limits [set OPTIONS]")
		}
		st, managed, err := hostStatus()
		if err == nil && !managed {
			err = fail("local system site is unavailable")
		}
		return st, err
	case "site limits set":
		if len(args) != 0 {
			return nil, fail("unexpected site limits set argument")
		}
		return configureLimits(o)
	case "profile remove":
		if err := need(args, 1, "profile remove NAME"); err != nil {
			return nil, err
		}
		return nil, editConfig(func(c *Config) error {
			if _, ok := c.Profiles[args[0]]; !ok {
				return fail("unknown personal profile %q", args[0])
			}
			// Retain the saved selection. Resolving a removed default must fail
			// rather than send the next operation to a different namespace.
			delete(c.Profiles, args[0])
			return nil
		})
	case "profile export", "profile import":
		if err := need(args, 1, key+" FILE"); err != nil {
			return nil, err
		}
		if key == "profile export" {
			c, err := loadConfig()
			if err != nil {
				return nil, err
			}
			return nil, writeJSON(args[0], Config{Profiles: c.Profiles})
		}
		var in struct {
			Profiles map[string]Profile `json:"profiles"`
		}
		if err := readJSON(args[0], &in); err != nil {
			return nil, err
		}
		if in.Profiles == nil {
			return nil, fail("missing profiles in import")
		}
		return nil, editConfig(func(c *Config) error {
			for name, p := range in.Profiles {
				if !validAlias(name) || sshAliases()[name] {
					return fail("invalid profile alias")
				}
				if err := p.validate(); err != nil {
					return err
				}
				c.Profiles[name] = p
			}
			return nil
		})
	}
	return nil, fail("unknown %s action %q", a[0], a[1])
}

func configureSite(p Profile, o options) (any, error) {
	if os.Geteuid() != 0 {
		return nil, rootRequired()
	}
	var admins []string
	for _, v := range strings.Split(o.v["admins"], ",") {
		if !nameRE.MatchString(v) {
			return nil, fail("supply valid --admins login names")
		}
		admins = append(admins, v)
	}
	identity, e := readCredentials(o.v["credentials-file"])
	if e != nil {
		return nil, e
	}
	var members []string
	if raw := o.v["members"]; raw != "" {
		for _, n := range strings.Split(raw, ",") {
			if !nameRE.MatchString(n) {
				return nil, fail("invalid site member")
			}
			members = append(members, n)
		}
	}
	lock, e := fileLock(siteConfig + ".lock")
	if e != nil {
		return nil, e
	}
	defer lock()
	var previous Site
	if e = readJSON(siteConfig, &previous); e != nil && !errors.Is(e, os.ErrNotExist) {
		return nil, e
	}
	return nil, writeJSON(siteConfig, Site{Store: p, Admins: admins, Members: members, Identity: identity, Limits: previous.Limits, Shares: previous.Shares})
}
func validAlias(s string) bool {
	return nameRE.MatchString(s) && s != "system" && s != "user-service" && s != "obs" && s != "local"
}
func emit(v any, machine bool) error {
	if _, ok := v.(streamedOutput); ok {
		return nil
	}
	if !machine {
		switch r := v.(type) {
		case interface{ print() }:
			r.print()
			return nil
		case nil:
			return nil
		case string:
			fmt.Println(r)
			return nil
		case positions:
			fmt.Printf("local  %s\nobs    %s\n", r.Local, r.OBS)
			return nil
		case map[string]any:
			if renderTransfer(r) {
				return nil
			}
		case datasetSummary:
			fmt.Println("类型      bundle · 只读")
			if mount, ok := r["mount_path"]; ok {
				fmt.Fprintln(os.Stdout, "挂载目录", mount)
			}
			fmt.Fprintln(os.Stdout, "站点路径", r["path"])
			fmt.Fprintf(os.Stdout, "可读取文件 %v 个 · 目录 %v 个 · %v 字节\n", r["files"], r["directories"], r["bytes"])
			if n, ok := r["samples"].(int64); ok && n > 0 {
				fmt.Fprintf(os.Stdout, "采样记录 %d 条 · 训练读取见 help training\n", n)
			}
			fmt.Fprintf(os.Stdout, "底层数据分片 %v 个 · 目标 %v MiB\n内容版本 %v\n布局摘要 %v\n", r["shards"], r["shard_mib"], r["data_version"], r["layout_sha256"])
			return nil
		case syncResult:
			r.print()
			return nil
		case localUsage:
			for _, r := range r.Directories {
				fmt.Printf("  %s  %d 个文件  %s\n", readableSize(r.Bytes), r.Files, safeLabel(r.Local))
			}
			fmt.Printf("合计  %s  %d 个文件  %s\n", readableSize(r.Bytes), r.Files, safeLabel(r.Local))
			return nil
		case duReport:
			return r.print(os.Stdout)
		case fetchReceipt:
			r.print()
			return nil
		case fetchPlan:
			r.print()
			return nil
		case packReceipt:
			if r.Aborted {
				fmt.Fprintln(os.Stdout, "已取消打包并回收未完成的分段。")
				return nil
			}
			_, err := fmt.Fprintf(os.Stdout, "OBS 打包文件 %s  %d 个文件  内容 %s  归档 %s  %s\n", safeLabel(r.Path), r.Files, readableSize(r.Bytes), readableSize(r.TarBytes), r.Compression)
			r.printStats()
			if r.SHA != "" {
				fmt.Println("归档 SHA-256", r.SHA)
			}
			return err
		case downloadLink:
			fmt.Fprintf(os.Stderr, "请在 %d 分钟内开始下载（截至 %s）。持有链接的人均可读取此文件。\n", (r.ExpiresIn+59)/60, r.ExpiresAt.Local().Format(time.RFC3339))
			_, err := fmt.Fprintln(os.Stdout, r.URL)
			return err
		case Page:
			width := columns(os.Stdout)
			for _, i := range r.Entries {
				suffix := ""
				if i.Dir {
					suffix = "/"
				}
				name := i.Key
				if badChars(name) {
					name = strconv.Quote(name)
				}
				if i.Bundle != "" && i.Dir {
					suffix += "  [bundle]"
				}
				size := readableSize(i.Size)
				if i.Dir && i.Bundle == "" {
					size = ""
				}
				if width < 36 {
					fmt.Printf("%s%s  %s\n", name, suffix, size)
				} else {
					fmt.Printf("%12s  %s%s\n", size, name, suffix)
				}
			}
			if r.Next != "" {
				fmt.Println("--cursor", r.Next)
			}
			return nil
		}
	}
	if v == nil {
		v = map[string]bool{"ok": true}
	}
	enc := json.NewEncoder(os.Stdout)
	if !machine {
		enc.SetIndent("", "  ")
	}
	return enc.Encode(v)
}
func (c *Client) list(p, marker string, limit int, refresh bool) (Page, error) {
	key := fmt.Sprintf("%s\x00%s\x00%d", p, marker, limit)
	_, groupPath := c.h.shared(p)
	if v, ok := c.pages[key]; ok && !groupPath && p != "/" && !refresh && time.Now().Before(v.expires) {
		return v.p, nil
	}
	page, e := c.readPage(p, marker, limit)
	if e != nil {
		return Page{}, e
	}
	if len(c.pages) > 512 {
		clear(c.pages)
	}
	c.pages[key] = cachedPage{page, time.Now().Add(4 * time.Second)}
	return page, nil
}

// Inventory walks consume each page once. Keep them out of the shell cache.
func (c *Client) readPage(p, marker string, limit int) (Page, error) {
	a, e := c.s.Call(Request{Op: "ls", Path: p, Marker: marker, Limit: limit})
	if e != nil {
		return Page{}, e
	}
	if a.Page == nil {
		return Page{}, fail("missing listing")
	}
	sort.Slice(a.Page.Entries, func(i, j int) bool { return a.Page.Entries[i].Key < a.Page.Entries[j].Key })
	if a.Page.Next != "" && a.Page.Next == marker {
		return Page{}, fail("repeated page marker")
	}
	return *a.Page, nil
}
func (c *Client) execute(args []string, o options) (any, error) {
	if len(args) == 0 {
		return nil, fail("command required")
	}
	op, a := args[0], args[1:]

	switch op {
	case "du":
		return c.du(a, o)
	case "pack", "tar":
		if err := need(a, 2, tarUsage); err != nil {
			return nil, err
		}
		return c.packWithPlan(a[0], a[1], o.b["abort"], "", o.tar)
	case "link":
		if e := need(a, 1, "link REMOTE"); e != nil {
			return nil, e
		}
		if a[0] == "" || strings.HasSuffix(a[0], "/") {
			return nil, fail("link 需要单个 OBS 文件路径")
		}
		p, e := c.path(a[0])
		if e != nil {
			return nil, e
		}
		if !c.h.DownloadLinks {
			return nil, fault("upgrade_required", "请升级提供此入口的 Bucketport 服务以使用 link")
		}
		answer, e := c.s.Call(Request{Op: "link", Path: p})
		if e != nil {
			return nil, e
		}
		if answer.Link == nil || answer.Link.URL == "" || answer.Link.ExpiresAt.IsZero() || answer.Link.ExpiresIn <= 0 {
			return nil, fail("站点未返回完整的下载链接")
		}
		return *answer.Link, nil
	case "checksum":
		if e := need(a, 1, "checksum REMOTE"); e != nil {
			return nil, e
		}
		p, e := c.path(a[0])
		if e != nil {
			return nil, e
		}
		return c.objectChecksum(p, o)
	case "pwd":
		return c.cwd, nil
	case "cd", "ls", "stat":
		if len(a) > 1 || len(a) == 0 && op == "stat" {
			return nil, fail("expected a virtual path")
		}
		p := c.cwd
		var e error
		if len(a) == 1 {
			p, e = c.path(a[0])
		} else if op == "cd" {
			p = c.h.Home
		}
		if e != nil {
			return nil, e
		}
		switch op {
		case "ls":
			n, e := intOpt(o, "limit", 500, 1, 1000)
			if e != nil {
				return nil, e
			}
			return c.list(p, o.v["cursor"], n, o.b["refresh"])
		case "cd":
			if !c.h.space(p) || c.h.Manager && strings.HasPrefix(p, "/home/") && p != c.h.Home {
				page, e := c.list(p, "", 1, false)
				if e != nil {
					return nil, e
				}
				if len(page.Entries) == 0 && !page.MarkerObject && page.Next == "" && !c.h.space(p) {
					return nil, fail("no visible objects in this prefix")
				}
			}
			c.cwd = p
			return p, nil
		case "stat":
			return c.stat(p)
		}

	}
	return nil, fail("unknown command %q", op)
}
func (c *Client) shell() error {
	reader := bufio.NewScanner(os.Stdin)
	reader.Buffer(make([]byte, 4096), 1<<20)
	interactive := term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stderr.Fd()))
	var editor *shellEditor
	if interactive {
		restoreOutput, err := terminalOutput()
		if err != nil {
			return err
		}
		defer restoreOutput()
		editor = c.newShellEditor()
		// Foreground operations install their own cancellation contexts. Keep
		// SIGINT in the gaps (including command output) from killing the shell.
		interrupts := make(chan os.Signal, 1)
		signal.Notify(interrupts, os.Interrupt)
		defer signal.Stop(interrupts)
		where, err := c.here()
		if err != nil {
			return err
		}
		identity := strings.TrimPrefix(c.h.Home, "/home/")
		if c.h.Manager {
			identity += " · 站点管理"
		}
		fmt.Fprintf(os.Stderr, "连接  %s    身份  %s\nlocal %s\nobs   %s\n\n", safeLabel(c.target.label()), safeLabel(identity), safeLabel(where.Local), safeLabel(where.OBS))
		if err := welcome(os.Stderr); err != nil {
			return err
		}
	}
	c.shellScanner, c.shellEditor = reader, editor
	defer func() { c.shellScanner = nil; c.shellEditor = nil }()
	for {
		var line string
		if interactive {
			label := "obs:" + c.cwd
			if c.bundleRoot != "" {
				if c.shardView {
					label += " [bundle · 分片 · 只读]"
				} else {
					label += " [bundle · 只读]"
				}
			}
			var err error
			line, err = editor.read(safeLabel(label)+"> ", commandInput)
			if errors.Is(err, errEditCancel) {
				continue
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
		} else {
			if !reader.Scan() {
				return reader.Err()
			}
			line = reader.Text()
		}
		a, e := words(line)
		var o options
		if e == nil && len(a) > 0 {
			o, a, e = parse(a)
			if e == nil && (o.v["host"] != "" || o.v["profile"] != "") {
				e = fail("select --host or --profile when starting the shell")
			}
			if e == nil && (o.b["help"] || len(a) > 0 && a[0] == "help") {
				e = printHelp(os.Stdout, a, true)
				if e == nil {
					continue
				}
			}
			if e == nil && o.b["version"] {
				fmt.Println(version)
				continue
			}
			if e == nil && len(a) == 1 && (a[0] == "exit" || a[0] == "quit") {
				return nil
			}
			if e == nil {
				var v any
				v, e = c.cmd(a, o)
				e = commandOutput(v, e, o.b["json"])
			}
		}
		if e != nil {
			if !interactive {
				if o.b["json"] {
					return &shellJSONFailure{e}
				}
				return e
			}
			if o.b["json"] {
				printJSONError(e)
			} else {
				fmt.Fprintln(os.Stderr, e)
			}
			if w, ok := c.s.(*wire); c.target.Host != "" && (isCode(e, "interrupted") || ok && w.ended()) {
				if err := c.resumeSSHAfterInterrupt(); err != nil {
					return err
				}
			}
		}
	}
}

// A terminal interrupt can reach OpenSSH as well as bucketport. Reuse a
// surviving bridge, or resume the shell at the same site and directory.
func (c *Client) resumeSSHAfterInterrupt() error {
	if _, err := c.s.Call(Request{Op: "hello"}); err == nil {
		return nil
	}
	next, err := openClient(c.target)
	if err != nil {
		return err
	}
	if next.h.Realm != c.h.Realm || next.h.Home != c.h.Home {
		next.s.Close()
		return fail("SSH 重连后站点或家目录已更改，请重新进入 shell")
	}
	c.s.Close()
	c.s, c.h = next.s, next.h
	clear(c.pages)
	return nil
}

func rootRequired() error { return fault("denied", "此操作需要 Linux 系统管理员权限。") }
func clientOnly() error {
	return fail("本机服务仅支持 Linux。请用 --host SSH_ALIAS 连接站点，或用 --profile ALIAS 选择个人区域。")
}
func run(a []string) (err error) {
	if len(a) == 0 || !strings.HasPrefix(a[0], "__") {
		recoverWindowsScratch()
	}
	if len(a) == 2 && a[0] == "__cleanup-tasks" {
		return localTaskWorker(a[1])
	}
	if len(a) > 0 && a[0] == "__client-mount" {
		return mountWorker(a[1:])
	}
	if len(a) == 2 && a[0] == "__managed-checkpoint-cleanup" {
		return managedCheckpointWorker(a[1])
	}
	if len(a) > 1 && (a[0] == "__complete" || a[0] == "__complete-bash") && strings.HasPrefix(a[1], "@") {
		var remote *Client
		// External shells opt in to remote lookups with an explicit obs: prefix.
		if strings.HasPrefix(a[1], "@obs:") || slices.Contains(a[2:], "pending") {
			o, pos, e := parse(a[2:])
			if e != nil && slices.Contains(a[2:], "tar") {
				o, pos, e = parseFlags(append(slices.Clone(a[2:]), a[1][1:]), &tarArgs{})
			}
			if e == nil && (pathAt(pos) != noPath || len(pos) > 0 && (pos[0] == "tar" || pos[0] == "fetch" || pos[0] == "mount" || pos[0] == "pending")) {
				remote, _ = openClient(entry{Profile: o.v["profile"], Host: o.v["host"]})
				if remote != nil {
					defer remote.s.Close()
				}
			}
		}
		items, local := completeResult(remote, a[2:], a[1][1:])
		if a[0] == "__complete-bash" {
			if local {
				fmt.Println("local")
			} else {
				fmt.Println("words")
			}
		}
		for _, v := range items {
			fmt.Println(v)
		}
		return nil
	}
	o, args, e := parse(a)
	if e != nil {
		return e
	}
	if o.b["version"] {
		return emit(version, o.b["json"])
	}
	if len(args) == 0 && !o.b["help"] {
		for flag := range o.v {
			if flag != "host" && flag != "profile" {
				return fail("--%s 需要指定命令", flag)
			}
		}
		for flag := range o.b {
			if flag != "json" {
				return fail("--%s 需要指定命令", flag)
			}
		}
	}
	if len(args) == 0 && len(o.b) == 0 && interactive(o) {
		args = []string{"shell"}
	}
	if o.b["help"] || len(args) == 0 || args[0] == "help" {
		return printHelp(os.Stdout, args, false)
	}
	cmd := args[0]
	if e = validateFlags(args, o, true); e != nil {
		return e
	}
	if !linuxService && (cmd == "service" || cmd == "members" || cmd == "serve" || cmd == "bridge" || o.b["system"] || cmd == "site") {
		return clientOnly()
	}
	switch cmd {
	case "mount", "unmount":
		return mountCommand(args, o, a)
	case "completion":
		if len(args) != 2 {
			return fail("usage: bucketport completion bash|zsh|powershell")
		}
		script, e := completionScript(args[1])
		if e != nil {
			return e
		}
		fmt.Print(script)
		return nil
	case "help":
		fmt.Print(usage)
		return nil
	case "version":
		return emit(version, o.b["json"])
	case "members":
		v, e := registry(args[1:])
		if e != nil {
			return e
		}
		return emit(v, o.b["json"])
	case "bridge":
		return bridge()
	case "serve":
		system, e := scope(o)
		if e != nil {
			return e
		}
		alias := o.v["profile"]
		if !system && alias == "" {
			if e = readJSON(filepath.Join(configDir(), "user-service.json"), &alias); e != nil {
				return e
			}
		}
		return serve(system, alias)
	case "install", "uninstall", "purge":
		sys, e := scope(o)
		if e != nil {
			return e
		}
		if cmd == "purge" {
			paths, err := purgeCommand(sys, o.b["checkpoints-only"], o.b["dry-run"])
			if err != nil {
				return err
			}
			if o.b["dry-run"] {
				return emit(paths, o.b["json"])
			}
		} else if cmd == "install" {
			e = install(sys)
		} else if o.b["dry-run"] {
			return emit(removalPaths(sys, cmd == "purge"), o.b["json"])
		} else {
			e = uninstall(sys, cmd == "purge")
		}
		if e == nil && o.b["json"] {
			return emit(nil, true)
		}
		return e
	case "service":
		if o.b["system"] && len(args) == 2 && args[1] != "status" && os.Geteuid() != 0 {
			return rootRequired()
		}
		sys, e := scope(o)
		if e != nil {
			return e
		}
		if len(args) != 2 {
			return fail("service action required")
		}
		if args[1] == "status" {
			v, e := serviceStatus(sys)
			if e != nil {
				return e
			}
			return emit(v, o.b["json"])
		}
		e = serviceCmd(args[1], sys, o.v["profile"])
		if e == nil && o.b["json"] {
			return emit(nil, true)
		}
		return e
	case "config", "profile", "credential", "site":
		v, e := configCmd(args, o)
		if e != nil {
			return e
		}
		return emit(v, o.b["json"])
	}
	if shellOnly(cmd) {
		return fail("use %s inside bucketport shell", cmd)
	}
	target := entry{Profile: o.v["profile"], Host: o.v["host"]}
	if cmd == "cleanup" && o.b["system"] {
		if target != (entry{}) {
			return fail("站点管理请在服务器上运行")
		}
		target.Profile = "system"
	}
	if target == (entry{}) {
		if alias := defaultEndpoint(args); alias != "" {
			target, e = namedEntry(alias)
			if e != nil {
				return e
			}
		}
	}
	c, e := openClient(target)
	if e != nil {
		return e
	}
	defer func() {
		if closeErr := c.s.Close(); err == nil {
			err = closeErr
		}
	}()
	if cmd == "shell" {
		return c.shell()
	}
	delete(o.v, "host")
	delete(o.v, "profile")
	v, e := c.cmd(args, o)
	return commandOutput(v, e, o.b["json"])
}
func commandOutput(v any, e error, jsonMode bool) error {
	_, partial := v.(syncResult)
	_, cleanup := v.(cleanupSummary)
	if e == nil || partial || cleanup {
		if out := emit(v, jsonMode); out != nil {
			return out
		}
	}
	return e
}

// A piped shell command may request JSON even when the outer shell did not.
type shellJSONFailure struct{ error }

func (f *shellJSONFailure) Unwrap() error { return f.error }
func printJSONError(e error) {
	json.NewEncoder(os.Stderr).Encode(map[string]any{"error": asFault(e)})
}

func main() {
	if e := run(os.Args[1:]); e != nil {
		_, machine := e.(*shellJSONFailure)
		for _, s := range os.Args[1:] {
			if s == "--" {
				break
			}
			machine = machine || s == "--json"
		}
		if machine {
			printJSONError(e)
		} else {
			fmt.Fprintln(os.Stderr, "bucketport:", e)
		}
		var f *Fault
		if errors.As(e, &f) && f.Code == "denied" {
			os.Exit(3)
		}
		os.Exit(1)
	}
}
