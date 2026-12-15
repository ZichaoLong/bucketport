package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/huaweicloud/huaweicloud-sdk-go-obs/obs"
)

type linkTestTransport func(*http.Request) (*http.Response, error)

func (f linkTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBrowserDownloadLink(t *testing.T) {
	b := testBackend()
	var lookedUp []string
	transport := linkTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != "HEAD" {
			t.Errorf("unexpected OBS method %s", r.Method)
		}
		lookedUp = append(lookedUp, r.URL.Path)
		code := http.StatusOK
		headers := make(http.Header)
		if strings.HasSuffix(r.URL.Path, "/missing") || strings.HasSuffix(r.URL.Path, "/"+datasetMarker) {
			code = http.StatusNotFound
		} else if strings.HasPrefix(r.URL.Path, "/grant/public/") {
			headers.Set("x-obs-version-id", "version-123")
		} else {
			headers.Set("x-obs-version-id", "null")
		}
		return &http.Response{StatusCode: code, Header: headers, Body: http.NoBody, Request: r}, nil
	})
	api, err := obs.New("test-id", "test-secret", "https://obs.cn-east-4.myhuaweicloud.com",
		obs.WithSignature(obs.SignatureObs), obs.WithSecurityToken("test-token"), obs.WithHttpClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	b.cloud.api = api
	c, err := client(b, entry{Host: "example"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ file, key, version string }{
		{"训练 结果.txt", "/grant/users/123/训练 结果.txt", ""},
		{"/public/data.bin", "/grant/public/data.bin", "version-123"},
	} {
		start := time.Now().Unix()
		result, err := c.cmd([]string{"link", tc.file}, options{})
		if err != nil {
			t.Fatal(err)
		}
		link := result.(downloadLink)
		u, err := url.Parse(link.URL)
		if err != nil {
			t.Fatal("invalid download URL")
		}
		q := u.Query()
		if u.Scheme != "https" || u.Path != tc.key || lookedUp[len(lookedUp)-1] != tc.key ||
			q.Get("Signature") == "" || q.Get("x-obs-security-token") != "test-token" ||
			q.Get("versionId") != tc.version || q.Get("response-content-disposition") != "attachment" {
			t.Fatal("download link does not match the authorized object")
		}
		if link.ExpiresIn != 1800 || q.Get("Expires") != strconv.FormatInt(link.ExpiresAt.Unix(), 10) ||
			link.ExpiresAt.Unix() < start+1800 || link.ExpiresAt.Unix() > time.Now().Unix()+1800 {
			t.Fatal("incorrect link lifetime")
		}
	}
	if _, err := c.cmd([]string{"link", "missing"}, options{}); !isCode(err, "not_found") {
		t.Fatalf("missing object: %v", err)
	}
	headCount := len(lookedUp)
	if _, err := b.Call(Request{Op: "link", Path: "/home/bob/secret"}); !isCode(err, "denied") {
		t.Fatalf("other member's object: %v", err)
	}
	for _, name := range []string{"", "/public/", "folder/"} {
		if _, err := c.cmd([]string{"link", name}, options{}); err == nil {
			t.Error("accepted directory path", name)
		}
	}
	c.h.DownloadLinks = false
	if _, err := c.cmd([]string{"link", "file"}, options{}); !isCode(err, "upgrade_required") {
		t.Errorf("old server: %v", err)
	}
	if len(lookedUp) != headCount {
		t.Fatal("unexpected object lookup")
	}
}

func TestDelegatedDownloadLinkLifetime(t *testing.T) {
	for _, tc := range []struct {
		name        string
		maxRequest  int
		maxGrant    int
		wantSeconds int
		wantCalls   []int
	}{
		{"full grant", 3600, 3600, 1800, []int{900, 3600}},
		{"IAM caps the returned grant", 3600, 900, 900, []int{900, 3600}},
		{"IAM accepts only 30 minutes", 1800, 1800, 1800, []int{900, 3600, 1800}},
		{"IAM accepts only 15 minutes", 900, 900, 900, []int{900, 3600, 1800, 900}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []int
			previous := directHTTP
			defer func() { directHTTP = previous }()
			directHTTP = &http.Client{Transport: linkTestTransport(func(r *http.Request) (*http.Response, error) {
				var body struct {
					Auth struct {
						Identity struct {
							Token struct {
								Duration int `json:"duration_seconds"`
							}
						}
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				seconds := body.Auth.Identity.Token.Duration
				calls = append(calls, seconds)
				res := &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody, Request: r}
				if seconds <= tc.maxRequest {
					limit := time.Now().UTC().Add(time.Duration(min(seconds, tc.maxGrant)) * time.Second)
					data := fmt.Sprintf(`{"credential":{"access":"test-id","secret":"test-secret","securitytoken":"test-token","expires_at":%q}}`, limit.Format(time.RFC3339))
					res.StatusCode = http.StatusCreated
					res.Body = io.NopCloser(strings.NewReader(data))
				}
				return res, nil
			})}
			b := testBackend()
			b.cloud.delegated = true
			for _, ttl := range []time.Duration{transferTicketTTL, downloadLinkTTL, transferTicketTTL} {
				raw, seconds, err := b.cloud.signedURL("GET", "file", nil, nil, ttl)
				if err != nil {
					t.Fatal(err)
				}
				u, _ := url.Parse(raw)
				expires, err := strconv.ParseInt(u.Query().Get("Expires"), 10, 64)
				if err != nil || expires > b.cloud.expires.Unix() || u.Query().Get("x-obs-security-token") != "test-token" {
					t.Fatal("signature exceeds the actual IAM grant or lost its temporary identity")
				}
				if ttl == transferTicketTTL && seconds != 240 {
					t.Errorf("transfer ticket lasts %d seconds", seconds)
				}
				if ttl == downloadLinkTTL && (seconds > tc.wantSeconds || seconds < tc.wantSeconds-5) {
					t.Errorf("download link lasts %d seconds, expected about %d", seconds, tc.wantSeconds)
				}
			}
			if !slices.Equal(calls, tc.wantCalls) {
				t.Errorf("IAM durations %v, want %v", calls, tc.wantCalls)
			}
		})
	}
}

func TestDownloadLinkRequiresTemporaryIdentity(t *testing.T) {
	for _, tc := range []struct{ status, calls int }{
		{http.StatusForbidden, 3}, {http.StatusServiceUnavailable, 1}, {http.StatusCreated, 1},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			previous := directHTTP
			defer func() { directHTTP = previous }()
			calls := 0
			directHTTP = &http.Client{Transport: linkTestTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				shortGrant := fmt.Sprintf(`{"credential":{"access":"test-id","secret":"test-secret","securitytoken":"test-token","expires_at":%q}}`, time.Now().Add(time.Minute).Format(time.RFC3339))
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(shortGrant)), Request: r}, nil
			})}
			b := testBackend()
			b.cloud.delegated = true
			raw, _, err := b.cloud.signedURL("GET", "file", nil, nil, downloadLinkTTL)
			if raw != "" || !isCode(err, "iam") || calls != tc.calls {
				t.Fatalf("unexpected signing result, calls=%d, error=%v", calls, err)
			}
		})
	}
}
