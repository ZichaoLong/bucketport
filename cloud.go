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

const (
	transferTicketTTL = 4 * time.Minute
	downloadLinkTTL   = 30 * time.Minute
	shortIAMLifetime  = 15 * time.Minute
)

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
	Code    string       `json:"code"`
	Message string       `json:"message"`
	Space   *spaceDetail `json:"space,omitempty"`
}

func (f *Fault) Error() string {
	if f.Space != nil {
		return f.Message
	}
	return f.Code + ": " + f.Message
}
func (f *Fault) Unwrap() error {
	if f.Space == nil {
		return nil
	}
	return f.Space.cause
}
func fault(code, msg string) error { return &Fault{Code: code, Message: msg} }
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

// Keep a window of data connections warm across batches. The station
// still authorizes each individual request and limits active work.
var directHTTP = &http.Client{
	Timeout: 15 * time.Minute,
	Transport: &http.Transport{
		ResponseHeaderTimeout: 100 * time.Second,
		IdleConnTimeout:       60 * time.Second,
		MaxIdleConns:          64, MaxIdleConnsPerHost: 16,
		DisableCompression: true,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func hashString(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func (c *Cloud) signer(ttl time.Duration) (*obs.ObsClient, time.Duration, error) {
	if !c.delegated {
		return c.api, ttl, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// Leave room for signing and clock skew before the IAM credential expires.
	minValidity := ttl + time.Minute
	if c.temporary != nil && time.Until(c.expires) > minValidity {
		return c.temporary, ttl, nil
	}
	lifetimes := []time.Duration{shortIAMLifetime}
	if ttl == downloadLinkTTL {
		lifetimes = []time.Duration{time.Hour, downloadLinkTTL, shortIAMLifetime}
	}
	var t signingIdentity
	var status int
	var err error
	for _, lifetime := range lifetimes {
		t, status, err = c.requestSigningIdentity(lifetime)
		if err == nil || (status != http.StatusBadRequest && status != http.StatusForbidden) {
			break
		}
	}
	if err != nil {
		return nil, 0, err
	}
	if t.Access == "" || t.Access == c.keys.AK || t.Secret == "" || t.Securitytoken == "" {
		return nil, 0, fault("iam", "invalid temporary signing identity")
	}
	remaining := time.Until(t.ExpiresAt)
	if ttl == downloadLinkTTL {
		// IAM may cap the grant at 15 minutes. Allow for transit and round down
		// so the exported deadline fits wholly inside the actual grant.
		if remaining < shortIAMLifetime-time.Minute {
			return nil, 0, fault("iam", "IAM 临时凭据的剩余有效期不足以签发下载链接")
		}
		ttl = min(ttl, (remaining - time.Second).Truncate(time.Second))
	} else if remaining <= minValidity {
		return nil, 0, fault("iam", "IAM 临时凭据的剩余有效期不足以签发传输票据")
	}
	api, err := obsAPI(c.profile, Credentials{t.Access, t.Secret}, t.Securitytoken)
	if err != nil {
		return nil, 0, err
	}
	c.temporary = api
	c.expires = t.ExpiresAt
	return api, ttl, nil
}

type signingIdentity struct {
	Access, Secret, Securitytoken string
	ExpiresAt                     time.Time `json:"expires_at"`
}

func (c *Cloud) requestSigningIdentity(lifetime time.Duration) (signingIdentity, int, error) {
	const host = "iam.myhuaweicloud.com"
	const route = "/v3.0/OS-CREDENTIAL/securitytokens"
	body := fmt.Appendf(nil, `{"auth":{"identity":{"methods":["token"],"token":{"duration_seconds":%d}}}}`, int(lifetime/time.Second))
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
		return signingIdentity{}, 0, fault("iam_transport", "cannot reach Huawei IAM")
	}
	defer res.Body.Close()
	if res.StatusCode != 201 {
		return signingIdentity{}, res.StatusCode, fault("iam", fmt.Sprintf("temporary signing identity: HTTP %d", res.StatusCode))
	}
	var result struct {
		Credential signingIdentity
	}
	if e = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&result); e != nil {
		return signingIdentity{}, res.StatusCode, fault("iam", "invalid credential response")
	}
	return result.Credential, res.StatusCode, nil
}

type Ticket struct {
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
}

func (c *Cloud) signedURL(method, key string, headers, query map[string]string, ttl time.Duration) (string, int, error) {
	api, ttl, e := c.signer(ttl)
	if e != nil {
		return "", 0, e
	}
	seconds := int(ttl / time.Second)
	r, e := api.CreateSignedUrl(&obs.CreateSignedUrlInput{
		Bucket: c.profile.Bucket, Key: key, Method: obs.HttpMethodType(method),
		Expires: seconds, Headers: headers, QueryParams: query,
	})
	if e != nil {
		return "", 0, cloudErr(e)
	}
	return r.SignedUrl, seconds, nil
}

type downloadLink struct {
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expires_at"`
	ExpiresIn int       `json:"expires_in_seconds"`
}

func (c *Cloud) downloadLink(key string) (*downloadLink, error) {
	if strings.HasSuffix(key, "/") {
		return nil, fail("link 需要单个 OBS 文件路径")
	}
	info, err := c.head(key)
	if err != nil {
		return nil, err
	}
	query := map[string]string{"response-content-disposition": "attachment"}
	if version := objectVersion(info.Version); version != "" {
		query["versionId"] = version
	}
	raw, seconds, err := c.signedURL("GET", key, nil, query, downloadLinkTTL)
	if err != nil {
		return nil, err
	}
	// Use the expiry in the OBS signature, including time spent obtaining credentials.
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, fail("OBS 返回的下载链接无效")
	}
	expires, err := strconv.ParseInt(u.Query().Get("Expires"), 10, 64)
	if err != nil {
		return nil, fail("OBS 下载链接缺少有效的过期时间")
	}
	return &downloadLink{URL: raw, ExpiresAt: time.Unix(expires, 0).UTC(), ExpiresIn: seconds}, nil
}

type Info struct {
	Mtime    string  `json:"mtime,omitempty"`
	Bundle   string  `json:"bundle,omitempty"`
	UID      *uint32 `json:"uid,omitempty"`
	PackID   string  `json:"pack_id,omitempty"`
	Archive  bool    `json:"archive,omitempty"`
	Key      string  `json:"name,omitempty"`
	Dir      bool    `json:"directory,omitempty"`
	Size     int64   `json:"size"`
	ETag     string  `json:"etag,omitempty"`
	Version  string  `json:"version,omitempty"`
	SHA      string  `json:"sha256,omitempty"`
	Modified string  `json:"modified,omitempty"`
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
	return Info{Mtime: canonicalTime(o.Metadata["bucketport-mtime"]), PackID: o.Metadata["bucketport-pack"], Archive: format == "indexed-tar-v2" || format == "archive-revisions-v3", Size: o.ContentLength, ETag: strings.Trim(o.ETag, "\""), Version: o.VersionId, SHA: o.Metadata["sha256"], Modified: o.LastModified.UTC().Format(time.RFC3339)}, nil
}

type Page struct {
	MarkerObject bool   `json:"marker_object,omitempty"`
	Entries      []Info `json:"entries"`
	Next         string `json:"next,omitempty"`
}

func (c *Cloud) list(prefix, marker string, limit int) (Page, error) {
	return c.listKeys(prefix, marker, limit, "/")
}

func (c *Cloud) listKeys(prefix, marker string, limit int, delimiter string) (Page, error) {
	o, e := c.listObjects(marker, obs.ListObjsInput{Prefix: prefix, Delimiter: delimiter, MaxKeys: limit})
	if e != nil {
		return Page{}, e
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
			if delimiter == "" && v.Size != 0 {
				return p, fail("non-empty OBS directory marker")
			}
			p.MarkerObject = true
			continue
		}
		p.Entries = append(p.Entries, Info{Key: strings.TrimPrefix(v.Key, prefix), Size: v.Size, ETag: strings.Trim(v.ETag, "\""), Modified: v.LastModified.UTC().Format(time.RFC3339)})
	}
	if o.IsTruncated {
		p.Next = o.NextMarker
	}
	return p, nil
}

func (c *Cloud) listObjects(marker string, opts obs.ListObjsInput) (*obs.ListObjectsOutput, error) {
	if marker != "" && !strings.HasPrefix(marker, opts.Prefix) {
		return nil, fail("invalid page marker")
	}
	if opts.MaxKeys < 1 || opts.MaxKeys > 1000 {
		opts.MaxKeys = 500
	}
	o, e := c.api.ListObjects(&obs.ListObjectsInput{Bucket: c.profile.Bucket, Marker: marker, ListObjsInput: opts})
	if e != nil {
		return nil, cloudErr(e)
	}
	if o.IsTruncated && (o.NextMarker <= marker || !strings.HasPrefix(o.NextMarker, opts.Prefix)) {
		return nil, fail("invalid OBS continuation")
	}
	return o, nil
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
func (c *Cloud) start(key, sha, packID string, overwrite bool, mtime string) (string, error) {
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
	if mtime != "" {
		if in.Metadata == nil {
			in.Metadata = map[string]string{}
		}
		in.Metadata["bucketport-mtime"] = mtime
	}
	if packID != "" {
		in.Metadata = map[string]string{"bucketport-pack": packID}
		in.ContentType = "application/x-tar"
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
	if e := c.available(key, overwrite); e != nil {
		return e
	}
	return c.complete(key, id, pieces, overwrite)
}

func (c *Cloud) complete(key, id string, pieces []Piece, overwrite bool) error {
	if len(pieces) == 0 || len(pieces) > 10000 {
		return fail("invalid part count")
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
	var obsErr obs.ObsError
	if !overwrite && errors.As(e, &obsErr) && (obsErr.StatusCode == 409 || obsErr.StatusCode == 412) {
		return fault("exists", "OBS refused to publish over an existing object")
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
		if origin.Mtime == "" && origin.fileTime() != "" {
			meta, er := c.api.GetObjectMetadata(&obs.GetObjectMetadataInput{Bucket: src.profile.Bucket, Key: source, VersionId: origin.Version})
			if er != nil {
				return cloudErr(er)
			}
			in.MetadataDirective = "REPLACE"
			in.HttpHeader = meta.HttpHeader
			in.Metadata = meta.Metadata
			if in.Metadata == nil {
				in.Metadata = map[string]string{}
			}
			in.Metadata["bucketport-mtime"] = origin.fileTime()
		}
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
		id, e := c.start(target, origin.SHA, "", overwrite, origin.fileTime())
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
