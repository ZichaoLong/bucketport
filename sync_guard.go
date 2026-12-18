package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

// Two independent directory enumerations can return a different order. Hash
// per path, then combine without storing all keys. This is a change detector,
// not a content checksum or a replacement for the individual deletion guards.
type treeFingerprint struct {
	count int64
	sum   [sha256.Size]byte
}

func (t *treeFingerprint) add(parent string, i Info) {
	b, _ := json.Marshal([]any{parent, i.Key, i.Dir, i.Size, i.ETag, i.Mtime, i.Modified})
	h := sha256.Sum256(b)
	t.count++
	for n, v := range h {
		t.sum[n] ^= v
	}
}
func (p *syncPlan) unchangedTree() error {
	p.owner.progress.phase("复查源目录", "项", p.inventory.count)
	if p.from.c != nil && p.from.c.virtual != nil {
		if e := p.from.c.virtual.stillPublished(); e != nil {
			return e
		}
	}
	var next treeFingerprint
	var visit func(string) error
	visit = func(rel string) error {
		return p.from.batches(rel, func(batch []Info) error {
			for _, v := range batch {
				next.add(rel, v)
				p.owner.progress.advance(1)
				if v.Dir {
					key := path.Join(rel, v.Key)
					if p.excluded(key) {
						continue
					}
					if id := p.embedded[key]; id != "" {
						m, e := latestPublication(p.from.c, p.from.name(key))
						if e != nil || m.id() != id {
							return fail("源 bundle 已改变")
						}
						continue
					}
					if err := visit(key); err != nil {
						return err
					}
				}
			}
			return nil
		})
	}
	if err := visit(""); err != nil {
		return err
	}
	if p.inventory != next {
		return fault("conflict", "扫描期间源目录发生变化，已停止清理")
	}
	return nil
}

func (p *syncPlan) checkRoots(first bool) error {
	for n, s := range []syncEnd{p.from, p.to} {
		if s.c != nil {
			continue
		}
		st, err := os.Lstat(s.root)
		if errors.Is(err, os.ErrNotExist) && first && n == 1 {
			continue
		}
		if err != nil {
			return err
		}
		if !st.IsDir() || !first && (p.roots[n] == nil || !os.SameFile(p.roots[n], st)) {
			return fail("同步目录已变化，拒绝清理 %q", s.root)
		}
		if err = guardDirectory(s.root, n == 1); err != nil {
			return err
		}
		p.roots[n] = st
	}
	return nil
}

// Do not recursively remove a home, a mounted filesystem or a tree spanning
// nested mounts. Check again immediately before destructive synchronization.
func guardDirectory(dir string, remove bool) error {
	if remove {
		if home, e := os.UserHomeDir(); e == nil {
			if actual, e := filepath.EvalSymlinks(home); e == nil {
				if rel, e := filepath.Rel(dir, actual); e == nil && (rel == "." || filepath.IsLocal(rel)) {
					return fail("拒绝清理用户家目录或其上级目录")
				}
			}
		}
	}
	if runtime.GOOS != "linux" {
		return nil
	}
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	defer f.Close()
	decode := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, "\\")
	scanner := bufio.NewScanner(f)
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 6 {
			return fail("无法核对挂载点")
		}
		point := decode.Replace(fields[4])
		if point == dir && remove || strings.HasPrefix(point, dir+"/") {
			return fail("清理范围涉及挂载点 %q，请分别处理子目录", point)
		}
	}
	return scanner.Err()
}
