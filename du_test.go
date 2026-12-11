package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/huaweicloud/huaweicloud-sdk-go-obs/obs"
)

type duObject struct {
	Key  string
	Size int64
}
type duListing struct {
	XMLName      xml.Name `xml:"ListBucketResult"`
	EncodingType string
	IsTruncated  bool
	NextMarker   string `xml:",omitempty"`
	Contents     []duObject
}

// Exercise the OBS SDK and record every cloud request. The fixture accepts
// only bucket LIST, so HEAD or downloading an object fails the test.
func duBackend(t *testing.T, objects []duObject) (*Backend, *[]string) {
	t.Helper()
	sort.Slice(objects, func(i, j int) bool { return objects[i].Key < objects[j].Key })
	var prefixes []string
	transport := linkTestTransport(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		prefix, marker := q.Get("prefix"), q.Get("marker")
		if r.Method != "GET" || strings.Trim(r.URL.Path, "/") != "" || q.Get("delimiter") != "" || q.Get("max-keys") != "1000" || q.Get("encoding-type") != "url" || prefix == "" {
			return nil, fmt.Errorf("unexpected OBS request: %s %s", r.Method, r.URL.RequestURI())
		}
		prefixes = append(prefixes, prefix)
		page := duListing{EncodingType: "url"}
		for _, obj := range objects {
			if !strings.HasPrefix(obj.Key, prefix) || obj.Key <= marker {
				continue
			}
			if len(page.Contents) == 1000 {
				page.IsTruncated = true
				page.NextMarker = page.Contents[999].Key
				break
			}
			obj.Key = url.QueryEscape(obj.Key)
			page.Contents = append(page.Contents, obj)
		}
		body, err := xml.Marshal(page)
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)), Request: r}, nil
	})
	api, err := obs.New("test-id", "test-secret", "https://obs.cn-east-4.myhuaweicloud.com", obs.WithSignature(obs.SignatureObs), obs.WithMaxRetryCount(0), obs.WithHttpClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(api.Close)
	b := testBackend()
	b.cloud.api = api
	return b, &prefixes
}

func TestDirectoryUsage(t *testing.T) {
	const key = "grant/users/123/input/"
	const p = "/home/alice/input"
	objects := []duObject{{key, 3}, {key + "direct", 11}, {key + "zero", 0}, {key + "train/", 0}, {key + "z/file", 7}, {key + "a/file", 7}, {key + "空/", 0},
		{"grant/users/123/input2/file", 70}, {"grant/public/data/x", 19}, {"grant/users/bob/private", 1 << 20}}
	for i := range 1002 {
		objects = append(objects, duObject{fmt.Sprintf("%strain/nested/secret-leaf-%05d", key, i), 2})
	}
	b, seen := duBackend(t, objects)
	left, right := net.Pipe()
	go serveLoop(right, b)
	wire := newWire(left, left, left.Close)
	defer wire.Close()
	c, err := client(wire, entry{Host: "test-site"})
	if err != nil {
		t.Fatal(err)
	}
	c.cwd = p
	run := func(args ...string) duReport {
		t.Helper()
		o, a, err := parse(append([]string{"du", "--json"}, args...))
		if err != nil {
			t.Fatal(err)
		}
		v, err := c.cmd(a, o)
		if err != nil {
			t.Fatal(err)
		}
		return v.(duReport)
	}
	summary := run()
	if summary.Path != p || summary.duCount != (duCount{2032, 1009}) || len(summary.Directories) != 0 {
		t.Fatal(summary)
	}
	if !slices.Equal(*seen, []string{key, key}) {
		t.Fatal("expected exactly two LISTs", *seen)
	}
	report := run("--max-depth", "1", ".")
	want := []duRow{{p + "/train", duCount{2004, 1003}}, {p + "/a", duCount{7, 1}}, {p + "/z", duCount{7, 1}}, {p + "/空", duCount{0, 1}}}
	if report.duRow != summary.duRow || !slices.Equal(report.Directories, want) {
		t.Fatalf("incorrect groups: %+v", report)
	}
	if len(*seen) != 4 {
		t.Fatal("grouping rescanned directories", *seen)
	}
	if r := run("空"); r.Bytes != 0 || r.Objects != 1 {
		t.Fatal("empty marker", r)
	}
	if r := run("/home", "--max-depth", "1"); r.duCount != (duCount{2102, 1010}) || !slices.Equal(r.Directories, []duRow{{"/home/alice", r.duCount}}) {
		t.Fatal(r)
	}
	if r := run("/", "--max-depth", "1"); r.duCount != (duCount{2121, 1011}) || !slices.Equal(r.Directories, []duRow{{"/home", duCount{2102, 1010}}, {"/public", duCount{19, 1}}}) {
		t.Fatal(r)
	}
	if r := run("/public/data"); r.duCount != (duCount{19, 1}) {
		t.Fatal(r)
	}
	var out bytes.Buffer
	if err = report.print(&out); err != nil || !strings.Contains(out.String(), "合计  1.98 KiB  1009 个对象  "+p) {
		t.Fatal(out.String(), err)
	}
	blob, err := json.Marshal(report)
	if err != nil || !strings.Contains(string(blob), `"bytes":2032,"objects":1009`) {
		t.Fatal(string(blob), err)
	}
	if _, err = c.cmd([]string{"du", p + "/missing"}, options{}); !isCode(err, "not_found") {
		t.Fatal(err)
	}
	before := len(*seen)
	for _, path := range []string{"/home/bob", "/other"} {
		if _, err = c.cmd([]string{"du", path}, options{}); !isCode(err, "denied") {
			t.Fatal(path, err)
		}
	}
	if len(*seen) != before {
		t.Fatal("out-of-scope requests reached OBS")
	}
	if _, err = c.cmd([]string{"du"}, options{v: map[string]string{"max-depth": "2"}}); err == nil {
		t.Fatal("invalid depth")
	}
	c.h.DirectoryUsage = false
	if _, err = c.cmd([]string{"du"}, options{}); !isCode(err, "upgrade_required") {
		t.Fatal(err)
	}
}

func TestDirectoryUsageSummaryTraffic(t *testing.T) {
	var objects []duObject
	for n := range 1001 {
		objects = append(objects, duObject{fmt.Sprintf("grant/public/folder/group/individual-file-%04d", n), 1})
	}
	b, seen := duBackend(t, objects)
	for _, depth := range []int{0, 1} {
		req := Request{Op: "du", Path: "/public/folder", MaxDepth: depth}
		a, err := b.Call(req)
		if err != nil || a.Usage.Next == "" || a.Usage.Objects != 1000 {
			t.Fatal(a, err)
		}
		cursor := a.Usage.Next
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil {
			t.Fatal(err)
		}
		wire, _ := json.Marshal(a)
		if len(wire) > 350 || bytes.Contains(wire, []byte("individual-file")) || bytes.Contains(raw, []byte("individual-file")) || bytes.Contains(raw, []byte("grant/public")) {
			t.Fatal("control reply contained source inventory")
		}
		if depth == 0 && len(a.Usage.Groups) > 0 {
			t.Fatal("unexpected grouping")
		}
		before := len(*seen)
		other := *b
		other.name, other.homePrefix = "bob", "grant/users/bob/"
		foreign := req
		foreign.Marker = cursor
		if _, err := other.Call(foreign); err == nil {
			t.Fatal("accepted another member's cursor for the same public prefix")
		}
		for _, bad := range []Request{
			{Op: "du", Path: "/public", Marker: cursor, MaxDepth: depth},
			{Op: "du", Path: req.Path, Marker: cursor, MaxDepth: 1 - depth},
			{Op: "du", Path: req.Path, Marker: cursor[:len(cursor)/2], MaxDepth: depth},
		} {
			if _, err := b.Call(bad); err == nil {
				t.Fatal("accepted wrong cursor")
			}
		}
		if len(*seen) != before {
			t.Fatal("bad cursor used for a LIST")
		}
		req.Marker = cursor
		a, err = b.Call(req)
		if err != nil || a.Usage.Next != "" || a.Usage.duCount != (duCount{1, 1}) {
			t.Fatal(a, err)
		}
	}
}

func TestDirectoryUsageEmptyPersonalAndViews(t *testing.T) {
	b, seen := duBackend(t, nil)
	b.site = false
	c, err := client(b, entry{Profile: "lab"})
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.cmd([]string{"du", "/"}, options{})
	if err != nil || v.(duReport).duCount != (duCount{}) || !slices.Equal(*seen, []string{b.homePrefix}) {
		t.Fatal(v, err, *seen)
	}
	if _, err = c.cmd([]string{"du", "/public"}, options{}); !isCode(err, "denied") {
		t.Fatal(err)
	}
	c.filesView = &manifest{}
	for _, cmd := range [][]string{{"du"}, {"pack", "src", "dst.tar"}, {"link", "file"}} {
		if _, err = c.cmd(cmd, options{}); err == nil || !strings.Contains(err.Error(), "view shards") {
			t.Fatal(cmd, err)
		}
	}
	if len(*seen) != 1 {
		t.Fatal("logical view reached OBS")
	}
	n := duCount{Bytes: math.MaxInt64}
	if err := n.add(duCount{Bytes: 1}); err == nil {
		t.Fatal("overflow accepted")
	}
}

// Stop after the first page even when another page is available. Interrupted
// and failed scans must not publish the first page as a successful total.
type duStopSession struct {
	Session
	after func()
	calls int
}

func (s *duStopSession) Call(r Request) (Answer, error) {
	s.calls++
	if s.calls == 1 {
		s.after()
		return Answer{Usage: &duPage{duCount: duCount{1, 1}, Next: "next"}}, nil
	}
	return Answer{}, fault("obs", "list failed")
}
func TestDirectoryUsageIncomplete(t *testing.T) {
	for _, interrupt := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		s := &duStopSession{after: func() {
			if interrupt {
				cancel()
			}
		}}
		var scanned atomic.Int64
		v, err := scanUsage(ctx, s, Hello{Home: "/home/me"}, "/home/me", 0, &scanned)
		cancel()
		if err == nil || v.Objects != 0 || scanned.Load() != 1 || interrupt && s.calls != 1 || !interrupt && s.calls != 2 {
			t.Fatal(interrupt, v, err, s.calls)
		}
	}
}
