package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

type pinnedSession struct {
	*Backend
	head             Info
	url, wantVersion string
	t                *testing.T
}

func (s *pinnedSession) Call(r Request) (Answer, error) {
	switch r.Op {
	case "stat":
		if r.Expected == nil || r.Expected.Version != s.wantVersion {
			s.t.Fatalf("HEAD version: %+v", r.Expected)
		}
		return Answer{Info: &s.head}, nil
	case "get":
		if r.Expected == nil || r.Expected.ETag != s.head.ETag || r.Expected.Version != s.head.Version {
			s.t.Fatalf("GET identity: %+v", r.Expected)
		}
		return Answer{Ticket: &Ticket{URL: s.url, Headers: map[string]string{"If-Match": "\"" + s.head.ETag + "\""}}}, nil
	}
	return s.Backend.Call(r)
}

func TestConditionalChecksum(t *testing.T) {
	const tag = "0123456789abcdef0123456789abcdef"
	data := bytes.Repeat([]byte{7}, int(block)+19)
	for _, tc := range []struct {
		name, version, actual, requested string
		n                                int
		retry, change, wrongTag, ok      bool
	}{
		{name: "historical retry", version: "v1", actual: "v1", requested: "v1", n: len(data), retry: true, ok: true},
		{name: "empty", ok: true}, {name: "null version", version: "null", actual: "null", n: 31, ok: true},
		{name: "missing GET version", version: "v1", n: 31}, {name: "changed GET version", version: "v1", actual: "v2", n: 31},
		{name: "different expected version", version: "v2", requested: "v1", n: 31}, {name: "different expected ETag", wrongTag: true, n: 31},
		{name: "replacement between blocks", n: len(data), change: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			h := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempt := calls.Add(1)
				if r.Header.Get("If-Match") != "\""+tag+"\"" {
					t.Error("missing condition")
				}
				w.Header().Set("ETag", "\""+tag+"\"")
				w.Header().Set("x-obs-version-id", tc.actual)
				if tc.n == 0 {
					if r.Header.Get("Range") != "" {
						t.Error("empty ranged GET")
					}
					return
				}
				var from, to int
				fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &from, &to)
				if tc.change && from > 0 {
					w.Header().Set("ETag", "fedcba9876543210")
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, tc.n))
				w.Header().Set("Content-Length", fmt.Sprint(to-from+1))
				w.WriteHeader(206)
				if tc.retry && attempt == 1 {
					to = from + 5
				}
				w.Write(data[from : to+1])
			}))
			defer h.Close()
			old := directHTTP
			directHTTP = h.Client()
			defer func() { directHTTP = old }()
			c, err := client(&pinnedSession{testBackend(), Info{ETag: tag, Version: tc.version, Size: int64(tc.n)}, h.URL, tc.requested, t}, entry{Profile: "test"})
			if err != nil {
				t.Fatal(err)
			}
			opts, _, _ := parse(nil)
			opts.v["etag"] = tag
			if tc.wrongTag {
				opts.v["etag"] = "ffffffffffffffff"
			}
			if tc.requested != "" {
				opts.v["version-id"] = tc.requested
			}
			v, err := c.objectChecksum("/home/alice/key", opts)
			if (err == nil) != tc.ok {
				t.Fatalf("receipt %+v error %v", v, err)
			}
			if tc.ok && (v.SHA != hashString(data[:tc.n]) || v.Bytes != int64(tc.n) || v.ETag != tag || v.Version != tc.actual || v.Path != "/home/alice/key") {
				t.Fatalf("bad receipt %+v", v)
			}
			if tc.retry && calls.Load() != 3 || tc.n == 0 && calls.Load() != 1 || tc.wrongTag && calls.Load() != 0 {
				t.Fatal("GET count", calls.Load())
			}
		})
	}
}
