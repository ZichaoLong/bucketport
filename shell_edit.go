package main

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// Positions are byte offsets, including those passed to the path completer.
// Cursor movement and deletion operate on extended grapheme clusters.
type editLine struct {
	text string
	pos  int
}

func atEnd(s string) editLine { return editLine{s, len(s)} }

func (l editLine) splice(start, end int, insert string) editLine {
	s := l.text[:start] + insert + l.text[end:]
	i := start + len(insert)
	// A combining mark or joiner can merge the clusters across the edit.
	if i != 0 && i < len(s) {
		g := uniseg.NewGraphemes(s)
		for g.Next() {
			if _, j := g.Positions(); j >= i {
				i = j
				break
			}
		}
	}
	return editLine{s, i}
}

func (l editLine) prev() int {
	start := 0
	g := uniseg.NewGraphemes(l.text[:l.pos])
	for g.Next() {
		start, _ = g.Positions()
	}
	return start
}

func (l editLine) next() int {
	cluster, _, _, _ := uniseg.FirstGraphemeClusterInString(l.text[l.pos:], -1)
	return l.pos + len(cluster)
}

func wordChar(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }

// Ctrl+W (unix-word-rubout) only stops at whitespace. Meta-Backspace
// (backward-kill-word) also stops at punctuation, as in Readline.
func (l editLine) wordLeft(spaceOnly bool) int {
	i, inWord := 0, false
	g := uniseg.NewGraphemes(l.text[:l.pos])
	for g.Next() {
		r, _ := utf8.DecodeRuneInString(g.Str())
		match := wordChar(r)
		if spaceOnly {
			match = !unicode.IsSpace(r)
		}
		if match && !inWord {
			i, _ = g.Positions()
		}
		inWord = match
	}
	return i
}

func (l editLine) wordRight() int {
	inWord := false
	g := uniseg.NewGraphemes(l.text[l.pos:])
	for g.Next() {
		r, _ := utf8.DecodeRuneInString(g.Str())
		if wordChar(r) {
			inWord = true
		} else if inWord {
			i, _ := g.Positions()
			return l.pos + i
		}
	}
	return len(l.text)
}

type editMode int

const (
	commandInput editMode = iota
	confirmInput
	secretInput
)

type editSession struct {
	history []string
	kill    string
}

func (s *editSession) remember(text string) {
	if strings.TrimSpace(text) == "" || strings.Contains(text, "://") ||
		(len(s.history) > 0 && s.history[len(s.history)-1] == text) {
		return
	}
	if len(s.history) == 100 {
		s.history = slices.Delete(s.history, 0, 1)
	}
	s.history = append(s.history, text)
}

type editState struct {
	*editSession
	editLine
	mode     editMode
	undo     []editLine
	saved    editLine
	index    int
	search   *reverseSearch
	lastKill bool
}

type reverseSearch struct {
	original editLine
	query    string
	index    int
	found    bool
}

func (s *editState) find(again bool) {
	r := s.search
	start := len(s.history)
	if again {
		start = r.index
	}
	for i := start - 1; i >= 0; i-- {
		if strings.Contains(s.history[i], r.query) {
			r.index, r.found = i, true
			s.editLine = atEnd(s.history[i])
			return
		}
	}
	r.found = false
}

func (s *editState) searchKey(key string) bool {
	r := s.search
	switch key {
	case "\x03", "\x07", "\x1b":
		s.editLine, s.search = r.original, nil
	case "\r", "\n":
		if r.found && r.query != "" {
			s.search = nil
			return false
		}
		s.editLine, s.search = r.original, nil
	case "\x12":
		s.find(true)
	case "\b", "\x7f":
		r.query = r.query[:atEnd(r.query).prev()]
		s.find(false)
	default:
		if printableInput(key) {
			if len(r.query)+len(key) <= maxInputBytes {
				r.query += key
				s.find(false)
			}
		} else {
			s.search = nil
			return false
		}
	}
	return true
}

const maxInputBytes = 64 << 10

func printableInput(s string) bool {
	return s != "" && strings.IndexFunc(s, unicode.IsControl) < 0
}

func (s *editState) replace(next editLine) {
	if next.text != s.text && s.mode == commandInput {
		if len(s.undo) >= 64 {
			s.undo = slices.Delete(s.undo, 0, 1)
		}
		s.undo = append(s.undo, s.editLine)
	}
	s.editLine = next
}

func (s *editState) edit(key string) {
	l := s.editLine
	join := s.lastKill
	s.lastKill = false
	cut := func(i, j int, back bool) {
		if i == j {
			return
		}
		if s.mode == commandInput {
			part := l.text[i:j]
			if !join || len(s.kill)+len(part) > maxInputBytes {
				s.kill = part
			} else if back {
				s.kill = part + s.kill
			} else {
				s.kill += part
			}
			s.lastKill = true
		}
		s.replace(l.splice(i, j, ""))
	}
	switch key {
	case "\x01", "\x1b[H", "\x1bOH", "\x1b[1~", "\x1b[7~":
		s.pos = 0
	case "\x05", "\x1b[F", "\x1bOF", "\x1b[4~", "\x1b[8~":
		s.pos = len(l.text)
	case "\x02", "\x1b[D", "\x1bOD":
		s.pos = l.prev()
	case "\x06", "\x1b[C", "\x1bOC":
		s.pos = l.next()
	case "\x1bb", "\x1b[1;5D", "\x1b[1;3D", "\x1b[5D", "\x1b\x1b[D", "\x1bOd":
		s.pos = l.wordLeft(false)
	case "\x1bf", "\x1b[1;5C", "\x1b[1;3C", "\x1b[5C", "\x1b\x1b[C", "\x1bOc":
		s.pos = l.wordRight()
	case "\x7f", "\b":
		s.replace(l.splice(l.prev(), l.pos, ""))
	case "\x04", "\x1b[3~":
		s.replace(l.splice(l.pos, l.next(), ""))
	case "\x17":
		cut(l.wordLeft(true), l.pos, true)
	case "\x1b\x7f", "\x1b\b":
		cut(l.wordLeft(false), l.pos, true)
	case "\x1bd", "\x1b[3;5~":
		cut(l.pos, l.wordRight(), false)
	case "\x15":
		cut(0, l.pos, true)
	case "\x0b":
		cut(l.pos, len(l.text), false)
	case "\x14":
		a, b := l.prev(), l.next()
		if l.pos == len(l.text) {
			l.pos = a
			a = l.prev()
		}
		if a < l.pos && l.pos < b {
			s.replace(l.splice(a, b, l.text[l.pos:b]+l.text[a:l.pos]))
		}
	case "\x19":
		if s.mode == commandInput {
			s.replace(l.splice(l.pos, l.pos, s.kill))
		}
	case "\x1f":
		if n := len(s.undo); n > 0 {
			s.editLine = s.undo[n-1]
			s.undo = s.undo[:n-1]
		}
	case "\x10", "\x1b[A", "\x1bOA":
		if s.mode == commandInput && s.index > 0 {
			if s.index == len(s.history) {
				s.saved = l
			}
			s.index--
			s.editLine = atEnd(s.history[s.index])
		}
	case "\x0e", "\x1b[B", "\x1bOB":
		if s.mode == commandInput && s.index < len(s.history) {
			s.index++
			if s.index == len(s.history) {
				s.editLine = s.saved
			} else {
				s.editLine = atEnd(s.history[s.index])
			}
		}
	case "\x12":
		if s.mode == commandInput {
			s.search = &reverseSearch{original: l, index: len(s.history)}
			s.find(false)
		}
	default:
		if printableInput(key) {
			s.replace(l.splice(l.pos, l.pos, key))
		}
	}
}
