package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"slices"
	"sync"
)

const limitSocket = "/run/bucketport/limits.sock"

type Limits struct {
	Jobs         int `json:"jobs"`
	PerUID       int `json:"per_uid"`
	Total        int `json:"total"`
	ControlUID   int `json:"control_per_uid"`
	ControlTotal int `json:"control_total"`
}

func defaultLimits() Limits { return Limits{4, 8, 32, 16, 128} }
func (l Limits) validate() error {
	if l.Jobs < 1 || l.Jobs > 256 || l.PerUID < l.Jobs || l.Total < l.PerUID || l.Total > 65536 ||
		l.ControlUID < 1 || l.ControlTotal < l.ControlUID || l.ControlTotal > 65536 {
		return fail("expected 1 <= per-command <= per-user <= total <= 65536, per-command <= 256, and 1 <= control-uid <= control-total <= 65536")
	}
	return nil
}
func configureLimits(o options) (any, error) {
	if !linuxService {
		return nil, clientOnly()
	}
	if os.Geteuid() != 0 {
		return nil, rootRequired()
	}
	lock, e := fileLock(siteConfig + ".lock")
	if e != nil {
		return nil, e
	}
	defer lock()
	var site Site
	if e = readJSON(siteConfig, &site); e != nil {
		return nil, e
	}
	l := site.Limits
	if l == (Limits{}) {
		l = defaultLimits()
	}
	for key, field := range map[string]*int{"per-command": &l.Jobs, "per-user": &l.PerUID, "total": &l.Total, "control-uid": &l.ControlUID, "control-total": &l.ControlTotal} {
		*field, e = intOpt(o, key, *field, 1, 65536)
		if e != nil {
			return nil, e
		}
	}
	if e = l.validate(); e != nil {
		return nil, e
	}
	site.Limits = l
	return l, writeJSON(siteConfig, site)
}

type owner struct {
	uid uint32
	pid int32
}
type waiter struct {
	owner
	ready   chan struct{}
	granted bool
}
type fairPool struct {
	mu                     sync.Mutex
	command, perUID, total int
	active                 int
	users                  map[uint32]int
	processes              map[owner]int
	waiting                []*waiter
}

func newPool(command, perUID, total int) *fairPool {
	return &fairPool{command: command, perUID: perUID, total: total, users: make(map[uint32]int), processes: make(map[owner]int)}
}
func (p *fairPool) dispatch() {
	for p.active < p.total {
		best := -1
		for i, w := range p.waiting {
			u, n := p.users[w.uid], p.processes[w.owner]
			if u >= p.perUID || n >= p.command {
				continue
			}
			if best < 0 {
				best = i
				continue
			}
			b := p.waiting[best]
			if u < p.users[b.uid] || (w.uid == b.uid && n < p.processes[b.owner]) {
				best = i
			}
		}
		if best < 0 {
			return
		}
		w := p.waiting[best]
		p.waiting = slices.Delete(p.waiting, best, best+1)
		p.active++
		p.users[w.uid]++
		p.processes[w.owner]++
		w.granted = true
		close(w.ready)
	}
}
func (p *fairPool) releaseLocked(id owner) {
	p.active--
	p.users[id.uid]--
	p.processes[id]--
	if p.users[id.uid] == 0 {
		delete(p.users, id.uid)
	}
	if p.processes[id] == 0 {
		delete(p.processes, id)
	}
	p.dispatch()
}
func (p *fairPool) acquire(ctx context.Context, id owner) (func(), error) {
	w := &waiter{owner: id, ready: make(chan struct{})}
	p.mu.Lock()
	p.waiting = append(p.waiting, w)
	p.dispatch()
	p.mu.Unlock()
	select {
	case <-w.ready:
		return func() { p.mu.Lock(); p.releaseLocked(id); p.mu.Unlock() }, nil
	case <-ctx.Done():
		p.mu.Lock()
		if w.granted {
			p.releaseLocked(id)
		} else if i := slices.Index(p.waiting, w); i >= 0 {
			p.waiting = slices.Delete(p.waiting, i, i+1)
		}
		p.mu.Unlock()
		return nil, ctx.Err()
	}
}

type limitStatus struct {
	Limits  Limits `json:"limits"`
	Active  int    `json:"host_active"`
	Waiting int    `json:"host_waiting"`
	User    int    `json:"uid_active"`
	Control int    `json:"control_active"`
}

func hostStatus() (limitStatus, bool, error) {
	var s limitStatus
	if !linuxService {
		return s, false, nil
	}
	conn, e := net.Dial("unix", limitSocket)
	if e != nil {
		if errors.Is(e, os.ErrNotExist) && !present("/etc/systemd/system/bucketport.service") {
			return s, false, nil
		}
		return s, true, fail("本机调度服务不可用: %w", e)
	}
	defer conn.Close()
	if _, e = conn.Write([]byte{'?'}); e == nil {
		e = json.NewDecoder(conn).Decode(&s)
	}
	return s, true, e
}
