package main

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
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
	for _, name := range []string{"python", "layout", "training", "sampling", "bundle", "prefetch"} {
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
