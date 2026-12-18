package main

import (
	"encoding/json"
	"fmt"
	"iter"
	"path"
	"strings"
)

// Build runs are disposable. Published v5 pages keep the original encoding.
// A local identity can be derived from its full stat tuple. Do not duplicate
// its high-entropy digest or the path in each intermediate representation.
type scratchEntry struct {
	Input dsInput
	Group *groupState `json:",omitempty"`
}

func (b *dsBuild) closeRuns() {
	for _, s := range []*scratchSort{&b.inputs, &b.sorted, &b.groups, &b.directories, &b.results} {
		s.close()
	}
}
func (b *dsBuild) insert(in dsInput, implicit bool) error {
	f := &in.File
	if !safeRelative(f.Path) || len(f.Path) > 4096 {
		return fail("invalid bundle source path %q", f.Path)
	}
	if b.c != nil {
		if e := b.c.cancelled(); e != nil {
			return e
		}
	}
	if f.Dir {
		if b.recent[f.Path] {
			return nil
		}
		if b.recent == nil || len(b.recent) > 4096 {
			b.recent = map[string]bool{}
		}
		b.recent[f.Path] = true
		b.dirs++
	} else {
		if b.staging == nil {
			b.progress.found(f.Bytes)
		}
		b.files++
		b.bytes += f.Bytes
	}
	b.inputs.client = b.c
	name := f.Path
	f.Path = ""
	if in.Mark != nil {
		f.SourceID = ""
	}
	data, e := json.Marshal(in)
	if e != nil {
		return e
	}
	if e = b.inputs.add(dsKey(name), data); e != nil {
		return e
	}
	if implicit && path.Dir(name) != "." {
		return b.insert(dsInput{File: dsFile{Path: path.Dir(name), Dir: true}}, true)
	}
	return nil
}
func pathFromKey(k string) string {
	p, n, _ := strings.Cut(k, "\x00")
	return path.Join(p, n)
}
func (b *dsBuild) eachInput(visit func([]byte, dsInput, []byte) error) error {
	last := ""
	dir := false
	return b.inputs.scan(func(row scratchRow) error {
		var in dsInput
		if e := json.Unmarshal(row.data, &in); e != nil {
			return e
		}
		in.File.Path = pathFromKey(row.key)
		if last == row.key {
			if !dir || !in.File.Dir {
				return fail("duplicate or conflicting entry %q", in.File.Path)
			}
			b.dirs--
			return nil
		}
		last = row.key
		dir = in.File.Dir
		return visit([]byte(row.key), in, row.data)
	})
}
func (b *dsBuild) collectGroups() error {
	var state groupState
	var last string
	flush := func() error {
		if last == "" {
			return nil
		}
		raw, e := json.Marshal(state)
		if e != nil {
			return e
		}
		return b.groups.add(last, raw)
	}
	e := b.sorted.scan(func(row scratchRow) error {
		seq, _, _ := strings.Cut(row.key, "\x00")
		if seq[0] == 'Z' {
			return nil
		}
		var ent scratchEntry
		if e := json.Unmarshal(row.data, &ent); e != nil {
			return e
		}
		if ent.Group == nil {
			return fail("missing group")
		}
		if seq != last {
			if e := flush(); e != nil {
				return e
			}
			state = *ent.Group
			last = seq
		} else {
			if state.Mask&ent.Group.Mask != 0 {
				return fail("duplicate template slot %q", row.key[strings.LastIndexByte(row.key, 0)+1:])
			}
			state.Size += ent.Group.Size
			state.Mask |= ent.Group.Mask
		}
		return nil
	})
	if e != nil {
		return e
	}
	return flush()
}
func (s *scratchSort) stream() iter.Seq2[scratchRow, error] {
	return func(yield func(scratchRow, error) bool) {
		err := s.scan(func(v scratchRow) error {
			if !yield(v, nil) {
				return errStopRun
			}
			return nil
		})
		if err != nil && err != errStopRun {
			yield(scratchRow{}, err)
		}
	}
}

var errStopRun = fmt.Errorf("stop merge")

func (b *dsBuild) eachOrdered(visit func([]byte, []byte, dsInput, groupState) error) error {
	next, stop := iter.Pull2(b.groups.stream())
	defer stop()
	var last string
	var group groupState
	return b.sorted.scan(func(row scratchRow) error {
		if b.c != nil {
			if e := b.c.cancelled(); e != nil {
				return e
			}
		}
		var ent scratchEntry
		if e := json.Unmarshal(row.data, &ent); e != nil {
			return e
		}
		seq, _, _ := strings.Cut(row.key, "\x00")
		if seq != last {
			last = seq
			group = groupState{}
			if seq[0] != 'Z' {
				v, e, ok := next()
				if e != nil {
					return e
				}
				if !ok || v.key != seq {
					return fail("temporary group index mismatch")
				}
				if e = json.Unmarshal(v.data, &group); e != nil {
					return e
				}
			}
		}
		f := &ent.Input.File
		f.Path = row.key[strings.LastIndexByte(row.key, 0)+1:]
		return visit([]byte(row.key), []byte(dsKey(f.Path)), ent.Input, group)
	})
}
func (b *dsBuild) record(in dsInput, spans []buildSpan, hash string) error {
	key := dsKey(in.File.Path)
	in.File.Path = ""
	in.File.Extents = nil
	in.File.Hash = hash
	in.File.Sample = ""
	in.File.Number = 0
	in.OBS = nil
	in.Staged = spans
	data, e := json.Marshal(in)
	if e != nil {
		return e
	}
	return b.results.add(key, data)
}
func (b *dsBuild) batchRows(visit func(dsFile) error) error {
	return b.results.scan(func(row scratchRow) error {
		var in dsInput
		if e := json.Unmarshal(row.data, &in); e != nil {
			return e
		}
		f := in.File
		f.Path = pathFromKey(row.key)
		if in.Mark != nil {
			f.SourceID = digestID(fmt.Sprint(*in.Mark))
		}
		if !f.Dir {
			var err error
			f.Extents, err = b.packed.extents(in.Staged)
			if err != nil {
				return err
			}
		}
		return visit(f)
	})
}
