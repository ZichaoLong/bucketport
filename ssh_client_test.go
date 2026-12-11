package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

type bridgeStream struct{ ssh.Channel }

func (bridgeStream) Close() error { return nil } // Send SSH exit status after the control stream ends.

// Exercise the installed native OpenSSH executable and a disposable loopback site.
// The fixture only exposes the synthetic home listing and needs no cloud credentials.
func TestNativeOpenSSH(t *testing.T) {
	dir := t.TempDir()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	hosts := filepath.Join(dir, "known_hosts")
	if err = os.WriteFile(hosts, fmt.Appendf(nil, "[127.0.0.1]:%d %s", port, ssh.MarshalAuthorizedKey(signer.PublicKey())), 0600); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "ssh_config")
	body := fmt.Sprintf("Host test-site\n HostName 127.0.0.1\n Port %d\n User site-user\n BatchMode yes\n IdentitiesOnly yes\n IdentityAgent none\n StrictHostKeyChecking yes\n UserKnownHostsFile \"%s\"\n", port, filepath.ToSlash(hosts))
	if err = os.WriteFile(config, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- serveTestSSH(listener, cfg) }()
	cmd, err := sshCommand("test-site")
	if err != nil {
		t.Fatal(err)
	}
	cmd.Args = slices.Insert(cmd.Args, 1, "-F", config)
	wire, err := sshWire(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := wire.Close(); err != nil {
			t.Error(err)
		}
	}()
	c, err := client(wire, entry{Host: "test-site"})
	if err != nil {
		t.Fatal(err)
	}
	pg, err := c.list("/home", "", 500, false)
	if err != nil || c.cwd != "/home/alice" || len(pg.Entries) != 1 || pg.Entries[0].Key != "alice" {
		t.Fatal(pg, err)
	}
	if _, err = c.list("/home/other", "", 500, false); !isCode(err, "denied") {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("ssh bridge did not exit")
		}
	})
}
func serveTestSSH(listener net.Listener, cfg *ssh.ServerConfig) error {
	conn, err := listener.Accept()
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	server, channels, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return err
	}
	defer server.Close()
	go ssh.DiscardRequests(reqs)
	ch, ok := <-channels
	if !ok || ch.ChannelType() != "session" {
		return errors.New("expected session channel")
	}
	stream, requests, err := ch.Accept()
	if err != nil {
		return err
	}
	defer stream.Close()
	for r := range requests {
		var command struct{ Command string }
		if r.Type != "exec" {
			r.Reply(false, nil)
			continue
		}
		if err := ssh.Unmarshal(r.Payload, &command); err != nil || command.Command != "/usr/local/bin/bucketport bridge" {
			r.Reply(false, nil)
			return errors.New("unexpected bridge command")
		}
		r.Reply(true, nil)
		serveLoop(bridgeStream{stream}, testBackend())
		if err = stream.CloseWrite(); err != nil {
			return err
		}
		if _, err = stream.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0})); err != nil {
			return err
		}
		if err = stream.Close(); err != nil {
			return err
		}
		// OpenSSH sends a disconnect after receiving the channel's exit and close.
		// Leave the TCP connection open until the native client has read both.
		err = server.Wait()
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return err
		}
		return nil
	}
	return io.ErrUnexpectedEOF
}

func TestMultiplexedResponses(t *testing.T) {
	left, right := net.Pipe()
	go serveControl(right, testBackend(), newPool(2, 2, 3), owner{23, 7})
	w := newWire(left, left, left.Close)
	defer w.Close()
	errs := make(chan error, 96)
	for i := range cap(errs) {
		go func() {
			var err error
			if i%2 == 0 {
				var a Answer
				a, err = w.Call(Request{Op: "hello"})
				if err == nil && (a.Hello == nil || a.Hello.Home != "/home/alice") {
					err = errors.New("mismatched hello")
				}
			} else {
				var a Answer
				a, err = w.Call(Request{Op: "ls", Path: "/home"})
				if err == nil && (a.Page == nil || len(a.Page.Entries) != 1) {
					err = errors.New("mismatched listing")
				}
			}
			errs <- err
		}()
	}
	for range cap(errs) {
		select {
		case err := <-errs:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("unanswered control request")
		}
	}
}
