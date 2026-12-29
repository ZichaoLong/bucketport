package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/rivo/uniseg"
)

func TestTerminalColumnsAndFlags(t *testing.T) {
	for _, test := range []struct {
		name   string
		render func(*bytes.Buffer) error
		words  []string
	}{
		{"welcome", func(b *bytes.Buffer) error { return welcome(b) }, []string{"浏览本地或 OBS 文件", "上传\n", "下载\n", "单向同步", "从 HTTPS", "复制、移动、删除", "生成浏览器临时下载链接", "打包，-xf 解包"}},
		{"groups", func(b *bytes.Buffer) error { return printCommandGroups(b, true) }, []string{"pwd ls", "cp mv", "mkdir rmdir", "bundle prefetch", "status"}},
	} {
		var out bytes.Buffer
		if e := test.render(&out); e != nil {
			t.Fatal(e)
		}
		if strings.Count(out.String(), "help all") > 1 {
			t.Fatal("duplicate help")
		}
		col := -1
		for _, word := range test.words {
			a, _, ok := strings.Cut(out.String(), word)
			v := uniseg.StringWidth(a[strings.LastIndex(a, "\n")+1:])
			if !ok || col >= 0 && col != v {
				t.Fatalf("%s %q at %d not %d\n%s", test.name, word, v, col, out.String())
			}
			col = v
		}
	}
	var b bytes.Buffer
	rows := textRows{{"中", "第一列"}, {"e\u0301", "第二列"}, {"👩‍💻", "a very long message"}}
	if err := rows.render(&b, 16, 2); err != nil || !strings.Contains(b.String(), "\n    a very long") {
		t.Fatal(b.String(), err)
	}
	if clipped("e\u0301👩‍💻中文", 4) != "e\u0301👩‍💻…" {
		t.Fatal("grapheme split")
	}
	c := &Client{}
	if !slices.Equal(completions(c, []string{"tar", "-caf", "obs:path.tar"}, ""), []string{"local:", "obs:"}) {
		t.Fatal("missing destination choices")
	}
	if len(completions(c, []string{"tar", "-caf", "obs:path.tar"}, "--std")) > 0 {
		t.Fatal("stdout in shell")
	}
	if len(completions(c, []string{"bundle", "append"}, "--over")) > 0 {
		t.Fatal("incompatible overwrite suggested")
	}
}
func TestTarHintSingleLine(t *testing.T) {
	for _, width := range []int{24, 40, 56, 64, 72, 80, 120} {
		line := tarHint(width, 30)
		if strings.Contains(line, "\n") || uniseg.StringWidth(line) > width {
			t.Fatalf("tar help wraps at %d columns: %q", width, line)
		}
		for _, word := range []string{"tar", "打包", "-x", "解包"} {
			if !strings.Contains(line, word) {
				t.Fatalf("missing %s at %d columns: %q", word, width, line)
			}
		}
		if width >= 40 && (!strings.Contains(line, "OBS 内") || !(strings.Contains(line, "双向") || strings.Contains(line, "↔"))) {
			t.Fatalf("missing directions at %d columns: %q", width, line)
		}
		if width >= 80 && !strings.Contains(line, "本地 ↔ OBS 和 OBS 内操作") {
			t.Fatalf("missing directions at %d columns: %q", width, line)
		}
	}
}

func TestInheritedShardLocation(t *testing.T) {
	root := "/home/reader/data"
	id := hexID()
	m := dsManifest{Generation: hexID(), Revision: 1, Format: appendFormat, Parents: []string{id}}
	if e := m.validateParents(); e != nil {
		t.Fatal(e)
	}
	x := dsObject{Owner: id, Hash: dsHash([]byte("x")), Bytes: 1, ETag: strings.Repeat("a", 32)}
	key := shardKey(m.storage(root), x)
	if !x.valid() || key != path.Join(root, datasetObjects, "generations", id, datasetObjects, "shards", x.Hash) {
		t.Fatal(key)
	}
	for _, id := range []string{"", "..", "../../home", m.Generation} {
		m.Parents = []string{id}
		if m.validateParents() == nil {
			t.Fatal("bad owner", id)
		}
	}
	m.Parents = []string{hexID()}
	m.Format = datasetFormat
	if m.validateParents() == nil {
		t.Fatal("legacy descriptor with dependencies")
	}
}
func TestSealedTarDirectory(t *testing.T) {
	entry := Info{Key: "中文/a", Size: 123, ETag: strings.Repeat("a", 32)}
	c := &Client{s: packIntercept{call: func(r Request) (Answer, error) {
		if r.Op == "stat" && r.Path == "/home/alice/data/"+entry.Key {
			return Answer{Info: &entry}, nil
		}
		if r.Op != "pack-list" {
			t.Fatal("unexpected data access")
		}
		return Answer{Page: &Page{Entries: []Info{entry}}}, nil
	}}}
	x := tarExport{job: packJob{Client: c, packRun: packRun{Source: "/home/alice/data"}}}
	s, e := x.localInventory(true, nil)
	if e != nil || s.Files != 1 || s.Bytes != 123 {
		t.Fatal(s, e)
	}
	entry.Mtime = "2004-01-02T03:04:05.123456789Z"
	if _, err := x.localInventory(false, nil); !isCode(err, "conflict") {
		t.Fatal("timestamp changed", err)
	}
	entry.Mtime = ""
	entry.ETag = strings.Repeat("b", 32)
	_, e = x.localInventory(false, func(Info, []byte) error { t.Fatal("changed entry passed to writer"); return nil })
	if !isCode(e, "conflict") {
		t.Fatal(e)
	}
	for _, key := range []string{"a/.bucketport-data/x", "a/.bucketport-dataset.json", "../secret", "d/"} {
		entry.Key = key
		if _, e = c.directorySnapshot("root", nil); e == nil {
			t.Fatal("accepted", key)
		}
	}
	if _, e = packHeader(Info{Key: "wide", Size: maxPackSize + 1, ETag: entry.ETag}); e != nil {
		t.Fatal(e)
	}
}
func TestAppendIncompatibleOptions(t *testing.T) {
	for _, flag := range []string{"overwrite", "remove-source", "samples"} {
		o := options{b: map[string]bool{"append": true, flag: true}}
		if _, e := (&Client{}).buildDataset("a", "b", o, false); e == nil {
			t.Fatal(flag)
		}
	}
}
func BenchmarkPagedInventory(b *testing.B) {
	for _, count := range []int{100, 1000, 10000, 100000, 1000000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			etag := strings.Repeat("b", 32)
			for range b.N {
				next := 0
				c := &Client{s: packIntercept{call: func(r Request) (Answer, error) {
					p := Page{}
					end := min(count, next+r.Limit)
					for ; next < end; next++ {
						p.Entries = append(p.Entries, Info{Key: fmt.Sprintf("frame/%09d.jpg", next), ETag: etag, Size: 4096})
					}
					if next < count {
						p.Next = base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%09d", next)))
					}
					return Answer{Page: &p}, nil
				}}}
				if _, e := c.directorySnapshot("root", nil); e != nil || next != count {
					b.Fatal(e, next)
				}
			}
		})
	}
}
