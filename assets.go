package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

//go:embed guide/index.html README.md docs/*.md python/bucketport/*.py examples/*.py skills/bucketport/SKILL.md skills/bucketport/public.json skills/bucketport/agents/openai.yaml deploy/bucketport-mount.service
var distribution embed.FS

const mountUnitPath = "/etc/systemd/system/bucketport-mount.service"

func resourceRoot(system bool) string {
	if system {
		return "/usr/local/share/bucketport"
	}
	return xdg("XDG_DATA_HOME", ".local/share")
}
func wheelName() string { return "bucketport-" + version + "-py3-none-any.whl" }

// The wheel contains exactly the standard-library Python sources installed
// for PYTHONPATH. Create it from the embedded tree, including a hashed RECORD.
func wheel() ([]byte, error) {
	info := "bucketport-" + version + ".dist-info/"
	files := map[string]string{
		info + "WHEEL":    "Wheel-Version: 1.0\nGenerator: bucketport\nRoot-Is-Purelib: true\nTag: py3-none-any\n",
		info + "METADATA": "Metadata-Version: 2.1\nName: bucketport\nVersion: " + version + "\nSummary: File layout and training helpers for Bucketport\nRequires-Python: >=3.9\n\n",
	}
	names, e := fs.Glob(distribution, "python/bucketport/*.py")
	if e != nil {
		return nil, e
	}
	for _, p := range names {
		raw, e := distribution.ReadFile(p)
		if e != nil {
			return nil, e
		}
		files[strings.TrimPrefix(p, "python/")] = string(raw)
	}
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	var rec strings.Builder
	for _, p := range slices.Sorted(maps.Keys(files)) {
		h := sha256.Sum256([]byte(files[p]))
		fmt.Fprintf(&rec, "%s,sha256=%s,%d\n", p, base64.RawURLEncoding.EncodeToString(h[:]), len(files[p]))
	}
	files[info+"RECORD"] = rec.String() + info + "RECORD,,\n"
	for _, p := range slices.Sorted(maps.Keys(files)) {
		dst, e := w.CreateHeader(&zip.FileHeader{Name: p, Method: zip.Store, ModifiedDate: 33})
		if e != nil {
			return nil, e
		}
		if _, e = dst.Write([]byte(files[p])); e != nil {
			return nil, e
		}
	}
	if e = w.Close(); e != nil {
		return nil, e
	}
	return buf.Bytes(), nil
}
func manPage() string {
	var s strings.Builder
	s.WriteString(".TH BUCKETPORT 1 \"\" \"Bucketport " + version + "\"\n.SH NAME\nbucketport \\- OBS file manager\n.SH SYNOPSIS\n.nf\n" + usage + ".fi\n.SH TRAINING\n")
	for _, name := range []string{"all", "cp", "mv", "sync", "stream", "mount", "pending", "bundle", "training", "layout", "sampling", "python"} {
		fmt.Fprintf(&s, ".PP\n.B bucketport help %s\n", name)
	}
	s.WriteString(".SH COMMANDS\n")
	for _, key := range slices.Sorted(maps.Keys(commands)) {
		d := commands[key]
		fmt.Fprintf(&s, ".TP\n.B %s\n%s\n", d.usage, d.description)
		for _, f := range strings.Fields(d.flags) {
			fmt.Fprintf(&s, ".br\n--%s  %s\n", f, optionHint(key, f))
		}
	}
	return s.String()
}
func assetFiles(system bool) (map[string]string, error) {
	root := resourceRoot(system)
	out := map[string]string{filepath.Join(root, "VERSION"): version + "\n"}
	err := fs.WalkDir(distribution, ".", func(p string, d fs.DirEntry, e error) error {
		if e != nil || d.IsDir() {
			return e
		}
		raw, e := distribution.ReadFile(p)
		if e != nil {
			return e
		}
		target := filepath.Join(root, filepath.FromSlash(p))
		if p == "deploy/bucketport-mount.service" {
			if !system {
				return nil
			}
			target = mountUnitPath
		}
		out[target] = string(raw)
		return nil
	})
	if err != nil {
		return nil, err
	}
	data, e := wheel()
	if e != nil {
		return nil, e
	}
	out[filepath.Join(root, "wheels", wheelName())] = string(data)
	if runtime.GOOS != "windows" {
		out[filepath.Join(filepath.Dir(root), "man", "man1", "bucketport.1")] = manPage()
	}
	return out, nil
}
func installAssets(assets map[string]string, r installRecord, next *installRecord, system bool) error {
	for p, h := range next.Assets {
		body, ok := assets[p]
		if !ok || hashString([]byte(body)) != h {
			return fail("resource mismatch: %s", p)
		}
		if system {
			if e := os.MkdirAll(filepath.Dir(p), 0755); e != nil {
				return e
			}
		}
		if err := writeAtomic(p, []byte(body), 0644); err != nil {
			return err
		}
	}
	for p := range r.Assets {
		if _, ok := next.Assets[p]; !ok {
			if e := safeRemove(p); e != nil {
				return e
			}
		}
	}
	return nil
}
func installedRoot() string {
	bin, _ := os.Executable()
	if bin == exeSystem {
		return resourceRoot(true)
	}
	if bin == userBin() {
		return resourceRoot(false)
	}
	dir := filepath.Dir(bin)
	if present(filepath.Join(dir, "python", "bucketport", "__init__.py")) {
		return dir
	}
	return resourceRoot(false)
}
func pythonHelp() string {
	root := installedRoot()
	dir := filepath.Join(root, "python")
	whl := filepath.Join(root, "wheels", wheelName())
	if !present(filepath.Join(dir, "bucketport", "__init__.py")) {
		return "先从发行目录运行 bucketport install --user，或将发行包的 python 目录加入 PYTHONPATH。\n"
	}
	quote := func(x string) string { return "'" + strings.ReplaceAll(x, "'", "'\\''") + "'" }
	export := "export PYTHONPATH=" + quote(dir) + "\"${PYTHONPATH:+:$PYTHONPATH}\""
	if runtime.GOOS == "windows" {
		quote = func(x string) string { return "'" + strings.ReplaceAll(x, "'", "''") + "'" }
		export = "$env:PYTHONPATH = " + quote(dir) + " + $(if ($env:PYTHONPATH) { ';' + $env:PYTHONPATH })"
	}
	hint := "临时加载\n  " + export + "\n"
	if present(whl) {
		hint += "\n也可安装到当前 Python 环境\n  python -m pip install " + quote(whl) + "\n"
	}
	return hint + "\n验证\n  python -c \"from bucketport import prefetch\"\n示例  " + filepath.Join(root, "examples") + "\nAI Skill  " + filepath.Join(root, "skills", "bucketport") + "\n"
}
