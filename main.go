package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/term"
	"golang.org/x/text/encoding"
	"golang.org/x/text/transform"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const usage = `Bucketport ` + version + ` — OBS file manager
  bucketport [--host SSH_ALIAS | --profile ALIAS] shell
  put -r ./dir dir       get -r dir ./dir       cd, ls, pwd, stat, cp, mv, rm
  bucketport help COMMAND                 bucketport help config add
  bucketport config | install | uninstall | purge | service | completion
  Cold archives: archive, restore, view, verify, retire, archive-abort
`

type options struct {
	v     map[string]string
	b     map[string]bool
	paths []string
}

func parse(args []string) (options, []string, error) {
	o := options{v: map[string]string{}, b: map[string]bool{}}
	for _, arg := range args {
		if !utf8.ValidString(arg) {
			return o, nil, fail("argument contains an invalid UTF-8 name: %q", arg)
		}
	}
	var pos []string
	values := " " + valueFlags + " "
	bools := " json system user dry-run recursive overwrite remove-source refresh help version list shards "
	for i := 0; i < len(args); i++ {
		s := args[i]
		if s == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if s == "-r" {
			s = "--recursive"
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
	if len(a) == 0 {
		return nil, fail("config action required")
	}
	action := a[0]
	if action == "site" && os.Geteuid() != 0 {
		return nil, rootRequired()
	}
	args := a[1:]
	switch action {
	case "jobs":
		if len(args) != 1 {
			return nil, fail("usage: config jobs N")
		}
		n, e := strconv.Atoi(args[0])
		if e != nil || n < 1 || n > 256 {
			return nil, fail("jobs must be 1..256")
		}
		return n, editConfig(func(c *Config) error { c.Jobs = n; return nil })
	case "limits":
		if len(args) != 0 {
			return nil, fail("unexpected argument")
		}
		return configureLimits(o)
	case "status":
		cfg, e := loadConfig()
		if e != nil {
			return nil, e
		}
		status, managed, e := hostStatus()
		if e != nil {
			return nil, e
		}
		return map[string]any{"personal_jobs": personalJobs(cfg), "managed": managed, "host": status}, nil
	case "show":
		return loadConfig()
	case "bind":
		if e := need(args, 1, "config bind REF --credentials-file CSV"); e != nil {
			return nil, e
		}
		if !nameRE.MatchString(args[0]) || o.v["credentials-file"] == "" {
			return nil, fail("credential alias and file required")
		}
		p, e := filepath.Abs(o.v["credentials-file"])
		if e != nil {
			return nil, e
		}
		if _, e = readCredentials(p); e != nil {
			return nil, e
		}
		return nil, editConfig(func(c *Config) error { c.Credentials[args[0]] = p; return nil })
	case "add", "site":
		bucket, prefix, e := parseRoot(o.v["root"])
		if e != nil {
			return nil, e
		}
		home := o.v["home"]
		if home == "" {
			home = currentName()
		}
		ref := o.v["credential"]
		if action == "site" {
			ref = "site"
		}
		p := Profile{o.v["region"], bucket, prefix, home, ref}
		if e = p.validate(); e != nil {
			return nil, e
		}
		if action == "site" {
			if len(args) != 0 {
				return nil, fail("unexpected config site argument")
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
			return nil, writeJSON(siteConfig, Site{Store: p, Admins: admins, Members: members, Identity: identity, Limits: previous.Limits})
		}
		if len(args) != 1 || !validAlias(args[0]) {
			return nil, fail("invalid or reserved profile alias")
		}
		return nil, editConfig(func(c *Config) error { c.Profiles[args[0]] = p; return nil })
	case "remove", "default":
		if e := need(args, 1, "config "+action+" ALIAS"); e != nil {
			return nil, e
		}
		return nil, editConfig(func(c *Config) error {
			alias := args[0]
			if _, ok := c.Profiles[alias]; !ok && (action != "default" || alias != "system" && alias != "user-service") {
				return fail("unknown profile")
			}
			if action == "remove" {
				delete(c.Profiles, alias)
				if c.Default == alias {
					c.Default = ""
				}
			} else {
				c.Default = alias
			}
			return nil
		})
	case "export", "import":
		if e := need(args, 1, "config "+action+" FILE"); e != nil {
			return nil, e
		}
		if action == "export" {
			c, e := loadConfig()
			if e != nil {
				return nil, e
			}
			c.Credentials = nil
			c.Jobs = 0
			return nil, writeJSON(args[0], c)
		}
		var in Config
		if e := readJSON(args[0], &in); e != nil {
			return nil, e
		}
		return nil, editConfig(func(c *Config) error {
			for name, p := range in.Profiles {
				if !validAlias(name) {
					return fail("invalid profile alias")
				}
				if e := p.validate(); e != nil {
					return e
				}
				c.Profiles[name] = p
			}
			if c.Default == "" {
				if _, ok := c.Profiles[in.Default]; ok {
					c.Default = in.Default
				}
			}
			return nil
		})
	}
	return nil, fail("unknown config action")
}
func validAlias(s string) bool { return nameRE.MatchString(s) && s != "system" && s != "user-service" }
func emit(v any, machine bool) error {
	if !machine {
		switch r := v.(type) {
		case nil:
			return nil
		case string:
			fmt.Println(r)
			return nil
		case shardView:
			fmt.Printf("分片视图  当前版本 %s  清单 %s\n", r.Generation, r.Manifest)
			for _, row := range r.Shards {
				fmt.Printf("%12d B  %-12s  %s\n", row.Bytes, row.Status, row.Object)
			}
			if r.Next != "" {
				fmt.Println("--cursor", r.Next)
			}
			return nil
		case Page:
			for _, i := range r.Entries {
				suffix := ""
				if i.Dir {
					suffix = "/"
				}
				name := i.Key
				if badChars(name) {
					name = strconv.Quote(name)
				}
				fmt.Printf("%12d  %s%s\n", i.Size, name, suffix)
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
	if v, ok := c.pages[key]; ok && !refresh && time.Now().Before(v.expires) {
		return v.p, nil
	}
	a, e := c.s.Call(Request{Op: "ls", Path: p, Marker: marker, Limit: limit})
	if e != nil {
		return Page{}, e
	}
	if a.Page == nil {
		return Page{}, fail("missing listing")
	}
	sort.Slice(a.Page.Entries, func(i, j int) bool { return a.Page.Entries[i].Key < a.Page.Entries[j].Key })
	if len(c.pages) > 512 {
		clear(c.pages)
	}
	c.pages[key] = cachedPage{*a.Page, time.Now().Add(4 * time.Second)}
	return *a.Page, nil
}
func (c *Client) execute(args []string, o options) (any, error) {
	if len(args) == 0 {
		return nil, fail("command required")
	}
	op, a := args[0], args[1:]

	if o.b["remove-source"] && op != "put" && op != "archive" {
		return nil, fail("--remove-source applies to put and archive")
	}
	if o.b["recursive"] && op != "get" && op != "put" && op != "cp" && op != "mv" && op != "rm" {
		return nil, fail("command does not support --recursive")
	}
	ow := o.b["overwrite"]
	switch op {
	case "pwd":
		return c.cwd, nil
	case "cd", "ls", "stat", "rm":
		if len(a) > 1 || len(a) == 0 && (op == "stat" || op == "rm") {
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
			if p != "/" && p != "/home" && p != c.h.Home && !(c.h.Site && p == "/public") {
				page, e := c.list(p, "", 1, false)
				if e != nil {
					return nil, e
				}
				if len(page.Entries) == 0 && !page.MarkerObject && page.Next == "" {
					return nil, fail("no visible objects in this prefix")
				}
			}
			c.cwd = p
			return p, nil
		case "stat":
			return c.stat(p)
		case "rm":
			return c.remove(p, o.b["recursive"])
		}
	case "get", "put", "abort-put", "archive-abort", "cp", "mv", "archive", "restore":
		if e := need(a, 2, op+" SOURCE DESTINATION"); e != nil {
			return nil, e
		}
		if op == "cp" || op == "mv" {
			return c.copyCommand(op, a[0], a[1], ow, o.b["recursive"])
		}
		local, remote := a[0], a[1]
		if op == "get" || op == "restore" {
			local, remote = a[1], a[0]
		}
		p, e := c.path(remote)
		if e != nil {
			return nil, e
		}
		if op == "put" || op == "archive" || op == "abort-put" || op == "archive-abort" {
			if _, e = c.s.Call(Request{Op: "allow-write", Path: p}); e != nil {
				return nil, e
			}
		}
		switch op {
		case "get":
			if o.b["recursive"] {
				return c.getTree(p, local, ow)
			}
			if st, er := os.Stat(local); er == nil && st.IsDir() {
				local = filepath.Join(local, path.Base(p))
			}
			return c.get(p, local, ow)
		case "put":
			if strings.HasSuffix(remote, "/") {
				name := filepath.Base(filepath.Clean(local))
				if !safeName(name) && !(name == "." && o.b["recursive"]) {
					return nil, fail("unsupported OBS basename %q; supply an explicit destination", name)
				}
				p = path.Join(p, name)
			}
			if e = c.ordinaryObject(p); e != nil {
				return nil, e
			}
			if o.b["recursive"] {
				return c.putTree(local, p, ow, o.b["remove-source"])
			}
			return c.put(local, p, ow, o.b["remove-source"])
		case "archive-abort":
			return nil, c.abortArchive(local, p)
		case "abort-put":
			return nil, c.abortPut(local, p)
		case "archive":
			if protectedShard(p) {
				return nil, fail("choose an archive root outside the reserved shard directory")
			}
			return c.archive(local, p, o)
		case "restore":
			return c.restore(p, local, o)
		}
	}
	return nil, fail("unknown command %q", op)
}
func (c *Client) shell() error {
	reader := bufio.NewScanner(os.Stdin)
	reader.Buffer(make([]byte, 4096), 1<<20)
	interactive := term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stderr.Fd()))
	var editor *term.Terminal
	if interactive {
		restoreOutput, err := terminalOutput()
		if err != nil {
			return err
		}
		defer restoreOutput()
		editor = term.NewTerminal(struct {
			io.Reader
			io.Writer
		}{transform.NewReader(os.Stdin, encoding.UTF8Validator), os.Stderr}, "")
		editor.AutoCompleteCallback = c.tabComplete(editor)
	}
	for {
		var line string
		if interactive {
			label := c.label
			if c.filesView != nil {
				label += "[清单·只读]"
			}
			editor.SetPrompt(fmt.Sprintf("%s:%s> ", label, c.cwd))
			if w, h, err := term.GetSize(int(os.Stderr.Fd())); err == nil && w > 0 && h > 0 {
				editor.SetSize(w, h)
			}
			var err error
			line, err = readTerminalLine(editor)
			if err != nil {
				fmt.Fprintln(os.Stderr)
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
		if e == nil && len(a) > 0 {
			var o options
			o, a, e = parse(a)
			if e == nil && (o.v["host"] != "" || o.v["profile"] != "") {
				e = fail("select --host or --profile when starting the shell")
			}
			if e == nil && (o.b["help"] || len(a) > 0 && a[0] == "help") {
				e = printHelp(os.Stdout, a)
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
				if e == nil {
					e = emit(v, o.b["json"])
				}
			}
		}
		if e != nil {
			if !interactive {
				return e
			}
			fmt.Fprintln(os.Stderr, e)
		}
	}
}
func readTerminalLine(t *term.Terminal) (line string, err error) {
	fd := int(os.Stdin.Fd())
	state, e := term.MakeRaw(fd)
	if e != nil {
		return "", e
	}
	defer func() {
		if e := term.Restore(fd, state); e != nil {
			err = e
		}
	}()
	return t.ReadLine()
}
func rootRequired() error { return fault("denied", "此操作需要 Linux 系统管理员权限。") }
func clientOnly() error {
	return fail("本机服务仅支持 Linux。请用 --host SSH_ALIAS 连接站点，或用 --profile ALIAS 选择个人区域。")
}
func run(a []string) (err error) {
	if len(a) > 1 && (a[0] == "__complete" || a[0] == "__complete-bash") && strings.HasPrefix(a[1], "@") {
		items, local := completeResult(nil, a[2:], a[1][1:])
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
	if o.b["help"] || len(args) == 0 || args[0] == "help" {
		return printHelp(os.Stdout, args)
	}
	cmd := args[0]
	if e = validateFlags(args, o, true); e != nil {
		return e
	}
	if !linuxService && (cmd == "service" || cmd == "members" || cmd == "serve" || cmd == "bridge" || o.b["system"] || cmd == "config" && len(args) > 1 && args[1] == "site") {
		return clientOnly()
	}
	switch cmd {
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
		if cmd == "install" {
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
	case "config":
		v, e := configCmd(args[1:], o)
		if e != nil {
			return e
		}
		return emit(v, o.b["json"])
	}
	s, label, e := openSession(o.v["profile"], o.v["host"])
	if e != nil {
		return e
	}
	defer func() {
		if closeErr := s.Close(); err == nil {
			err = closeErr
		}
	}()
	c, e := client(s, label)
	if e != nil {
		return e
	}
	if cmd == "shell" {
		return c.shell()
	}
	delete(o.v, "host")
	delete(o.v, "profile")
	v, e := c.cmd(args, o)
	if e != nil {
		return e
	}
	return emit(v, o.b["json"])
}
func main() {
	if e := run(os.Args[1:]); e != nil {
		machine := false
		for _, s := range os.Args[1:] {
			machine = machine || s == "--json"
		}
		if machine {
			json.NewEncoder(os.Stderr).Encode(map[string]any{"error": asFault(e)})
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
