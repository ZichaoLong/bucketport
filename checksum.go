package main

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

type checksumReceipt struct {
	mtime   string
	listed  bool   // LIST has no version ID. Caller validates the GET version against HEAD.
	Path    string `json:"path"`
	Bytes   int64  `json:"bytes"`
	SHA     string `json:"sha256"`
	ETag    string `json:"etag"`
	Version string `json:"version,omitempty"`
}

func objectVersion(s string) string {
	if s == "null" {
		return ""
	}
	return s
}

func (c *Client) objectChecksum(p string, o options) (checksumReceipt, error) {
	out := checksumReceipt{Path: p}
	tag, hasTag := o.v["etag"]
	version, hasVersion := o.v["version-id"]
	tag = strings.Trim(tag, "\"")
	if hasTag && !etagRE.MatchString(tag) {
		return out, fail("invalid expected ETag")
	}
	if hasVersion && (objectVersion(version) == "" || !validID(version) || badChars(version)) {
		return out, fail("specify an immutable version ID")
	}
	a, err := c.s.Call(Request{Op: "stat", Path: p, Expected: &Info{Version: version}})
	if err != nil {
		return out, err
	}
	if a.Info == nil || a.Info.Size < 0 || !etagRE.MatchString(a.Info.ETag) {
		return out, fail("missing object identity")
	}
	i := *a.Info
	if hasTag && i.ETag != tag || hasVersion && i.Version != version {
		return out, fault("conflict", "expected object identity differs")
	}
	c.progress.transfer("计算 SHA-256", false)
	c.progress.discover(i.Size)
	c.progress.scannedAll()
	c.activity = c.progress.start(p, i.Size)
	h := sha256.New()
	if i.Size == 0 {
		err = c.readIdentifiedRange(p, i, 0, -1, h, &out)
	} else {
		err = c.readIntervalIdentity(p, i, 0, i.Size, h, &out)
	}
	if err == nil {
		out.Bytes = i.Size
		out.SHA = hex.EncodeToString(h.Sum(nil))
		if i.SHA != "" && i.SHA != out.SHA {
			err = fail("checksum does not match object SHA-256 metadata")
		}
	}
	c.activity.end(err == nil, false)
	return out, err
}
