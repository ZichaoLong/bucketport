package main

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// A job owns at most one open multipart upload. Completed members live at
// their final paths and are rechecked on replay. No unbounded receipt list.
type tarState struct {
	Plan                                 tarPlan
	Group                                string `json:",omitempty"`
	ID, Action, Source, Target, Identity string
	Upload, Key, Root                    string
}

func (s tarState) valid() bool {
	if !validDigest(s.ID, 16) || !validDigest(s.Identity, 32) || s.Source == "" || s.Target == "" {
		return false
	}
	if s.Action != "tar-upload" && s.Action != "tar-extract" {
		return false
	}
	if s.Root != "" && (s.Action != "tar-extract" || !validDigest(s.Root, 32)) {
		return false
	}
	if s.Upload == "" {
		return s.Key == ""
	}
	k, base := location(s.Target)
	if k != "obs" || !validID(s.Upload) || path.Clean(s.Key) != s.Key {
		return false
	}
	if s.Action == "tar-upload" {
		return s.Key == base
	}
	return strings.HasPrefix(s.Key, base+"/") && validTarName(strings.TrimPrefix(s.Key, base+"/"))
}

type tarReport struct {
	tarStats
	Target   string `json:"target"`
	Files    int64  `json:"files"`
	Bytes    int64  `json:"bytes"`
	TarBytes int64  `json:"tar_bytes,omitempty"`
	SHA      string `json:"sha256,omitempty"`
	Dry      bool   `json:"dry_run"`
	Reused   int64  `json:"reused_files,omitempty"`
}

func (r tarReport) print() {
	label := "完成"
	if r.Dry {
		label = "预演"
	}
	size := "压缩后未知"
	if r.TarBytes > 0 {
		size = readableSize(r.TarBytes)
	}
	fmt.Printf("%s  %s  %d 个文件  内容 %s  归档 %s  %s\n", label, safeLabel(r.Target), r.Files, readableSize(r.Bytes), size, r.Compression)
	r.printStats()
	if r.Reused > 0 {
		fmt.Printf("已核对并复用 %d 个文件\n", r.Reused)
	}
	if r.SHA != "" {
		fmt.Println("归档 SHA-256", r.SHA)
	}
}

type tarTask struct {
	c        *Client
	src, dst syncEnd
	state    tarState
	journal  string
	resume   bool
	result   tarReport
}

func (c *Client) abortTarPart(s tarState) error {
	if !s.valid() {
		return fail("tar 断点无效")
	}
	if s.Upload == "" {
		return nil
	}
	_, err := c.s.Call(Request{Op: "abort", Path: s.Key, ID: s.Upload})
	if isCode(err, "not_found") {
		return nil
	}
	return err
}
func (t *tarTask) save() error {
	if !t.state.valid() {
		return fail("无效的 tar 任务")
	}
	if err := writeCheckpoint(t.journal, t.state); err != nil {
		return err
	}
	t.c.progress.watch(t.journal, t.state.ID)
	return nil
}
func (t *tarTask) begin(identity string) error {
	if t.resume {
		if t.state.Identity != identity {
			return fault("conflict", "源已变化，未继续。请核对 pending 和已写出的文件")
		}
		t.c.progress.watch(t.journal, t.state.ID)
		return nil
	}
	t.state.Identity = identity
	if t.result.Dry {
		return nil
	}
	return t.save()
}

func (c *Client) tarCommand(args []string, o options) (any, error) {
	if len(args) != 3 {
		return nil, fail(tarUsage)
	}
	extract, localIn, localOut := o.b["extract"], o.b["tar-source-local"], o.b["local-tar"]
	if localIn && localOut {
		return nil, fail("至少一端需要是 OBS，纯本地请用系统 tar")
	}
	end := func(raw string, local bool) (syncEnd, error) {
		prefix := "obs:"
		if local {
			prefix = "local:"
		}
		v, close, err := c.syncEndpoint(prefix + raw)
		close()
		return v, err
	}
	src, err := end(args[1], localIn)
	if err != nil {
		return nil, err
	}
	dst, err := end(args[2], localOut)
	if err != nil {
		return nil, err
	}
	if dst.spaceRoot() {
		return nil, fail("目标需要是新的文件或目录，不能是空间根")
	}
	if src.c != nil && dst.c != nil && (within(src.root, dst.root) || within(dst.root, src.root)) {
		return nil, fail("源与目标不能重叠")
	}
	action := "tar-upload"
	if extract {
		action = "tar-extract"
	}
	t := tarTask{
		c: c, src: src, dst: dst,
		state:  tarState{Plan: o.tar, Group: c.taskGroup, ID: hexID(), Source: src.label(), Target: dst.label(), Action: action},
		result: tarReport{tarStats: tarStats{Compression: o.tar.Codec}, Dry: o.b["dry-run"], Target: dst.label()},
	}
	if !t.result.Dry {
		release, e := c.useCheckpoints()
		if e != nil {
			return nil, e
		}
		defer release()
		t.journal = c.state("tar-jobs", action, dst.label())
		done, e := lockCheckpoint(t.journal, tryLockFile)
		if e != nil {
			return nil, busyCheckpoint("tar", e)
		}
		defer done()
		var saved tarState
		if e = readJSON(t.journal, &saved); e == nil {
			if !saved.valid() || saved.Action != action || saved.Source != src.label() || saved.Target != dst.label() {
				return nil, fail("目标已有其他 tar 任务，请先查看 pending")
			}
			if saved.Plan != o.tar {
				return nil, fail("tar 断点的版本、格式或目录层级不同，请用原版本和原参数继续，或核对 pending")
			}
			t.state, t.resume = saved, true
		} else if !errors.Is(e, os.ErrNotExist) {
			return nil, e
		}
		if o.b["abort"] {
			if !t.resume {
				return nil, fail("未找到本次 tar 的断点")
			}
			if err = c.abortTarPart(saved); err != nil {
				return nil, err
			}
			return "已放弃任务，保留已经写出的文件", os.Remove(t.journal)
		}
	}
	if dst.c != nil {
		defer clear(c.pages)
		if err = c.writable(dst.root); err != nil {
			return nil, err
		}
		for k := path.Dir(dst.root); !c.h.space(k); k = path.Dir(k) {
			if _, e := c.stat(k); e == nil {
				return nil, fail("上级路径已有文件 %q", k)
			} else if !isCode(e, "not_found") {
				return nil, e
			}
		}
	}
	info, exists, err := dst.item("")
	if err != nil {
		return nil, err
	}
	if exists && (!t.resume || info.Dir != extract || extract && t.state.Root == "") {
		return nil, fault("exists", "目标已存在，请指定新路径 "+dst.label())
	}
	if extract {
		err = t.extract(exists)
	} else if localIn {
		err = t.upload(exists)
	} else {
		// Dry-run of either existing OBS export path, with no multipart work.
		d, rel, e := c.findDataset(src.root)
		if e != nil {
			return nil, e
		}
		reader := *c
		reader.tarSource, reader.tarRelative = d, rel
		if d == nil {
			reader.tarBundles, e = c.nestedBundles(src.root)
			if e != nil {
				return nil, e
			}
		}
		x := tarExport{job: packJob{Client: &reader, packRun: packRun{Source: src.root, Plan: o.tar}}}
		c.progress.transfer("扫描目录", true)
		s, e := x.localInventory(true, nil)
		if e != nil {
			return nil, e
		}
		if !localOut && s.TarBytes > maxPackSize {
			return nil, fail("tar 超过 OBS 打包上限 625 GiB，请按子目录分批")
		}
		t.result.Files, t.result.Bytes, t.result.TarBytes = s.Files, s.Bytes, s.TarBytes
	}
	if err != nil {
		if localOut {
			err = fileSpaceError(destinationSpace, dst.root, err)
		}
		if !t.result.Dry && t.state.Identity != "" && present(t.journal) {
			if isSpaceError(err) {
				return nil, spaceState(err, "check_target", "可能已有部分结果，请查看 pending，保持两端不变后重跑原命令。")
			}
			return nil, fault(asFault(err).Code, err.Error()+"。可能已有部分结果，请查看 pending，保持两端不变后重跑原命令")
		}
		return nil, err
	}
	if !t.result.Dry {
		if t.state.Upload != "" {
			return nil, fail("仍有未完成的分段，请核对 pending")
		}
		if err = os.Remove(t.journal); err != nil {
			return nil, err
		}
	}
	if !extract && t.result.Dry {
		t.result.StreamBytes = t.result.TarBytes
		if o.tar.compressed() {
			t.result.TarBytes = 0
		}
	}
	t.result.finish(c.tarMeter, t.result.TarBytes)
	return t.result, nil
}
func endsCompressed(s string) bool {
	if f := archiveSuffix(s); f != "" && f != "tar" {
		return true
	}
	low := strings.ToLower(s)
	for _, suffix := range []string{".zstd", ".lz", ".lz4", ".lzma", ".zip", ".7z", ".br", ".lzo", ".z"} {
		if strings.HasSuffix(low, suffix) {
			return true
		}
	}
	return false
}

func (t *tarTask) probe() error {
	id := hexID()
	return t.c.probePack(path.Join(t.c.h.Home, packSpace, "probe", id), id)
}

func (t *tarTask) makeRoot() error {
	if t.dst.c == nil {
		if err := os.MkdirAll(filepath.Dir(t.dst.root), 0700); err != nil {
			return err
		}
		return os.Mkdir(t.dst.root, 0700)
	}
	_, err := t.c.directoryCommand("mkdir", t.dst.root)
	return err
}

// Tie replay to the directory we created, even if a failed first attempt
// stopped between saving a journal and creating its destination.
func (t *tarTask) bindRoot(existing bool) error {
	var mark string
	if t.dst.c == nil {
		st, e := os.Lstat(t.dst.root)
		if e != nil {
			return e
		}
		if !st.IsDir() {
			return fail("解包目标不是普通目录")
		}
		f, e := os.Open(t.dst.root)
		if e != nil {
			return e
		}
		defer f.Close()
		now, e := f.Stat()
		if e != nil {
			return e
		}
		if !os.SameFile(st, now) {
			return fail("解包目录已变化")
		}
		m, e := fileIdentity(f, now)
		if e != nil {
			return e
		}
		mark = digestID(fmt.Sprint(m.Device), fmt.Sprint(m.Inode), fmt.Sprint(downloadBirth(f, now)))
	} else {
		i, e := t.c.stat(t.dst.root + "/")
		if e != nil {
			return e
		}
		if i.Size != 0 || !etagRE.MatchString(i.ETag) {
			return fail("解包目录标记已变化")
		}
		mark = digestID(i.ETag, i.Version, i.Modified)
	}
	if existing {
		if t.state.Root != mark {
			return fault("conflict", "解包目录已变化，请先核对 pending 和已写出的文件")
		}
		return nil
	}
	t.state.Root = mark
	return t.save()
}
