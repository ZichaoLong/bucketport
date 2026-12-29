package main

import (
	"log"
	"maps"
	"path"
	"strings"
	"time"
)

// First fence the writer in the durable catalog. A sweep can be repeated after
// a crash, an ambiguous OBS response or a late, previously signed PUT.
func (s *siteCatalog) discard(k string) error {
	s.Lock()
	if s.stopped {
		s.Unlock()
		return fail("站点任务登记不可用")
	}
	j, found := s.state.Jobs[k]
	if !found {
		s.Unlock()
		return nil
	}
	if s.busy(k) {
		s.Unlock()
		return fault("busy", "任务正在运行")
	}
	if j.Abandoned == 0 {
		j.Abandoned = time.Now().Unix()
		if e := s.saveJob(k, j); e != nil {
			s.Unlock()
			return e
		}
	}
	delete(s.leases, k)
	s.Unlock()
	return s.collect(k)
}
func (s *siteCatalog) collect(k string) error {
	s.Lock()
	if s.stopped {
		s.Unlock()
		return fail("站点任务登记不可用")
	}
	j, ok := s.state.Jobs[k]
	if !ok || j.Abandoned == 0 || s.busy(k) {
		s.Unlock()
		return nil
	}
	if s.sweeping == nil {
		s.sweeping = map[string]bool{}
	}
	if s.sweeping[j.Key] || j.Store != "" && s.blocked(j.Key) {
		s.Unlock()
		return nil
	}
	// Revalidate the physical binding, including a move that raced the sweep.
	if j.Store != "" {
		for name, id := range s.state.Roots {
			if id == j.Store {
				j.Key = name
				break
			}
		}
		if s.blocked(j.Key) || s.state.Pending != nil {
			s.Unlock()
			return nil
		}
	}
	s.sweeping[j.Key] = true
	defer func() { s.Lock(); delete(s.sweeping, j.Key); s.Unlock() }()
	attached := s.state.Roots[j.Key] == j.Store
	s.Unlock()
	c, root := s.internal(j.Key, j.Store)
	if j.Upload != "" {
		if !strings.HasPrefix(j.Key, s.prefix) || !validID(j.Upload) {
			return fail("invalid upload receipt")
		}
		if e := s.c.s.(*Backend).cloud.abort(j.Key, j.Upload); e != nil && !isCode(e, "not_found") {
			return e
		}
		if j.Stage != "" {
			if err := s.closePack(c, j); err != nil {
				return err
			}
		}
	} else {
		if !validDigest(j.Store, 16) || !validDigest(j.Instance, 16) || !safeRelative(j.Key) {
			return fail("invalid collector binding")
		}
		if _, err := s.c.dsPut(catalogHome+"/cancelled/"+k, []byte("cancelled")); err != nil {
			return err
		}
		if j.Stage != "" {
			if !safeRelative(j.Stage) || !strings.HasSuffix(path.Dir(j.Stage), "/.bucketport-work") || !validDigest(path.Base(j.Stage), 16) {
				return fail("invalid task stage")
			}
			if _, err := c.removePrivateTree(c.h.Home + "/" + j.Stage); err != nil {
				return err
			}
		}
		if attached {
			published, err := collectInstance(c, root, j)
			if err != nil {
				return err
			}
			if !published {
				// Detach an unpublished namespace, so a late PUT cannot reach a new job.
				s.Lock()
				if !s.stopped && s.state.Roots[j.Key] == j.Store {
					next := s.state
					next.Roots = maps.Clone(next.Roots)
					delete(next.Roots, j.Key)
					err = s.commit(next)
				} else {
					err = fail("collector binding changed")
				}
				s.Unlock()
				if err != nil {
					return err
				}
				attached = false
			}
		}
		if !attached {
			// The old generated store is no longer reachable through any virtual path.
			// No user-supplied prefix is ever passed to the deletion routine.
			if _, e := s.c.removePrivateTree(path.Join(catalogHome, "objects", j.Store, datasetObjects)); e != nil {
				return e
			}
		}
	}
	// Keep the tombstone through the longest client HTTP timeout and ticket TTL.
	if (j.Upload == "" || j.Stage != "") && time.Since(time.Unix(j.Abandoned, 0)) < transferTicketTTL+24*time.Hour {
		return nil
	}
	s.Lock()
	defer s.Unlock()
	if s.state.Jobs[k].Abandoned != j.Abandoned {
		return nil
	}
	return s.saveJob(k, siteJob{})
}
func collectInstance(c *Client, root string, j siteJob) (bool, error) {
	latest, e := latestPublication(c, root)
	if isCode(e, "not_found") {
		if j.Revision != 0 {
			return false, fail("cannot confirm previous publication")
		}
		return false, nil
	}
	if e != nil {
		return true, e
	}
	if latest.Instance != j.Instance {
		return true, fail("bundle instance changed")
	}
	refs := map[string]bool{}
	storage := latest.storage(root)
	for n := latest.Revision; n >= 0; n-- {
		m := latest
		if n != latest.Revision {
			m, e = readPublication(c, root, n)
			if e != nil {
				return true, e
			}
		}
		if m.Instance != latest.Instance {
			return true, fail("inconsistent bundle lineage")
		}
		d := dsRead{client: c, root: root, m: m, pages: newPageCache(32 << 20)}
		parts, err := d.imageParts()
		if err != nil {
			return true, err
		}
		for _, v := range parts {
			refs[v.key(storage)] = true
		}
		cache, err := d.cachedMap()
		if err != nil {
			return true, err
		}
		if cache != nil {
			for _, p := range cache.Blocks {
				refs[dsBlobPath(storage, "pages", p.Hash)] = true
			}
		}
	}
	var trash []string
	e = c.walkEntries(storage, func(k string, i Info) error {
		if !refs[k] && !i.Dir && validDigest(path.Base(k), 32) {
			for _, kind := range []string{"pages", "shards", "samples"} {
				if k == dsBlobPath(storage, kind, path.Base(k)) {
					trash = append(trash, k)
				}
			}
		}
		return nil
	})
	if e != nil {
		return true, e
	}
	current, e := latestPublication(c, root)
	if e != nil {
		return true, e
	}
	if current.Generation != latest.Generation {
		return true, fail("publication changed")
	}
	_, e = c.deleteKeys(trash)
	return true, e
}
func (s *siteCatalog) startCollector() func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		timer := time.NewTimer(15 * time.Second)
		defer timer.Stop()
		for {
			select {
			case <-stop:
				return
			case <-timer.C:
				var keys []string
				stale := 0
				s.RLock()
				for k, j := range s.state.Jobs {
					if j.Abandoned != 0 {
						keys = append(keys, k)
					} else if !s.busy(k) && time.Since(time.Unix(j.Updated, 0)) > 30*24*time.Hour {
						stale++
					}
				}
				s.RUnlock()
				if stale > 0 {
					log.Printf("inactive transfer tasks over 30 days: %d", stale)
				}
				for _, k := range keys {
					if e := s.collect(k); e != nil {
						log.Printf("collection retained task %.12s for retry", k)
					}
				}
				timer.Reset(30 * time.Minute)
			}
		}
	}()
	return func() { close(stop); <-done }
}

// Archive inventory lives under the initiating account, even for a shared target.
// Never interpret the source directory in an untrusted inventory as a deletion key.
func (s *siteCatalog) closePack(c *Client, j siteJob) error {
	if !safeRelative(j.Stage) || !validDigest(j.Plan, 16) || path.Base(path.Dir(j.Stage)) != packSpace || path.Base(j.Stage) != digestID(j.Target) {
		return fail("invalid pack binding")
	}
	home := path.Dir(path.Dir(j.Stage))
	b := s.c.s.(*Backend)
	if digestID(locationID(b.cloud.profile), s.prefix+home+"/") != j.Owner {
		return fail("invalid pack owner")
	}
	base := path.Join(c.h.Home, j.Stage)
	job := packJob{Client: c, packRun: packRun{Target: j.Target, Generation: j.Plan, Upload: j.Upload}, base: base}
	var receipt packReceipt
	done, e := c.packRecord(job.closed(), &receipt)
	if e != nil {
		return e
	}
	if done {
		if receipt.Path != j.Target {
			return fail("unexpected tar target")
		}
		return job.cleanWork()
	}
	pg, e := c.list(path.Join(base, "runs"), "", 1, true)
	if e != nil || len(pg.Entries) == 0 {
		return e
	}
	if !safeName(pg.Entries[0].Key) {
		return fail("unexpected run slot")
	}
	var slot packRun
	present, e := c.packRecord(path.Join(base, "runs", pg.Entries[0].Key), &slot)
	if e != nil || !present || slot.Upload != j.Upload || slot.Generation != j.Plan || slot.Target != j.Target {
		return e
	}
	job.packRun = slot
	current, e := b.cloud.head(j.Key)
	if e == nil && current.PackID == j.Plan {
		_, e = job.published(current)
		return e
	}
	if e != nil && !isCode(e, "not_found") {
		return e
	}
	_, e = job.closeWith(packReceipt{Path: j.Target, Aborted: true})
	return e
}
