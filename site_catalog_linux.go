package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	bolt "go.etcd.io/bbolt"
)

// Only the daemon opens this client. Its home prefix is outside all exported
// user, public and group roots. Keys in the catalog are physical names so
// recovery never depends on which login happens to start the service.
type siteSnapshot struct {
	Jobs    map[string]siteJob `json:",omitempty"`
	Epoch   int64
	Realm   string
	Homes   map[string]binding
	Shares  map[string]Share
	Roots   map[string]string
	Pending *siteMove
}
type siteMove struct {
	From, To, ID string
	Marker       Info
}
type siteCatalog struct {
	meter    *siteMeter
	leases   map[string]map[string]int64
	sweeping map[string]bool
	sync.RWMutex
	c       *Client
	prefix  string
	db      *bolt.DB
	state   siteSnapshot
	stopped bool
}

func siteClient(c *Cloud) *Client {
	b := &Backend{cloud: c, name: "catalog", homePrefix: c.profile.Prefix + ".bucketport-site/v5/"}
	return &Client{s: b, h: b.hello(), jobs: 1, cwd: b.home(), pages: map[string]cachedPage{}}
}

const catalogHome = "/home/catalog"

func snapshotKey(n int64) string { return fmt.Sprintf("%s/log/%018d", catalogHome, lastRevision-n) }
func loadSnapshot(c *Client, realm string) (siteSnapshot, error) {
	z := siteSnapshot{Realm: realm, Homes: map[string]binding{}, Roots: map[string]string{}}
	p, e := c.readPage(catalogHome+"/log", "", 1)
	if e != nil {
		return z, e
	}
	if len(p.Entries) == 0 {
		return z, nil
	}
	n, e := strconv.ParseInt(p.Entries[0].Key, 10, 64)
	if e != nil || n < 0 || n >= lastRevision {
		return z, fail("invalid site catalog")
	}
	key := snapshotKey(lastRevision - n)
	i, e := c.stat(key)
	if e != nil {
		return z, e
	}
	raw, e := dsBytes(c, key, i, 32<<20)
	if e != nil {
		return z, e
	}
	if json.Unmarshal(raw, &z) != nil || z.Realm != realm || z.Epoch != lastRevision-n || z.Roots == nil || z.Homes == nil {
		return z, fail("site catalog integrity failure")
	}
	for k, j := range z.Jobs {
		if !validDigest(j.Owner, 32) || !validDigest(j.ID, 16) || jobKey(j.Owner, j.ID) != k || j.Updated <= 0 || j.Abandoned < 0 || !safeRelative(strings.TrimPrefix(j.Target, "/")) {
			return z, fail("invalid site task identity")
		}
		if j.Upload != "" {
			if j.Kind != "upload" || !validID(j.Upload) || j.Store != "" || j.ID != digestID("upload", j.Upload)[:32] || !strings.HasPrefix(j.Key, c.s.(*Backend).cloud.profile.Prefix) {
				return z, fail("invalid upload receipt")
			}
		} else if (j.Kind != "bundle" && j.Kind != "import" && j.Kind != "reindex") || !validDigest(j.Store, 16) || !validDigest(j.Instance, 16) || !safeRelative(j.Key) || j.Revision < 0 || j.Revision >= lastRevision || j.Abandoned == 0 && z.Roots[j.Key] != j.Store {
			return z, fail("invalid site writer")
		}
	}
	ids := map[string]bool{}
	for k, id := range z.Roots {
		if !validDigest(id, 16) || ids[id] || !safeRelative(k) {
			return z, fail("invalid site mapping")
		}
		ids[id] = true
	}
	return z, nil
}
func (s *siteCatalog) cache() error {
	if s.db == nil {
		return nil
	}
	body, e := json.Marshal(s.state)
	if e != nil {
		return e
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		b, e := tx.CreateBucketIfNotExists([]byte("catalog"))
		if e != nil {
			return e
		}
		if raw := b.Get([]byte("latest")); raw != nil {
			var old siteSnapshot
			if json.Unmarshal(raw, &old) == nil && old.Epoch > s.state.Epoch {
				return fail("OBS catalog is older than local cache")
			}
		}
		return b.Put([]byte("latest"), body)
	})
}
func (s *siteCatalog) commit(next siteSnapshot) error {
	if s.stopped {
		return fail("站点目录需要恢复，请联系管理员")
	}
	next.Epoch = s.state.Epoch + 1
	raw, e := json.Marshal(next)
	if e != nil {
		return e
	}
	if len(raw) > 32<<20 {
		return fail("site catalog size limit")
	}
	if _, e = s.c.dsPut(snapshotKey(next.Epoch), raw); e != nil {
		s.stopped = true
		return e
	}
	s.state = next
	if e = s.cache(); e != nil {
		s.stopped = true
	}
	return e
}
func openCatalog(c *Cloud, realm, dir string, shares map[string]Share) (*siteCatalog, error) {
	x := &siteCatalog{prefix: c.profile.Prefix, c: siteClient(c)}
	var e error
	if x.state, e = loadSnapshot(x.c, realm); e != nil {
		return nil, e
	}
	if e = os.MkdirAll(dir, 0700); e != nil {
		return nil, e
	}
	homes, e := readBindings(dir)
	if e != nil {
		return nil, e
	}
	for uid, b := range x.state.Homes {
		if homes[uid] != b {
			return nil, fail("缺少或冲突的站点绑定，请先执行 members recover，核对后以 members import 恢复")
		}
	}
	file := filepath.Join(dir, "catalog.db")
	x.db, e = bolt.Open(file, 0600, &bolt.Options{Timeout: 1e9})
	if e != nil && !errors.Is(e, bolt.ErrTimeout) {
		if err := os.Rename(file, file+".bad-"+hexID()); err != nil {
			return nil, e
		}
		x.db, e = bolt.Open(file, 0600, &bolt.Options{Timeout: 1e9})
	}
	if e != nil {
		return nil, e
	}
	done := false
	defer func() {
		if !done {
			x.db.Close()
		}
	}()
	if e = x.cache(); e != nil {
		return nil, e
	}
	if e = x.replay(); e != nil {
		return nil, e
	}
	if x.state.Epoch == 0 || !maps.Equal(x.state.Homes, homes) || !maps.Equal(x.state.Shares, shares) {
		next := x.state
		next.Homes = homes
		next.Shares = shares
		if e = x.commit(next); e != nil {
			return nil, e
		}
	}
	done = true
	return x, nil
}
func (s *siteCatalog) bind(uid string, b binding) error {
	s.Lock()
	defer s.Unlock()
	if old, ok := s.state.Homes[uid]; ok {
		if old != b {
			return fail("站点账户绑定不一致")
		}
		return nil
	}
	next := s.state
	next.Homes = maps.Clone(next.Homes)
	next.Homes[uid] = b
	return s.commit(next)
}
func (s *siteCatalog) resolveKey(key string) (string, error) {
	before, after, ok := strings.Cut(strings.TrimPrefix(key, s.prefix), "/"+datasetObjects+"/")
	if !ok {
		if strings.HasSuffix(key, "/"+datasetMarker) {
			root := strings.TrimSuffix(strings.TrimPrefix(key, s.prefix), "/"+datasetMarker)
			s.RLock()
			defer s.RUnlock()
			if p := s.state.Pending; p != nil && (root == p.From || root == p.To) {
				return "", fault("conflict", "bundle 正在移动")
			}
		}
		return key, nil
	}
	s.RLock()
	defer s.RUnlock()
	if s.stopped {
		return "", fail("site catalog unavailable")
	}
	if p := s.state.Pending; p != nil && (p.From == before || p.To == before) {
		return "", fault("conflict", "bundle 正在移动，请重试")
	}
	if id := s.state.Roots[before]; id != "" {
		return s.prefix + ".bucketport-site/v5/objects/" + id + "/" + datasetObjects + "/" + after, nil
	}
	if strings.HasPrefix(after, "store/") {
		return "", fault("not_found", "未登记的 bundle 路径")
	}
	return key, nil
}
func (s *siteCatalog) control(b *Backend, r Request) error {
	// Authorize both virtual names first, including each group's current ACL.
	raw := *b
	raw.catalog = nil
	name := func(k string) (string, error) {
		if hiddenDatasetPath(k) || protectedShard(k) || strings.HasSuffix(k, "/") {
			return "", fail("invalid bundle path")
		}
		a, e := raw.resolve(k, true, false)
		if e != nil {
			return "", e
		}
		return strings.TrimPrefix(a, s.prefix), nil
	}
	src, e := name(r.Path)
	if e != nil {
		return e
	}
	var dst string
	if r.Op == "bundle-move" {
		dst, e = name(r.To)
		if e != nil {
			return e
		}
		if within(src, dst) || within(dst, src) {
			return fail("overlapping bundle paths")
		}
	}
	if r.Op == "bundle-move" || r.Op == "bundle-reserve" {
		root := r.Path
		if r.Op == "bundle-move" {
			root = r.To
		}
		for k := path.Dir(root); !b.hello().space(k); k = path.Dir(k) {
			rawKey, err := raw.resolve(k, true, false)
			if err != nil {
				return err
			}
			for _, probe := range []string{rawKey, rawKey + "/" + datasetMarker} {
				if _, err = b.cloud.head(probe); !isCode(err, "not_found") {
					return fail("上级路径有文件或 bundle")
				}
			}
		}
	}
	s.Lock()
	defer s.Unlock()
	if s.stopped {
		return fail("catalog unavailable")
	}
	if e = s.replay(); e != nil {
		return e
	}
	id := s.state.Roots[src]
	if r.Op != "bundle-reserve" && (s.blocked(src) || dst != "" && s.blocked(dst)) {
		return fault("conflict", "bundle 有未完成任务，请先查看 pending")
	}
	next := s.state
	next.Roots = maps.Clone(next.Roots)
	switch r.Op {
	case "bundle-reserve":
		if id != "" {
			return nil
		}
		pg, err := b.cloud.list(s.prefix+src+"/", "", 1)
		if err != nil {
			return err
		}
		if len(pg.Entries) != 0 || pg.MarkerObject {
			return fault("conflict", "目标非空或未受站点管理")
		}
		for k := range next.Roots {
			if within(k, src) || within(src, k) {
				return fault("conflict", "不能嵌套 bundle")
			}
		}
		next.Roots[src] = hexID()
		return s.commit(next)
	case "bundle-release":
		if id == "" {
			return nil
		}
		if _, err := b.cloud.head(s.prefix + src + "/" + datasetMarker); !isCode(err, "not_found") {
			return fail("bundle 仍然存在")
		}
		pg, err := s.c.readPage(catalogHome+"/objects/"+id, "", 1)
		if err != nil {
			return err
		}
		if len(pg.Entries) > 0 || pg.Next != "" {
			return fail("bundle 仍有在用对象")
		}
		delete(next.Roots, src)
		return s.commit(next)
	case "bundle-move":
		if id == "" || next.Roots[dst] != "" {
			return fault("conflict", "源未登记或目标已占用")
		}
		for k := range next.Roots {
			if within(k, dst) || within(dst, k) {
				return fault("conflict", "目标已有 bundle")
			}
		}
		if _, err := b.cloud.head(s.prefix + dst); !isCode(err, "not_found") {
			return fail("目标已存在或不可用")
		}
		pg, err := b.cloud.list(s.prefix+dst+"/", "", 1)
		if err != nil {
			return err
		}
		if pg.MarkerObject || len(pg.Entries) > 0 {
			return fail("目标目录非空")
		}
		pg, err = b.cloud.list(s.prefix+src+"/", "", 2)
		if err != nil {
			return err
		}
		if pg.MarkerObject || pg.Next != "" || len(pg.Entries) != 1 || pg.Entries[0].Key != datasetMarker {
			return fail("源目录还有其他对象")
		}
		marker, err := b.cloud.head(s.prefix + src + "/" + datasetMarker)
		if err != nil {
			return err
		}
		// Read the latest manifest against this exact protected store, without
		// re-entering the catalog lock.
		inner := *b
		inner.catalog = lockedCatalog{src: s.prefix + src, store: s.prefix + ".bucketport-site/v5/objects/" + id}
		current, err := latestPublication(&Client{s: &inner}, r.Path)
		if err != nil {
			return err
		}
		if current.Format != portableFormat || current.Instance != r.ID || current.Root.Hash != r.SHA {
			return fail("源 bundle 已改变")
		}
		next.Pending = &siteMove{From: src, To: dst, ID: id, Marker: marker}
		if e = s.commit(next); e != nil {
			return e
		}
		if e = s.replay(); e == nil {
			s.meter.move(s.prefix+src+"/", s.prefix+dst+"/", current)
		}
		return e
	}
	return fail("invalid catalog operation")
}

type lockedCatalog struct{ src, store string }

func (l lockedCatalog) resolveKey(k string) (string, error) {
	if !strings.HasPrefix(k, l.src+"/"+datasetObjects+"/") {
		return k, nil
	}
	return l.store + strings.TrimPrefix(k, l.src), nil
}
func (l lockedCatalog) control(*Backend, Request) error { return fail("read only") }
func (s *siteCatalog) replay() error {
	p := s.state.Pending
	if p == nil {
		return nil
	}
	if s.state.Roots[p.From] != p.ID || !validDigest(p.ID, 16) || !safeRelative(p.To) || s.state.Roots[p.To] != "" {
		return fail("invalid pending move")
	}
	c := s.c.s.(*Backend).cloud
	source := s.prefix + p.From + "/" + datasetMarker
	target := s.prefix + p.To + "/" + datasetMarker
	a, e := c.head(source)
	if e != nil && !isCode(e, "not_found") {
		return e
	}
	if e == nil && !a.same(p.Marker) {
		return fail("pending move source changed")
	}
	copied, err := c.head(target)
	if isCode(err, "not_found") && e == nil {
		if err = c.copyFrom(c, source, target, a, false); err != nil {
			return err
		}
		copied, err = c.head(target)
	}
	if err != nil {
		return err
	}
	if !verified(copied, p.Marker.SHA, p.Marker.Size) {
		return fail("pending move destination conflict")
	}
	if e == nil {
		if err = c.del(source, &a); err != nil {
			return err
		}
	}
	next := s.state
	next.Pending = nil
	next.Roots = maps.Clone(next.Roots)
	delete(next.Roots, p.From)
	next.Roots[p.To] = p.ID
	return s.commit(next)
}
