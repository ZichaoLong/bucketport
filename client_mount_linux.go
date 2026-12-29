package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

func mountRuntime() string {
	d := os.Getenv("XDG_RUNTIME_DIR")
	if !filepath.IsAbs(d) {
		d = "/tmp"
	}
	return filepath.Join(d, fmt.Sprintf("bucketport-mounts-%d", os.Getuid()))
}
func ownMounts() mountList {
	dir := mountRuntime()
	out := mountList{}
	if checkAccountDir(dir, os.Getuid()) != nil {
		return out
	}
	files, _ := os.ReadDir(dir)
	for _, f := range files {
		if !f.Type().IsRegular() || !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		var r mountRecord
		if readJSON(filepath.Join(dir, f.Name()), &r) == nil && r.Name+".json" == f.Name() && r.Socket == filepath.Join(dir, r.Name+".sock") && mountedSource(r.Dir) == r.Name {
			out = append(out, r)
		}
	}
	return out
}
func mountTime(o options) string {
	if o.v["time"] == "original" {
		return "original"
	}
	return "obs"
}

func mountCommand(a []string, o options, raw []string) error {
	if a[0] == "unmount" {
		if len(a) != 2 {
			return fail("用法 unmount 本地挂载目录")
		}
		p, e := filepath.Abs(a[1])
		if e != nil {
			return e
		}
		for _, m := range ownMounts() {
			if p != m.Dir || o.v["host"] != "" && o.v["host"] != m.Target.Host || o.v["profile"] != "" && o.v["profile"] != m.Target.Profile {
				continue
			}
			cmd := exec.Command("fusermount3", "-u", "--", p)
			if out, e := cmd.CombinedOutput(); e != nil {
				return fail("卸载失败，请先退出挂载目录并关闭文件。%s", out)
			}
			return emit("已卸载 "+p, o.b["json"])
		}
		return fail("此路径不是当前用户创建的 Bucketport 挂载")
	}
	if len(a) == 1 {
		return emit(ownMounts(), o.b["json"])
	}
	system := len(a) == 2 && o.v["host"] == "" && o.v["profile"] == "" && os.Geteuid() == 0
	if !system && (len(a) != 3 || !strings.HasPrefix(a[1], "obs:") || o.v["socket"] != "") {
		return fail("用法 bucketport [--host 别名 | --profile 名称] mount obs:目录 本地空目录")
	}
	if mountTime(o) == "original" && !o.b["json"] {
		fmt.Fprintln(os.Stderr, "注意：原始修改时间需要逐个查询普通对象的元数据（HEAD）。大目录的 ls -l、时间排序和递归扫描可能显著变慢，并增加 OBS 请求次数。优先考虑浏览性能时，请使用默认的 --time obs。")
	}
	if system {
		return runDatasetMount(a[1:], o)
	}
	exe, e := os.Executable()
	if e != nil {
		return e
	}
	rd, wr, e := os.Pipe()
	if e != nil {
		return e
	}
	defer rd.Close()
	cmd := exec.Command(exe, append([]string{"__client-mount"}, raw...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.ExtraFiles = []*os.File{wr}
	e = cmd.Start()
	wr.Close()
	if e != nil {
		return e
	}
	rd.SetReadDeadline(time.Now().Add(90 * time.Second))
	var answer struct {
		Mount mountRecord
		Error string
	}
	if e = json.NewDecoder(rd).Decode(&answer); e != nil {
		_ = cmd.Process.Kill()
		cmd.Wait()
		return fail("挂载进程未就绪，请检查 FUSE 和连接。%v", e)
	}
	if answer.Error != "" {
		cmd.Wait()
		return fail("%s", answer.Error)
	}
	_ = cmd.Process.Release()
	return emit(mountList{answer.Mount}, o.b["json"])
}
func mountWorker(raw []string) (err error) {
	report := os.NewFile(3, "ready")
	if report == nil {
		return fail("missing readiness channel")
	}
	defer func() {
		if err != nil {
			_ = json.NewEncoder(report).Encode(map[string]string{"error": err.Error()})
		}
		report.Close()
	}()
	o, a, e := parse(raw)
	if e != nil || len(a) != 3 || a[0] != "mount" || validateFlags(a, o, true) != nil {
		return fail("用法 mount obs:目录 本地空目录")
	}
	p, e := filepath.Abs(a[2])
	if e != nil {
		return e
	}
	if p == "/" || badChars(p) || mountedSource(p) != "" {
		return fail("请选择未挂载的本地空目录")
	}
	if e = os.MkdirAll(p, 0700); e != nil {
		return e
	}
	real, e := filepath.EvalSymlinks(p)
	if e != nil || real != p {
		return fail("请使用真实路径，挂载目录不能含符号链接")
	}
	for _, other := range ownMounts() {
		if covers(other.Dir, p) || covers(p, other.Dir) {
			return fail("挂载点不能相互嵌套")
		}
	}
	d := mountRuntime()
	if e = os.MkdirAll(d, 0700); e != nil {
		return e
	}
	if e = checkAccountDir(d, os.Getuid()); e != nil {
		return e
	}
	lock := filepath.Join(d, "lock-"+digestID(p)[:12])
	release, e := fileLockWith(lock, tryLockFile)
	if e != nil {
		return fail("挂载目录正忙")
	}
	defer release()
	defer os.Remove(lock)
	if mountedSource(p) != "" {
		return fail("目录已挂载")
	}
	target := entry{Profile: o.v["profile"], Host: o.v["host"]}
	if target == (entry{}) {
		cfg, e := loadConfig()
		if e != nil {
			return e
		}
		target, e = selectedEntry(target, cfg, present("/etc/systemd/system/bucketport.service"))
		if e != nil {
			return e
		}
	}
	c, e := openMountClient(target)
	if e != nil {
		return e
	}
	if _, ok := c.s.(*wire); ok {
		c.s = &reconnectSession{current: c.s, target: target, identity: c.h}
	}
	defer c.s.Close()
	root, e := c.path(strings.TrimPrefix(a[1], "obs:"))
	if e != nil {
		return e
	}
	if !mountAllowed(c, root) || hiddenDatasetPath(root) {
		return fail("无权挂载此目录")
	}
	name := "bucketport-" + hexID()[:16]
	m := mountRecord{Name: name, Dir: p, Root: root, Target: target, Realm: c.h.Realm, Socket: filepath.Join(d, name+".sock"), TimeMode: mountTime(o)}
	record := filepath.Join(d, name+".json")
	defer os.Remove(record)
	defer os.Remove(m.Socket)
	o.v["socket"] = m.Socket
	// Don't pin the launch directory or inherit any terminal streams.
	if e = os.Chdir("/"); e != nil {
		return e
	}
	return serveMount([]string{p}, o, &m, c, func() error {
		if e := writeJSON(record, m); e != nil {
			return e
		}
		if mountedSource(p) != name {
			return fail("FUSE 挂载身份核对失败")
		}
		e := json.NewEncoder(report).Encode(map[string]mountRecord{"mount": m})
		report.Close()
		return e
	})
}
func openMountClient(target entry) (*Client, error) {
	if target.Host == "" {
		return openClient(target)
	}
	cmd, e := sshCommand(target.Host)
	if e != nil {
		return nil, e
	}
	cmd.Args = append([]string{"ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=12", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=2", "-o", "ClearAllForwardings=yes", "-o", "ControlMaster=no", "-o", "ControlPath=none"}, cmd.Args[1:]...)
	s, e := sshWire(cmd)
	if e != nil {
		return nil, e
	}
	c, e := client(s, target)
	if e != nil {
		s.Close()
		return nil, fail("SSH 控制连接失败。请检查免交互登录及服务状态。%w", e)
	}
	return c, nil
}

type reconnectSession struct {
	mu       sync.Mutex
	current  Session
	target   entry
	identity Hello
	closed   bool
}

func (s *reconnectSession) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return s.current.Close()
}
func (s *reconnectSession) Call(r Request) (Answer, error) {
	switch r.Op {
	case "hello", "stat", "ls", "get", "du":
	default:
		return Answer{}, fault("denied", "只读挂载")
	}
	s.mu.Lock()
	w := s.current
	s.mu.Unlock()
	a, e := w.Call(r)
	if e == nil || !w.(*wire).ended() {
		return a, e
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return a, e
	}
	if s.current == w {
		c, err := openMountClient(s.target)
		if err != nil {
			s.mu.Unlock()
			return Answer{}, err
		}
		if c.h.Realm != s.identity.Realm || c.h.Home != s.identity.Home || c.h.Site != s.identity.Site {
			s.mu.Unlock()
			c.s.Close()
			return Answer{}, fail("入口身份已改变，请重新挂载")
		}
		s.current = c.s
		go w.Close()
	}
	w = s.current
	s.mu.Unlock()
	return w.Call(r)
}
