package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCleanupIndependentUIDs(t *testing.T) {
	accounts := []string{"0", "1001", "1002"}
	inspect := func(uid string) (pendingList, error) {
		if uid == "1001" {
			return nil, errors.New("bad user storage")
		}
		return pendingList{{worker: uid, Kind: "download"}}, nil
	}
	rows, e := combineManagedTasks(accounts, "", "", inspect)
	if e != nil || len(rows) != 3 || rows[1].Kind != "retained" || rows[2].worker != "1002" {
		t.Fatal(rows, e)
	}
	if _, e = combineManagedTasks(accounts, "1001", "id", inspect); e == nil {
		t.Fatal("discard reported a false success")
	}
	if rows, e = combineManagedTasks(accounts, "1002", "id", inspect); e != nil || len(rows) != 1 || rows[0].worker != "1002" {
		t.Fatal(rows, e)
	}
}

func TestCleanupDeferredCollector(t *testing.T) {
	isolated(t)
	b := testBackend()
	owner := b.hello().Realm
	id := hexID()
	k := jobKey(owner, id)
	job := siteJob{Kind: "bundle", Owner: owner, Target: b.home() + "/d", ID: id, Store: hexID(), Key: "dest", Abandoned: time.Now().Unix()}
	s := &siteCatalog{prefix: b.cloud.profile.Prefix, state: siteSnapshot{Roots: map[string]string{"dest": job.Store}, Jobs: map[string]siteJob{k: job, "other": {Key: "dest", Store: job.Store}}}}
	b.catalog = s
	c, e := client(b, entry{Profile: "system"})
	if e != nil {
		t.Fatal(e)
	}
	if !c.h.Tasks {
		t.Fatal("missing task support")
	}
	v, e := c.cleanup(options{b: map[string]bool{"dry-run": true}})
	if e != nil || v.(cleanupSummary).Reclaiming != 1 || v.(cleanupSummary).Stopped != 0 {
		t.Fatal(v, e)
	}
	var summary cleanupSummary
	rows := pendingList{{Kind: "bundle", children: pendingList{{remote: id}}}}
	if e = c.applyCleanup(rows, false, false, &summary); e != nil || summary.Queued != 1 || summary.Removed != 0 {
		t.Fatal(summary, e)
	}
	other := *b
	other.homePrefix += "other/"
	a, e := other.Call(Request{Op: "task-list"})
	if e != nil || a.Reclaiming != 0 || len(a.Tasks) != 0 {
		t.Fatal(a, e)
	}
}

func TestSiteTaskBoundary(t *testing.T) {
	b := testBackend()
	s := &siteCatalog{prefix: b.cloud.profile.Prefix, state: siteSnapshot{Roots: make(map[string]string), Jobs: make(map[string]siteJob)}}
	b.catalog = s
	other := *b
	other.homePrefix += "other/"
	id := hexID()
	owner := b.hello().Realm
	k := jobKey(owner, id)
	s.state.Jobs[k] = siteJob{Kind: "bundle", Owner: owner, Target: b.home() + "/d", ID: id}
	lease := hexID()
	s.touch(k, lease)
	if v, e := b.Call(Request{Op: "task-list"}); e != nil || len(v.Tasks) != 1 || !v.Tasks[0].Busy {
		t.Fatal(v, e)
	}
	if v, e := other.Call(Request{Op: "task-list"}); e != nil || len(v.Tasks) != 0 {
		t.Fatal(v, e)
	}
	for _, a := range []Request{{Op: "task-discard", ID: id}, {Op: "task-list", Overwrite: true}, {Op: "task-publish", Task: &taskRef{ID: id, Lease: hexID()}, Path: b.home() + "/d"}, {Op: "copy", Path: b.home() + "/other", To: publicationKey(b.home()+"/demo", 1)}, {Op: "put", Path: publicationKey(b.home()+"/demo", 0)}, {Op: "finish", ID: "test", Path: publicationKey(b.home()+"/demo", 0)}, {Op: "pack-finish", ID: "test", Path: publicationKey(b.home()+"/demo", 1)}} {
		if _, e := b.Call(a); e == nil {
			t.Fatal("unexpected access", a.Op)
		}
	}
}
func checkLiveTaskRecovery(t *testing.T, s *siteCatalog, writer, second, other *Client) {
	t.Helper()
	check := func(e error) {
		if e != nil {
			t.Fatal(e)
		}
	}
	dir := t.TempDir()
	root := writer.h.Home + "/fence-test"
	check(os.WriteFile(filepath.Join(dir, "one"), []byte("original"), 0600))
	call := func(c *Client, action string) error {
		o, p, e := parse([]string{"bundle", action, "local:" + dir, "obs:" + root, "--json"})
		check(e)
		_, e = c.cmd(p, o)
		return e
	}
	check(call(writer, "create"))
	check(os.WriteFile(filepath.Join(dir, "two"), []byte("not published"), 0600))
	var late Request
	plain := writer.s
	writer.s = packIntercept{plain, func(r Request) (Answer, error) {
		if r.Op == "task-publish" {
			late = r
			rows, e := second.tasks(false)
			check(e)
			if len(rows) != 1 || !rows[0].Busy {
				t.Fatal("missing busy job", rows)
			}
			if e = second.discardJob(r.Task.ID, false); !isCode(e, "busy") {
				t.Fatal("unprotected writer", e)
			}
			if x, err := other.tasks(false); err != nil || len(x) != 0 {
				t.Fatal("leaked to another owner")
			}
			if _, err := second.s.Call(Request{Op: "task-open", Path: root, Task: r.Task}); err == nil {
				t.Fatal("concurrent writer")
			}
			return Answer{}, fail("stop before publication")
		}
		return plain.Call(r)
	}}
	err := call(writer, "append")
	writer.s = plain
	if err == nil || !strings.Contains(err.Error(), "stop before publication") {
		t.Fatal(err)
	}
	rows, err := second.tasks(false)
	check(err)
	if len(rows) != 1 || rows[0].Busy {
		t.Fatal(rows)
	}
	check(second.discardGroup(rows[0], false))
	if _, e := plain.Call(late); !isCode(e, "expired") {
		t.Fatal("late write", e)
	}
	if _, e := second.s.Call(Request{Op: "task-open", Path: root, Task: late.Task}); e == nil {
		t.Fatal("resurrected abandoned task")
	}
	m, err := latestPublication(second, root)
	check(err)
	if m.Files != 1 || m.Revision != 0 {
		t.Fatal(m.Files)
	}
	key := jobKey(writer.h.Realm, late.Task.ID)
	j := s.state.Jobs[key]
	inner, place := s.internal(j.Key, j.Store)
	body := []byte("late unsigned input from test")
	orphan := dsBlobPath(m.storage(place), "shards", dsHash(body))
	_, err = inner.dsPut(orphan, body)
	check(err)
	check(s.collect(key))
	if _, e := inner.stat(orphan); !isCode(e, "not_found") {
		t.Fatal("late object not swept", e)
	}
	d, e := openDataset(second, root, nil, nil)
	check(e)
	_, e = d.verify(true)
	check(e)
	_, e = writer.cleanup(options{b: map[string]bool{"yes": true}})
	check(e)
	check(call(writer, "append"))
	if m, e = latestPublication(second, root); e != nil || m.Files != 2 {
		t.Fatal(m.Files, e)
	}
	check(s.collect(key))
	d, e = openDataset(second, root, nil, nil)
	check(e)
	_, e = d.verify(true)
	check(e)
	// A second client can close the tar inventory without access to the first client's files.
	src := writer.h.Home + "/tar-input"
	dst := writer.h.Home + "/cancel.tar"
	_, e = writer.dsPut(src+"/one", []byte("hello"))
	check(e)
	writer.s = packIntercept{plain, func(r Request) (Answer, error) {
		if r.Op == "part" && r.Path == dst {
			return Answer{}, fail("paused archive")
		}
		return plain.Call(r)
	}}
	o, p, e := parse([]string{"tar", "-cf", "obs:" + dst, "-C", "obs:" + src, ".", "--json"})
	check(e)
	_, err = writer.cmd(p, o)
	writer.s = plain
	if err == nil || !strings.Contains(err.Error(), "paused archive") {
		t.Fatal(err)
	}
	rows, err = writer.tasks(false)
	check(err)
	if len(rows) != 1 || rows[0].Busy {
		t.Fatal("archive grouping", rows)
	}
	remote, err := second.tasks(false)
	check(err)
	if len(remote) != 1 || remote[0].Busy {
		t.Fatal("remote archive", remote)
	}
	check(second.discardGroup(remote[0], false))
	_, err = writer.cleanup(options{b: map[string]bool{"yes": true}})
	check(err)
	stats, err := writer.walk(writer.h.Home + "/" + packSpace + "/" + digestID(dst) + "/work")
	check(err)
	if len(stats) != 0 {
		t.Fatal("unclean archive inventory")
	}

}
