package main

// Station logical usage is a disposable estimate, never an authorization or quota.
// Meter keys below are already resolved physical bindings, never client-supplied roots.
import (
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

type usageRow struct {
	Path       string `json:"path"`
	Bytes      int64  `json:"bytes"`
	Files      int64  `json:"files"`
	Calibrated int64  `json:"calibrated_at,omitempty"`
	Changed    int64  `json:"updated_at,omitempty"`
	Stale      bool   `json:"needs_refresh"`
}

type usageReport []usageRow

func (rows usageReport) print() {
	fmt.Println("逻辑用量估算 · 含当前 bundle 内容 · 不含内部副本及历史分片")
	for _, v := range rows {
		date := "尚未校准"
		if v.Calibrated != 0 {
			date = time.Unix(v.Calibrated, 0).Format("2006-01-02 15:04")
		}
		flag := ""
		if v.Stale {
			flag = " · 待校准"
		}
		value := fmt.Sprintf("%12s %10d 个文件", readableSize(v.Bytes), v.Files)
		if v.Calibrated == 0 {
			value = "        未知                    "
		}
		fmt.Printf("%s   %s   %s%s\n", value, date, safeLabel(v.Path), flag)
	}
	fmt.Println("手动校准会列举 OBS 对象。可用 bucketport site usage refresh obs:/home/账户")
}

func siteUsage(args []string, refresh bool) (any, error) {
	if len(args) > 1 {
		return nil, fail("expected at most one station root")
	}
	p := ""
	if len(args) == 1 {
		p = strings.TrimPrefix(args[0], "obs:")
		if !strings.HasPrefix(p, "/") {
			return nil, fail("expected an absolute station root")
		}
	}
	s, e := socketSession(siteSocket)
	if e != nil {
		return nil, e
	}
	defer s.Close()
	op := "site-usage"
	if refresh {
		op += "-refresh"
	}
	a, e := s.Call(Request{Op: op, Path: p})
	if e != nil {
		return nil, e
	}
	if len(a.Totals) == 0 {
		return nil, fail("station usage unavailable")
	}
	return a.Totals, nil
}

type usageCache struct {
	Roots   map[string]usageRow
	Bundles map[string]duCount
}

type observation struct {
	old     duCount
	known   bool
	pending bool
	sha     string
}
type siteMeter struct {
	mu              sync.Mutex
	disk            sync.Mutex
	refresh         sync.Mutex
	file            string
	prefix          string
	cache           usageCache
	seen            map[string]observation
	seq             map[string]uint64
	revision, saved uint64
}

func newMeter(file, prefix string) *siteMeter {
	m := &siteMeter{file: file, prefix: prefix, seen: map[string]observation{}, seq: map[string]uint64{}}
	var c usageCache
	if file != "" && readJSON(file, &c) == nil && c.Roots != nil && c.Bundles != nil {
		m.cache = c
	} else {
		m.cache = usageCache{map[string]usageRow{}, map[string]duCount{}}
	}
	return m
}

func (m *siteMeter) flush() error {
	m.disk.Lock()
	defer m.disk.Unlock()
	m.mu.Lock()
	rev := m.revision
	if m.saved == rev || m.file == "" {
		m.mu.Unlock()
		return nil
	}
	snapshot := usageCache{maps.Clone(m.cache.Roots), maps.Clone(m.cache.Bundles)}
	m.mu.Unlock()
	if err := writeJSON(m.file, snapshot); err != nil {
		return err
	}
	m.saved = rev
	return nil
}
func (m *siteMeter) run() func() {
	stop := make(chan struct{})
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if m.flush() != nil {
					log.Print("cannot save station usage cache")
				}
			}
		}
	}()
	return func() { close(stop); _ = m.flush() }
}

// All root keys include their trailing slash.
func (m *siteMeter) root(key string) string {
	rel, ok := strings.CutPrefix(key, m.prefix)
	if !ok {
		return ""
	}
	if strings.HasPrefix(rel, "public/") {
		return m.prefix + "public/"
	}
	group, tail, ok := strings.Cut(rel, "/")
	if !ok || (group != "users" && group != "shares") {
		return ""
	}
	id, _, ok := strings.Cut(tail, "/")
	if !ok || id == "" {
		return ""
	}
	return m.prefix + group + "/" + id + "/"
}

func (m *siteMeter) change(root string, old, next duCount, known bool) {
	if root == "" {
		return
	}
	v := m.cache.Roots[root]
	if !known || old.Bytes > v.Bytes || old.Objects > v.Files || old.Bytes < 0 || old.Objects < 0 {
		v.Stale = true
	} else {
		n := duCount{Bytes: v.Bytes - old.Bytes, Objects: v.Files - old.Objects}
		if n.add(next) != nil {
			v.Stale = true
		} else {
			v.Bytes, v.Files = n.Bytes, n.Objects
		}
	}
	if v.Calibrated == 0 {
		v.Stale = true
	}
	v.Changed = time.Now().Unix()
	m.cache.Roots[root] = v
	m.seq[root]++
	m.revision++
}

// A PUT ticket is not a write. Consume at most one delta on a later successful
// OBS stat, reusing the normal upload verification. Retain bounded hints only.
func (m *siteMeter) observe(key string, r Request, a Answer, err error) {
	if m == nil || key == "" || strings.HasSuffix(key, "/") {
		return
	}
	root := m.root(key)
	if root == "" {
		return
	}
	if r.Op == "delete" && err == nil && strings.HasSuffix(key, "/"+datasetMarker) {
		m.mu.Lock()
		defer m.mu.Unlock()
		id := strings.TrimSuffix(key, datasetMarker)
		old, known := m.cache.Bundles[id]
		m.change(root, old, duCount{}, known)
		delete(m.cache.Bundles, id)
		return
	}
	if hiddenDatasetPath(strings.TrimPrefix(key, m.prefix)) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.seen) >= 8192 {
		for k, o := range m.seen {
			if o.pending {
				m.change(m.root(k), duCount{}, duCount{}, false)
			}
		}
		clear(m.seen)
	}
	o := m.seen[key]
	switch r.Op {
	case "stat":
		if r.Expected != nil && r.Expected.Version != "" {
			return
		}
		if isCode(err, "not_found") {
			m.seen[key] = observation{known: true}
			return
		}
		if err != nil || a.Info == nil {
			return
		}
		n := duCount{Bytes: a.Info.Size, Objects: 1}
		if o.pending {
			if o.sha == "" || o.sha == a.Info.SHA {
				m.change(root, o.old, n, o.known)
			} else {
				m.change(root, o.old, n, false)
			}
		}
		m.seen[key] = observation{old: n, known: true}
	case "put", "finish", "pack-finish", "copy":
		if err != nil {
			return
		}
		if !r.Overwrite {
			o = observation{known: true}
		}
		if r.Op == "copy" {
			n := duCount{Bytes: a.Info.Size, Objects: 1}
			m.change(root, o.old, n, o.known)
			m.seen[key] = observation{old: n, known: true}
			return
		}
		o.pending = true
		o.sha = r.SHA
		m.seen[key] = o
		m.seq[root]++
	case "delete":
		if err != nil {
			return
		}
		if r.Expected != nil {
			o = observation{old: duCount{Bytes: r.Expected.Size, Objects: 1}, known: true}
		}
		m.change(root, o.old, duCount{}, o.known)
		delete(m.seen, key)
	}
}

func (m *siteMeter) publish(key string, before, after dsManifest) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	n := duCount{Bytes: after.Bytes, Objects: after.Files}
	old := duCount{Bytes: before.Bytes, Objects: before.Files}
	m.change(m.root(key), old, n, true)
	m.cache.Bundles[key] = n
}
func (m *siteMeter) move(src, dst string, cur dsManifest) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	n := duCount{Bytes: cur.Bytes, Objects: cur.Files}
	from, to := m.root(src), m.root(dst)
	if from != to {
		m.change(from, n, duCount{}, true)
		m.change(to, duCount{}, n, true)
	}
	delete(m.cache.Bundles, src)
	m.cache.Bundles[dst] = n
	m.seq[from]++
	m.seq[to]++
	m.revision++
}

// The refresh builds an independent total. Never publish a partial page or
// overwrite a newer estimate when a concurrent operation has touched this root.
func (m *siteMeter) calibrate(b *Backend, name, key string) error {
	m.mu.Lock()
	start := m.seq[key]
	m.mu.Unlock()
	r := Request{Op: "du", Path: name}
	var total duCount
	bundles := map[string]duCount{}
	for {
		a, e := b.usagePageWithBundles(key, r, bundles)
		if e != nil {
			return e
		}
		if e = total.add(a.duCount); e != nil {
			return e
		}
		if a.Next == "" {
			break
		}
		r.Marker = a.Next
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if start != m.seq[key] {
		return fail("校准时数据发生变化，请重试 %s", name)
	}
	for k := range m.cache.Bundles {
		if strings.HasPrefix(k, key) {
			delete(m.cache.Bundles, k)
		}
	}
	for k := range m.seen {
		if strings.HasPrefix(k, key) {
			delete(m.seen, k)
		}
	}
	maps.Copy(m.cache.Bundles, bundles)
	now := time.Now().Unix()
	m.cache.Roots[key] = usageRow{Bytes: total.Bytes, Files: total.Objects, Calibrated: now, Changed: now}
	m.revision++
	return nil
}

func (m *siteMeter) report(b *Backend, r Request) (usageReport, error) {
	if m == nil || !b.manager() || !b.site {
		return nil, fault("denied", "仅站点 root 可查看或校准全站统计")
	}
	refresh := r.Op == "site-usage-refresh"
	if refresh {
		if !m.refresh.TryLock() {
			return nil, fail("已有校准任务")
		}
		defer m.refresh.Unlock()
	}
	homes, e := b.memberHomes()
	if e != nil {
		return nil, e
	}
	roots := []string{"/public"}
	for k := range b.grants() {
		roots = append(roots, k)
	}
	for _, h := range homes {
		roots = append(roots, "/home/"+h.Key)
	}
	slices.Sort(roots)
	var result usageReport
	for _, name := range slices.Compact(roots) {
		if r.Path != "" && r.Path != name {
			continue
		}
		key, e := b.resolve(name, false, true)
		if e != nil {
			return nil, e
		}
		if refresh {
			if e = m.calibrate(b, name, key); e != nil {
				return nil, e
			}
			if e = m.flush(); e != nil {
				return nil, fail("用量缓存未保存")
			}
		}
		m.mu.Lock()
		v, ok := m.cache.Roots[key]
		m.mu.Unlock()
		v.Path = name
		v.Stale = v.Stale || !ok
		result = append(result, v)
	}
	if len(result) == 0 {
		return nil, fail("请选择一个已登记的个人目录、共享根或 /public")
	}
	return result, nil
}
