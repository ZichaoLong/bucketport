package main

import (
	"context"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// A task name is scoped by the authenticated realm. A lease is an ephemeral
// writer capability, never saved to a checkpoint or returned in listings.
type taskRef struct {
	ID, Group, Kind, Instance, Lease, Plan string
	Revision                               int64
}
type taskView struct {
	ID, Group, Target, Kind string
	Busy                    bool
	Updated                 int64
}
type taskCoordinator interface {
	action(*Backend, Request) (Answer, error)
	guard(*Backend, Request) error
	multipart(*Backend, Request, string) error
}
type operationSession struct {
	Session
	ctx     context.Context
	group   string
	token   string
	uploads atomic.Bool
	active  *taskRef
}

func (s *operationSession) Call(r Request) (Answer, error) {
	if s.ctx != nil && s.ctx.Err() != nil && r.Op != "abort" && (!strings.HasPrefix(r.Op, "task-") || r.Op == "task-publish") {
		return Answer{}, interruptedTask()
	}
	if r.Task == nil {
		if s.active != nil {
			r.Task = s.active
		} else if s.group != "" && slices.Contains([]string{"start", "finish", "pack-finish", "part", "abort", "parts"}, r.Op) {
			s.uploads.Store(true)
			r.Task = &taskRef{Group: s.group, Lease: s.token}
		}
	}
	return s.Session.Call(r)
}
func interruptedTask() error {
	return fault("interrupted", "操作中断。重跑原命令可检查进度，cleanup 可清理中断任务。")
}
func (c *Client) cmd(args []string, o options) (any, error) {
	if len(args) == 0 || !slices.Contains([]string{"cp", "mv", "sync", "tar", "bundle", "fetch", "rm"}, args[0]) {
		if c.shellEditor == nil || len(args) == 0 {
			return c.dispatch(args, o)
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		prev, oldFetch := c.commandContext, c.fetchContext
		c.commandContext, c.fetchContext = ctx, ctx
		defer func() { c.commandContext, c.fetchContext = prev, oldFetch }()
		v, err := c.dispatch(args, o)
		if ctx.Err() != nil && err != nil {
			return v, fault("interrupted", "操作中断")
		}
		return v, err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	prev, old, prior := c.commandContext, c.s, c.taskGroup
	// Do not store URLs, producer arguments or credentials. A resumed fetch may have a new URL.
	parts := args
	if args[0] == "fetch" && len(args) > 1 {
		parts = []string{"fetch", args[len(args)-1]}
	}
	here, _ := os.Getwd()
	c.taskGroup = digestID(append([]string{"operation", c.h.Realm, c.cwd, c.localDir, here}, parts...)...)[:32]
	c.commandContext = ctx
	guard := &operationSession{Session: old, ctx: ctx, group: c.taskGroup, token: hexID()}
	c.s = guard
	oldFetch := c.fetchContext
	c.fetchContext = ctx
	defer func() { c.fetchContext = oldFetch }()
	if c.h.Tasks {
		defer guard.maintain()()
	}
	defer func() { c.s = old; c.commandContext = prev; c.taskGroup = prior }()
	v, e := c.dispatch(args, o)
	if ctx.Err() != nil && !isCode(e, "interrupted") {
		return v, interruptedTask()
	}
	return v, e
}
func (c *Client) acquireJob(root string, ref taskRef) (taskRef, func(bool) error, error) {
	noop := func(bool) error { return nil }
	if !c.h.Tasks {
		return ref, noop, nil
	}
	if ref.Group == "" {
		ref.Group = ref.ID
	}
	base := c.s
	a, e := base.Call(Request{Op: "task-open", Path: root, Task: &ref})
	if e != nil {
		return ref, noop, e
	}
	if !validDigest(a.ID, 16) {
		return ref, noop, fail("missing task lease")
	}
	if ref.Kind == "import" {
		if len(a.Tasks) != 1 || !validDigest(a.Tasks[0].ID, 16) {
			return ref, noop, fail("missing import binding")
		}
		ref.ID = a.Tasks[0].ID
		ref.Instance = ref.ID
		ref.Group = ref.ID
	}
	ref.Lease = a.ID
	c.s = &operationSession{Session: base, ctx: c.commandContext, active: &ref}
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				_, _ = base.Call(Request{Op: "task-renew", Task: &ref})
			}
		}
	}()
	return ref, func(success bool) error {
		close(done)
		<-stopped
		c.s = base
		_, err := base.Call(Request{Op: "task-close", Task: &ref, Overwrite: success})
		return err
	}, nil
}
func (c *Client) publishDescriptor(root string, m dsManifest, body []byte) (dsObject, error) {
	if !c.h.Tasks {
		return c.dsPut(publicationKey(root, m.Revision), body)
	}
	_, e := c.s.Call(Request{Op: "task-publish", Path: root, Body: body})
	return dsObject{}, e
}
func (c *Client) discardJob(id string, all bool) error {
	_, e := c.s.Call(Request{Op: "task-discard", ID: id, Overwrite: all})
	return e
}

func baseSession(s Session) Session {
	for {
		guard, ok := s.(*operationSession)
		if !ok {
			return s
		}
		s = guard.Session
	}
}

func (s *operationSession) maintain() func() {
	done, stopped := make(chan struct{}), make(chan struct{})
	call := func(op string) {
		if s.uploads.Load() {
			_, _ = s.Session.Call(Request{Op: op, Task: &taskRef{Group: s.group, Lease: s.token}})
		}
	}
	go func() {
		defer close(stopped)
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				call("task-pulse")
			}
		}
	}()
	return func() { close(done); <-stopped; call("task-pause") }
}
