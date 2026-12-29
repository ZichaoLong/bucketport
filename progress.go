package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/term"
)

type progress struct {
	tarMeter                *tarMeter
	mu                      sync.Mutex
	since                   time.Time
	stop, stopped           chan struct{}
	once                    sync.Once
	terminal, drawn, paused bool

	step           progressStep
	scannedObjects *atomic.Int64
	meter          *fetchMeter
	jobs           map[progressJob]bool

	flow                                          string
	tree, scanned                                 bool
	files, done, skipped, bytes, accepted, reused int64
	activities                                    map[*activity]bool
}

type activity struct {
	p                          *progress
	name, phase                string
	job                        progressJob
	since, transferring        time.Time
	size, checkSize, position  int64
	attempt, committed, reused int64
}

func progressLabel(args []string, o options) string {
	switch args[0] {
	case "cp", "sync", "mv":
		if o.b["dry-run"] {
			return "预演"
		}
		return "检查路径"
	case "tar", "pack":
		if o.b["extract"] {
			return "准备解包"
		}
		return "准备打包"
	case "checksum":
		return "核对文件"
	case "object":
		if len(args) > 1 && args[1] == "checksum" {
			return "核对对象"
		}
	case "bundle":
		return "检查 bundle"
	case "prefetch":
		return "等待预取"
	case "rm":
		return "检查删除范围"
	case "du":
		return "统计目录"
	}
	return ""
}

// A journalled job can be inspected from another terminal even if stderr
// is redirected. A short command never draws or writes a progress snapshot.
func startProgress(enabled bool) *progress {
	p := &progress{terminal: enabled && term.IsTerminal(int(os.Stderr.Fd())), activities: make(map[*activity]bool), since: time.Now(), stop: make(chan struct{}), stopped: make(chan struct{})}
	go p.run()
	return p
}

func (p *progress) run() {
	defer close(p.stopped)
	ticker := time.NewTicker(350 * time.Millisecond)
	defer ticker.Stop()
	live := liveProgress{}
	defer live.close()
	var next time.Time
	for {
		select {
		case now := <-ticker.C:
			p.mu.Lock()
			if p.terminal && !p.paused {
				fmt.Fprint(os.Stderr, "\r\x1b[2K", p.frame(now).render(columns(os.Stderr)-1, true))
				p.drawn = true
			}
			if now.Before(next) {
				p.mu.Unlock()
				continue
			}
			lines := p.snapshots(now)
			p.mu.Unlock()
			if len(lines)+len(live) > 0 {
				live.update(lines)
				next = now.Add(2 * time.Second)
			}
		case <-p.stop:
			if p.drawn {
				fmt.Fprint(os.Stderr, "\r\x1b[2K")
			}
			return
		}
	}
}

func (p *progress) watch(journal, token string) {
	if p == nil || token == "" {
		return
	}
	p.mu.Lock()
	if p.jobs == nil {
		p.jobs = make(map[progressJob]bool)
	}
	p.jobs[progressJob{journal, token}] = true
	p.mu.Unlock()
}

func (p *progress) close() {
	if p != nil {
		p.once.Do(func() { close(p.stop); <-p.stopped })
	}
}
func (p *progress) discover(n int64) {
	if p != nil {
		p.mu.Lock()
		p.files++
		p.bytes += n
		p.mu.Unlock()
	}
}
func (p *progress) scannedAll() {
	if p != nil {
		p.mu.Lock()
		p.scanned = true
		p.mu.Unlock()
	}
}
func (p *progress) start(name string, size int64) *activity {
	if p == nil {
		return nil
	}
	a := &activity{p: p, name: filepath.Base(name), size: size, phase: "检查文件", since: time.Now()}
	p.mu.Lock()
	p.activities[a] = true
	p.mu.Unlock()
	return a
}
func (a *activity) watch(journal, token string) {
	if a == nil || token == "" {
		return
	}
	a.p.mu.Lock()
	a.job = progressJob{journal, token}
	a.p.mu.Unlock()
}

func (a *activity) stage(phase string) {
	if a != nil {
		a.p.mu.Lock()
		if a.phase != phase {
			a.since = time.Now()
			a.phase = phase
			a.position = 0
		}
		if (phase == "上传" || phase == "下载") && a.transferring.IsZero() {
			a.transferring = a.since
		}
		a.p.mu.Unlock()
	}
}
func (a *activity) read(n int64) {
	if a != nil {
		a.p.mu.Lock()
		a.position += n
		a.p.mu.Unlock()
	}
}

// A failed range rolls back only its own tentative progress. The HTTP
// transport can finish reading a request body asynchronously after an error.
type attemptProgress struct {
	a    *activity
	n    int64
	done bool
}

func (a *activity) track(r io.Reader) (io.Reader, func(bool)) {
	if a == nil {
		return r, func(bool) {}
	}
	t := &attemptProgress{a: a}
	return observedReader{r, t.add}, t.finish
}
func (t *attemptProgress) add(n int64) {
	a := t.a
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	if !t.done {
		t.n += n
		a.attempt += n
	}
}
func (t *attemptProgress) finish(ok bool) {
	a := t.a
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	t.done = true
	if ok {
		a.committed += t.n
	}
	a.attempt -= t.n
}
func (a *activity) commit(n int64) {
	if a != nil {
		a.p.mu.Lock()
		a.committed += n
		a.p.mu.Unlock()
	}
}
func (a *activity) credited(n int64) {
	if a != nil {
		a.p.mu.Lock()
		a.reused += n
		a.p.mu.Unlock()
	}
}
func (a *activity) end(ok, skip bool) {
	if a == nil {
		return
	}
	p := a.p
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.activities, a)
	p.accepted += a.committed
	p.reused += a.reused
	if ok {
		p.done++
		if skip {
			p.skipped++
			p.reused += max(0, a.size-a.reused-a.committed)
		}
	}
}

type observedReader struct {
	r       io.Reader
	observe func(int64)
}

func (r observedReader) Read(b []byte) (int, error) {
	n, e := r.r.Read(b)
	r.observe(int64(n))
	return n, e
}
func observeHash(r io.Reader, a *activity) io.Reader {
	if a == nil {
		return r
	}
	return observedReader{r, a.read}
}

// Only the local system entry shares the station's data slots. Holding the
// socket for the HTTPS request releases the slot even if the client exits.
// Include data requests issued by overlapped metadata workers in the
// same per-command window, including personal profiles and SSH clients.
func (c *Client) permit() (context.Context, func(), error) {
	window := c.dataWindow
	if window == nil {
		return c.sitePermit()
	}
	ctx := c.fetchContext
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case window <- struct{}{}:
	case <-ctx.Done():
		return ctx, nil, ctx.Err()
	}
	ctx, closeFn, e := c.sitePermit()
	if e != nil {
		<-window
		return ctx, nil, e
	}
	return ctx, func() { closeFn(); <-window }, nil
}

func (c *Client) sitePermit() (context.Context, func(), error) {
	ctx := context.Background()
	if c.fetchContext != nil {
		ctx = c.fetchContext
		if e := ctx.Err(); e != nil {
			return ctx, nil, e
		}
	}
	if c.target.Profile != "system" {
		return ctx, func() {}, nil
	}
	c.activity.stage("等待本机名额")
	conn, e := net.Dial("unix", limitSocket)
	if e != nil {
		return ctx, nil, e
	}
	if ctx.Done() != nil {
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		defer stop()
	}
	request := []byte{'+'}
	if c.delegate != nil {
		request = []byte{'@'}
		request = binary.BigEndian.AppendUint32(request, c.delegate.uid)
		request = binary.BigEndian.AppendUint32(request, uint32(c.delegate.pid))
	}
	if _, e = conn.Write(request); e == nil {
		var b [1]byte
		_, e = io.ReadFull(conn, b[:])
		if e == nil && b[0] != '+' {
			e = fail("unexpected scheduler response")
		}
	}
	if e != nil {
		conn.Close()
		return ctx, nil, e
	}
	ctx, cancel := context.WithCancel(ctx)
	go func() { var b [1]byte; _, _ = conn.Read(b[:]); cancel() }()
	return ctx, func() { cancel(); conn.Close() }, nil
}
