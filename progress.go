package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"golang.org/x/term"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type progress struct {
	mu                                            sync.Mutex
	files, done, skipped, bytes, accepted, reused int64
	scanned, paused                               bool
	activities                                    map[*activity]bool
	since                                         time.Time
	stop                                          chan struct{}
	stopped                                       chan struct{}
	once                                          sync.Once
}
type activity struct {
	p                                          *progress
	name, phase                                string
	size, position, attempt, committed, reused int64
}

func startProgress(enabled bool) *progress {
	if !enabled || !term.IsTerminal(int(os.Stderr.Fd())) {
		return nil
	}
	p := &progress{activities: make(map[*activity]bool), since: time.Now(), stop: make(chan struct{}), stopped: make(chan struct{})}
	go func() {
		defer close(p.stopped)
		ticker := time.NewTicker(220 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				p.draw()
			case <-p.stop:
				p.draw()
				fmt.Fprintln(os.Stderr)
				return
			}
		}
	}()
	return p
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
func (p *progress) scanning() {
	if p != nil {
		p.mu.Lock()
		p.scanned = false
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
	a := &activity{p: p, name: filepath.Base(name), size: size, phase: "扫描"}
	p.mu.Lock()
	p.activities[a] = true
	p.mu.Unlock()
	return a
}
func (a *activity) stage(phase string) {
	if a != nil {
		a.p.mu.Lock()
		a.phase = phase
		a.position = 0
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
func (p *progress) draw() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.paused {
		return
	}
	count, reused := p.accepted, p.reused
	var focus *activity
	for a := range p.activities {
		count += a.committed + a.attempt
		reused += a.reused
		if focus == nil || a.size > focus.size {
			focus = a
		}
	}
	secs := max(time.Since(p.since).Seconds(), 0.001)
	total := "扫描中"
	if p.scanned {
		total = fmt.Sprintf("%d", p.files)
	} else {
		total = fmt.Sprintf("已发现%d", p.files)
	}
	phase := ""
	if focus != nil {
		pos := focus.committed + focus.attempt + focus.reused
		if strings.Contains(focus.phase, "哈希") || focus.phase == "扫描" {
			pos = focus.position
		}
		phase = fmt.Sprintf("  %s %s %.1f/%.1f MiB", focus.phase, strings.Map(func(r rune) rune {
			if r < 32 || r == 127 {
				return '?'
			}
			return r
		}, focus.name), float64(pos)/(1<<20), float64(focus.size)/(1<<20))
	}
	line := fmt.Sprintf("已处理 %d/%s 文件  跳过 %d  %.2f/%.2f MiB（复用 %.2f）  %.1f 文件/s  %.1f MiB/s%s", p.done, total, p.skipped, float64(count+reused)/(1<<20), float64(p.bytes)/(1<<20), float64(reused)/(1<<20), float64(p.done)/secs, float64(count)/(1<<20)/secs, phase)
	fmt.Fprint(os.Stderr, "\r\x1b[2K", clipped(line, columns(os.Stderr)-1))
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
