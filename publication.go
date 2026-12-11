package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"
)

const revisionFormat = 3
const maxRevision int64 = 9999999999999999

// The first slot also recognizes legacy v2 manifests. Subsequent fixed-width
// keys sort newest first in OBS, so finding the head needs one uncached LIST.
func revisionSlot(root string, n int64) string {
	if n == 0 {
		return path.Join(root, "manifest.json")
	}
	return path.Join(root, ".bucketport-archives/revisions", fmt.Sprintf("%016d.json", maxRevision-n))
}
func generationManifest(root, gen string) string {
	return path.Join(root, ".bucketport-archives", gen, "inventory.json")
}

type archiveRevision struct {
	Version     int    `json:"version"`
	Revision    int64  `json:"revision"`
	Generation  string `json:"generation,omitempty"`
	Parent      string `json:"parent,omitempty"`
	ManifestSHA string `json:"manifest_sha256,omitempty"`
	Cancelled   string `json:"cancelled,omitempty"`
}
type publishedArchive struct {
	manifest
	revision    int64
	slot        string
	identity    Info
	manifestKey string
}

func (c *Client) latestSlot(root string) (int64, string, error) {
	pg, err := c.list(path.Join(root, ".bucketport-archives/revisions"), "", 1, true)
	if err != nil {
		return 0, "", err
	}
	if len(pg.Entries) == 0 {
		if pg.Next != "" {
			return 0, "", fail("incomplete archive revision listing")
		}
		return 0, revisionSlot(root, 0), nil
	}
	key := pg.Entries[0].Key
	inverse, err := strconv.ParseInt(strings.TrimSuffix(key, ".json"), 10, 64)
	n := maxRevision - inverse
	if err != nil || n <= 0 || n > maxRevision || pg.Entries[0].Dir || path.Base(revisionSlot(root, n)) != key {
		return 0, "", fail("invalid archive revision key")
	}
	return n, revisionSlot(root, n), nil
}

func (c *Client) archiveJSON(key string, info Info, limit int64, dst any) error {
	if info.Size < 0 || info.Size > limit {
		return fail("archive metadata exceeds size limit")
	}
	var buf bytes.Buffer
	if err := c.readObject(key, info, &buf); err != nil {
		return err
	}
	if info.SHA != "" && hashString(buf.Bytes()) != info.SHA {
		return fail("archive metadata digest mismatch")
	}
	if !utf8.Valid(buf.Bytes()) {
		return fail("archive metadata contains invalid UTF-8")
	}
	return json.Unmarshal(buf.Bytes(), dst)
}
func (c *Client) readRevision(key string, n int64, info Info, legacy *manifest) (archiveRevision, error) {
	var record struct {
		archiveRevision
		Directories []string        `json:"directories"`
		Files       []archiveMember `json:"files"`
		Shards      []shard         `json:"shards"`
	}
	limit := int64(4096)
	if n == 0 {
		limit = 128 << 20
	} // the legacy root can contain the entire inventory
	if err := c.archiveJSON(key, info, limit, &record); err != nil {
		return record.archiveRevision, err
	}
	r := record.archiveRevision
	if r.Version == archiveVersion && n == 0 && validDigest(r.Generation, 16) {
		if legacy != nil {
			*legacy = manifest{Version: r.Version, Generation: r.Generation, Directories: record.Directories, Files: record.Files, Shards: record.Shards}
			return r, legacy.validate()
		}
		return r, nil
	}
	if r.Version != revisionFormat || r.Revision != n || info.Size > 4096 ||
		(r.Parent != "" && !validDigest(r.Parent, 16)) {
		return r, fail("invalid archive revision")
	}
	if r.Cancelled != "" {
		if !validDigest(r.Cancelled, 16) || r.Generation != "" || r.ManifestSHA != "" {
			return r, fail("invalid cancelled revision")
		}
	} else if !validDigest(r.Generation, 16) || !validDigest(r.ManifestSHA, 32) {
		return r, fail("invalid published revision")
	}
	return r, nil
}
func (c *Client) publication(root string) (publishedArchive, error) {
	n, slot, err := c.latestSlot(root)
	out := publishedArchive{revision: n, slot: slot}
	if err != nil {
		return out, err
	}
	for ; n >= 0; n-- {
		key := revisionSlot(root, n)
		info, err := c.stat(key)
		if isCode(err, "not_found") && n == 0 && n == out.revision {
			out.revision = -1
			return out, nil
		}
		if err != nil {
			return out, err
		}
		if n == out.revision {
			out.identity = info
		}
		r, err := c.readRevision(key, n, info, &out.manifest)
		if err != nil {
			return out, err
		}
		if r.Cancelled != "" {
			continue
		}
		out.manifestKey = key
		if r.Version == archiveVersion {
			return out, nil
		}
		out.manifestKey = generationManifest(root, r.Generation)
		info, err = c.stat(out.manifestKey)
		if err != nil {
			return out, err
		}
		if info.SHA != r.ManifestSHA {
			return out, fail("published inventory identity changed")
		}
		err = c.archiveJSON(out.manifestKey, info, 128<<20, &out.manifest)
		if err != nil {
			return out, err
		}
		if out.Generation != r.Generation {
			return out, fail("published inventory generation differs")
		}
		return out, out.validate()
	}
	return out, nil
}
func (c *Client) currentArchive(root string) (publishedArchive, error) {
	a, err := c.publication(root)
	if err == nil && a.Generation == "" {
		err = fault("not_found", "no published archive")
	}
	return a, err
}

// A successful write can lose its response. Adopt only this exact immutable
// record, including the randomly allocated generation and inventory digest.
func (c *Client) createMetadata(key string, body []byte) error {
	sha := hashString(body)
	size := int64(len(body))
	root := path.Base(key) == "manifest.json"
	_, putErr := c.send(Request{Op: "put", Path: key, Archive: root, ArchiveV3: root, MD5: md5String(body), SHA: sha}, bytes.NewReader(body), size)
	info, err := c.stat(key)
	if err != nil {
		if putErr != nil {
			return putErr
		}
		return err
	}
	if verified(info, sha, size) {
		return nil
	}
	return fault("conflict", "another writer owns this immutable record")
}

func (c *Client) removeProbe(key string, body []byte) error {
	// If a versioned bucket ignored the condition, the two identical test writes
	// can each have created a version. Delete only verified probe versions.
	for range 3 {
		i, err := c.stat(key)
		if isCode(err, "not_found") {
			return nil
		}
		if err != nil {
			return err
		}
		if !verified(i, hashString(body), int64(len(body))) {
			return fail("unexpected probe content; retained")
		}
		if _, err = c.s.Call(Request{Op: "delete", Path: key, Expected: &i}); err != nil {
			return err
		}
	}
	return fail("could not clear archive capability probe")
}
func (c *Client) requireCreateOnly(root, gen string) (result error) {
	return c.probeCreateOnly(path.Join(root, ".bucketport-archives", gen, "create-check"), gen)
}

func (c *Client) probeCreateOnly(key, gen string) (result error) {
	body := []byte(gen)
	if err := c.removeProbe(key, body); err != nil {
		return err
	}
	ctx, release, err := c.permit()
	if err != nil {
		return err
	}
	defer release()
	a, err := c.s.Call(Request{Op: "put", Path: key, MD5: md5String(body), SHA: hashString(body)})
	if err != nil {
		return err
	}
	if a.Ticket == nil || a.Ticket.Headers["x-obs-forbid-overwrite"] != "true" {
		return fail("publication requires signed create-only PUT")
	}
	defer func() {
		if e := c.removeProbe(key, body); result == nil {
			result = e
		}
	}()
	put := func() error {
		resp, e := doData(ctx, *a.Ticket, http.MethodPut, bytes.NewReader(body), int64(len(body)), nil)
		if e != nil {
			return e
		}
		defer resp.Body.Close()
		_, e = io.Copy(io.Discard, resp.Body)
		return e
	}
	if err = put(); err != nil {
		return err
	}
	// Replay the same ticket to bypass the HEAD at authorization time.
	err = put()
	if f, ok := err.(*Fault); ok && f.Code == "data_http" && (f.Message == "409" || f.Message == "412") {
		return nil
	}
	if err != nil {
		return err
	}
	return fault("unsupported", "this OBS bucket does not enforce create-only PUT")
}
