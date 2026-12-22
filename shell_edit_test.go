package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/rivo/uniseg"
)

func TestEditClusters(t *testing.T) {
	for _, cluster := range []string{"中", "ｅ", "e\u0301", "👩‍💻", "🇨🇳", "👍🏽"} {
		s := editState{editSession: &editSession{}, editLine: atEnd("abc" + cluster + "界")}
		s.edit("\x1b[D")
		s.edit("\x7f")
		if s.editLine != (editLine{"abc界", 3}) {
			t.Fatal(cluster, s.editLine)
		}
		s.edit("\x1f")
		s.edit("\x02")
		s.edit("\x04")
		if s.editLine != (editLine{"abc界", 3}) {
			t.Fatal(cluster, s.editLine)
		}
		s.edit(cluster)
		s.edit("\x14")
		if s.text != "abc界"+cluster {
			t.Fatal(cluster, s.text)
		}
	}
}

func TestEditReadline(t *testing.T) {
	const input = "cp local:./训练数据/模型-v2.pt obs:备份/实验一/模型.pt"
	s := editState{editSession: &editSession{}, editLine: atEnd(input)}
	for _, k := range []string{"\x1b[1;5D", "\x1b[1;3D", "\x1bb", "\x1b[5D"} {
		s.edit(k)
		if input[s.pos:] != "pt" {
			t.Fatal(k, s.pos)
		}
		s.edit("\x1bf")
		if s.pos != len(input) {
			t.Fatal(k, s.pos)
		}
	}
	s.edit("\x1bb")
	s.edit("\x1bb")
	if input[s.pos:] != "模型.pt" {
		t.Fatal(s.pos)
	}
	s.edit("\x05")
	s.edit("\x17")
	if s.text != "cp local:./训练数据/模型-v2.pt " {
		t.Fatal(s.text)
	}
	s.edit("\x19")
	s.edit("\x1b\x7f")
	if s.text != strings.TrimSuffix(input, "pt") {
		t.Fatal(s.text)
	}
	s.edit("\x15")
	s.edit("\x19")
	if s.text != input {
		t.Fatal(s.text)
	}
	s.edit("\x01")
	s.edit("\x1bd")
	if s.text != input[2:] {
		t.Fatal(s.text)
	}
	s.edit("\x0b")
	if s.text != "" {
		t.Fatal(s.text)
	}
}

func TestEditHistoryIsolation(t *testing.T) {
	h := &editSession{kill: "clip"}
	h.remember("cd obs:实验一")
	h.remember("pwd")
	h.remember("fetch https://example.test/secret obs:name")
	s := editState{editSession: h, index: len(h.history), editLine: atEnd("draft")}
	s.edit("\x1b[A")
	if s.text != "pwd" {
		t.Fatal(s.text)
	}
	s.edit("\x1b[B")
	s.edit("\x12")
	s.searchKey("实验")
	if s.text != "cd obs:实验一" {
		t.Fatal(s.text)
	}
	s.searchKey("\x03")
	if s.text != "draft" {
		t.Fatal(s.text)
	}
	s.edit("\x12")
	s.searchKey("missing input")
	if !s.searchKey("\r") || s.text != "draft" {
		t.Fatal("failed search must not submit an unrelated command")
	}
	for _, mode := range []editMode{secretInput, confirmInput} {
		s = editState{editSession: h, mode: mode, index: len(h.history)}
		for _, k := range []string{"\x10", "\x12", "\x19", "hidden", "\x15", "\x1f"} {
			s.edit(k)
		}
		if s.text != "" || s.search != nil || h.kill != "clip" || len(s.undo) != 0 || len(h.history) != 2 {
			t.Fatal(s)
		}
	}
}

func TestEditWrap(t *testing.T) {
	const prompt = "obs:训练> "
	l := atEnd("A👩‍💻中e\u0301文")
	for w := 4; w <= 64; w++ {
		f := layoutInput(prompt, l, w, 100)
		if strings.Join(f.lines, "") != prompt+l.text || f.row != len(f.lines)-1 || f.col != uniseg.StringWidth(f.lines[f.row]) {
			t.Fatal(w, f)
		}
		for _, row := range f.lines {
			if uniseg.StringWidth(row) >= w || strings.HasSuffix(row, "👩") || strings.HasSuffix(row, "e") {
				t.Fatal(w, row)
			}
		}
	}
	a := layoutInput("", atEnd("中文"), 80, 5)
	b := layoutInput("", atEnd("中"), 80, 5)
	c := layoutInput("", editLine{}, 80, 5)
	if a.col != 4 || b.col != 2 || c.col != 0 || a.paint(b) != "\r\x1b[2C\x1b[J" || b.paint(c) != "\r\x1b[J" {
		t.Fatal(a, b, c)
	}
	f := layoutInput("", atEnd("abcd界"), 6, 2)
	if !slices.Equal(f.lines, []string{"abcd", "界"}) || f.row != 1 || f.col != 2 {
		t.Fatal(f)
	}
}

func TestShellPasteAndKeySequences(t *testing.T) {
	afterEscape := shellEditor{in: bufio.NewReader(strings.NewReader("\x1b中文"))}
	for _, want := range []string{"中", "文"} {
		if got, err := afterEscape.readKey(); err != nil || got != want {
			t.Fatal(got, err)
		}
	}
	e := shellEditor{in: bufio.NewReader(strings.NewReader("中文\x1b[1;5D\x1b[200~a b中\x1b[201~\r"))}
	for _, want := range []string{"中文", "\x1b[1;5D", "\x1b[200~"} {
		if got, err := e.readKey(); err != nil || got != want {
			t.Fatal(got, err)
		}
	}
	if got, err := e.paste(); err != nil || got != "a b中" {
		t.Fatal(got, err)
	}
	if got, err := e.readKey(); err != nil || got != "\r" {
		t.Fatal(got, err)
	}
}

func TestInterruptedTransferInputs(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	stop()
	c := &Client{commandContext: ctx}
	if _, err := io.Copy(io.Discard, commandReader{strings.NewReader("file"), c}); !isCode(err, "interrupted") {
		t.Fatal(err)
	}
	n, err := c.transferTree(func(yield func(treeFile) error) error { return nil }, nil)
	if n != 0 || !isCode(err, "interrupted") && !errors.Is(err, context.Canceled) {
		t.Fatal(n, err)
	}
}
