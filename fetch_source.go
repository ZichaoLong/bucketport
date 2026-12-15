package main

import (
	"context"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Source requests never use the OBS ticket transport or the station session.
// Don't surface net/url, redirect, TLS or HTTP errors: they can contain bearer URLs.
var sourceTransport http.RoundTripper = &http.Transport{
	Proxy:                  http.ProxyFromEnvironment,
	DialContext:            (&net.Dialer{Timeout: 20 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	TLSHandshakeTimeout:    15 * time.Second,
	ResponseHeaderTimeout:  45 * time.Second,
	IdleConnTimeout:        60 * time.Second,
	DisableCompression:     true,
	ForceAttemptHTTP2:      true,
	MaxResponseHeaderBytes: 1 << 20,
}

func safeFetchURL(u *url.URL) bool {
	return u != nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Opaque == ""
}

func sourceRequest(ctx context.Context, raw string) (*http.Request, error) {
	r, err := http.NewRequestWithContext(ctx, "GET", raw, nil)
	if err != nil || !safeFetchURL(r.URL) || len(raw) > 65536 {
		return nil, fail("请提供不含用户名或密码的 HTTPS 文件直链")
	}
	r.URL.Fragment, r.URL.RawFragment = "", ""
	r.Header.Set("Accept-Encoding", "identity")
	return r, nil
}

type sourceResponse struct {
	body          io.ReadCloser
	size, offset  int64
	identity, tag string // digests of the final URL and the strong entity tag
	ranged        bool
}

var sourceRange = regexp.MustCompile(`^bytes ([0-9]+)-([0-9]+)/([0-9]+)$`)

func parseSourceRange(r *http.Response, offset int64, probe bool) (int64, error) {
	m := sourceRange.FindStringSubmatch(r.Header.Get("Content-Range"))
	if len(m) == 4 {
		first, e1 := strconv.ParseInt(m[1], 10, 64)
		last, e2 := strconv.ParseInt(m[2], 10, 64)
		total, e3 := strconv.ParseInt(m[3], 10, 64)
		if e1 == nil && e2 == nil && e3 == nil && first == offset && first <= last && last < total &&
			(probe && last == 0 || !probe && last == total-1) && (r.ContentLength < 0 || r.ContentLength == last-first+1) {
			return total, nil
		}
	}
	return 0, fault("source_range", "下载源返回的 Content-Range 或长度不符合请求，已停止")
}

func strongTag(h http.Header) string {
	v := h.Get("ETag")
	if len(h.Values("ETag")) != 1 || len(v) < 2 || v[0] != '"' || v[len(v)-1] != '"' {
		return ""
	}
	for _, b := range []byte(v[1 : len(v)-1]) {
		if b < 0x21 || b == '"' || b == 0x7f {
			return ""
		}
	}
	return hashString([]byte(v))
}

// A range is a bandwidth optimisation only. If its identity cannot be proved,
// request the whole file and compare the acknowledged prefix before appending.
func openSourceHTTP(ctx context.Context, raw string, cp *fetchState, probe bool) (*sourceResponse, error) {
	request, err := sourceRequest(ctx, raw)
	if err != nil {
		return nil, err
	}
	offset := int64(0)
	if probe {
		request.Header.Set("Range", "bytes=0-0")
	} else if cp.Offset > 0 && (cp.Expected != "" || cp.Tag != "") {
		offset = cp.Offset
		request.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	cl := http.Client{Transport: sourceTransport, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		req.Header.Del("Referer")
		if len(via) > 8 || !safeFetchURL(req.URL) {
			return http.ErrUseLastResponse
		}
		return nil
	}}
	for {
		r, e := cl.Do(request)
		if e != nil {
			return nil, fault("source_retry", "下载源连接失败，检查网络、HTTPS 证书和链接有效期")
		}
		if r.StatusCode == 416 && r.Header.Get("Content-Range") == "bytes */0" && probe {
			return &sourceResponse{body: r.Body, size: 0}, nil
		}
		if r.StatusCode != 200 && r.StatusCode != 206 {
			r.Body.Close()
			switch r.StatusCode {
			case 408, 429, 500, 502, 503, 504:
				return nil, fault("source_retry", fmt.Sprintf("下载源暂时不可用 (HTTP %d)", r.StatusCode))
			case 401, 403:
				return nil, fault("source_auth", "下载源拒绝访问，请用有效的新直链重试")
			case 412, 416:
				if probe || offset != 0 {
					// Some CDNs reject every range request, including an empty tail.
					offset = 0
					probe = false
					request.Header.Del("Range")
					continue
				}
			}
			return nil, fault("source_http", fmt.Sprintf("需要 HTTPS 文件直链，下载源返回 HTTP %d", r.StatusCode))
		}
		src := &sourceResponse{body: r.Body, size: r.ContentLength, tag: strongTag(r.Header), identity: hashString([]byte(r.Request.URL.String()))}
		typ, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		switch {
		case r.Uncompressed || r.Header.Get("Content-Encoding") != "" && !strings.EqualFold(r.Header.Get("Content-Encoding"), "identity"):
			err = fail("下载源未返回原始文件字节，请使用支持 identity 编码的链接")
		case typ == "text/html" || typ == "application/xhtml+xml":
			err = fail("下载源返回网页，请使用文件直链")
		case r.StatusCode == 206:
			if request.Header.Get("Range") == "" {
				err = fail("下载源意外返回部分内容")
				break
			}
			src.ranged = true
			src.offset = offset
			src.size, err = parseSourceRange(r, offset, probe)
		case r.Header.Get("Content-Range") != "":
			err = fail("下载源返回了不一致的范围信息")
		}
		if err != nil {
			r.Body.Close()
			return nil, err
		}
		if cp.ID != "" && cp.Size >= 0 && src.size >= 0 && src.size != cp.Size {
			r.Body.Close()
			return nil, fault("source_changed", "下载源长度已变化，保留原断点")
		}
		if cp.Offset > 0 && src.identity == cp.Identity && cp.Tag != "" && src.tag != "" && src.tag != cp.Tag {
			r.Body.Close()
			return nil, fault("source_changed", "下载源的强 ETag 已变化，保留原断点")
		}
		if src.offset > 0 && cp.Expected == "" && (src.identity != cp.Identity || src.tag == "") {
			r.Body.Close()
			offset = 0
			request.Header.Del("Range")
			continue
		}
		return src, nil
	}
}

// Only count time spent waiting for input; OBS backpressure can legitimately
// leave an otherwise healthy HTTP body unread for a long time.
type fetchReader struct {
	r      io.Reader
	cancel context.CancelFunc
	meter  *fetchMeter
	idle   time.Duration
}

func (r fetchReader) Read(b []byte) (int, error) {
	timer := time.AfterFunc(r.idle, r.cancel)
	n, e := r.r.Read(b)
	if !timer.Stop() {
		e = io.ErrUnexpectedEOF
	}
	r.meter.download.Add(int64(n))
	return n, e
}
