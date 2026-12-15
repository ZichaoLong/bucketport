package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"path"
	"unicode/utf8"
)

const maxRevision int64 = 9999999999999999

func (c *Client) recordJSON(key string, info Info, limit int64, dst any) error {
	if info.Size < 0 || info.Size > limit {
		return fail("task metadata exceeds size limit")
	}
	var buf bytes.Buffer
	if err := c.readObject(key, info, &buf); err != nil {
		return err
	}
	if info.SHA != "" && hashString(buf.Bytes()) != info.SHA {
		return fail("task metadata digest mismatch")
	}
	if !utf8.Valid(buf.Bytes()) {
		return fail("task metadata contains invalid UTF-8")
	}
	return json.Unmarshal(buf.Bytes(), dst)
}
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
	return fail("could not clear publication capability probe")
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
