package main

import (
	"fmt"
	"io"
	"os"
	"path"
	"runtime"
	"sort"
	"strings"
)

func ordinaryName(k string) bool {
	return safeName(k) && !hiddenDatasetPath(k) && !protectedShard(k) && k != packSpace && !(strings.HasPrefix(k, ".bucketport-") && (strings.HasSuffix(k, ".lock") || strings.HasSuffix(k, ".part") || strings.HasSuffix(k, ".part.resume")))
}

// Keep one page per depth. Never read or sort the whole tree to begin copying.
func (s syncEnd) batches(rel string, visit func([]Info) error) error {
	if s.c != nil {
		cursor := ""
		for {
			pg, e := s.c.readPage(s.name(rel), cursor, 1000)
			if e != nil {
				return e
			}
			if cursor == "" && !pg.MarkerObject && len(pg.Entries) == 0 && pg.Next == "" && !(rel == "" && s.spaceRoot()) {
				return fault("not_found", "目录已消失 "+s.name(rel))
			}
			for n, i := range pg.Entries {
				if !ordinaryName(i.Key) || n > 0 && i.Key == pg.Entries[n-1].Key {
					return fail("重名、无法映射或受保护的路径 %q，请单独处理 bundle", s.name(path.Join(rel, i.Key)))
				}
			}
			if e = visit(pg.Entries); e != nil {
				return e
			}
			cursor = pg.Next
			if cursor == "" {
				return nil
			}
		}
	}
	d, e := openUnderMode(s.root, rel, false)
	if e != nil {
		return e
	}
	defer d.Close()
	stream, e := d.Open(".")
	if e != nil {
		return e
	}
	defer stream.Close()
	for {
		entries, e := stream.ReadDir(1000)
		if e != nil && e != io.EOF {
			return e
		}
		if len(entries) == 0 {
			return nil
		}
		batch := make([]Info, 0, len(entries))
		for _, v := range entries {
			if !ordinaryName(v.Name()) {
				return fault("conflict", fmt.Sprintf("不安全或内部路径 %q", v.Name()))
			}
			st, er := d.Lstat(v.Name())
			if er != nil {
				return er
			}
			if !st.IsDir() && !st.Mode().IsRegular() {
				return fault("conflict", fmt.Sprintf("拒绝符号链接或特殊文件 %q", v.Name()))
			}
			batch = append(batch, localInfo(st))
		}
		sort.Slice(batch, func(i, j int) bool { return batch[i].Key < batch[j].Key })
		if err := visit(batch); err != nil {
			return err
		}
	}
}

func (p *syncPlan) directory(rel string, missing bool) error {
	if rel != "" {
		if ok, e := p.nested(rel, missing); ok || e != nil {
			return e
		}
		if !missing && p.to.c != nil {
			if _, e := readPublication(p.to.c, p.to.name(rel), 0); e == nil {
				return fault("conflict", "目标是 bundle，保留原内容 "+rel)
			} else if !isCode(e, "not_found") {
				return e
			}
		}
	}
	empty := true
	// A marker can also be present on a nonempty directory. Keep it until
	// the move has passed its full verification barrier.
	var marker Info
	if p.from.c != nil && p.op == "mv" {
		var e error
		marker, e = p.from.c.stat(p.from.name(rel) + "/")
		if e != nil && !isCode(e, "not_found") {
			return e
		}
		if marker.Size != 0 {
			return fail("目录标记包含数据，不能移动")
		}
	}
	if missing {
		if p.journal != nil {
			p.journal.started = true
		}
		p.result.Directories++
		if !p.dry && p.to.c == nil {
			d, e := openUnder(p.to.root, rel)
			if e != nil {
				return e
			}
			d.Close()
		}
	}
	if p.to.c != nil && !missing && rel != "" {
		if err := p.to.c.checkLeaf(p.to.name(rel)); err != nil {
			return err
		}
	}
	var names localTreeIndex
	// On case-folding clients check spelling across page boundaries too.
	if p.to.c == nil && runtime.GOOS != "linux" && !missing {
		if e := p.to.batches(rel, func(batch []Info) error {
			for _, i := range batch {
				k := i.Key
				if i.Dir {
					k += "/"
				}
				if e := names.check(k); e != nil {
					return e
				}
			}
			return nil
		}); e != nil {
			return e
		}
	}
	e := p.from.batches(rel, func(batch []Info) error {
		if len(batch) > 0 {
			empty = false
		}
		var files, dirs []Info
		for _, v := range batch {
			if p.mirror || p.op == "mv" && !p.dry {
				p.inventory.add(rel, v)
			}
			if p.to.c == nil {
				if !localComponent(v.Key) {
					return fail("本地无法表示 %q", v.Key)
				}
				if runtime.GOOS != "linux" {
					k := v.Key
					if v.Dir {
						k += "/"
					}
					if e := names.check(k); e != nil {
						return e
					}
				}
			}
			if p.excluded(path.Join(rel, v.Key)) {
				continue
			}
			if v.Dir {
				dirs = append(dirs, v)
			} else {
				files = append(files, v)
			}
		}
		if len(files) > 0 {
			if e := p.process(files, rel, false, missing); e != nil {
				return e
			}
		}
		for _, v := range dirs {
			sub := path.Join(rel, v.Key)
			absent := missing
			if !missing {
				old, exists, e := p.to.item(sub)
				if e != nil {
					return e
				}
				if exists && !old.Dir {
					return fault("conflict", "文件和目录重名 "+sub)
				}
				absent = !exists
			}
			if e := p.directory(sub, absent); e != nil {
				return e
			}
		}
		return nil
	})
	if e != nil {
		return e
	}
	if empty && missing && p.to.c != nil && !p.dry {
		if _, e = p.to.c.directoryCommand("mkdir", p.to.name(rel)); e != nil {
			return e
		}
	}
	if p.op == "mv" && !p.dry {
		return p.journal.directory(rel, marker)
	}
	return nil
}

// Seek to a bounded window around the incoming names. Sparse misses outside
// the window fall back to point lookups. The server validates the relative
// marker under the caller's authorized prefix.
type targetWindow struct {
	byName      map[string]Info
	after, last string
	end         bool
}

func (p *syncPlan) window(batch []Info, rel string, missing bool) (targetWindow, error) {
	var w targetWindow
	if missing || p.to.c == nil || len(batch) < 8 {
		return w, nil
	}
	first := batch[0].Key
	if len(first) > 1 {
		r := []rune(first)
		w.after = string(r[:len(r)-1])
		if !safeName(w.after) {
			w.after = ""
		}
	}
	a, e := p.to.c.s.Call(Request{Op: "ls", Path: p.to.name(rel), After: w.after, Limit: 1000})
	if e != nil {
		return w, e
	}
	if a.Page == nil {
		return w, fail("无法获取目录清单")
	}
	w.byName = map[string]Info{}
	for _, i := range a.Page.Entries {
		if _, ok := w.byName[i.Key]; ok {
			return w, fail("文件和目录重名 %q", i.Key)
		}
		w.byName[i.Key] = i
		k := i.Key
		if i.Dir {
			k += "/"
		}
		if k > w.last {
			w.last = k
		}
	}
	w.end = a.Page.Next == ""
	return w, nil
}
func (p *syncPlan) process(batch []Info, rel string, single, missing bool) error {
	var page *proofPage
	var recoverWrites bool
	var e error
	if p.journal != nil {
		page, e = p.journal.page(rel, batch)
		if e != nil {
			return e
		}
		if !page.replay() {
			recoverWrites, e = p.journal.beginPage(page, batch, missing)
			if e != nil {
				return e
			}
		}
	}
	w, e := p.window(batch, rel, missing || page.replay())
	if e != nil {
		return e
	}
	parent := p.from.c
	if parent == nil {
		parent = p.to.c
	}
	p.result.Scanned += int64(len(batch))
	_, e = parent.transferTree(func(yield func(treeFile) error) error {
		for _, i := range batch {
			k := path.Join(rel, i.Key)
			if single {
				k = ""
			}
			parent.progress.discover(i.Size)
			display := k
			if single {
				display = path.Base(slashName(p.from.root))
			}
			if e := yield(treeFile{local: k, name: display, key: i.Key, size: i.Size, listed: i}); e != nil {
				return e
			}
		}
		return nil
	}, func(worker *Client, f treeFile) (bool, error) {
		s, d := p.from, p.to
		if s.c == nil {
			d.c = worker
		} else {
			s.c = worker
			if d.c != nil {
				other := *d.c
				other.slots = worker.slots
				other.dataWindow = worker.dataWindow
				other.activity = worker.activity
				other.pages = map[string]cachedPage{}
				d.c = &other
			}
		}
		if page.replay() {
			i := page.slots[f.local]
			src, err := s.proof(f.local)
			if err != nil {
				return false, err
			}
			dst, err := d.proof(f.local)
			if err != nil {
				return false, err
			}
			page.pairs[i] = filePair{Relative: f.local, Source: src, Destination: dst}
			return true, nil
		}
		old, exists := w.byName[f.key]
		var err error
		if !missing && !exists && !(w.byName != nil && f.key > w.after && (w.end || f.key+"/" <= w.last)) {
			old, exists, err = d.item(f.local)
		}
		if err == nil && exists && old.Dir {
			err = fault("conflict", "目录与文件同名")
		}
		action := ""
		if err == nil {
			action, err = p.file(s, d, f, old, exists, recoverWrites)
		}
		if err != nil {
			// Do not queue thousands of doomed writes or lose the reason in a summary.
			if d.c == nil {
				err = fileSpaceError(destinationSpace, d.name(f.local), err)
			}
			if isSpaceError(err) || p.op != "sync" && !p.dry {
				return false, fmt.Errorf("%q: %w", d.name(f.local), err)
			}
			p.problem(f.local, err, isCode(err, "conflict") || isCode(err, "exists"))
			worker.activity.end(false, false)
			worker.activity = nil
			return false, nil
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		switch action {
		case "ignored", "unchanged", "resumed":
			p.result.Skipped++
			switch action {
			case "ignored":
				p.result.Ignored++
			case "resumed":
				p.result.Resumed++
			default:
				p.result.Unchanged++
			}
			return true, nil
		default:
			if exists {
				p.result.Updated++
			} else {
				p.result.Created++
			}
			p.result.Bytes += f.size
			if !p.dry {
				p.result.Verified++
			}
			p.sample(action, d.name(f.local))
			return false, nil
		}
	})
	if e == nil && page != nil {
		if page.replay() {
			if e = page.check(true); e == nil {
				p.journal.unseen--
				p.result.Resumed += int64(len(batch))
				p.result.Skipped += int64(len(batch))
			}
		} else if !single {
			e = p.journal.finishPage(page)
		}
	}
	return e
}

func (s syncEnd) current(rel string, list Info) (Info, error) {
	if s.c == nil {
		return list, nil
	}
	v, e := s.c.stat(s.name(rel))
	if e != nil {
		return v, e
	}
	if list.Size != v.Size || list.ETag != v.ETag || list.Modified != v.Modified || v.Archive {
		return v, fault("conflict", "对象已变化或受保护")
	}
	return v, nil
}
func (p *syncPlan) file(s, d syncEnd, f treeFile, old Info, exists, recoverWrites bool) (string, error) {
	rel := f.local
	if p.journal != nil && p.journal.resuming {
		ok, e := p.journal.reuse(rel, s, d)
		if e != nil || ok {
			return "resumed", e
		}
		if recoverWrites && exists {
			if e = p.journal.recoverWrite(s, d, rel, f.listed); e != nil {
				return "", e
			}
			p.mu.Lock()
			if s.c != nil {
				p.result.Readback += f.size
			}
			if d.c != nil {
				p.result.Readback += f.size
			}
			p.mu.Unlock()
			return "resumed", nil
		}
	}
	if exists && p.op == "sync" && p.ignore {
		return "ignored", p.record.skip(rel, "ignored")
	}
	if exists && p.op == "sync" && old.Size == f.size && p.sizeOnly {
		return "unchanged", p.record.skip(rel, "size")
	}
	if exists && p.op != "sync" && !p.overwrite {
		ok, e := p.conflict(d.name(rel))
		if e != nil || !ok {
			return "ignored", e
		}
	}
	p.gate.RLock()
	defer p.gate.RUnlock()
	if p.policy == "stop" {
		return "", fail("操作已停止")
	}
	if d.c != nil {
		if e := d.c.ordinaryObject(d.name(rel)); e != nil {
			return "", e
		}
		if !exists {
			if e := d.c.checkLeaf(d.name(rel)); e != nil {
				return "", e
			}
		}
	}
	a := f.listed
	small := s.c != nil && s.c.virtual == nil && d.c == nil && !exists && f.size > 0 && f.size <= 1<<20 && etagRE.MatchString(a.ETag) && path.Base(s.name(rel)) != "manifest.json"
	var e error
	if !small && (exists && old.Size == a.Size && p.op == "sync" || !p.dry) {
		a, e = s.current(rel, a)
		if e != nil {
			return "", e
		}
	}
	if exists {
		b, e := d.current(rel, old)
		if e != nil {
			return "", e
		}
		if p.op == "sync" && a.Size == b.Size && p.checksum {
			x, err := s.readProof(rel, fileProof{Info: a})
			if err != nil {
				return "", err
			}
			y, err := d.readProof(rel, fileProof{Info: b})
			if err != nil {
				return "", err
			}
			p.mu.Lock()
			p.result.Readback += 2 * a.Size
			p.mu.Unlock()
			if x == y {
				return "unchanged", p.record.skip(rel, "checksum")
			}
		} else if p.op == "sync" && a.Size == b.Size && a.fileTime() != "" && a.fileTime() == b.fileTime() {
			return "unchanged", p.record.skip(rel, "time")
		}
	}
	action := "新增"
	if exists {
		action = "更新"
	}
	if p.dry {
		return action, nil
	}
	var src fileProof
	if !small && s.c != nil {
		src = fileProof{Info: a}
	}
	sp, dp := s.name(rel), d.name(rel)
	var sent receipt
	switch {
	case s.c == nil:
		dir, leaf, e := s.parent(rel, false)
		if e != nil {
			return "", e
		}
		defer dir.Close()
		file, e := openRegularAt(dir, leaf, os.O_RDONLY)
		if e != nil {
			return "", e
		}
		defer file.Close()
		st, e := file.Stat()
		if e != nil {
			return "", e
		}
		if st.Size() != a.Size || stamp(st.ModTime()) != a.fileTime() {
			return "", fail("本地源文件已变化")
		}
		sent, e = d.c.putOpened(file, sp, dp, exists, false)
		if e != nil {
			return "", e
		}
	case d.c == nil:
		dir, leaf, e := d.parent(rel, true)
		if e != nil {
			return "", e
		}
		defer dir.Close()
		if small {
			f.key = sp
			src.Info, sent.SHA, e = s.c.smallTreeFile(dir, leaf, f)
		} else {
			sent, e = s.c.getAt(sp, dir, leaf, a, exists)
		}
		if e != nil {
			return "", e
		}
	default:
		s.c.activity.stage("云内复制")
		if s.c.virtual != nil {
			f, err := s.c.virtual.lookup(datasetRelative(s.c.virtual.root, sp))
			if err != nil {
				return "", err
			}
			e = copyMember(s.c.virtual, f, d.c, dp, exists)
		} else {
			e = p.transferObject(s.c, sp, d.c, dp, a, exists)
		}
		if e != nil {
			return "", e
		}
		t, e := d.c.stat(dp)
		if e != nil {
			return "", e
		}
		if t.Size != a.Size || a.SHA != "" && a.SHA != t.SHA {
			return "", fail("复制结果不符")
		}
		s.c.activity.credited(a.Size)
		sent.SHA = t.SHA
		sent.verified = &t
	}
	if p.journal != nil || p.record != nil {
		if sent.source != nil {
			src = *sent.source
			if src.Info.Size != a.Size || src.Info.fileTime() != a.fileTime() {
				return "", fail("本地源文件已变化")
			}
		}
		var dest fileProof
		if sent.verified != nil {
			dest.Info = *sent.verified
		} else {
			dest, e = d.proof(rel)
		}
		if e != nil {
			return "", e
		}
		if dest.Info.Size != a.Size || d.c != nil && sent.SHA != "" && dest.Info.SHA != sent.SHA {
			return "", fail("写入后目标已变化")
		}
		entry := filePair{Relative: rel, Source: src, Destination: dest, SHA: sent.SHA, Action: action}
		if p.journal != nil {
			if e = p.journal.save(entry); e != nil {
				return "", e
			}
		}
		if p.record != nil {
			if e = p.record.add(entry); e != nil {
				return "", e
			}
		}
	}
	return action, nil
}
