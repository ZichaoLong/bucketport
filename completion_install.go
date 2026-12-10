package main

import (
	"bytes"
	_ "embed"
	"errors"
	"golang.org/x/text/encoding/unicode"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"
)

//go:embed completions/bucketport.bash
var bashCompletion string

//go:embed completions/_bucketport
var zshCompletion string

//go:embed completions/bucketport.ps1
var psCompletion string

func completionScript(shell string) (string, error) {
	switch shell {
	case "bash":
		return bashCompletion, nil
	case "zsh":
		return zshCompletion, nil
	case "powershell":
		return psCompletion, nil
	}
	return "", fail("choose bash, zsh or powershell")
}

type profileHook struct {
	Line    string `json:"line"`
	Created bool   `json:"created,omitempty"`
}

func completionFiles(system bool) map[string]string {
	data := filepath.Dir(xdg("XDG_DATA_HOME", ".local/share"))
	if system {
		data = "/usr/share"
	}
	files := map[string]string{}
	if runtime.GOOS == "windows" {
		files[filepath.Join(data, "bucketport", "completion.ps1")] = psCompletion
		return files
	}
	files[filepath.Join(data, "bash-completion", "completions", "bucketport")] = bashCompletion
	if system {
		files["/usr/share/zsh/vendor-completions/_bucketport"] = zshCompletion
	} else if runtime.GOOS == "darwin" || filepath.Base(os.Getenv("SHELL")) == "zsh" {
		files[filepath.Join(data, "bucketport", "_bucketport")] = zshCompletion
	}
	return files
}
func completionHooks(files map[string]string) (map[string]string, error) {
	hooks := map[string]string{}
	for p := range files {
		switch filepath.Base(p) {
		case "_bucketport":
			if p == "/usr/share/zsh/vendor-completions/_bucketport" {
				continue
			}
			dir := os.Getenv("ZDOTDIR")
			if dir == "" {
				dir = homeDir()
			}
			q := quoteWordForShell(p)
			hooks[filepath.Join(dir, ".zshrc")] = "[[ -r " + q + " ]] && source " + q + " # Bucketport completion"
		case "completion.ps1":
			for _, shell := range []string{"pwsh", "powershell"} {
				exe, err := exec.LookPath(shell)
				if err != nil {
					continue
				}
				// PowerShell resolves redirected Documents folders and edition-specific profiles.
				out, err := exec.Command(exe, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", "[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false); [Console]::Write($PROFILE.CurrentUserAllHosts)").Output()
				if err != nil {
					return nil, err
				}
				profile := strings.TrimSpace(string(out))
				if !filepath.IsAbs(profile) {
					return nil, fail("cannot locate %s profile", shell)
				}
				q := "'" + strings.ReplaceAll(p, "'", "''") + "'"
				hooks[profile] = "if (Test-Path -LiteralPath " + q + ") { . " + q + " } # Bucketport completion"
			}
		}
	}
	return hooks, nil
}
func quoteWordForShell(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }

// Preserve the profile's other lines, newline convention, encoding and permissions.
func editProfile(p string, h profileHook, add bool) error {
	data, e := os.ReadFile(p)
	if errors.Is(e, os.ErrNotExist) && !add {
		return nil
	}
	if e != nil && !errors.Is(e, os.ErrNotExist) {
		return e
	}
	mode := os.FileMode(0600)
	if e == nil {
		p, e = filepath.EvalSymlinks(p)
		if e != nil {
			return e
		}
		st, e := os.Stat(p)
		if e != nil {
			return e
		}
		mode = st.Mode().Perm()
	}
	var codec unicode.Endianness
	utf16File := false
	bom := []byte{}
	switch {
	case bytes.HasPrefix(data, []byte{0xff, 0xfe}):
		codec = unicode.LittleEndian
		utf16File = true
	case bytes.HasPrefix(data, []byte{0xfe, 0xff}):
		codec = unicode.BigEndian
		utf16File = true
	case bytes.HasPrefix(data, []byte{0xef, 0xbb, 0xbf}):
		bom = data[:3]
		data = data[3:]
	case len(data) == 0 && runtime.GOOS == "windows":
		bom = []byte{0xef, 0xbb, 0xbf}
	}
	if utf16File {
		data, e = unicode.UTF16(codec, unicode.ExpectBOM).NewDecoder().Bytes(data)
		if e != nil {
			return e
		}
	}
	if !utf8.Valid(data) {
		return fail("unsupported shell profile encoding: %s", p)
	}
	s := string(data)
	nl := "\n"
	if strings.Contains(s, "\r\n") || s == "" && runtime.GOOS == "windows" {
		nl = "\r\n"
	}
	var result strings.Builder
	found := false
	for line := range strings.SplitAfterSeq(s, "\n") {
		if strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r") == h.Line {
			found = true
			if !add {
				continue
			}
		}
		result.WriteString(line)
	}
	if found == add {
		return nil
	}
	if add {
		if len(s) > 0 && !strings.HasSuffix(s, "\n") {
			result.WriteString(nl)
		}
		result.WriteString(h.Line + nl)
	}
	if !add && h.Created && result.Len() == 0 {
		return safeRemove(p)
	}
	raw := []byte(result.String())
	if utf16File {
		raw, e = unicode.UTF16(codec, unicode.UseBOM).NewEncoder().Bytes(raw)
		if e != nil {
			return e
		}
	} else {
		raw = append(bytes.Clone(bom), raw...)
	}
	return writeAtomic(p, raw, mode)
}
func verifyCompletions(files map[string]string, r installRecord) error {
	for p := range files {
		if !present(p) {
			continue
		}
		h, e := fileHash(p)
		if e != nil {
			return e
		}
		if expected, ok := r.Completions[p]; !ok || h != expected {
			return fail("preserving unmanaged or modified completion: %s", p)
		}
	}
	return nil
}
