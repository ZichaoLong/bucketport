package main

import (
	"path"
	"strings"
	"time"
)

// Share names are virtual roots. Their physical prefixes never alias homes
// or public data. A group is resolved on the station, never on a laptop.
type Share struct {
	Group  string `json:"group"`
	Access string `json:"access"`
}
type shareGrant struct {
	GID   uint32 `json:"gid"`
	Write bool   `json:"write,omitempty"`
}

func spaceName(p string) string {
	name, _, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/")
	return "/" + name
}
func (h Hello) space(p string) bool {
	if p == "/" || p == "/home" || p == h.Home || h.Site && p == "/public" {
		return true
	}
	if h.Manager && path.Dir(p) == "/home" {
		return true
	}
	_, ok := h.Shares[p]
	return ok
}
func (h Hello) shared(p string) (shareGrant, bool) {
	g, ok := h.Shares[spaceName(p)]
	return g, ok
}
func (b *Backend) grants() map[string]shareGrant {
	if b.groupAccess == nil {
		return nil
	}
	return b.groupAccess()
}
func (b *Backend) manager() bool { return b.rootHome != nil && !b.mountReadOnly }

// Refresh before serving a cached listing or a mount read. The station also
// checks permissions on every operation, without trusting this snapshot.
func (c *Client) refreshRights() error {
	if !c.h.Site || !c.h.GroupSite || time.Since(c.grantsUpdated) < 2*time.Second {
		return nil
	}
	a, err := c.s.Call(Request{Op: "hello"})
	if err != nil {
		return err
	}
	if a.Hello == nil || a.Hello.Realm != c.h.Realm || a.Hello.Home != c.h.Home {
		return fault("denied", "站点身份已变化")
	}
	clear(c.pages)
	c.h = *a.Hello
	c.grantsUpdated = time.Now()
	return nil
}
