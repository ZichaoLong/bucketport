package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/rivo/uniseg"
	"golang.org/x/term"
)

type shellEditor struct {
	editSession
	in         *bufio.Reader
	out        *os.File
	complete   func(string, int, rune) (string, int, bool)
	candidates strings.Builder
}

func (c *Client) newShellEditor() *shellEditor {
	e := &shellEditor{in: bufio.NewReader(os.Stdin), out: os.Stderr}
	e.complete = c.tabComplete(&e.candidates)
	return e
}

// Explicit line breaks keep a wide grapheme off the last single cell.
// Never split a cluster or depend on a terminal's delayed autowrap.
type editFrame struct {
	lines    []string
	row, col int
}

func layoutInput(prompt string, l editLine, w, h int) editFrame {
	width := max(w-1, 2)
	height := max(h, 1)
	raw := prompt + l.text
	cursor := len(prompt) + l.pos
	f := editFrame{}
	begin, x := 0, 0
	g := uniseg.NewGraphemes(raw)
	for g.Next() {
		i, j := g.Positions()
		if x+g.Width() > width {
			f.lines = append(f.lines, raw[begin:i])
			begin, x = i, 0
		}
		if i <= cursor && cursor < j {
			f.row, f.col = len(f.lines), x
		}
		x += g.Width()
	}
	if cursor == len(raw) {
		f.row, f.col = len(f.lines), x
	}
	f.lines = append(f.lines, raw[begin:])
	if len(f.lines) > height {
		top := max(0, f.row-height+1)
		f.lines = f.lines[top:min(top+height, len(f.lines))]
		f.row -= top
	}
	return f
}

func moveRows(b *strings.Builder, delta int) {
	if delta < 0 {
		fmt.Fprintf(b, "\x1b[%dA", -delta)
	}
	if delta > 0 {
		fmt.Fprintf(b, "\x1b[%dB", delta)
	}
}

func commonCells(old, next string) (int, int) {
	a, b := uniseg.NewGraphemes(old), uniseg.NewGraphemes(next)
	end, x := 0, 0
	for a.Next() && b.Next() && a.Str() == b.Str() {
		_, end = a.Positions()
		x += a.Width()
	}
	return end, x
}

func (prev editFrame) paint(next editFrame) string {
	var b strings.Builder
	y := prev.row
	if len(prev.lines) > 0 && !slices.Equal(next.lines, prev.lines) {
		// Redraw the changed suffix and erase the old tail, including
		// previously wrapped lines. Cursor motion is always in cells.
		b.WriteByte('\r')
		moveRows(&b, -y)
		y = 0
		end, x := commonCells(prev.lines[0], next.lines[0])
		if x > 0 {
			fmt.Fprintf(&b, "\x1b[%dC", x)
		}
		b.WriteString("\x1b[J")
		b.WriteString(next.lines[0][end:])
	} else if len(prev.lines) == 0 {
		b.WriteString(next.lines[0])
	}
	if !slices.Equal(next.lines, prev.lines) {
		for _, line := range next.lines[1:] {
			b.WriteString("\r\n")
			b.WriteString(line)
			y++
		}
		if y == next.row && next.col == uniseg.StringWidth(next.lines[y]) {
			return b.String()
		}
	} else if prev.col == next.col && y == next.row {
		return ""
	}
	b.WriteByte('\r')
	moveRows(&b, next.row-y)
	if next.col > 0 {
		fmt.Fprintf(&b, "\x1b[%dC", next.col)
	}
	return b.String()
}

func (e *shellEditor) readKey() (string, error) {
	r, n, err := e.in.ReadRune()
	if err != nil {
		return "", err
	}
	if r == utf8.RuneError && n == 1 {
		return "", fail("shell input contains an invalid UTF-8 name")
	}
	if r != '\x1b' {
		// Coalesce a buffered run of literal text (pastes and IME commits).
		if r >= ' ' && r != 127 && e.in.Buffered() > 0 {
			data, _ := e.in.Peek(e.in.Buffered())
			count := 0
			for count < len(data) && utf8.FullRune(data[count:]) {
				ch, size := utf8.DecodeRune(data[count:])
				if ch < 32 || ch == 127 || ch == utf8.RuneError && size == 1 {
					break
				}
				count += size
			}
			s := string(r) + string(data[:count])
			e.in.Discard(count)
			return s, nil
		}
		return string(r), nil
	}
	key := "\x1b"
	for len(key) < 32 {
		if e.in.Buffered() == 0 && !terminalReady(int(os.Stdin.Fd())) {
			return key, nil
		}
		c, size, err := e.in.ReadRune()
		if err != nil {
			return "", err
		}
		if c == utf8.RuneError && size == 1 {
			return "", fail("shell input contains an invalid UTF-8 name")
		}
		if c >= utf8.RuneSelf {
			return string(c), nil
		}
		if c == 3 || c == 4 || c == '\r' || c == '\n' {
			return string(c), nil
		}
		key += string(c)
		if key == "\x1b\x1b" {
			continue
		}
		if key == "\x1b[" || key == "\x1bO" || key == "\x1b\x1b[" {
			continue
		}
		if c >= 0x40 || len(key) == 2 {
			break
		}
	}
	return key, nil
}

// Bracketed paste is literal text, never keystrokes or confirmation input.
// Reject a multi-line paste as a unit rather than submitting partial commands.
func (e *shellEditor) paste() (string, error) {
	const stop = "\x1b[201~"
	var b strings.Builder
	match := 0
	for {
		c, err := e.in.ReadByte()
		if err != nil {
			return "", err
		}
		if c == stop[match] {
			match++
			if match == len(stop) {
				break
			}
			continue
		}
		if match != 0 {
			b.WriteString(stop[:match])
			match = 0
			if c == stop[0] {
				match++
				continue
			}
		}
		b.WriteByte(c)
		if b.Len() > maxInputBytes {
			return "", fail("粘贴内容过长")
		}
	}
	v := strings.TrimRight(b.String(), "\r\n")
	if !utf8.ValidString(v) || !printableInput(v) {
		fmt.Fprint(e.out, "\a")
		return "", nil
	}
	return v, nil
}

var errEditCancel = errors.New("已取消输入")

func (e *shellEditor) read(prompt string, mode editMode) (answer string, err error) {
	fd := int(os.Stdin.Fd())
	state, err := term.MakeRaw(fd)
	if err != nil {
		return "", err
	}
	var screen editFrame
	defer func() {
		// Leave subsequent program output below the entire edited command.
		var b strings.Builder
		moveRows(&b, max(0, len(screen.lines)-1-screen.row))
		b.WriteString("\x1b[?2004l\r\n")
		fmt.Fprint(e.out, b.String())
		if restore := term.Restore(fd, state); restore != nil {
			err = restore
		}
	}()
	fmt.Fprint(e.out, "\x1b[?2004h")
	s := editState{editSession: &e.editSession, index: len(e.history), mode: mode}
	w, h := 0, 0
redraw:
	for {
		cols, rows, szerr := term.GetSize(int(e.out.Fd()))
		if szerr != nil || cols < 3 || rows < 1 {
			cols, rows = 80, 24
		}
		if w != 0 && (cols != w || rows != h) {
			// A terminal may have reflowed the old display on resize.
			var b strings.Builder
			b.WriteByte('\r')
			moveRows(&b, -min(screen.row, rows-1))
			b.WriteString("\x1b[J")
			fmt.Fprint(e.out, b.String())
			screen = editFrame{}
		}
		w, h = cols, rows
		label, line := prompt, s.editLine
		if mode == secretInput {
			line = editLine{}
		}
		if r := s.search; r != nil {
			marker := "搜索"
			if !r.found {
				marker = "未找到"
			}
			label = "(" + marker + " " + r.query + ") "
		}
		next := layoutInput(label, line, w, h)
		if output := screen.paint(next); output != "" {
			if _, err = io.WriteString(e.out, output); err != nil {
				return "", err
			}
		}
		screen = next
		for e.in.Buffered() == 0 && !terminalReady(fd) {
			n, m, err := term.GetSize(int(e.out.Fd()))
			if err == nil && n >= 3 && m > 0 && (w != n || h != m) {
				continue redraw
			}
		}
		key, err := e.readKey()
		if err != nil {
			return "", err
		}
		if key == "\x1b[200~" {
			key, err = e.paste()
			if err != nil {
				return "", err
			}
			if key == "" {
				continue
			}
		}
		if s.search != nil && s.searchKey(key) {
			continue
		}
		switch key {
		case "\r", "\n":
			if key == "\r" && e.in.Buffered() > 0 {
				if b, _ := e.in.Peek(1); len(b) > 0 && b[0] == '\n' {
					e.in.Discard(1)
				}
			}
			if mode == commandInput {
				e.remember(s.text)
			}
			return s.text, nil
		case "\x03":
			return "", errEditCancel
		case "\x04":
			if mode != commandInput {
				return "", errEditCancel
			}
			if len(s.text) == 0 {
				return "", io.EOF
			}
			s.edit(key)
		case "\x0c":
			fmt.Fprint(e.out, "\x1b[2J\x1b[H")
			screen = editFrame{}
		case "\t":
			if mode != commandInput {
				continue
			}
			e.candidates.Reset()
			text, pos, ok := e.complete(s.text, s.pos, '\t')
			if ok {
				if e.candidates.Len() != 0 {
					fmt.Fprint(e.out, "\r\n", strings.ReplaceAll(e.candidates.String(), "\n", "\r\n"))
					screen = editFrame{}
				}
				s.replace(editLine{text, pos}.splice(pos, pos, ""))
			}
		default:
			s.edit(key)
		}
		if len(s.text) > maxInputBytes {
			return "", fail("交互输入过长")
		}
	}
}
