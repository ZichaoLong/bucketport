package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSiteCatalogIsolation(t *testing.T) {
	b := testBackend()
	s := &siteCatalog{prefix: b.cloud.profile.Prefix, state: siteSnapshot{Roots: map[string]string{"public/pkg": "server-key"}}}
	b.catalog = s
	k, err := b.resolve("/public/pkg/"+datasetObjects+"/store/id", false, false)
	if err != nil || !strings.HasPrefix(k, s.prefix+".bucketport-site/v5/objects/server-key/") {
		t.Fatal(k, err)
	}
	if _, err = b.resolve("/public/pkg/"+datasetObjects+"/store/id", true, false); err == nil {
		t.Fatal("unprivileged write")
	}
	if _, err = b.resolve("/home/other/pkg/"+datasetObjects+"/store/id", false, false); err == nil {
		t.Fatal("unauthorized home")
	}
	if _, err = b.Call(Request{Op: "bundle-move", Path: "/public/pkg", To: b.home() + "/copy"}); err == nil {
		t.Fatal("unprivileged move")
	}
	if _, err = b.resolve("/public/previous/"+datasetObjects+"/store/id", false, false); !isCode(err, "not_found") {
		t.Fatal("unregistered store accessible")
	}
	s.state.Pending = &siteMove{From: "public/pkg"}
	if _, err = b.resolve("/public/pkg/"+datasetObjects+"/store/id", false, false); err == nil {
		t.Fatal("pending path allowed")
	}
}
func TestLiveCatalogRecovery(t *testing.T) {
	profile := os.Getenv("BP_LIVE_CATALOG_PROFILE")
	if profile == "" {
		t.Skip("opt in with an isolated OBS test profile")
	}
	backend, e := personalBackend(profile)
	if e != nil {
		t.Fatal(e)
	}
	cloud := backend.cloud
	prefix := "catalog-test-" + hexID()
	cloud.profile.Prefix += prefix + "/"
	root := &Client{s: backend, h: backend.hello(), jobs: 3}
	defer func() {
		v, e := root.walk(backend.home() + "/" + prefix)
		if e == nil {
			_, e = root.deleteKeys(v)
		}
		if e != nil {
			t.Error(e)
		}
	}()
	boot := func(dir string) *siteCatalog {
		cat, e := openCatalog(cloud, "realm", dir, nil)
		if e != nil {
			t.Fatal(e)
		}
		return cat
	}
	dir := t.TempDir()
	s := boot(dir)
	sm := siteMembers{catalog: s, dir: dir, lookup: func(uid uint32) (string, error) {
		if uid == 0 {
			return "root", nil
		}
		return "reader", nil
	}}
	login := func(uid uint32) *Client {
		b, e := sm.member(cloud, uid)
		if e != nil {
			t.Fatal(e)
		}
		c, e := client(b, entry{Profile: profile})
		if e != nil {
			t.Fatal(e)
		}
		c.checkpoints = t.TempDir()
		return c
	}
	c, r := login(0), login(23)
	checkLiveTaskRecovery(t, s, c, login(0), r)
	run := func(c *Client, a ...string) any {
		o, p, e := parse(append(a, "--json"))
		if e != nil {
			t.Fatal(e)
		}
		v, e := c.cmd(p, o)
		if e != nil {
			t.Fatal(a[0], e)
		}
		return v
	}
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "x"), []byte("alpha"), 0600)
	made := run(c, "bundle", "create", "local:"+src, "obs:demo").(map[string]any)
	run(c, "bundle", "reindex", "obs:demo")
	os.WriteFile(filepath.Join(src, "y"), []byte("beta"), 0600)
	run(c, "bundle", "append", "local:"+src, "obs:demo")
	v := run(c, "mv", "obs:demo", "obs:/public/shared").(map[string]any)
	if v["instance"] != made["instance"] || v["route"] != "metadata" {
		t.Fatal("full copy")
	}
	run(r, "bundle", "verify", "obs:/public/shared", "--checksum-data")
	d, e := openDataset(r, "/public/shared", nil, nil)
	if e != nil {
		t.Fatal(e)
	}
	oldKey := dsBlobPath(d.m.storage(d.root), "pages", d.m.Root.Hash)
	if _, e = r.stat(oldKey); e != nil {
		t.Fatal(e)
	}
	run(c, "mv", "obs:/public/shared", "obs:/home/reader/taken")
	if _, e = r.stat(oldKey); !isCode(e, "not_found") {
		t.Fatal("old path still active", e)
	}
	// Simulate shutdown after durable intent and target marker creation.
	from := strings.TrimPrefix(r.s.(*Backend).homePrefix, cloud.profile.Prefix) + "taken"
	to := "public/recovered"
	marker, e := cloud.head(cloud.profile.Prefix + from + "/" + datasetMarker)
	if e != nil {
		t.Fatal(e)
	}
	next := s.state
	next.Pending = &siteMove{From: from, To: to, ID: next.Roots[from], Marker: marker}
	if !validDigest(next.Pending.ID, 16) {
		t.Fatal("missing registry key")
	}
	if e = s.commit(next); e != nil {
		t.Fatal(e)
	}
	if e = cloud.copyFrom(cloud, cloud.profile.Prefix+from+"/"+datasetMarker, cloud.profile.Prefix+to+"/"+datasetMarker, marker, false); e != nil {
		t.Fatal(e)
	}
	if e = s.db.Close(); e != nil {
		t.Fatal(e)
	}
	empty := t.TempDir()
	if x, e := openCatalog(cloud, "realm", empty, nil); e == nil {
		x.db.Close()
		t.Fatal("accepted missing homes")
	}
	state, e := loadSnapshot(siteClient(cloud), "realm")
	if e != nil {
		t.Fatal(e)
	}
	for key, x := range state.Homes {
		if err := writeJSON(filepath.Join(empty, key+".json"), x); err != nil {
			t.Fatal(err)
		}
	}
	s = boot(empty)
	defer s.db.Close()
	sm.catalog = s
	sm.dir = empty
	r = login(23)
	run(r, "bundle", "verify", "obs:/public/recovered", "--checksum-data")
	if _, e = r.stat(publicationKey(r.h.Home+"/taken", 0)); !isCode(e, "not_found") {
		t.Fatal("pending source survived", e)
	}
	c = login(0)
	run(c, "rm", "-r", "obs:/public/recovered")
	run(c, "rm", "-r", "obs:fence-test")
	if len(s.state.Roots) != 0 {
		t.Fatal("catalog leak")
	}
}

// An explicit, paid boundary test. It runs only with a disposable child
// prefix under a configured Linux site and never touches the running daemon.
func TestLiveVolumeBoundary(t *testing.T) {
	if os.Getenv("BP_LIVE_VOLUME_TEST") != "8GiB" {
		t.Skip("requires explicit OBS volume test opt-in")
	}
	var cfg Site
	if err := readJSON(siteConfig, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Store.Prefix += "bp-volume-test-" + hexID() + "/"
	cloud, e := openCloud(cfg.Store, cfg.Identity, true)
	if e != nil {
		t.Fatal(e)
	}
	b := &Backend{cloud: cloud, name: "volume", homePrefix: cfg.Store.Prefix}
	c, e := client(b, entry{Profile: "test"})
	if e != nil {
		t.Fatal(e)
	}
	c.checkpoints = t.TempDir()
	defer func() {
		v, e := c.walk(b.home())
		if e == nil {
			_, e = c.deleteKeys(v)
		}
		if e != nil {
			t.Error(e)
		} else {
			t.Log("cleaned objects", len(v))
		}
	}()
	dir := t.TempDir()
	file, e := os.Create(filepath.Join(dir, "payload"))
	if e != nil {
		t.Fatal(e)
	}
	const size = 132 * 64 << 20
	if e = file.Truncate(size); e != nil {
		t.Fatal(e)
	}
	for i := range 132 {
		if _, e = file.WriteAt([]byte{byte(i + 1)}, int64(i)<<26); e != nil {
			t.Fatal(e)
		}
	}
	file.Close()
	run := func(a ...string) map[string]any {
		o, p, e := parse(append(a, "--json"))
		if e != nil {
			t.Fatal(e)
		}
		v, e := c.cmd(p, o)
		if e != nil {
			t.Fatal(a[1], e)
		}
		r := v.(map[string]any)
		t.Log(a[1], r)
		return r
	}
	disk := "local:" + t.TempDir()
	v := run("bundle", "create", "local:"+dir, "obs:source", "--shard-mib", "64")
	plan := run("bundle", "export", "obs:source", disk, "--dry-run")
	if plan["volumes"] != 2 {
		t.Fatal("expected 2 volumes")
	}
	for _, n := range []string{"2", "1"} {
		run("bundle", "export", "obs:source", disk, "--volumes", n)
		r := run("bundle", "import", disk, "obs:copy", "--volumes", n)
		if r["published"] != (n == "1") {
			t.Fatal("wrong publication")
		}
		if n == "2" {
			if _, err := latestPublication(c, c.h.Home+"/copy"); !isCode(err, "not_found") {
				t.Fatal("premature publication")
			}
			if r = run("pending", "show", "obs:copy"); r["missing_volumes"] != "1" {
				t.Fatal("missing status")
			}
			c.checkpoints = t.TempDir()
		}
	}
	if r := run("bundle", "verify", "obs:copy", "--checksum-data"); r["data_version"] != v["data_version"] || r["verified_bytes"] != int64(size) {
		t.Fatal("version mismatch")
	}
}
