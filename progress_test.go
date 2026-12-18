package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rivo/uniseg"
)

func TestProgressFrames(t *testing.T) {
	p := &progress{since: time.Now(), activities: map[*activity]bool{}}
	p.transfer("上传", false)
	p.discover(50 << 30)
	a := p.start("secret\x1b[2J-notes", 50<<30)
	a.stage("计算本地哈希")
	a.read(19 << 30)
	now := time.Now().Add(19 * time.Second)
	frame := p.frame(now)
	line := frame.render(79, true)
	for _, s := range []string{"计算本地哈希", "19GiB/50GiB", "38.0%", "用时", "/s", "约余"} {
		if !strings.Contains(line, s) {
			t.Fatalf("missing %q in %s", s, line)
		}
	}
	if strings.Contains(line, "\x1b") || strings.Contains(frame.render(192, false), "secret") {
		t.Fatal(line)
	}
	a.stage("上传")
	a.credited(5 << 30)
	sub := attemptProgress{a: a}
	sub.add(1 << 30)
	f := p.frame(now)
	if f.value != 6<<30 || f.rate > float64(1<<30)/18 {
		t.Fatal("resume counted as bandwidth", f)
	}
	sub.finish(false)
	if p.frame(now).value != 5<<30 {
		t.Fatal("retry double count")
	}
	a.stage("合并分段")
	if line = p.frame(now).render(60, true); !strings.HasPrefix(line, "合并分段") || strings.Contains(line, "%") {
		t.Fatal(line)
	}
	p.phase("生成分片", byteUnit, 100)
	p.shard(30, true)
	p.shard(50, false)
	f = p.frame(now)
	if f.value != 80 || f.shards != 2 || f.reusedShards != 1 {
		t.Fatal(f)
	}
	p.phase("扫描源目录", "文件", 0)
	p.found(34)
	line = p.frame(now).render(79, true)
	if strings.Contains(line, "%") || strings.Contains(line, "约余") || !strings.Contains(line, "34B") {
		t.Fatal(line)
	}
	for _, width := range []int{1, 12, 39, 55, 79, 159} {
		for _, v := range []progressFrame{frame, f, p.frame(now)} {
			if got := v.render(width, true); uniseg.StringWidth(got) > width || strings.ContainsAny(got, "\r\n\x1b") {
				t.Fatalf("width %d: %q", width, got)
			}
		}
	}
}

func TestProgressTreeNeverUsesBatchAsTotal(t *testing.T) {
	p := &progress{since: time.Now(), activities: map[*activity]bool{}}
	p.transfer("同步", true)
	for range 1000 {
		p.discover(32)
		p.start("item", 32).end(true, true)
	}
	s := p.frame(time.Now()).render(159, true)
	if !strings.Contains(s, "已发现 1000") || !strings.Contains(s, "跳过 1000") || strings.Contains(s, "%") {
		t.Fatal(s)
	}
	p.phase("复查源目录", "项", 1001)
	p.advance(1)
	if s = p.frame(time.Now()).render(79, true); !strings.Contains(s, "1/1001") || strings.Contains(s, "跳过") {
		t.Fatal(s)
	}
}

func TestProgressBundlePending(t *testing.T) {
	isolated(t)
	t.Setenv("TMPDIR", t.TempDir())
	f := &mirrorFixture{Backend: testBackend(), data: map[string][]byte{}}
	held := make(chan struct{})
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	var once sync.Once
	// Let one shard finish, hold the other at the data plane. Control calls
	// and the independent pending command must still be able to complete.
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("X-Object")
		if r.Method == "PUT" {
			f.mu.Lock()
			_, exists := f.data[key]
			f.mu.Unlock()
			if exists {
				w.WriteHeader(412)
				return
			}
			if strings.Contains(key, "/shards/") {
				blocked := false
				once.Do(func() { close(held); blocked = true })
				if blocked {
					<-resume
				}
			}
		}
		f.ServeHTTP(w, r)
	}))
	defer server.Close()
	f.url = server.URL
	old := directHTTP
	directHTTP = server.Client()
	defer func() { directHTTP = old }()
	session := packIntercept{f, func(r Request) (Answer, error) {
		a, e := f.Call(r)
		if e == nil && r.Op == "put" {
			a.Ticket.Headers["x-obs-forbid-overwrite"] = "true"
		}
		return a, e
	}}
	c, e := client(session, entry{Profile: "test"})
	if e != nil {
		t.Fatal(e)
	}
	c.h.Site = false // This in-memory fixture has no managed site registry.
	observer := *c
	dir := t.TempDir()
	body := append(bytes.Repeat([]byte{7}, 1<<20), bytes.Repeat([]byte{8}, 1<<20)...)
	if e = os.WriteFile(filepath.Join(dir, "private.bin"), body, 0600); e != nil {
		t.Fatal(e)
	}
	o, args, e := parse([]string{"bundle", "create", "local:" + dir, "obs:demo", "--shard-mib", "1", "--json"})
	if e != nil {
		t.Fatal(e)
	}
	result := make(chan error, 1)
	go func() { _, e := c.cmd(args, o); result <- e; close(result) }()
	defer func() {
		release()
		<-result
	}()
	select {
	case <-held:
	case e := <-result:
		t.Fatal("build did not reach shard upload", e)
	case <-time.After(5 * time.Second):
		t.Fatal("no shard request")
	}
	var r pendingItem
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		items, e := observer.pending(nil)
		if e != nil {
			t.Fatal(e)
		}
		if len(items.(pendingList)) == 1 {
			r = items.(pendingList)[0]
			if strings.Contains(r.Progress, "1MiB/2MiB") {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	if !r.Busy || r.Kind != "bundle" || !strings.Contains(r.Progress, "生成分片") || !strings.Contains(r.Progress, "50.0%") {
		t.Fatal(r)
	}
	shown, e := observer.pending([]string{"show", r.ID})
	if e != nil {
		t.Fatal(e)
	}
	data, _ := json.Marshal(shown)
	if bytes.Contains(data, []byte(r.token)) || bytes.Contains(data, []byte("private.bin")) || !bytes.Contains(data, []byte("progress")) {
		t.Fatal(string(data))
	}
	file := livePath(r.file, r.token, false)
	if st, err := os.Stat(file); err != nil || st.Size() > 1024 || linuxService && st.Mode().Perm() != 0600 {
		t.Fatal(st, err)
	}
	if _, e = observer.pending([]string{"discard", r.ID}); e == nil {
		t.Fatal("discarded live job")
	}
	release()
	if e = <-result; e != nil {
		t.Fatal(e)
	}
	if present(file) || present(r.file) {
		t.Fatal("finished job still visible")
	}
}

func TestProgressFileSnapshotsAndExpiry(t *testing.T) {
	isolated(t)
	t.Setenv("TMPDIR", t.TempDir())
	p := &progress{since: time.Now(), activities: map[*activity]bool{}}
	p.transfer("同步", true)
	a, b := p.start("secret-url", 100), p.start("token", 200)
	a.watch("file-a", "id-a")
	b.watch("file-b", "id-b")
	a.stage("上传")
	a.commit(75)
	b.stage("下载")
	b.commit(20)
	lines := p.snapshots(time.Now())
	if len(lines) != 2 || !strings.Contains(lines[a.job], "75.0%") || !strings.Contains(lines[b.job], "10.0%") || strings.Contains(lines[a.job], "secret-url") {
		t.Fatal(lines)
	}
	live := liveProgress{}
	defer live.close()
	live.update(lines)
	row := pendingItem{file: "file-a", token: "id-a", Busy: true}
	if got := row.live(); got != lines[a.job] {
		t.Fatalf("missing live item %q", got)
	}
	row.Busy = false
	if row.live() != "" {
		t.Fatal("showed progress for idle journal")
	}
	row.Busy = true
	row.token = "new-id"
	if row.live() != "" {
		t.Fatal("reused old progress for a new job")
	}
	row.token = "id-a"
	old := time.Now().Add(-time.Minute)
	if e := os.Chtimes(live[a.job], old, old); e != nil {
		t.Fatal(e)
	}
	if row.live() != "" {
		t.Fatal("displayed a stale heartbeat")
	}
	a.end(true, false)
	path := live[a.job]
	live.update(p.snapshots(time.Now()))
	if present(path) || len(live) != 1 {
		t.Fatal("finished transfer still tracked")
	}
}

func TestFetchProgressCounts(t *testing.T) {
	now := time.Now()
	m := &fetchMeter{stream: true}
	m.phase.Store("传输")
	m.size.Store(-1)
	m.download.Store(2000)
	m.upload.Store(500)
	p := &progress{since: now.Add(-time.Second * 5), meter: m}
	frame := p.frame(now)
	if line := frame.render(79, false); strings.Contains(line, "%") || !strings.Contains(line, "读取") || !strings.Contains(line, "上传") {
		t.Fatal(line)
	}
	m.reused.Store(500)
	m.size.Store(2000)
	frame = p.frame(now)
	if frame.value != 1000 || frame.rate != 100 || frame.reused != 500 {
		t.Fatal(frame)
	}
	m.checkStart.Store(now.Add(-time.Second).UnixNano())
	m.checked.Store(900)
	m.phase.Store("回读校验")
	if frame = p.frame(now); frame.value != 900 || frame.rate != 900 || frame.total != 2000 {
		t.Fatal(frame)
	}
}
