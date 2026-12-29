package main

import (
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

const fileCommands = "sync fetch status pwd ls du stat checksum link tar bundle prefetch object cp mv rm mkdir rmdir cat less head tail pending cleanup"
const clientCommands = "shell config profile credential completion install uninstall purge help version"
const serverCommands = "service members site mount unmount"

type shellToken struct {
	value      string
	start, end int
}

func tokenize(line string, partial bool) ([]shellToken, error) {
	if !utf8.ValidString(line) {
		return nil, fail("shell input contains an invalid UTF-8 name")
	}
	var tokens []shellToken
	var word strings.Builder
	var quote rune
	start := -1
	escape := false
	for i, r := range line {
		if escape {
			word.WriteRune(r)
			escape = false
			continue
		}
		if quote == 0 && (r == ' ' || r == '\t') {
			if start >= 0 {
				tokens = append(tokens, shellToken{word.String(), start, i})
				word.Reset()
				start = -1
			}
			continue
		}
		if start < 0 {
			start = i
		}
		if r == '\\' && quote != '\'' && runtime.GOOS != "windows" {
			escape = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
		} else if r == '\'' || r == '"' {
			quote = r
		} else {
			word.WriteRune(r)
		}
	}
	if !partial && (quote != 0 || escape) {
		return nil, fail("unterminated quote or escape")
	}
	if start >= 0 {
		tokens = append(tokens, shellToken{word.String(), start, len(line)})
	}
	return tokens, nil
}
func words(line string) ([]string, error) {
	tokens, e := tokenize(line, false)
	if e != nil {
		return nil, e
	}
	out := make([]string, 0, len(tokens))
	for _, t := range tokens {
		out = append(out, t.value)
	}
	return out, nil
}
func quoteWord(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t'\"\\") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}
func (c *Client) tabComplete(t io.Writer) func(string, int, rune) (string, int, bool) {
	return func(line string, pos int, key rune) (string, int, bool) {
		if key != '\t' {
			return "", 0, false
		}
		tokens, _ := tokenize(line[:pos], true)
		start, end := pos, pos
		prefix := ""
		if n := len(tokens); n > 0 && tokens[n-1].end == pos {
			last := tokens[n-1]
			start, prefix = last.start, last.value
			tokens = tokens[:n-1]
		}
		// Replace the current word when completing in the middle of a line.
		all, _ := tokenize(line, true)
		for _, token := range all {
			if token.start == start {
				end = token.end
				break
			}
		}
		var before []string
		for _, token := range tokens {
			before = append(before, token.value)
		}
		matches := completions(c, before, prefix)
		if len(matches) == 0 {
			return "", 0, false
		}
		v := matches[0]
		if len(matches) > 1 {
			for _, s := range matches[1:] {
				for !strings.HasPrefix(s, v) {
					_, n := utf8.DecodeLastRuneInString(v)
					v = v[:len(v)-n]
				}
			}
			if len(v) <= len(prefix) {
				fmt.Fprintln(t, strings.Join(matches, "  "))
				return line, pos, true
			}
		}
		value := quoteWord(v)
		if len(matches) == 1 && !strings.HasSuffix(v, ":") && !strings.HasSuffix(v, "/") && !strings.HasSuffix(v, string(filepath.Separator)) && (end == len(line) || line[end] != ' ' && line[end] != '\t') {
			value += " "
		}
		return line[:start] + value + line[end:], start + len(value), true
	}
}
func sortedMatches(items []string, prefix string) []string {
	var out []string
	for _, s := range items {
		if utf8.ValidString(s) && strings.HasPrefix(s, prefix) && strings.IndexFunc(s, func(r rune) bool { return r < 32 || r == 127 }) < 0 {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return slices.Compact(out)
}
func localEntries(p string, onlyDirs bool) []string {
	dir, leaf := filepath.Split(p)
	search := dir
	if search == "" {
		search = "."
	}
	entries, _ := os.ReadDir(search)
	var out []string
	for _, v := range entries {
		if !strings.HasPrefix(v.Name(), leaf) || (strings.HasPrefix(v.Name(), ".") && !strings.HasPrefix(leaf, ".")) {
			continue
		}
		s := dir + v.Name()
		isDir := v.IsDir()
		if v.Type()&os.ModeSymlink != 0 {
			if st, e := os.Stat(s); e == nil {
				isDir = st.IsDir()
			}
		}
		if isDir {
			s += string(filepath.Separator)
		} else if onlyDirs {
			continue
		}
		out = append(out, s)
	}
	return out
}
func (c *Client) remoteEntries(p string, onlyDirs bool) []string {
	dir, leaf := path.Split(p)
	base, err := c.path(dir)
	if err != nil {
		return nil
	}
	var out []string
	var ds *dsRead
	var rel string
	if !c.h.space(base) {
		ds, rel, err = c.findDataset(base)
		if err != nil {
			return nil
		}
	}
	cursor := ""
	for {
		var page Page
		var err error
		if ds != nil {
			page, err = ds.ls(rel, cursor, 500)
		} else {
			page, err = c.list(base, cursor, 500, false)
		}
		if err != nil {
			return nil
		}
		for _, v := range page.Entries {
			if hiddenDatasetPath(v.Key) || v.Key == packSpace || !strings.HasPrefix(v.Key, leaf) || !safeName(v.Key) || onlyDirs && !v.Dir {
				continue
			}
			value := dir + v.Key
			if v.Dir {
				value += "/"
			}
			out = append(out, value)
		}
		if page.Next == "" || len(out) >= 100 {
			break
		}
		cursor = page.Next
	}
	return out
}
func completions(c *Client, before []string, word string) []string {
	items, _ := completeResult(c, before, word)
	return items
}
func completeResult(c *Client, before []string, word string) ([]string, bool) {
	var pos []string
	local, recursive := false, false
	user, system := false, false
	selected := ""
	valueOpts := strings.Fields(valueFlags)
	var value string
	flags := true
	for _, s := range before {
		if value != "" {
			value = ""
			continue
		}
		if flags && s == "--" {
			flags = false
			continue
		}
		if flags && strings.HasPrefix(s, "-") {
			if s == "--help" || s == "-h" || s == "--version" {
				return nil, false
			}
			user = user || s == "--user"
			system = system || s == "--system"
			opt, _, _ := strings.Cut(s, "=")
			if opt == "--host" || opt == "--profile" {
				selected = opt
			}
			if s == "-r" || s == "--recursive" {
				recursive = true
			}
			if opt, ok := strings.CutPrefix(s, "--"); ok && slices.Contains(valueOpts, opt) {
				if !strings.Contains(s, "=") {
					value = opt
				}
			}
			continue
		}
		pos = append(pos, s)
	}
	prefix := ""
	if flags && value == "" && strings.HasPrefix(word, "--") {
		if k, rest, found := strings.Cut(word, "="); found {
			value = k[2:]
			prefix = k + "="
			word = rest
		}
	}
	cmd, sub := "", ""
	if len(pos) > 0 {
		cmd = pos[0]
	}
	if len(pos) > 1 {
		sub = pos[1]
	}
	var items []string
	var choices string
	execMode := slices.Contains(before, "--exec")
	stdinMode := slices.Contains(before, "--stdin")
	if cmd == "tar" && (value == "" || value == "file" || value == "directory") {
		return completeTar(c, before, prefix+word)
	}
	if execMode && !flags {
		return nil, false
	}
	siteChoice := c == nil && (cmd == "" || cmd == "mount" || cmd == "unmount" || sessionCommand(cmd) || docKey(pos) == "config default")
	serviceChoice := c == nil && personalService(docKey(pos)) && user && !system
	if value == "profile" && (!siteChoice && !serviceChoice || selected == "--host") {
		return nil, false
	}
	switch {
	case value == "profile" || (value == "" && cmd == "profile" && len(pos) == 2 && (sub == "show" || sub == "remove")):
		cfg, _ := loadConfig()
		for v := range cfg.Profiles {
			items = append(items, v)
		}
		if linuxService && value == "profile" && !serviceChoice {
			items = append(items, "system", "user-service")
		}
	case value == "host" && selected != "--profile":
		if home, err := os.UserHomeDir(); err == nil {
			if data, err := os.ReadFile(filepath.Join(home, ".ssh", "config")); err == nil {
				for _, line := range strings.Split(string(data), "\n") {
					line, _, _ = strings.Cut(line, "#")
					fields := strings.Fields(strings.Replace(line, "=", " ", 1))
					if len(fields) > 1 && strings.EqualFold(fields[0], "host") {
						for _, alias := range fields[1:] {
							if validHost(alias) && !strings.ContainsAny(alias, "!*?[]") {
								items = append(items, alias)
							}
						}
					}
				}
			}
		}
	case value == "time" && cmd == "ls":
		choices = "obs original both"
	case value == "time" && cmd == "mount":
		choices = "obs original"
	case value == "credential":
		cfg, _ := loadConfig()
		for v := range cfg.Credentials {
			items = append(items, v)
		}
	case inputPaths[value] != noPath:
		items, local = pathMatches(c, inputPaths[value], word, false)
	case value == "credentials-file" || value == "file":
		local = true
		items = localEntries(word, false)
	case value == "max-depth" && cmd == "du":
		choices = "0 1"
	case value != "":
		return nil, false
	case flags && strings.HasPrefix(word, "-"):
		choices = "--json --help -h"
		if c == nil {
			choices += " --version"
			if siteChoice && selected == "" {
				choices += " --host"
			}
			if (siteChoice || serviceChoice) && selected == "" {
				choices += " --profile"
			}
		}
		for _, flag := range strings.Fields(commands[docKey(pos)].flags) {
			if len(pos) > 1 && strings.HasPrefix(pos[1], "local:") && obsOnlyFlag(cmd, flag) {
				continue
			}
			if cmd == "sync" && ((flag == "ignore-existing" && slices.Contains(before, "--size-only")) || (flag == "size-only" && slices.Contains(before, "--ignore-existing"))) {
				continue
			}
			if cmd == "cp" {
				if c != nil && slices.Contains([]string{"trust-eof", "sha256", "stdin", "exec", "verify"}, flag) {
					continue
				}
				if (stdinMode || execMode) && (flag == "exec" || flag == "stdin" || flag == "remove-source" || flag == "recursive" || flag == "jobs") {
					continue
				}
				if flag == "trust-eof" && (!stdinMode || slices.Contains(before, "--sha256")) || flag == "sha256" && slices.Contains(before, "--trust-eof") {
					continue
				}
				if (recursive || slices.Contains(before, "--remove-source")) && (flag == "stdin" || flag == "exec") {
					continue
				}
			}
			if flag == "socket" && cmd == "mount" {
				continue
			}
			if flag == "system" && !linuxService {
				continue
			}
			choices += " --" + flag
			if flag == "recursive" {
				choices += " -r"
			}
		}
	case len(pos) == 0:
		choices = fileCommands
		if c != nil {
			choices += " cd exit quit help view"
		} else if selected != "" {
			choices += " shell"
			if linuxService {
				choices += " mount unmount"
			}
			if linuxService && selected == "--profile" {
				choices += " service serve"
			}
		} else {
			choices += " " + clientCommands
			if linuxService {
				choices += " " + serverCommands
			}
		}
	case cmd == "help":
		if len(pos) == 1 {
			choices += " " + guideNames
		}
		for key := range commands {
			parts := strings.Fields(key)
			if len(pos) == len(parts) && slices.Equal(pos[1:], parts[:len(parts)-1]) {
				choices += " " + parts[len(parts)-1]
			}
		}
	case len(pos) == 1 && cmd == "view" && c != nil:
		choices = "files shards"
	case cmd == "pending":
		if len(pos) == 1 {
			choices = "show discard"
		} else if len(pos) == 2 && (sub == "show" || sub == "discard") && c != nil {
			if x, e := c.pending(nil); e == nil {
				for _, v := range x.(pendingList) {
					items = append(items, v.ID)
				}
			}
		}
	case cmd == "mount":
		if len(pos) == 1 {
			items, local = pathMatches(c, targetPath, word, true)
		} else if len(pos) == 2 {
			items = localEntries(word, true)
			local = true
		}
	case cmd == "unmount" && len(pos) == 1:
		for _, m := range ownMounts() {
			items = append(items, m.Dir)
		}
	case cmd == "cp" && (stdinMode || execMode):
		if len(pos) == 1 {
			items, local = pathMatches(c, targetPath, word, false)
		} else if execMode && len(pos) == 2 {
			choices = "--"
		}
	case cmd == "fetch":
		if len(pos) == 2 && strings.HasPrefix(pos[1], "https://") || len(pos) == 1 && (slices.Contains(before, "--url-stdin") || slices.Contains(before, "--abort")) {
			items, local = pathMatches(c, targetPath, word, false)
		}
	case pathAt(pos) != noPath:
		onlyDirs := cmd == "sync" || cmd == "cd" || cmd == "du" || cmd == "rmdir" || cmd == "mkdir" || recursive && cmd == "cp"
		role := pathAt(pos)
		if role == managePath {
			// Offer explicit locations first. Never default to local names.
			role = browsePath
			if word == "" {
				role = sourcePath
			}
		}
		if (role == copyPath || cmd == "sync") && len(pos) == 2 && strings.HasPrefix(pos[1], "local:") {
			role = targetPath
		}
		items, local = pathMatches(c, role, word, onlyDirs)
		if word != "" && !strings.ContainsAny(word, "/:") && role != localPath && (cmd == "cp" || cmd == "mv" || cmd == "sync" || cmd == "ls" || cmd == "du" || cmd == "stat" || cmd == "bundle" && (sub == "info" || sub == "import" || sub == "export" || sub == "verify")) {
			hosts := sshAliases()
			cfg, _ := loadConfig()
			for name := range cfg.Profiles {
				if !hosts[name] {
					items = append(items, name+":/")
				}
			}
			for name := range hosts {
				if _, present := cfg.Profiles[name]; !present {
					items = append(items, name+":/")
				}
			}
		}
		if (sub == "export" || sub == "import") && cmd == "bundle" && role == localPath && word == "" {
			items = []string{"local:"}
			local = false
		}
	case cmd == "bundle" || cmd == "object" || cmd == "config" || cmd == "profile" || cmd == "credential" || cmd == "site":
		parent := strings.Join(pos, " ") + " "
		for key := range commands {
			if child, ok := strings.CutPrefix(key, parent); ok && !strings.Contains(child, " ") {
				choices += " " + child
			}
		}
		if cmd == "profile" && len(pos) == 2 && (sub == "export" || sub == "import") {
			local = true
			items = localEntries(word, false)
		}
	case len(pos) == 1 && cmd == "completion":
		choices = "bash zsh powershell"
	case len(pos) == 1 && cmd == "service":
		choices = "enable disable start stop restart status"
	case len(pos) == 1 && cmd == "members":
		choices = "export import recover"
	case cmd == "members" && len(pos) == 2 && (sub == "export" || sub == "import" || sub == "recover"):
		local = true
		items = localEntries(word, false)
	}
	items = sortedMatches(append(items, strings.Fields(choices)...), word)
	for i := range items {
		items[i] = prefix + items[i]
	}
	return items, local
}

func pathAt(pos []string) pathRole {
	key := docKey(pos)
	i := len(pos) - len(strings.Fields(key))
	if i >= 0 && i < len(pathsFor[key]) {
		return pathsFor[key][i]
	}
	return noPath
}
func pathMatches(c *Client, role pathRole, word string, dirs bool) ([]string, bool) {
	prefix, p := location(word)
	var choices []string
	if prefix == "" {
		if role == sourcePath || role == copyPath || role == browsePath && word != "" {
			choices = append(choices, "local:")
		}
		if role == sourcePath || role == targetPath || role == copyPath || role == browsePath && word != "" {
			choices = append(choices, "obs:")
		}
		if role == sourcePath || role == targetPath {
			return choices, false
		}
	}
	if prefix == "local" && (role == remotePath || role == targetPath) || prefix == "obs" && role == localPath {
		return nil, false
	}
	local := prefix == "local" || role == localPath
	var matches []string
	if local {
		if c != nil && c.localDir != "" && !filepath.IsAbs(p) {
			dir, leaf := filepath.Split(p)
			for _, m := range localEntries(filepath.Join(c.localDir, dir)+string(filepath.Separator)+leaf, dirs) {
				matches = append(matches, dir+strings.TrimPrefix(m, filepath.Join(c.localDir, dir)+string(filepath.Separator)))
			}
		} else {
			matches = localEntries(p, dirs)
		}
	} else if c != nil {
		matches = c.remoteEntries(p, dirs)
	}
	for _, m := range matches {
		if prefix != "" {
			m = prefix + ":" + m
		}
		choices = append(choices, m)
	}
	return choices, local
}

// Reuse the short-option parser so -cJf, -f and --file take the same
// position in interactive and external shells.
func completeTar(c *Client, before []string, word string) ([]string, bool) {
	const cursor = "\x00"
	prefix := ""
	for _, p := range []string{"--file=", "--directory="} {
		if strings.HasPrefix(word, p) {
			prefix = p
			word = word[len(p):]
			break
		}
	}
	var a tarArgs
	o, pos, e := parseFlags(append(slices.Clone(before), prefix+cursor), &a)
	if e != nil {
		return nil, false
	}
	choices := []string{}
	local := false
	switch {
	case a.archive == cursor || a.dir == cursor:
		role := sourcePath
		if a.dir == cursor && (strings.HasPrefix(a.archive, "local:") || a.archive == "-") || a.archive == cursor && strings.HasPrefix(a.dir, "local:") {
			role = targetPath
		}
		choices, local = pathMatches(c, role, word, a.dir == cursor)
	case strings.HasPrefix(word, "-") || (!a.create && !a.extract):
		choices = []string{"--help", "--jobs"}
		if a.archive != "-" {
			choices = append(choices, "--json")
			if !o.b["abort"] {
				choices = append(choices, "--dry-run")
			}
			if !o.b["dry-run"] {
				choices = append(choices, "--abort")
			}
		}
		if !a.create && !a.extract {
			choices = append(choices, "-cf", "-xf", "--create", "--extract")
			if a.codec == "" && !a.auto {
				choices = append(choices, "-caf", "-czf", "-cJf", "-cjf", "-xzf", "-xJf", "-xjf")
			}
		}
		if a.archive == "" {
			choices = append(choices, "--file", "-f")
		}
		if a.dir == "" {
			choices = append(choices, "--directory", "-C")
		}
		if a.codec == "" && !a.auto {
			choices = append(choices, "--zstd", "--gzip", "--bzip2", "--xz")
			if !a.extract {
				choices = append(choices, "--auto-compress")
			}
		}
	case a.archive == "":
		choices = []string{"-f", "--file"}
	case a.extract && a.dir == "":
		choices = []string{"-C", "--directory"}
	case a.create && len(pos) == 2:
		if a.dir != "" {
			choices = []string{"."}
		} else {
			role := sourcePath
			if strings.HasPrefix(a.archive, "local:") || a.archive == "-" {
				role = targetPath
			}
			choices, local = pathMatches(c, role, word, true)
		}
	}
	items := sortedMatches(choices, word)
	for i := range items {
		items[i] = prefix + items[i]
	}
	return items, local
}
