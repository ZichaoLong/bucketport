package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"syscall"
	"time"
)

func peerOwner(c *net.UnixConn) (owner, error) {
	raw, e := c.SyscallConn()
	if e != nil {
		return owner{}, e
	}
	var cred *syscall.Ucred
	var inner error
	e = raw.Control(func(fd uintptr) {
		cred, inner = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	})
	if e != nil {
		return owner{}, e
	}
	if inner != nil {
		return owner{}, inner
	}
	return owner{cred.Uid, cred.Pid}, nil
}
func startAdmission(socket string, limits Limits, control *fairPool) (net.Listener, error) {
	if st, e := os.Lstat(socket); e == nil {
		if st.Mode()&os.ModeSocket == 0 {
			return nil, fail("invalid scheduler socket path")
		}
		if e = os.Remove(socket); e != nil {
			return nil, e
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return nil, e
	}
	l, e := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if e != nil {
		return nil, e
	}
	if e = os.Chmod(socket, 0666); e != nil {
		l.Close()
		return nil, e
	}
	data := newPool(limits.Jobs, limits.PerUID, limits.Total)
	go func() {
		for {
			conn, e := l.AcceptUnix()
			if e != nil {
				return
			}
			go servePermit(conn, limits, data, control)
		}
	}()
	return l, nil
}
func servePermit(c *net.UnixConn, l Limits, p, control *fairPool) {
	defer c.Close()
	id, e := peerOwner(c)
	if e != nil {
		return
	}
	var op [1]byte
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, e = io.ReadFull(c, op[:]); e != nil {
		return
	}
	if op[0] == '@' {
		if id.uid != 0 {
			return
		}
		var data [8]byte
		if _, e = io.ReadFull(c, data[:]); e != nil {
			return
		}
		id = owner{binary.BigEndian.Uint32(data[:4]), int32(binary.BigEndian.Uint32(data[4:]))}
		op[0] = '+'
	}
	c.SetReadDeadline(time.Time{})
	switch op[0] {
	case '?':
		p.mu.Lock()
		s := limitStatus{Limits: l, Active: p.active, Waiting: len(p.waiting), User: p.users[id.uid]}
		p.mu.Unlock()
		control.mu.Lock()
		s.Control = control.active
		control.mu.Unlock()
		_ = json.NewEncoder(c).Encode(s)
	case '+':
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() { var b [1]byte; _, _ = c.Read(b[:]); cancel() }()
		release, e := p.acquire(ctx, id)
		if e != nil {
			return
		}
		defer release()
		if _, e = c.Write([]byte{'+'}); e == nil {
			<-ctx.Done()
		}
	}
}
