package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const volumeSize int64 = 8 << 30
const volumeHeaderLimit = 24 << 20
const volumeMagic = "BPVOL05\n"

type volumeHeader struct {
	Plan          string
	Number, Total int
	Image         dsManifest
	Parts         []imagePart
}

func portableImage(m dsManifest) dsManifest {
	m.Generation = ""
	m.Revision = 0
	m.Instance = ""
	return m
}
func imagePlan(m dsManifest) string {
	data, _ := json.Marshal(portableImage(m))
	return dsHash(append([]byte(volumeMagic), data...))
}
func (h volumeHeader) frame() ([]byte, int64, error) {
	raw, e := json.Marshal(h)
	if e != nil || len(raw) > volumeHeaderLimit {
		return nil, 0, fail("volume header too large")
	}
	data := binary.BigEndian.AppendUint32([]byte(volumeMagic), uint32(len(raw)))
	digest := sha256.Sum256(raw)
	data = append(data, digest[:]...)
	data = append(data, raw...)
	size := int64(len(data))
	for _, v := range h.Parts {
		if !v.valid() || v.Bytes > volumeSize-size {
			return nil, 0, fail("invalid volume payload")
		}
		size += v.Bytes
	}
	return data, size, nil
}
func volumeName(n int) string { return fmt.Sprintf("%06d.bpvol", n) }
func planVolumes(m dsManifest, parts []imagePart, limit int64) ([]volumeHeader, error) {
	if len(parts) == 0 {
		return nil, fail("empty volume plan")
	}
	image := portableImage(m)
	id := imagePlan(image)
	var result []volumeHeader
	for len(parts) > 0 {
		i := 0
		var n int64
		for i < len(parts) && i < 32768 && parts[i].Bytes <= limit-n {
			n += parts[i].Bytes
			i++
		}
		if i == 0 {
			return nil, fail("object exceeds volume limit")
		}
		result = append(result, volumeHeader{Plan: id, Number: len(result) + 1, Image: image, Parts: parts[:i]})
		parts = parts[i:]
	}
	if len(result) > 999999 {
		return nil, fail("volume count exceeds format limit")
	}
	for i := range result {
		result[i].Total = len(result)
	}
	return result, nil
}
func volumeSelection(spec string, total int) (map[int]bool, error) {
	result := map[int]bool{}
	if spec == "" {
		spec = "1-"
	}
	for _, v := range strings.Split(spec, ",") {
		a, b, ok := strings.Cut(v, "-")
		first, e := strconv.Atoi(a)
		if e != nil || first < 1 || first > total {
			return nil, fail("卷号超出范围 1..%d", total)
		}
		last := first
		if ok {
			last = total
			if b != "" {
				last, e = strconv.Atoi(b)
			}
			if e != nil || last < first || last > total {
				return nil, fail("卷号范围无效 %q", v)
			}
		}
		for i := first; i <= last; i++ {
			result[i] = true
		}
	}
	return result, nil
}
func ranges(numbers []int) string {
	var s []string
	for len(numbers) > 0 {
		i := 1
		for i < len(numbers) && numbers[i] == numbers[0]+i {
			i++
		}
		r := strconv.Itoa(numbers[0])
		if i > 1 {
			r += "-" + strconv.Itoa(numbers[i-1])
		}
		s = append(s, r)
		numbers = numbers[i:]
	}
	return strings.Join(s, ",")
}
func (h *volumeHeader) valid() bool {
	m := h.Image
	return h.Total > 0 && h.Total <= 999999 && h.Number > 0 && h.Number <= h.Total && len(h.Parts) > 0 && len(h.Parts) <= 32768 && m.Format == portableFormat && m.Generation == "" && m.Instance == "" && m.Revision == 0 && m.Statistics != nil && m.Statistics.valid() && m.Root.valid() && m.Version == m.Root.Logical && validDigest(m.Version, 32) && m.Files >= 0 && m.Dirs >= 0 && m.Bytes >= 0 && m.Samples >= 0 && m.ShardMiB >= 1 && m.ShardMiB <= 512 && len(m.Parents) == 0 && h.Plan == imagePlan(m)
}
func readVolume(f *os.File) (volumeHeader, error) {
	var h volumeHeader
	var start [44]byte
	if _, e := io.ReadFull(f, start[:]); e != nil || string(start[:8]) != volumeMagic {
		return h, fail("不是 Bucketport v5 迁移卷")
	}
	n := binary.BigEndian.Uint32(start[8:12])
	if n > volumeHeaderLimit {
		return h, fail("invalid volume header size")
	}
	raw := make([]byte, n)
	if _, e := io.ReadFull(f, raw); e != nil {
		return h, e
	}
	sum := sha256.Sum256(raw)
	if !bytes.Equal(sum[:], start[12:]) || json.Unmarshal(raw, &h) != nil || !h.valid() {
		return h, fail("卷头损坏或不匹配")
	}
	frame, size, e := h.frame()
	if e != nil {
		return h, e
	}
	st, e := f.Stat()
	if e != nil {
		return h, e
	}
	if !bytes.Equal(frame[44:], raw) || st.Size() != size || !st.Mode().IsRegular() {
		return h, fail("迁移卷已截断或格式错误")
	}
	return h, nil
}
func verifyPart(r io.Reader, v imagePart) error {
	h := sha256.New()
	if _, e := io.CopyN(h, r, v.Bytes); e != nil {
		return e
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != v.Hash {
		return fail("迁移卷对象校验失败 %s", v.Hash)
	}
	return nil
}
func (d *dsRead) exportVolume(dir *os.Root, h volumeHeader) error {
	name := volumeName(h.Number)
	frame, _, err := h.frame()
	if err != nil {
		return err
	}
	if f, err := openRegularAt(dir, name, os.O_RDONLY); err == nil {
		defer f.Close()
		got, e := readVolume(f)
		if e != nil {
			return e
		}
		if got.Number != h.Number || got.Plan != h.Plan || !slices.Equal(got.Parts, h.Parts) {
			return fail("卷号已用于另一份数据")
		}
		for _, v := range h.Parts {
			if e = verifyPart(f, v); e != nil {
				return e
			}
			d.client.progress.advance(v.Bytes)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	done, err := d.client.useCheckpoints()
	if err != nil {
		return err
	}
	defer done()
	target := filepath.Join(dir.Name(), name)
	journal := d.client.state("volume-exports", target, h.Plan)
	tmp := "." + name + "." + h.Plan + ".partial"
	unlock, err := downloadLock(dir, name)
	if err != nil {
		return err
	}
	defer unlock()
	f, err := dir.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if errors.Is(err, os.ErrExist) {
		f, err = openRegularAt(dir, tmp, os.O_RDWR)
		if err != nil {
			return err
		}
		check := make([]byte, len(frame))
		if _, err = io.ReadFull(f, check); err != nil || !bytes.Equal(frame, check) {
			f.Close()
			return fail("未完成的卷头不一致，请检查 %s", tmp)
		}
	} else if err == nil {
		if err = trackVolume(d.client, dir, f, journal, name, tmp, h.Plan); err != nil {
			f.Close()
			_ = dir.Remove(tmp)
			return err
		}
		_, err = f.Write(frame)
	}
	if f != nil {
		defer f.Close()
	}
	if err != nil {
		return err
	}
	at := int64(len(frame))
	for _, v := range h.Parts {
		if verifyPart(io.NewSectionReader(f, at, v.Bytes), v) != nil {
			if err = f.Truncate(at); err != nil {
				return err
			}
			if _, err = f.Seek(at, 0); err != nil {
				return err
			}
			key := v.key(d.m.storage(d.root))
			sum := sha256.New()
			if err = d.client.readObject(key, Info{SHA: v.Hash, Size: v.Bytes}, io.MultiWriter(sum, f)); err != nil {
				return err
			}
			if fmt.Sprintf("%x", sum.Sum(nil)) != v.Hash {
				return fail("OBS 内容与清单不符")
			}
		}
		d.client.progress.advance(v.Bytes)
		at += v.Bytes
	}
	if err = f.Sync(); err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	named, err := dir.Lstat(tmp)
	if err != nil || named.Size() != at || !os.SameFile(st, named) {
		return fail("导出临时文件发生变化")
	}
	if err = publishFile(dir, tmp, name, false); err != nil {
		return err
	}
	if err = syncDownloadDir(dir); err != nil {
		return err
	}
	return safeRemove(journal)
}
func (c *Client) exportVolumes(src, dst string, o options) (any, error) {
	root, e := c.path(src)
	if e != nil {
		return nil, e
	}
	d, e := openDataset(c, root, nil, newPageCache(32<<20))
	if e != nil {
		return nil, e
	}
	c.progress.phase("生成分卷清单", "", 0)
	parts, e := d.imageParts()
	if e != nil {
		return nil, e
	}
	vols, e := planVolumes(d.m, parts, volumeSize-volumeHeaderLimit-44)
	if e != nil {
		return nil, e
	}
	selected, e := volumeSelection(o.v["volumes"], len(vols))
	if e != nil {
		return nil, e
	}
	plan, e := newDownloadPlan(dst)
	if e != nil {
		return nil, e
	}
	var total, chosen, need int64
	var recommend []int
	var full bool
	for _, h := range vols {
		_, n, e := h.frame()
		if e != nil {
			return nil, e
		}
		total += n
		if !selected[h.Number] {
			continue
		}
		chosen += n
		if st, e := os.Lstat(filepath.Join(plan.Destination, volumeName(h.Number))); e == nil {
			if !st.Mode().IsRegular() || st.Size() != n {
				return nil, fail("已有卷文件长度或类型错误")
			}
		} else if !errors.Is(e, os.ErrNotExist) {
			return nil, e
		} else {
			partial := filepath.Join(plan.Destination, "."+volumeName(h.Number)+"."+h.Plan+".partial")
			if st, err := os.Lstat(partial); err == nil {
				if !st.Mode().IsRegular() || st.Size() > n {
					return nil, fail("未完成的卷文件无效")
				}
				n -= st.Size()
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			need += n
		}
		if uint64(need) > plan.Available {
			full = true
		}
		if !full {
			recommend = append(recommend, h.Number)
		}
	}
	r := map[string]any{"plan": vols[0].Plan, "volumes": len(vols), "total_bytes": total, "selected_bytes": chosen, "required_bytes": need, "available_bytes": plan.Available, "recommended_volumes": ranges(recommend), "dry_run": o.b["dry-run"]}
	if o.b["dry-run"] {
		return r, nil
	}
	if full {
		err := checkSpace(destinationSpace, uint64(need), plan.Available, 0, nil)
		if len(recommend) > 0 {
			err = fmt.Errorf("%w本次可选 --volumes %s。", err, ranges(recommend))
		}
		return nil, err
	}
	if err := os.MkdirAll(plan.Destination, 0700); err != nil {
		return nil, fileSpaceError(destinationSpace, plan.Destination, err)
	}
	dir, e := os.OpenRoot(plan.Destination)
	if e != nil {
		return nil, e
	}
	defer dir.Close()
	c.progress.phase("导出迁移卷", byteUnit, chosen)
	for _, h := range vols {
		if selected[h.Number] {
			if e = d.exportVolume(dir, h); e != nil {
				return nil, spaceError(destinationSpace, dir.Name(), e)
			}
		}
	}
	if e = d.stillPublished(); e != nil {
		return nil, e
	}
	return r, nil
}

type importState struct {
	Plan, Owner, Instance string
	Total                 int
}

func importPrefix(root string) string { return path.Join(root, datasetObjects, "import") }
func (c *Client) importState(root string) (importState, error) {
	var s importState
	key := path.Join(importPrefix(root), "plan")
	i, e := c.stat(key)
	if e != nil {
		return s, e
	}
	raw, e := dsBytes(c, key, i, 2048)
	if e != nil {
		return s, e
	}
	if json.Unmarshal(raw, &s) != nil || !validDigest(s.Instance, 16) || s.Total < 1 || s.Total > 999999 || !validDigest(s.Plan, 32) || s.Owner != c.h.Realm {
		return s, fail("导入任务无效或属于其他账户")
	}
	return s, nil
}
func (c *Client) missingVolumes(root string, s importState) ([]int, error) {
	done := map[int]bool{}
	prefix := path.Join(importPrefix(root), "done")
	cursor := ""
	for {
		pg, e := c.readPage(prefix, cursor, 1000)
		if e != nil {
			return nil, e
		}
		for _, x := range pg.Entries {
			n, e := strconv.Atoi(x.Key)
			if e != nil || n < 1 || n > s.Total || x.Dir {
				return nil, fail("invalid import status")
			}
			done[n] = true
		}
		if pg.Next == "" {
			break
		}
		cursor = pg.Next
	}
	var missing []int
	for i := 1; i <= s.Total; i++ {
		if !done[i] {
			missing = append(missing, i)
		}
	}
	return missing, nil
}
func (c *Client) pendingImport(op, name string) (any, error) {
	return c.pendingImportChecked(op, name, "")
}
func (c *Client) pendingImportChecked(op, name, expected string) (any, error) {
	root, e := c.path(name)
	if e != nil {
		return nil, e
	}
	if hiddenDatasetPath(root) || c.h.space(root) {
		return nil, fail("请选择导入的目标 bundle")
	}
	if op == "discard" && !c.h.Tasks {
		done, err := c.useCheckpoints()
		if err != nil {
			return nil, err
		}
		defer done()
		release, err := lockCheckpoint(c.state("volume-imports", root), tryLockFile)
		if err != nil {
			return nil, busyCheckpoint("import", err)
		}
		defer release()
	}
	s, e := c.importState(root)
	if e != nil {
		if expected != "" && isCode(e, "not_found") {
			return nil, c.rememberImport(root, importState{Instance: expected}, true)
		}
		return nil, e
	}
	if expected != "" && s.Instance != expected {
		return nil, fail("导入身份已变化")
	}
	missing, e := c.missingVolumes(root, s)
	if e != nil {
		return nil, e
	}
	_, e = latestPublication(c, root)
	published := e == nil
	if !published && !isCode(e, "not_found") {
		return nil, e
	}
	r := map[string]any{"path": root, "plan": s.Plan, "volumes": s.Total, "missing_volumes": ranges(missing), "published": published}
	if op == "discard" {
		if published {
			if expected != "" {
				return nil, c.rememberImport(root, s, true)
			}
			return nil, fail("已发布的 bundle 不能通过 pending 删除")
		}
		if e = c.writable(root); e != nil {
			return nil, e
		}
		if c.h.Tasks {
			if e = c.discardJob(s.Instance, false); e != nil {
				return nil, e
			}
			r["discarded"] = true
			return r, nil
		}
		if _, e = c.dsPut(path.Join(importPrefix(root), "decision"), []byte("discard "+s.Instance)); e != nil {
			return nil, e
		}
		if _, e = c.removePrivateTree((dsManifest{Instance: s.Instance, Format: portableFormat}).storage(root)); e != nil {
			return nil, e
		}
		if _, e = c.removePrivateTree(importPrefix(root)); e != nil {
			return nil, e
		}
		if c.h.Registry {
			if _, e = c.s.Call(Request{Op: "bundle-release", Path: root}); e != nil {
				return nil, e
			}
		}
		if e = c.rememberImport(root, s, true); e != nil {
			return nil, e
		}
		r["discarded"] = true
	}
	return r, nil
}
func (c *Client) importFile(dir *os.Root, root string, s importState, h volumeHeader) error {
	f, e := openRegularAt(dir, volumeName(h.Number), os.O_RDONLY)
	if e != nil {
		return e
	}
	defer f.Close()
	got, e := readVolume(f)
	if e != nil {
		return e
	}
	if got.Plan != h.Plan || got.Number != h.Number || !slices.Equal(got.Parts, h.Parts) {
		return fail("导入期间卷被替换")
	}
	storage := (dsManifest{Format: portableFormat, Instance: s.Instance}).storage(root)
	for _, part := range h.Parts {
		key := part.key(storage)
		i, err := c.stat(key)
		if err == nil {
			if !verified(i, part.Hash, part.Bytes) {
				return fail("目标内容不符")
			}
			if err = verifyPart(f, part); err != nil {
				return err
			}
		} else if isCode(err, "not_found") {
			data := make([]byte, part.Bytes)
			if _, err = io.ReadFull(f, data); err != nil {
				return err
			}
			if dsHash(data) != part.Hash {
				return fail("卷 %d 内容损坏，请重新取得该卷", h.Number)
			}
			if _, err = c.dsPutHash(key, data, part.Hash, false); err != nil {
				return err
			}
		} else {
			return err
		}
		c.progress.advance(part.Bytes)
	}
	frame, _, e := h.frame()
	if e != nil {
		return e
	}
	_, e = c.dsPut(path.Join(importPrefix(root), "done", strconv.Itoa(h.Number)), []byte(dsHash(frame)))
	return e
}
func (c *Client) importVolumes(src, dst string, o options) (any, error) {
	root, e := c.path(dst)
	if e != nil {
		return nil, e
	}
	if c.h.Site && !c.h.Registry {
		return nil, fail("请先将共享站点服务升级到 v6")
	}
	if hiddenDatasetPath(root) || c.h.space(root) {
		return nil, fail("请选择新的 OBS 目标")
	}
	if _, e = c.s.Call(Request{Op: "allow-write", Path: root}); e != nil {
		return nil, e
	}
	dir, e := os.OpenRoot(src)
	if e != nil {
		return nil, e
	}
	defer dir.Close()
	disk, e := dir.Open(".")
	if e != nil {
		return nil, e
	}
	files, e := disk.ReadDir(-1)
	disk.Close()
	if e != nil {
		return nil, e
	}
	var hs []volumeHeader
	var first volumeHeader
	var selected map[int]bool
	var bytesSelected int64
	for _, file := range files {
		name := file.Name()
		if !strings.HasSuffix(name, ".bpvol") {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSuffix(name, ".bpvol"))
		if err != nil || name != volumeName(n) {
			return nil, fail("无效迁移卷名 %q", name)
		}
		f, err := openRegularAt(dir, name, os.O_RDONLY)
		if err != nil {
			return nil, err
		}
		h, err := readVolume(f)
		f.Close()
		if err != nil {
			return nil, err
		}
		if first.Number == 0 {
			first = h
			if o.v["volumes"] != "" {
				selected, e = volumeSelection(o.v["volumes"], h.Total)
				if e != nil {
					return nil, e
				}
			}
		}
		if n != h.Number || h.Plan != first.Plan || h.Total != first.Total {
			return nil, fail("混入不同数据、布局或卷号的迁移卷")
		}
		if selected != nil && !selected[n] {
			continue
		}
		delete(selected, n)
		hs = append(hs, h)
		for _, v := range h.Parts {
			bytesSelected += v.Bytes
		}
	}
	if len(hs) == 0 || len(selected) > 0 {
		return nil, fail("目录中缺少指定的迁移卷")
	}
	if m, err := latestPublication(c, root); err == nil {
		if imagePlan(m) != first.Plan {
			return nil, fail("目标已有另一份 bundle")
		}
		return map[string]any{"published": true, "unchanged": true, "plan": first.Plan}, nil
	} else if !isCode(err, "not_found") {
		return nil, err
	}
	if err := c.writable(root); err != nil {
		return nil, err
	}
	if _, err := c.stat(root); !isCode(err, "not_found") {
		return nil, fail("目标已有文件或不可访问")
	}
	pg, e := c.readPage(root, "", 2)
	if e != nil {
		return nil, e
	}
	if pg.MarkerObject || pg.Next != "" || len(pg.Entries) > 1 || len(pg.Entries) == 1 && (pg.Entries[0].Key != datasetObjects || !pg.Entries[0].Dir) {
		return nil, fail("目标目录已存在")
	}
	r := map[string]any{"path": root, "plan": first.Plan, "volumes": first.Total, "selected": len(hs), "selected_bytes": bytesSelected, "dry_run": o.b["dry-run"]}
	if !o.b["dry-run"] && !c.h.Tasks {
		done, err := c.useCheckpoints()
		if err != nil {
			return nil, err
		}
		defer done()
		release, err := checkpointLock(c.state("volume-imports", root))
		if err != nil {
			return nil, err
		}
		defer release()
	}
	s, e := c.importState(root)
	newPlan := isCode(e, "not_found")
	if e != nil && !newPlan {
		return nil, e
	}
	if !newPlan && (s.Plan != first.Plan || s.Total != first.Total) {
		return nil, fail("目标有不同的导入任务，见 pending show obs:目标")
	}
	if o.b["dry-run"] {
		return r, nil
	}
	if newPlan {
		if c.h.Registry {
			if _, e = c.s.Call(Request{Op: "bundle-reserve", Path: root}); e != nil {
				return nil, e
			}
		}
		s = importState{Plan: first.Plan, Owner: c.h.Realm, Total: first.Total, Instance: hexID()}
	}
	var success bool
	if c.h.Tasks {
		ref, finish, err := c.acquireJob(root, taskRef{Kind: "import", ID: s.Instance, Instance: s.Instance, Plan: s.Plan, Group: s.Instance})
		if err != nil {
			return nil, err
		}
		defer func() { _ = finish(success) }()
		s.Instance = ref.Instance
	}
	if newPlan {
		probe := hexID()
		if e = c.probeCreateOnly(path.Join(importPrefix(root), "probe-"+probe), probe); e != nil {
			return nil, e
		}
		raw, _ := json.Marshal(s)
		if _, e = c.dsPut(path.Join(importPrefix(root), "plan"), raw); e != nil && !isCode(e, "conflict") {
			return nil, e
		}
		got, e := c.importState(root)
		if e != nil {
			return nil, e
		}
		if got.Plan != first.Plan || got.Total != first.Total || c.h.Tasks && got.Instance != s.Instance {
			return nil, fail("导入计划已改变，未写入迁移卷")
		}
		s = got
	}
	if !c.h.Tasks {
		if e = c.rememberImport(root, s, false); e != nil {
			return nil, e
		}
	}
	c.progress.phase("核验并导入迁移卷", byteUnit, bytesSelected)
	for _, h := range hs {
		if e = c.importFile(dir, root, s, h); e != nil {
			return nil, e
		}
	}
	missing, e := c.missingVolumes(root, s)
	if e != nil {
		return nil, e
	}
	r["missing_volumes"] = ranges(missing)
	r["published"] = false
	if len(missing) > 0 {
		return r, nil
	}
	m := first.Image
	m.Instance = s.Instance
	m.Generation = s.Instance
	d := dsRead{client: c, root: root, m: m, pages: newPageCache(32 << 20)}
	parts, e := d.imageParts()
	if e != nil {
		return nil, e
	}
	vols, e := planVolumes(m, parts, volumeSize-volumeHeaderLimit-44)
	if e != nil {
		return nil, e
	}
	if len(vols) != s.Total {
		return nil, fail("分卷计划与索引不符")
	}
	for _, h := range vols {
		frame, _, err := h.frame()
		if err != nil {
			return nil, err
		}
		key := path.Join(importPrefix(root), "done", strconv.Itoa(h.Number))
		i, err := c.stat(key)
		if err != nil {
			return nil, err
		}
		if !verified(i, dsHash([]byte(dsHash(frame))), 64) {
			return nil, fail("分卷计划校验失败")
		}
	}
	if _, e = c.dsPut(path.Join(importPrefix(root), "decision"), []byte("publish "+s.Instance)); e != nil {
		return nil, e
	}
	if e = c.publishImage(root, m); e != nil {
		return nil, e
	}
	success = true
	if !c.h.Tasks {
		if e = safeRemove(c.state("volume-imports", root)); e != nil {
			return nil, e
		}
	}
	r["published"] = true
	r["instance"] = s.Instance
	return r, nil
}

func trackVolume(c *Client, dir *os.Root, f *os.File, journal, name, tmp, plan string) error {
	st, e := f.Stat()
	if e != nil {
		return e
	}
	mark, e := fileIdentity(f, st)
	if e != nil {
		return e
	}
	return writeCheckpoint(journal, downloadState{Group: c.taskGroup, Target: filepath.Join(dir.Name(), name), Partial: filepath.Join(dir.Name(), tmp), Device: mark.Device, Inode: mark.Inode, Birth: downloadBirth(f, st), ObjectID: plan})
}
