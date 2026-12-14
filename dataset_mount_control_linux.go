package main

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"time"
)

// Only the privileged FUSE front end can report the kernel caller. The regular
// station socket continues to derive the UID from its own SO_PEERCRED.
func startMountReader(socket string, m siteMembers, cloud *Cloud, pool *fairPool) (net.Listener, error) {
	if st, e := os.Lstat(socket); e == nil {
		if st.Mode()&os.ModeSocket == 0 {
			return nil, fail("invalid mount reader socket")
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
	if e = os.Chmod(socket, 0600); e != nil {
		l.Close()
		return nil, e
	}
	go func() {
		for {
			conn, e := l.AcceptUnix()
			if e != nil {
				return
			}
			go func() {
				defer conn.Close()
				peer, e := peerOwner(conn)
				if e != nil || peer.uid != 0 {
					return
				}
				conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				var raw [4]byte
				if _, e = io.ReadFull(conn, raw[:]); e != nil {
					return
				}
				conn.SetReadDeadline(time.Time{})
				id := owner{uid: binary.BigEndian.Uint32(raw[:])}
				b, e := m.member(cloud, id.uid)
				if e != nil {
					json.NewEncoder(conn).Encode(Answer{Error: asFault(e)})
					return
				}
				b.mountReadOnly = true
				serveControl(conn, b, pool, id)
			}()
		}
	}()
	return l, nil
}
