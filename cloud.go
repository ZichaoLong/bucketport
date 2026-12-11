package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/huaweicloud/huaweicloud-sdk-go-obs/obs"
)

type Cloud struct {
	profile   Profile
	keys      Credentials
	api       *obs.ObsClient
	delegated bool
	mu        sync.Mutex
	temporary *obs.ObsClient
	expires   time.Time
}

func obsAPI(p Profile, k Credentials, token string) (*obs.ObsClient, error) {
	return obs.New(k.AK, k.SK, "https://obs."+p.Region+".myhuaweicloud.com", obs.WithSignature(obs.SignatureObs), obs.WithSecurityToken(token), obs.WithSslVerify(true), obs.WithRegion(p.Region), obs.WithProxyFromEnv(false), obs.WithMaxRedirectCount(0), obs.WithMaxRetryCount(0), obs.WithConnectTimeout(12), obs.WithHeaderTimeout(90), obs.WithSocketTimeout(120))
}
func openCloud(p Profile, k Credentials, delegated bool) (*Cloud, error) {
	if e := p.validate(); e != nil {
		return nil, e
	}
	api, e := obsAPI(p, k, "")
	if e != nil {
		return nil, e
	}
	return &Cloud{profile: p, keys: k, api: api, delegated: delegated}, nil
}

type Fault struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (f *Fault) Error() string     { return f.Code + ": " + f.Message }
func fault(code, msg string) error { return &Fault{code, msg} }
func cloudErr(err error) error {
	if err == nil {
		return nil
	}
	var e obs.ObsError
	if errors.As(err, &e) {
		if e.StatusCode == 404 {
			return fault("not_found", "object or upload does not exist")
		}
		if e.StatusCode == 403 {
			return fault("obs", fmt.Sprintf("OBS 拒绝访问，请核对云身份在所选桶和前缀的权限（HTTP 403 %s，request %s）。", e.Code, e.RequestId))
		}
		return fault("obs", fmt.Sprintf("HTTP %d %s (request %s)", e.StatusCode, e.Code, e.RequestId))
	}
	return fault("obs_transport", "OBS request failed; check the regional endpoint and network")
}
func isCode(e error, code string) bool { var f *Fault; return errors.As(e, &f) && f.Code == code }

var directHTTP = &http.Client{Timeout: 15 * time.Minute, Transport: &http.Transport{ResponseHeaderTimeout: 100 * time.Second, IdleConnTimeout: 60 * time.Second, DisableCompression: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func hashString(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func (c *Cloud) signer() (*obs.ObsClient, error) {
	if !c.delegated {
		return c.api, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.temporary != nil && time.Until(c.expires) > 5*time.Minute {
		return c.temporary, nil
	}
	const host = "iam.myhuaweicloud.com"
	const route = "/v3.0/OS-CREDENTIAL/securitytokens"
	body := []byte(`{"auth":{"identity":{"methods":["token"],"token":{"duration_seconds":900}}}}`)
	stamp := time.Now().UTC().Format("20060102T150405Z")
	headers := "content-type:application/json\nhost:" + host + "\nx-sdk-date:" + stamp + "\n"
	named := "content-type;host;x-sdk-date"
	canonical := strings.Join([]string{"POST", route + "/", "", headers, named, hashString(body)}, "\n")
	mac := hmac.New(sha256.New, []byte(c.keys.SK))
	fmt.Fprint(mac, "SDK-HMAC-SHA256\n"+stamp+"\n"+hashString([]byte(canonical)))
	req, _ := http.NewRequest("POST", "https://"+host+route, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Sdk-Date", stamp)
	req.Header.Set("Authorization", "SDK-HMAC-SHA256 Access="+c.keys.AK+", SignedHeaders="+named+", Signature="+hex.EncodeToString(mac.Sum(nil)))
	res, e := directHTTP.Do(req)
	if e != nil {
		return nil, fault("iam_transport", "cannot reach Huawei IAM")
	}
	defer res.Body.Close()
	if res.StatusCode != 201 {
		return nil, fault("iam", fmt.Sprintf("temporary signing identity: HTTP %d", res.StatusCode))
	}
	var result struct {
		Credential struct {
			Access, Secret, Securitytoken string
			ExpiresAt                     time.Time `json:"expires_at"`
		}
	}
	if e = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&result); e != nil {
		return nil, fault("iam", "invalid credential response")
	}
	t := result.Credential
	if t.Access == "" || t.Access == c.keys.AK || t.Secret == "" || t.Securitytoken == "" || time.Until(t.ExpiresAt) < 5*time.Minute {
		return nil, fault("iam", "invalid temporary signing identity")
	}
	api, e := obsAPI(c.profile, Credentials{t.Access, t.Secret}, t.Securitytoken)
	if e != nil {
		return nil, e
	}
	c.temporary = api
	c.expires = t.ExpiresAt
	return api, nil
}

type Ticket struct {
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
}

func (c *Cloud) ticket(method, key string, headers, query map[string]string) (Ticket, error) {
	api, e := c.signer()
	if e != nil {
		return Ticket{}, e
	}
	r, e := api.CreateSignedUrl(&obs.CreateSignedUrlInput{Bucket: c.profile.Bucket, Key: key, Method: obs.HttpMethodType(method), Expires: 240, Headers: headers, QueryParams: query})
	if e != nil {
		return Ticket{}, cloudErr(e)
	}
	return Ticket{r.SignedUrl, headers}, nil
}

type Info struct {
	Archive  bool   `json:"archive,omitempty"`
	Key      string `json:"name,omitempty"`
	Dir      bool   `json:"directory,omitempty"`
	Size     int64  `json:"size"`
	ETag     string `json:"etag,omitempty"`
	Version  string `json:"version,omitempty"`
	SHA      string `json:"sha256,omitempty"`
	Modified string `json:"modified,omitempty"`
}

func (a Info) same(b Info) bool {
	return a.Size == b.Size && a.ETag == b.ETag && a.Version == b.Version && a.Modified == b.Modified
}
func (c *Cloud) head(key string) (Info, error) {
	return c.headVersion(key, "")
}
func (c *Cloud) headVersion(key, version string) (Info, error) {
	o, e := c.api.GetObjectMetadata(&obs.GetObjectMetadataInput{Bucket: c.profile.Bucket, Key: key, VersionId: version})
	if e != nil {
		return Info{}, cloudErr(e)
	}
	format := o.Metadata["bucketport-format"]
	return Info{Archive: format == "indexed-tar-v2" || format == "archive-revisions-v3", Size: o.ContentLength, ETag: strings.Trim(o.ETag, "\""), Version: o.VersionId, SHA: o.Metadata["sha256"], Modified: o.LastModified.UTC().Format(time.RFC3339)}, nil
}

type Page struct {
	MarkerObject bool   `json:"marker_object,omitempty"`
	Entries      []Info `json:"entries"`
	Next         string `json:"next,omitempty"`
}

func (c *Cloud) list(prefix, marker string, limit int) (Page, error) {
	if marker != "" && !strings.HasPrefix(marker, prefix) {
		return Page{}, fail("invalid page marker")
	}
	if limit < 1 || limit > 1000 {
		limit = 500
	}
	o, e := c.api.ListObjects(&obs.ListObjectsInput{Bucket: c.profile.Bucket, Marker: marker, ListObjsInput: obs.ListObjsInput{Prefix: prefix, Delimiter: "/", MaxKeys: limit}})
	if e != nil {
		return Page{}, cloudErr(e)
	}
	p := Page{Entries: []Info{}}
	for _, k := range o.CommonPrefixes {
		if !strings.HasPrefix(k, prefix) {
			return p, fail("unexpected OBS prefix")
		}
		p.Entries = append(p.Entries, Info{Key: strings.TrimSuffix(strings.TrimPrefix(k, prefix), "/"), Dir: true})
	}
	for _, v := range o.Contents {
		if !strings.HasPrefix(v.Key, prefix) {
			return p, fail("unexpected OBS key")
		}
		if v.Key == prefix {
			p.MarkerObject = true
			continue
		}
		p.Entries = append(p.Entries, Info{Key: strings.TrimPrefix(v.Key, prefix), Size: v.Size, ETag: strings.Trim(v.ETag, "\""), Modified: v.LastModified.UTC().Format(time.RFC3339)})
	}
	if o.IsTruncated {
		if o.NextMarker == "" || o.NextMarker <= marker {
			return p, fail("invalid OBS continuation")
		}
		p.Next = o.NextMarker
	}
	return p, nil
}
func (c *Cloud) available(key string, overwrite bool) error {
	if overwrite {
		return nil
	}
	_, e := c.head(key)
	if isCode(e, "not_found") {
		return nil
	}
	if e != nil {
		return e
	}
	return fault("exists", "destination exists; specify --overwrite")
}
func (c *Cloud) del(key string, expected *Info) error {
	in := &obs.DeleteObjectInput{Bucket: c.profile.Bucket, Key: key}
	if expected != nil {
		now, e := c.head(key)
		if e != nil {
			return e
		}
		if !now.same(*expected) {
			return fault("conflict", "source identity changed; retained")
		}
		if expected.Version != "" && expected.Version != "null" {
			in.VersionId = expected.Version
		}
		_, e = c.api.DeleteObject(in, obs.WithCustomHeader("If-Match", "\""+now.ETag+"\""))
		return cloudErr(e)
	}
	_, e := c.api.DeleteObject(in)
	return cloudErr(e)
}
func (c *Cloud) start(key, sha string, overwrite bool) (string, error) {
	if e := c.available(key, overwrite); e != nil {
		return "", e
	}
	in := &obs.InitiateMultipartUploadInput{}
	in.Bucket = c.profile.Bucket
	in.Key = key
	in.ContentType = "application/octet-stream"
	if sha != "" {
		in.Metadata = map[string]string{"sha256": sha}
	}
	o, e := c.api.InitiateMultipartUpload(in)
	if e != nil {
		return "", cloudErr(e)
	}
	return o.UploadId, nil
}

type Piece struct {
	Number int    `json:"number"`
	ETag   string `json:"etag"`
	Size   int64  `json:"size"`
}

func (c *Cloud) parts(key, id string) ([]Piece, error) {
	var pieces []Piece
	marker := 0
	for {
		o, e := c.api.ListParts(&obs.ListPartsInput{Bucket: c.profile.Bucket, Key: key, UploadId: id, PartNumberMarker: marker})
		if e != nil {
			return nil, cloudErr(e)
		}
		for _, p := range o.Parts {
			pieces = append(pieces, Piece{p.PartNumber, strings.Trim(p.ETag, "\""), p.Size})
		}
		if !o.IsTruncated {
			break
		}
		if o.NextPartNumberMarker <= marker {
			return nil, fail("invalid part marker")
		}
		marker = o.NextPartNumberMarker
	}
	return pieces, nil
}
func (c *Cloud) finish(key, id string, pieces []Piece, overwrite bool) error {
	if len(pieces) == 0 || len(pieces) > 10000 {
		return fail("invalid part count")
	}
	if e := c.available(key, overwrite); e != nil {
		return e
	}
	in := &obs.CompleteMultipartUploadInput{Bucket: c.profile.Bucket, Key: key, UploadId: id}
	for i, p := range pieces {
		if p.Number != i+1 || !etagRE.MatchString(p.ETag) {
			return fail("invalid part identity")
		}
		in.Parts = append(in.Parts, obs.Part{PartNumber: p.Number, ETag: p.ETag})
	}
	var e error
	if overwrite {
		_, e = c.api.CompleteMultipartUpload(in)
	} else {
		_, e = c.api.CompleteMultipartUpload(in, obs.WithCustomHeader("x-obs-forbid-overwrite", "true"))
	}
	return cloudErr(e)
}

var etagRE = regexp.MustCompile(`^[0-9A-Fa-f-]{16,128}$`)

func (c *Cloud) abort(key, id string) error {
	_, e := c.api.AbortMultipartUpload(&obs.AbortMultipartUploadInput{Bucket: c.profile.Bucket, Key: key, UploadId: id})
	return cloudErr(e)
}
func (c *Cloud) copyFrom(src *Cloud, source, target string, origin Info, overwrite bool) error {
	if src.profile.Region != c.profile.Region {
		return fault("route", "native OBS copy requires the same region")
	}
	if e := c.available(target, overwrite); e != nil {
		return e
	}
	if origin.Size <= 5*1000*1000*1000 {
		in := &obs.CopyObjectInput{CopySourceBucket: src.profile.Bucket, CopySourceKey: source, CopySourceVersionId: origin.Version, CopySourceIfMatch: "\"" + origin.ETag + "\""}
		in.Bucket = c.profile.Bucket
		in.Key = target
		var o *obs.CopyObjectOutput
		var e error
		if overwrite {
			o, e = c.api.CopyObject(in)
		} else {
			o, e = c.api.CopyObject(in, obs.WithCustomHeader("x-obs-forbid-overwrite", "true"))
		}
		if e != nil {
			return cloudErr(e)
		}
		if o.ETag == "" {
			return fail("copy returned no object identity")
		}
	} else {
		id, e := c.start(target, origin.SHA, overwrite)
		if e != nil {
			return e
		}
		completed := false
		defer func() {
			if !completed {
				_ = c.abort(target, id)
			}
		}()
		var parts []Piece
		step := partSize(origin.Size)
		for start := int64(0); start < origin.Size; start += step {
			end := min(start+step, origin.Size) - 1
			n := len(parts) + 1
			o, e := c.api.CopyPart(&obs.CopyPartInput{Bucket: c.profile.Bucket, Key: target, UploadId: id, PartNumber: n, CopySourceBucket: src.profile.Bucket, CopySourceKey: source, CopySourceVersionId: origin.Version, CopySourceRange: fmt.Sprintf("bytes=%d-%d", start, end)}, obs.WithCustomHeader("x-obs-copy-source-if-match", "\""+origin.ETag+"\""))
			if e != nil {
				return cloudErr(e)
			}
			parts = append(parts, Piece{n, strings.Trim(o.ETag, "\""), end - start + 1})
		}
		if e = c.finish(target, id, parts, overwrite); e != nil {
			return e
		}
		completed = true
	}
	dest, e := c.head(target)
	if e != nil {
		return e
	}
	if dest.Size != origin.Size || (origin.SHA != "" && dest.SHA != origin.SHA) {
		return fail("destination verification failed")
	}
	return nil
}
func validDigest(s string, n int) bool { b, e := hex.DecodeString(s); return e == nil && len(b) == n }
func validID(s string) bool            { return s != "" && len(s) < 2048 && !strings.ContainsAny(s, "\r\n\x00") }
func locationID(p Profile) string      { return digestID(p.Region, p.Bucket, p.Prefix, p.Home) }
func doData(ctx context.Context, t Ticket, method string, body io.Reader, length int64, extra map[string]string) (*http.Response, error) {
	u, e := url.Parse(t.URL)
	if e != nil || u.Scheme != "https" || u.User != nil {
		return nil, fail("invalid HTTPS data URL")
	}
	if body != nil && length == 0 {
		body = http.NoBody
	}
	req, e := http.NewRequestWithContext(ctx, method, t.URL, body)
	if e != nil {
		return nil, fail("invalid signed request")
	}
	if body != nil {
		req.ContentLength = length
	}
	for k, v := range t.Headers {
		req.Header.Set(k, v)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	res, e := directHTTP.Do(req)
	if e != nil {
		return nil, fault("data_transport", "direct HTTPS connection to OBS failed")
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		res.Body.Close()
		return nil, fault("data_http", strconv.Itoa(res.StatusCode))
	}
	return res, nil
}
