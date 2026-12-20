package main

import (
	"maps"
	"path"
	"strings"
	"time"
)

// This state goes into the same create-only OBS log as bundle bindings.
// Upload IDs and physical object names never leave the daemon in task listings.
type siteJob struct {
	Published                                                                 bool `json:",omitempty"`
	Owner, ID, Group, Kind, Target, Key, Store, Instance, Plan, Stage, Upload string
	Revision, Updated, Abandoned                                              int64
}

const jobTTL = 120

func jobKey(owner, id string) string { return digestID("job", owner, id) }
func (s *siteCatalog) busy(k string) bool {
	now := time.Now().Unix()
	for _, until := range s.leases[k] {
		if until > now {
			return true
		}
	}
	return false
}
func (s *siteCatalog) blocked(key string) bool {
	if s.sweeping[key] {
		return true
	}
	for _, j := range s.state.Jobs {
		if j.Key == key && j.Store != "" && j.Abandoned == 0 {
			return true
		}
	}
	return false
}
func (s *siteCatalog) saveJob(k string, j siteJob) error {
	next := s.state
	next.Jobs = maps.Clone(next.Jobs)
	if next.Jobs == nil {
		next.Jobs = map[string]siteJob{}
	}
	if j.ID == "" {
		delete(next.Jobs, k)
	} else {
		next.Jobs[k] = j
	}
	return s.commit(next)
}
func (s *siteCatalog) lease(k, token string) bool {
	return validDigest(token, 16) && s.leases[k][token] > time.Now().Unix()
}
func (s *siteCatalog) touch(k, token string) {
	if s.leases == nil {
		s.leases = map[string]map[string]int64{}
	}
	if s.leases[k] == nil {
		s.leases[k] = map[string]int64{}
	}
	now := time.Now().Unix()
	for t, until := range s.leases[k] {
		if until <= now {
			delete(s.leases[k], t)
		}
	}
	s.leases[k][token] = now + jobTTL
}
func (s *siteCatalog) action(b *Backend, r Request) (a Answer, e error) {
	owner := b.hello().Realm
	if r.Op == "task-discard" {
		if !validDigest(r.ID, 16) && !validDigest(r.ID, 32) {
			return a, fail("invalid task")
		}
		k := jobKey(owner, r.ID)
		if r.Overwrite {
			if !b.manager() || !validDigest(r.ID, 32) {
				return a, fault("denied", "仅限站点管理")
			}
			k = r.ID
		}
		e = s.discard(k)
		s.RLock()
		if s.state.Jobs[k].Abandoned != 0 {
			a.Reclaiming = 1
		}
		s.RUnlock()
		return a, e
	}
	raw := *b
	raw.catalog = nil
	var key string
	if r.Op == "task-open" || r.Op == "task-publish" || r.Op == "task-stage" {
		if strings.HasSuffix(r.Path, "/") {
			return a, fail("invalid task target")
		}
		key, e = raw.resolve(r.Path, true, false)
		if e != nil {
			return a, e
		}
		key = strings.TrimPrefix(key, s.prefix)
		if !safeRelative(key) {
			return a, fail("invalid task target")
		}
	}
	s.Lock()
	defer s.Unlock()
	if s.stopped {
		return a, fail("站点任务登记不可用")
	}
	now := time.Now().Unix()
	if r.Op == "task-pulse" || r.Op == "task-pause" {
		if r.Task == nil || !validDigest(r.Task.Lease, 16) {
			return a, fail("missing upload session")
		}
		for k, j := range s.state.Jobs {
			if j.Owner == owner && j.Upload != "" && j.Abandoned == 0 && s.lease(k, r.Task.Lease) {
				if r.Op == "task-pulse" {
					s.touch(k, r.Task.Lease)
				} else {
					delete(s.leases[k], r.Task.Lease)
				}
			}
		}
		return a, nil
	}
	if r.Op == "task-list" {
		if r.Overwrite && !b.manager() {
			return a, fault("denied", "仅限站点管理")
		}
		for k, j := range s.state.Jobs {
			if !r.Overwrite && j.Owner != owner {
				continue
			}
			if j.Abandoned != 0 {
				a.Reclaiming++
				continue
			}
			id := j.ID
			if r.Overwrite {
				id = k
			}
			group := j.Group
			if r.Overwrite {
				if group == "" {
					group = j.ID
				}
				group = digestID(j.Owner, group)[:32]
			}
			a.Tasks = append(a.Tasks, taskView{ID: id, Group: group, Target: j.Target, Kind: j.Kind, Updated: j.Updated, Busy: s.busy(k)})
		}
		return a, nil
	}
	if r.Task == nil || !validDigest(r.Task.ID, 16) {
		return a, fail("missing task identity")
	}
	t := *r.Task
	k := jobKey(owner, t.ID)
	j, exists := s.state.Jobs[k]
	if r.Op == "task-open" {
		if hiddenDatasetPath(r.Path) || protectedShard(r.Path) || !validDigest(t.Group, 16) || !validDigest(t.Instance, 16) || t.Revision < 0 || t.Revision >= lastRevision || t.Revision == 0 && t.Instance != t.ID || !(t.Kind == "bundle" || t.Kind == "reindex" && t.Revision > 0 || t.Kind == "import" && validDigest(t.Plan, 32) && t.Revision == 0) {
			return a, fail("invalid bundle task")
		}
		store := s.state.Roots[key]
		if !validDigest(store, 16) || s.state.Pending != nil || s.sweeping[key] {
			return a, fault("conflict", "目标正忙或未登记")
		}
		if t.Kind == "import" && !exists {
			for other, v := range s.state.Jobs {
				if v.Owner == owner && v.Kind == "import" && v.Plan == t.Plan && v.Abandoned == 0 && v.Store == store && v.Key == key {
					t.ID = v.ID
					t.Instance = v.Instance
					t.Group = v.Group
					k = other
					j = v
					exists = true
					break
				}
			}
		}
		for other, v := range s.state.Jobs {
			if other != k && v.Store != "" && v.Abandoned == 0 && v.Key == key {
				return a, fault("conflict", "此 bundle 有未完成的写入。请先查看 pending")
			}
		}
		if exists {
			if j.Abandoned != 0 || j.Instance != t.Instance || j.Revision != t.Revision || j.Kind != t.Kind || j.Key != key || j.Store != store || j.Plan != t.Plan || j.Kind != "import" && s.busy(k) {
				return a, fault("conflict", "任务已失效或正在其他客户端运行")
			}
		} else {
			// Fencing survives removal of a completed garbage-collection entry.
			if _, err := s.c.stat(catalogHome + "/cancelled/" + k); !isCode(err, "not_found") {
				if err != nil {
					return a, err
				}
				return a, fault("conflict", "此任务已从其他客户端放弃，请用 cleanup 清理旧断点")
			}
			j = siteJob{ID: t.ID, Group: t.Group, Kind: t.Kind, Owner: owner, Target: r.Path, Key: key, Store: store, Instance: t.Instance, Revision: t.Revision, Plan: t.Plan}
		}
		j.Updated = now
		if e = s.saveJob(k, j); e != nil {
			return a, e
		}
		a.ID = hexID()
		if j.Kind == "import" {
			a.Tasks = []taskView{{ID: j.ID}}
		}
		s.touch(k, a.ID)
		return a, nil
	}
	if !exists || j.Abandoned != 0 || !s.lease(k, t.Lease) {
		if r.Op == "task-close" && !exists {
			return a, nil
		}
		return a, fault("expired", "写入租约已失效，未发布。请检查 pending")
	}
	switch r.Op {
	case "task-renew":
		s.touch(k, t.Lease)
		if now-j.Updated > 1800 {
			j.Updated = now
			return a, s.saveJob(k, j)
		}
		return a, nil
	case "task-stage":
		if !strings.HasPrefix(r.Path, b.home()+"/.bucketport-work/") || !validDigest(strings.TrimPrefix(r.Path, b.home()+"/.bucketport-work/"), 16) || j.Stage != "" && j.Stage != key {
			return a, fail("invalid staging prefix")
		}
		j.Stage = key
		return a, s.saveJob(k, j)
	case "task-close":
		delete(s.leases[k], t.Lease)
		if s.busy(k) {
			if r.Overwrite && j.Kind == "import" {
				j.Published = true
				return a, s.saveJob(k, j)
			}
			return a, nil
		}
		delete(s.leases, k)
		if r.Overwrite || j.Published {
			return a, s.saveJob(k, siteJob{})
		}
		j.Updated = now
		return a, s.saveJob(k, j)
	case "task-publish":
		if j.Kind == "reindex" || j.Key != key || j.Store == "" || s.state.Roots[key] != j.Store || len(r.Body) > 16<<20 || s.sweeping[key] {
			return a, fault("conflict", "发布目标已变化")
		}
		m, err := parsePublication(r.Body, r.Path, j.Revision)
		if err != nil || m.Generation != j.ID || m.Instance != j.Instance || m.Format != portableFormat || j.Kind == "import" && imagePlan(m) != j.Plan {
			return a, fail("发布内容与登记任务不符")
		}
		c, root := s.internal(key, j.Store)
		var previous dsManifest
		if j.Revision > 0 {
			last, err := latestPublication(c, root)
			previous = last
			if err != nil {
				return a, err
			}
			if last.Instance != j.Instance || last.Revision+1 != j.Revision && last.Generation != j.ID {
				return a, fault("conflict", "目标已变化")
			}
		}
		_, e = c.dsPut(publicationKey(root, j.Revision), r.Body)
		if e == nil {
			s.meter.publish(s.prefix+key+"/", previous, m)
		}
		return a, e
	}
	return a, fail("unsupported task operation")
}

// Never resolve an arbitrary client path as the service account. These two
// parameters are authenticated physical bindings from a committed snapshot.
func (s *siteCatalog) internal(key, store string) (*Client, string) {
	b := &Backend{cloud: s.c.s.(*Backend).cloud, homePrefix: s.prefix, name: "collector"}
	if store != "" {
		b.catalog = lockedCatalog{src: s.prefix + key, store: s.prefix + ".bucketport-site/v5/objects/" + store}
	}
	return &Client{s: b, h: b.hello(), jobs: 2, pages: map[string]cachedPage{}}, b.home() + "/" + key
}
func (s *siteCatalog) guard(b *Backend, r Request) error {
	target := r.Path
	switch r.Op {
	case "copy":
		target = r.To
	case "part", "parts", "finish", "pack-finish", "abort":
		if r.ID == "" {
			return fail("missing upload ID")
		}
		key := jobKey(b.hello().Realm, digestID("upload", r.ID)[:32])
		s.Lock()
		j, known := s.state.Jobs[key]
		if known && (j.Target != r.Path || j.Abandoned != 0 && r.Op != "abort") {
			s.Unlock()
			return fault("expired", "上传已放弃")
		}
		if known && r.Op != "abort" {
			s.touch(key, uploadLease(r, r.ID))
		}
		s.Unlock()
		if r.Op != "finish" && r.Op != "pack-finish" {
			return nil
		}
	case "put", "start", "delete":
	default:
		return nil
	}
	if !hiddenDatasetPath(target) {
		return nil
	}
	target = strings.TrimSuffix(target, "/")
	if r.Op != "delete" && (strings.HasSuffix(target, "/"+datasetMarker) || strings.Contains(target, "/"+datasetObjects+"/revisions/")) {
		return fault("denied", "描述文件只能由站点服务发布")
	}
	root, _, found := strings.Cut(target, "/"+datasetObjects+"/")
	if !found {
		root = path.Dir(target)
	}
	raw := *b
	raw.catalog = nil
	k, e := raw.resolve(root, true, false)
	if e != nil {
		return e
	}
	k = strings.TrimPrefix(k, s.prefix)
	s.RLock()
	defer s.RUnlock()
	if s.sweeping[k] {
		return fault("conflict", "站点正在核验此 bundle")
	}
	if s.blocked(k) || r.Op != "delete" && found && s.state.Roots[k] != "" {
		if r.Task == nil {
			return fault("conflict", "bundle 写入中")
		}
		id := jobKey(b.hello().Realm, r.Task.ID)
		j := s.state.Jobs[id]
		if j.Key != k || j.Store == "" || j.Store != s.state.Roots[k] || j.Abandoned != 0 || !s.lease(id, r.Task.Lease) {
			return fault("expired", "写入租约已失效")
		}
	}
	return nil
}
func (s *siteCatalog) multipart(b *Backend, r Request, id string) error {
	owner := b.hello().Realm
	if r.Op != "start" {
		id = r.ID
	}
	k := jobKey(owner, digestID("upload", id)[:32])
	var physical string
	if r.Op == "start" {
		var e error
		physical, e = b.resolve(r.Path, true, false)
		if e != nil {
			return e
		}
	}
	s.Lock()
	defer s.Unlock()
	delete(s.leases, k)
	if r.Op != "start" {
		if _, ok := s.state.Jobs[k]; !ok {
			return nil
		}
		return s.saveJob(k, siteJob{})
	}
	j := siteJob{Owner: owner, ID: digestID("upload", id)[:32], Target: r.Path, Key: physical, Kind: "upload", Updated: time.Now().Unix(), Upload: id}
	if validDigest(r.PackID, 16) && !within(r.Path, path.Join(b.home(), packSpace)) {
		home := strings.TrimPrefix(b.homePrefix, s.prefix)
		if !safeRelative(strings.TrimSuffix(home, "/")) {
			return fail("invalid pack workspace")
		}
		j.Stage = path.Join(home, packSpace, digestID(r.Path))
		j.Plan = r.PackID
	}
	if r.Task != nil && validDigest(r.Task.Group, 16) {
		j.Group = r.Task.Group
	}
	s.touch(k, uploadLease(r, id))
	return s.saveJob(k, j)
}

func uploadLease(r Request, fallback string) string {
	if r.Task != nil && validDigest(r.Task.Lease, 16) {
		return r.Task.Lease
	}
	return fallback
}
