package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/huaweicloud/huaweicloud-sdk-go-obs/obs"
)

type duCount struct {
	Bytes   int64 `json:"bytes"`
	Objects int64 `json:"objects"`
}

func (n *duCount) add(v duCount) error {
	if v.Bytes < 0 || v.Objects < 0 || n.Bytes > math.MaxInt64-v.Bytes || n.Objects > math.MaxInt64-v.Objects {
		return fail("invalid or overflowing OBS directory totals")
	}
	n.Bytes += v.Bytes
	n.Objects += v.Objects
	return nil
}

type duGroups map[string]duCount

func (g duGroups) add(name string, v duCount) error {
	n := g[name]
	if err := n.add(v); err != nil {
		return err
	}
	g[name] = n
	return nil
}

type duPage struct {
	duCount
	Groups duGroups `json:"groups,omitempty"`
	Next   string   `json:"next,omitempty"`
}

// OBS uses an object key as its marker. Seal it so a summary response does
// not disclose that individual name or require a per-scan table on the site.
var duCursorCipher = sync.OnceValues(func() (cipher.AEAD, error) {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
})

func (b *Backend) usagePage(prefix string, r Request) (*duPage, error) {
	if r.MaxDepth != 0 && r.MaxDepth != 1 {
		return nil, fail("max-depth must be 0 or 1")
	}
	return b.usagePageWithBundles(prefix, r, nil)
}
func (b *Backend) usagePageWithBundles(prefix string, r Request, bundles map[string]duCount) (*duPage, error) {
	aead, err := duCursorCipher()
	if err != nil {
		return nil, err
	}
	scope := []byte(digestID(b.hello().Realm, prefix, fmt.Sprint(r.MaxDepth)))
	marker := ""
	if r.Marker != "" {
		if len(r.Marker) > 2048 {
			return nil, fail("invalid du cursor")
		}
		sealed, e := base64.RawURLEncoding.DecodeString(r.Marker)
		if e != nil {
			return nil, fail("invalid du cursor")
		}
		plain, e := aead.Open(nil, nil, sealed, scope)
		if e != nil {
			return nil, fail("invalid du cursor")
		}
		marker = string(plain)
	}
	out, err := b.cloud.listObjects(marker, obs.ListObjsInput{Prefix: prefix, MaxKeys: 1000, EncodingType: "url"})
	if err != nil {
		return nil, err
	}
	page := &duPage{}
	if r.MaxDepth == 1 {
		page.Groups = duGroups{}
	}
	if len(out.CommonPrefixes) != 0 {
		return nil, fail("OBS returned a grouped listing for a recursive scan")
	}
	for _, obj := range out.Contents {
		rel, ok := strings.CutPrefix(obj.Key, prefix)
		if !ok {
			return nil, fail("unexpected OBS key outside requested directory")
		}
		v := duCount{Bytes: obj.Size, Objects: 1}
		if strings.HasSuffix(rel, "/"+datasetMarker) {
			logical := path.Join(r.Path, path.Dir(rel))
			m, err := latestPublication(&Client{s: b}, logical)
			if err != nil {
				return nil, err
			}
			v = duCount{Bytes: m.Bytes, Objects: m.Files}
			if bundles != nil {
				bundles[strings.TrimSuffix(obj.Key, datasetMarker)] = v
			}
		} else if strings.Contains(rel, "/"+datasetObjects+"/") {
			continue
		}
		if err := page.duCount.add(v); err != nil {
			return nil, err
		}
		if r.MaxDepth == 1 {
			if name, _, group := strings.Cut(rel, "/"); group {
				if err := page.Groups.add(name, v); err != nil {
					return nil, err
				}
			}
		}
	}
	if out.IsTruncated {
		token := aead.Seal(nil, nil, []byte(out.NextMarker), scope)
		page.Next = base64.RawURLEncoding.EncodeToString(token)
	}
	return page, nil
}

type duRow struct {
	Path string `json:"path"`
	duCount
}
type duReport struct {
	Logical bool `json:"logical_files,omitempty"`
	duRow
	Directories []duRow `json:"directories,omitempty"`
}

func scanUsage(ctx context.Context, session Session, h Hello, p string, depth int, scanned *atomic.Int64) (duReport, error) {
	total := duReport{duRow: duRow{Path: p}}
	groups := duGroups{}
	roots := []string{p}
	if p == "/" || p == "/home" {
		roots = []string{h.Home}
		if h.Manager {
			roots = nil
			cursor := ""
			for {
				if e := ctx.Err(); e != nil {
					return duReport{}, e
				}
				page, e := session.Call(Request{Op: "ls", Path: "/home", Limit: 1000, Marker: cursor})
				if e != nil {
					return duReport{}, e
				}
				if page.Page == nil {
					return duReport{}, fail("无法获取站点目录")
				}
				for _, row := range page.Page.Entries {
					if !row.Dir || !nameRE.MatchString(row.Key) {
						return duReport{}, fail("无效站点目录")
					}
					roots = append(roots, "/home/"+row.Key)
				}
				if page.Page.Next == "" {
					break
				}
				if page.Page.Next == cursor {
					return duReport{}, fail("重复的站点目录分页标记")
				}
				cursor = page.Page.Next
			}
		}
		if p == "/" && h.Site {
			roots = append(roots, "/public")
			for root := range h.Shares {
				roots = append(roots, root)
			}
		}
	}
	for _, root := range roots {
		// At a synthetic root, the entire authorized prefix is a single
		// child group. Asking OBS for its own children would reveal too much.
		req := Request{Op: "du", Path: root, MaxDepth: depth}
		virtualGroup := ""
		if root != p {
			req.MaxDepth = 0
			base := strings.TrimSuffix(p, "/") + "/"
			child, _, _ := strings.Cut(strings.TrimPrefix(root, base), "/")
			virtualGroup = base + child
		}
		for {
			if err := ctx.Err(); err != nil {
				return duReport{}, err
			}
			a, err := session.Call(req)
			if err != nil {
				return duReport{}, err
			}
			page := a.Usage
			if page == nil {
				return duReport{}, fail("missing directory usage response")
			}
			if err = total.duCount.add(page.duCount); err != nil {
				return duReport{}, err
			}
			scanned.Store(total.Objects)
			if virtualGroup != "" && depth == 1 {
				if err = groups.add(virtualGroup, page.duCount); err != nil {
					return duReport{}, err
				}
			} else {
				for name, v := range page.Groups {
					if req.MaxDepth != 1 || strings.Contains(name, "/") {
						return duReport{}, fail("invalid directory group")
					}
					// Preserve the literal OBS prefix, including unusual components such as "..".
					group := root + "/" + name
					if name == "" {
						group += "/"
					}
					if err = groups.add(group, v); err != nil {
						return duReport{}, err
					}
				}
			}
			if page.Next == "" {
				break
			}
			if page.Next == req.Marker {
				return duReport{}, fail("repeated du cursor")
			}
			req.Marker = page.Next
		}
	}
	if total.Objects == 0 && !h.space(p) {
		return duReport{}, fault("not_found", "没有找到该 OBS 目录。查看单个文件请使用 stat")
	}
	for name, v := range groups {
		total.Directories = append(total.Directories, duRow{Path: name, duCount: v})
	}
	total.sort()
	return total, nil
}

func (total duReport) sort() {
	sort.Slice(total.Directories, func(i, j int) bool {
		a, b := total.Directories[i], total.Directories[j]
		if a.Bytes != b.Bytes {
			return a.Bytes > b.Bytes
		}
		return a.Path < b.Path
	})
}

func (c *Client) du(args []string, o options) (any, error) {
	if len(args) > 1 {
		return nil, fail("usage: du [REMOTE_DIR] [--max-depth 0|1]")
	}
	depth, err := intOpt(o, "max-depth", 0, 0, 1)
	if err != nil {
		return nil, err
	}
	p := c.cwd
	if len(args) == 1 {
		p, err = c.path(args[0])
		if err != nil {
			return nil, err
		}
	}
	if !c.h.DirectoryUsage {
		return nil, fault("upgrade_required", "请升级提供此入口的 Bucketport 服务以使用 du")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	type result struct {
		report duReport
		err    error
	}
	done := make(chan result, 1)
	var scanned atomic.Int64
	go func(s Session, h Hello) {
		report, e := scanUsage(ctx, s, h, p, depth, &scanned)
		done <- result{report, e}
	}(c.s, c.h)
	if c.progress != nil {
		c.progress.phase("正在统计 OBS 目录", "对象", 0)
		c.progress.mu.Lock()
		c.progress.scannedObjects = &scanned
		c.progress.mu.Unlock()
	}
	select {
	case <-ctx.Done():
		return nil, fault("interrupted", "已中断 OBS 目录统计")
	case v := <-done:
		// Ctrl+C reaches the foreground process group. If OpenSSH exits
		// first, EOF can win this select before SIGINT is delivered.
		// Recover only a failed interactive bridge, never replay the scan.
		if v.err != nil && c.shellEditor != nil && c.target.Host != "" {
			if w, ok := c.s.(*wire); ok && w.ended() {
				return nil, fault("interrupted", fmt.Sprintf("SSH 连接中断，目录统计未完成（%v）", v.err))
			}
		}
		if ctx.Err() == nil {
			return v.report, v.err
		}
		return nil, fault("interrupted", "已中断 OBS 目录统计")
	}
}

func readableSize(nBytes int64) string {
	units := [...]string{"B", "KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}
	n := float64(nBytes)
	i := 0
	for n >= 1024 && i < len(units)-1 {
		n /= 1024
		i++
	}
	size := fmt.Sprintf("%d B", nBytes)
	if i > 0 {
		size = fmt.Sprintf("%.2f %s", n, units[i])
	}
	return size
}

func (r duReport) print(w io.Writer) error {
	unit, label := "个对象", "合计"
	if r.Logical {
		unit, label = "个文件", "逻辑合计"
	}
	sizeWidth, countWidth := len(readableSize(r.Bytes)), len(fmt.Sprint(r.Objects))
	for _, v := range r.Directories {
		sizeWidth = max(sizeWidth, len(readableSize(v.Bytes)))
	}
	row := func(tag string, v duRow) error {
		size := readableSize(v.Bytes)
		name := v.Path
		if strings.IndexFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
			name = strconv.QuoteToGraphic(name)
		}
		_, err := fmt.Fprintf(w, "%s  %*s  %*d %s  %s\n", padCells(tag, len([]rune(label))*2), sizeWidth, size, countWidth, v.Objects, unit, name)
		return err
	}
	for _, v := range r.Directories {
		if err := row("目录", v); err != nil {
			return err
		}
	}
	return row(label, r.duRow)
}
