package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestResources(t *testing.T) {
	isolated(t)
	data, e := wheel()
	if e != nil {
		t.Fatal(e)
	}
	zipfile, e := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if e != nil {
		t.Fatal(e)
	}
	if _, e = zipfile.Open("bucketport/__init__.py"); e != nil {
		t.Fatal(e)
	}
	for _, name := range []string{"skill", "python", "layout", "training", "sampling", "bundle", "prefetch"} {
		var buf bytes.Buffer
		if e = printHelp(&buf, []string{"help", name}, true); e != nil || buf.Len() == 0 {
			t.Fatal(name, e)
		}
	}
}
func TestExportAssets(t *testing.T) {
	dest := os.Getenv("BP_RELEASE_ASSETS")
	if dest == "" {
		t.Skip("used by release builder")
	}
	data, e := wheel()
	if e != nil {
		t.Fatal(e)
	}
	if e = writeAtomic(filepath.Join(dest, "wheels", wheelName()), data, 0644); e != nil {
		t.Fatal(e)
	}
	if e = writeAtomic(filepath.Join(dest, "man", "man1", "bucketport.1"), []byte(manPage()), 0644); e != nil {
		t.Fatal(e)
	}
}

func TestSystemInstallationDoesNotRequireHome(t *testing.T) {
	if !linuxService {
		t.Skip("Linux system installation")
	}
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME"} {
		t.Setenv(key, "")
	}
	if completionFiles(true)["/usr/share/bash-completion/completions/bucketport"] == "" {
		t.Fatal("missing system completion")
	}
	if hooks, err := completionHooks(completionFiles(true)); err != nil || len(hooks) > 0 {
		t.Fatal(hooks, err)
	}
	data, err := assetFiles(true)
	if err != nil || data[mountUnitPath] == "" {
		t.Fatal(err)
	}
	if !strings.Contains(data["/usr/local/share/bucketport/python/bucketport/__init__.py"], `__version__ = "`+version+`"`) {
		t.Fatal("Python version mismatch")
	}
}

func TestQuickStart(t *testing.T) {
	isolated(t)
	assets, err := assetFiles(false)
	if err != nil {
		t.Fatal(err)
	}
	page := assets[filepath.Join(resourceRoot(false), "guide", "index.html")]
	for _, text := range []string{"https://github.com/ZichaoLong/bucketport/releases/tag/v" + version + `"`, "Bucketport v" + version, "bucketport --host my-server", "bucketport config default --host my-server", "cp -r local:./project obs:project", "bundle create", "cp --verify --exec"} {
		if !strings.Contains(page, text) {
			t.Fatalf("missing %s", text)
		}
	}
	for _, match := range regexp.MustCompile(`<code>(?:bucketport )?(help [a-z ]+)</code>`).FindAllStringSubmatch(page, -1) {
		var output bytes.Buffer
		if err := printHelp(&output, strings.Fields(match[1]), true); err != nil || output.Len() == 0 {
			t.Fatal(match[1], err)
		}
	}
	for _, recipe := range regexp.MustCompile(`(?s)<pre><code>(.*?)</code></pre>`).FindAllStringSubmatch(page, -1) {
		for _, cmd := range strings.Split(strings.TrimSpace(recipe[1]), "\n") {
			cmd = strings.TrimPrefix(cmd, "bucketport ")
			if strings.HasPrefix(cmd, "--host ") || strings.HasPrefix(cmd, "help ") {
				continue
			}
			args := strings.Fields(cmd)
			name := args[0]
			if name == "config" || name == "bundle" {
				name += " " + args[1]
			}
			doc, ok := commands[name]
			if !ok {
				t.Fatal(cmd)
			}
			for _, arg := range args {
				if arg == "--" {
					break
				}
				if arg == "-r" {
					arg = "--recursive"
				}
				if strings.HasPrefix(arg, "--") && !strings.Contains(doc.usage, arg) && !slices.Contains(strings.Fields(doc.flags), arg[2:]) {
					t.Fatal(cmd, arg)
				}
			}
		}
	}
}

func TestPublicSkill(t *testing.T) {
	const dir = "skills/bucketport"
	var spec struct {
		Schema  int
		Topics  map[string]string
		Indexes map[string]string
	}
	raw, err := distribution.ReadFile(dir + "/public.json")
	if err != nil || json.Unmarshal(raw, &spec) != nil || spec.Schema != 1 {
		t.Fatal("missing public catalog", err)
	}
	allowed := map[string]bool{}
	for name, file := range spec.Topics {
		target := path.Join(dir, file)
		if _, err := distribution.ReadFile(target); err != nil || strings.HasSuffix(target, "/ADMIN.md") {
			t.Fatal(name, err)
		}
		allowed[target] = true
	}
	for _, file := range spec.Indexes {
		allowed[path.Join(dir, file)] = true
	}
	body, err := distribution.ReadFile(dir + "/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, link := range regexp.MustCompile("\\]\\(([^)#]+)").FindAllStringSubmatch(string(body), -1) {
		if !allowed[path.Join(dir, link[1])] {
			t.Error("unregistered link", link[1])
		}
	}
}
