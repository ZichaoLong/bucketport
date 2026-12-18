package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	bolt "go.etcd.io/bbolt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// Use the same typed, byte-sortable key in Go and Python. NUL separates
// the group from the member name. Numeric ties retain the original spelling.
var digitRuns = regexp.MustCompile("[0-9]+")

func natural(s string) string {
	return digitRuns.ReplaceAllStringFunc(s, func(raw string) string {
		d := strings.TrimLeft(raw, "0")
		return fmt.Sprintf("\x02%04x%s%04x", len(d), d, len(raw))
	})
}

type templateRule struct {
	re               *regexp.Regexp
	names            []int
	set, slot, total int
}
type dsRule struct {
	Match string `json:"match"`
	Group string `json:"group"`
	re    *regexp.Regexp
}
type dsLayout struct {
	Together  []string   `json:"together,omitempty"`
	Groups    [][]string `json:"groups,omitempty"`
	Rules     []dsRule   `json:"rules,omitempty"`
	templates []templateRule
	manifest  string
}

var placeholder = regexp.MustCompile(`\{([A-Za-z_][A-Za-z_0-9]*)\}`)

func parseLayout(data []byte) (dsLayout, error) {
	var l dsLayout
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if e := dec.Decode(&l); e != nil {
		return l, e
	}
	if dec.Decode(new(any)) != io.EOF {
		return l, fail("trailing layout input")
	}
	if len(l.Together) > 0 {
		l.Groups = append(l.Groups, l.Together)
	}
	if len(l.Groups)+len(l.Rules) == 0 {
		return l, fail("empty layout")
	}
	for i, group := range l.Groups {
		if len(group) == 0 || len(group) > 63 {
			return l, fail("use 1..63 templates per group")
		}
		var canonical []string
		for j, tmpl := range group {
			var re strings.Builder
			re.WriteString("^")
			if !safeRelative(tmpl) {
				return l, fail("invalid template %q", tmpl)
			}
			pos := 0
			names := []string{}
			seen := map[string]bool{}
			for _, loc := range placeholder.FindAllStringSubmatchIndex(tmpl, -1) {
				literal := tmpl[pos:loc[0]]
				name := tmpl[loc[2]:loc[3]]
				if strings.ContainsAny(literal, "{}") || seen[name] || pos != 0 && literal == "" {
					return l, fail("invalid or ambiguous template %q", tmpl)
				}
				re.WriteString(regexp.QuoteMeta(literal))
				re.WriteString("([^/]+)")
				seen[name] = true
				names = append(names, name)
				pos = loc[1]
			}
			if len(names) == 0 || strings.ContainsAny(tmpl[pos:], "{}") {
				return l, fail("invalid template %q", tmpl)
			}
			if j == 0 {
				canonical = names
			}
			if len(names) != len(canonical) {
				return l, fail("all members need the same placeholders")
			}
			for _, key := range canonical {
				if !seen[key] {
					return l, fail("missing {%s}", key)
				}
			}
			re.WriteString(regexp.QuoteMeta(tmpl[pos:]))
			re.WriteString("$")
			pattern, e := regexp.Compile(re.String())
			if e != nil {
				return l, e
			}
			// reorder captures to match the first template
			idx := map[string]int{}
			for k, name := range names {
				idx[name] = k + 1
			}
			slots := []int{}
			for _, name := range canonical {
				slots = append(slots, idx[name])
			}
			l.templates = append(l.templates, templateRule{pattern, slots, i, j, len(group)})
		}
	}
	for i := range l.Rules {
		r := &l.Rules[i]
		if r.Match == "" || r.Group == "" {
			return l, fail("layout rule requires match and group")
		}
		var e error
		r.re, e = regexp.Compile(r.Match)
		if e != nil {
			return l, e
		}
	}
	return l, nil
}
func readLayout(file string) (dsLayout, error) {
	if file == "" {
		return dsLayout{}, nil
	}
	if strings.HasSuffix(file, ".jsonl") || strings.HasSuffix(file, ".jsonl.gz") || strings.HasSuffix(file, ".bin") {
		return dsLayout{manifest: file}, nil
	}
	data, e := os.ReadFile(file)
	if e != nil {
		return dsLayout{}, e
	}
	return parseLayout(data)
}

type layoutPlacement struct {
	key, label string
	mask, want uint64
}

func (l dsLayout) match(p string) (layoutPlacement, error) {
	var out layoutPlacement
	for _, t := range l.templates {
		m := t.re.FindStringSubmatch(p)
		if m == nil {
			continue
		}
		if out.key != "" {
			return out, fail("multiple template matches for %q", p)
		}
		parts := []string{fmt.Sprint(t.set)}
		for _, k := range t.names {
			parts = append(parts, m[k])
		}
		label := strings.Join(parts, "/")
		if !safeRelative(label) {
			return out, fail("invalid template expansion %q", label)
		}
		out = layoutPlacement{"T" + natural(label), label, 1 << t.slot, 1<<t.total - 1}
	}
	for _, r := range l.Rules {
		m := r.re.FindStringSubmatchIndex(p)
		if m == nil {
			continue
		}
		if out.key != "" {
			return out, fail("conflicting template and regex for %q", p)
		}
		g := string(r.re.ExpandString(nil, r.Group, p, m))
		if !safeRelative(g) {
			return out, fail("invalid layout expansion for %q", p)
		}
		out = layoutPlacement{key: "R" + natural(g), label: g}
		break
	}
	return out, nil
}

type keyRecord struct {
	Path string `json:"path"`
	Key  []any  `json:"key"`
}

func (r keyRecord) sortKey() (string, error) {
	if !safeRelative(r.Path) || len(r.Path) > 4096 || len(r.Key) == 0 {
		return "", fail("invalid path or empty key")
	}
	var key strings.Builder
	for _, v := range r.Key {
		switch t := v.(type) {
		case string:
			if badChars(t) || len(t) > 4096 {
				return "", fail("invalid string key")
			}
			key.WriteString("S" + natural(t) + "\x01")
		case json.Number:
			n, e := t.Int64()
			if e != nil {
				return "", e
			}
			fmt.Fprintf(&key, "I%016x", uint64(n)^(1<<63))
		default:
			return "", fail("layout keys accept integers and strings")
		}
	}
	if key.Len() > 12000 {
		return "", fail("layout key too long")
	}
	return key.String(), nil
}

type layoutReport struct {
	Matched   int64    `json:"matched_files"`
	Unmatched int64    `json:"unmatched_files"`
	Complete  int64    `json:"complete_groups"`
	Missing   int64    `json:"incomplete_groups"`
	Examples  []string `json:"incomplete_examples,omitempty"`
	Split     int64    `json:"split_groups"`
	Shards    int64    `json:"estimated_shards"`
	Fill      float64  `json:"fill_ratio"`
}

var layoutKeys = []byte("layout")
var groupSizes = []byte("groups")

type groupState struct {
	Size       int64
	Mask, Want uint64
	Label      string
}

func (b *dsBuild) loadText() error {
	file := b.layout.manifest
	if file == "" || strings.HasSuffix(file, ".bin") {
		return nil
	}
	f, e := os.Open(file)
	if e != nil {
		return e
	}
	defer f.Close()
	var rd io.Reader = f
	if strings.HasSuffix(file, ".gz") {
		gz, e := gzip.NewReader(f)
		if e != nil {
			return e
		}
		defer gz.Close()
		rd = gz
	}
	sc := scanner(rd)
	for sc.Scan() {
		var r keyRecord
		dec := json.NewDecoder(bytes.NewReader(sc.Bytes()))
		dec.DisallowUnknownFields()
		dec.UseNumber()
		if e = dec.Decode(&r); e != nil || dec.Decode(new(any)) != io.EOF {
			return fail("invalid layout line %d", b.explicit+1)
		}
		k, e := r.sortKey()
		if e != nil {
			return e
		}
		if e = b.setKey([]byte(dsKey(r.Path)), k); e != nil {
			return e
		}
	}
	return sc.Err()
}
func (b *dsBuild) setKey(path []byte, key string) error {
	if b.tx == nil {
		if e := b.start(); e != nil {
			return e
		}
	}
	bucket := b.tx.Bucket(layoutKeys)
	if bucket.Get(path) != nil {
		return fail("duplicate layout path %q", path)
	}
	if e := bucket.Put(path, []byte(key)); e != nil {
		return e
	}
	b.explicit++
	if b.explicit%2048 == 0 {
		return b.commit()
	}
	return nil
}

// Binary records use one-based file numbers in dsKey order. The high bit
// starts a group. The name digest prevents applying ranks to a stale tree.
func (b *dsBuild) loadBinary() error {
	f, e := os.Open(b.layout.manifest)
	if e != nil {
		return e
	}
	defer f.Close()
	buf := bufio.NewReader(f)
	check := sha256.New()
	rd := io.TeeReader(buf, check)
	var head [56]byte
	if _, e = io.ReadFull(rd, head[:]); e != nil {
		return e
	}
	rows := binary.LittleEndian.Uint64(head[48:])
	b.roster = bytes.Clone(head[16:48])
	if string(head[:8]) != "BPLAY2\r\n" || binary.LittleEndian.Uint64(head[8:]) != uint64(b.files) || b.files > 0x7fffffff || rows > uint64(b.files) {
		return fail("layout inventory differs or unknown format")
	}
	// Stream ranks into scratch by ordinal, then join with the sorted files.
	var group uint64
	for i := uint64(0); i < rows; i++ {
		var raw [4]byte
		if _, e = io.ReadFull(rd, raw[:]); e != nil {
			return e
		}
		v := binary.LittleEndian.Uint32(raw[:])
		if v>>31 != 0 {
			group++
		}
		n := v & 0x7fffffff
		if group == 0 || n == 0 || int64(n) > b.files {
			return fail("invalid binary file number")
		}
		if e = b.setKey([]byte("#"+strconv.Itoa(int(n))), fmt.Sprintf("I%016x", group)); e != nil {
			return e
		}
	}
	var footer [32]byte
	if _, e = io.ReadFull(buf, footer[:]); e != nil || !bytes.Equal(footer[:], check.Sum(nil)) {
		return fail("layout checksum failed")
	}
	if _, e = buf.ReadByte(); e != io.EOF {
		return fail("trailing layout data")
	}
	return b.commit()
}
func (b *dsBuild) arrange() error {
	b.progress.phase("读取布局", "", 0)
	binaryMode := strings.HasSuffix(b.layout.manifest, ".bin")
	if binaryMode {
		if e := b.loadBinary(); e != nil {
			return e
		}
	} else if e := b.loadText(); e != nil {
		return e
	}
	if e := b.commit(); e != nil {
		return e
	}
	b.progress.phase("排列文件", "文件", b.files)
	var id int
	digest := sha256.New()
	e := scanBolt(b.db, dsInputs, func(k, val []byte) error {
		var in dsInput
		if e := json.Unmarshal(val, &in); e != nil {
			return e
		}
		f := in.File
		if f.Dir {
			return nil
		}
		if b.tx == nil {
			if e := b.start(); e != nil {
				return e
			}
		}
		id++
		b.progress.advance(1)
		group, e := b.layout.match(f.Path)
		if e != nil {
			return e
		}
		if b.layout.manifest != "" {
			lookup := k
			if binaryMode {
				lookup = []byte("#" + strconv.Itoa(id))
				digest.Write([]byte(f.Path + "\x00"))
			}
			if key := b.tx.Bucket(layoutKeys).Get(lookup); key != nil {
				group = layoutPlacement{key: "E" + string(key), label: "record-" + strconv.Itoa(id)}
			}
		}
		rank := b.tx.Bucket(dsRanks).Get([]byte("path:" + f.Path))
		if rank == nil && f.Sample != "" {
			rank = b.tx.Bucket(dsRanks).Get([]byte("sample:" + f.Sample))
		}
		if rank != nil {
			group = layoutPlacement{key: "A" + string(rank), label: "order-" + string(rank)}
		}
		seq := group.key
		if seq == "" {
			seq = "Z" + natural(f.Path)
			b.report.Unmatched++
		} else {
			b.report.Matched++
			groups := b.tx.Bucket(groupSizes)
			var state groupState
			if prev := groups.Get([]byte(seq)); prev != nil {
				if e = json.Unmarshal(prev, &state); e != nil {
					return e
				}
			}
			if state.Mask&group.mask != 0 {
				return fail("duplicate template slot %q", f.Path)
			}
			if state.Label == "" {
				state.Label = group.label
			}
			state.Size += f.Bytes
			state.Mask |= group.mask
			state.Want = group.want
			data, e := json.Marshal(state)
			if e != nil {
				return e
			}
			if e = groups.Put([]byte(seq), data); e != nil {
				return e
			}
		}
		sort := seq + "\x00" + natural(f.Path) + "\x00" + f.Path
		if e = b.tx.Bucket(dsSort).Put([]byte(sort), k); e != nil {
			return e
		}
		if id%2048 == 0 {
			return b.commit()
		}
		return nil
	})
	if e != nil {
		return e
	}
	if e = b.commit(); e != nil {
		return e
	}
	if b.layout.manifest != "" && b.explicit != b.report.Matched {
		return fail("layout lists unknown files")
	}
	if binaryMode && !bytes.Equal(digest.Sum(nil), b.roster) {
		return fail("binary layout paths differ from source")
	}
	return b.preview()
}
func (b *dsBuild) groupInfo(seq []byte) (groupState, error) {
	var state groupState
	if seq[0] == 'Z' {
		return state, nil
	}
	e := b.db.View(func(tx *bolt.Tx) error { return json.Unmarshal(tx.Bucket(groupSizes).Get(seq), &state) })
	return state, e
}
func (b *dsBuild) preview() error { return b.simulate(nil) }
func (b *dsBuild) simulate(emit func(string, int64, []buildSpan) error) error {
	b.progress.phase("规划分片", "文件", b.files)
	target := int64(b.packed.target)
	var used int64
	number := 0
	report := layoutReport{Matched: b.report.Matched, Unmatched: b.report.Unmatched}
	flush := func() {
		if used > 0 {
			if emit == nil {
				b.simulatedSizes = append(b.simulatedSizes, used)
			}
			number++
			used = 0
		}
	}
	last := ""
	e := scanBolt(b.db, dsSort, func(key, k []byte) error {
		seq, _, _ := bytes.Cut(key, []byte{0})
		if string(seq) != last {
			last = string(seq)
			s, e := b.groupInfo(seq)
			if e != nil {
				return e
			}
			if seq[0] != 'Z' {
				if s.Mask == s.Want {
					report.Complete++
				} else {
					report.Missing++
					if len(report.Examples) < 5 {
						report.Examples = append(report.Examples, s.Label)
					}
				}
				if s.Size > target {
					report.Split++
				} else if used+s.Size > target {
					flush()
				}
			}
		}
		var in dsInput
		if e := b.db.View(func(tx *bolt.Tx) error { return json.Unmarshal(tx.Bucket(dsInputs).Get(k), &in) }); e != nil {
			return e
		}
		b.progress.advance(1)
		n := in.File.Bytes
		if n <= target && used+n > target {
			flush()
		}
		var spans []buildSpan
		for n > 0 {
			if used == target {
				flush()
			}
			chunk := min(n, target-used)
			if emit != nil {
				spans = append(spans, buildSpan{number, used, chunk})
			}
			used += chunk
			n -= chunk
		}
		if emit != nil {
			return emit(in.File.Path, in.File.Bytes, spans)
		}
		return nil
	})
	if e != nil {
		return e
	}
	flush()
	report.Shards = int64(number)
	if report.Shards > 0 {
		report.Fill = float64(b.bytes) / float64(report.Shards*target)
	}
	if b.samples && (report.Missing > 0 || report.Matched == 0) {
		return fail("sample selection requires complete matched groups, run without --samples to inspect")
	}
	b.report = report
	return nil
}
