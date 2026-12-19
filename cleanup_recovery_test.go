package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func cleanupFixture(t *testing.T) (*Client, string, string) {
	t.Helper()
	c, _ := fetchFixture(t, 1, 0, zeroSource(1))
	d, e := os.OpenRoot(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer d.Close()
	dst := filepath.Join(d.Name(), "test")
	src := "/home/alice/sample"
	journal := c.state("downloads", src, dst, "tag", "v", "time")
	part := ".bucketport-" + filepath.Base(journal) + ".part"
	expected := downloadState{Pending: locator{Source: src, Tag: "tag", Version: "v", Modified: "time"}, ObjectID: digestID("sample"), Partial: filepath.Join(d.Name(), part), Target: dst}
	if _, e = prepareDownload(d, part, part+".resume", journal, expected); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(expected.Partial, []byte("unfinished"), 0600); e != nil {
		t.Fatal(e)
	}
	return c, journal, expected.Partial
}

func TestCleanupContinuesPastBadRecords(t *testing.T) {
	c, journal, part := cleanupFixture(t)
	bad := c.state("streams", "broken")
	if e := writeAtomic(bad, []byte("{"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := writeAtomic(filepath.Join(c.checkpointBase(), "uploads"), []byte("not a directory"), 0600); e != nil {
		t.Fatal(e)
	}
	v, e := c.cleanup(options{b: map[string]bool{"dry-run": true}})
	if e != nil || v.(cleanupSummary).Retained != 2 || v.(cleanupSummary).Stopped != 1 || !present(part) {
		t.Fatal(v, e)
	}
	v, e = c.cleanup(options{b: map[string]bool{"yes": true}})
	if e == nil || v.(cleanupSummary).Retained != 2 || v.(cleanupSummary).Removed != 1 || present(journal) || present(part) || !present(bad) {
		t.Fatal(v, e)
	}
}

func TestCleanupMissingSidecar(t *testing.T) {
	for _, replace := range []bool{false, true} {
		c, journal, part := cleanupFixture(t)
		if e := os.Remove(part + ".resume"); e != nil {
			t.Fatal(e)
		}
		if replace {
			if e := os.Rename(part, part+".prev"); e != nil {
				t.Fatal(e)
			}
			if e := os.WriteFile(part, []byte("replacement"), 0600); e != nil {
				t.Fatal(e)
			}
		}
		v, e := c.cleanup(options{b: map[string]bool{"yes": true}})
		if replace {
			b, er := os.ReadFile(part)
			if e == nil || er != nil || string(b) != "replacement" || !present(journal) || v.(cleanupSummary).Failed != 1 {
				t.Fatal(v, e, er)
			}
		} else if e != nil || v.(cleanupSummary).Removed != 1 || present(journal) || present(part) {
			t.Fatal(v, e)
		}
	}
}

type abortMemberReader struct{ written bool }

func (r *abortMemberReader) Read(b []byte) (int, error) {
	if r.written {
		os.Exit(46)
	}
	r.written = true
	return copy(b, "partial"), nil
}
func TestCleanupInterruptedMember(t *testing.T) {
	if out := os.Getenv("BP_TEST_RESTORE_ABORT"); out != "" {
		dir, e := os.OpenRoot(out)
		if e != nil {
			t.Fatal(e)
		}
		defer dir.Close()
		c := &Client{h: Hello{Realm: os.Getenv("BP_TEST_REALM")}}
		e = c.publishStreamMember(dir, "large", restoreMember{Size: 5 << 20, Mode: 0600}, &abortMemberReader{}, false, false)
		t.Fatal("failed to abort", e)
	}
	c, _ := fetchFixture(t, 1, 0, zeroSource(1))
	out := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCleanupInterruptedMember$")
	cmd.Env = append(os.Environ(), "BP_TEST_RESTORE_ABORT="+out, "BP_TEST_REALM="+c.h.Realm)
	data, err := cmd.CombinedOutput()
	if x, ok := err.(*exec.ExitError); !ok || x.ExitCode() != 46 {
		t.Fatal(err, string(data))
	}
	records, e := checkpointFiles(c.checkpointBase(), false)
	if e != nil || len(records) != 1 {
		t.Fatal(records, e)
	}
	var cp downloadState
	if e = readJSON(records[0], &cp); e != nil || !present(cp.Partial) {
		t.Fatal(cp, e)
	}
	release, e := checkpointLock(records[0])
	if e != nil {
		t.Fatal(e)
	}
	v, e := c.cleanup(options{b: map[string]bool{"yes": true}})
	release()
	if e != nil || v.(cleanupSummary).Busy != 1 || !present(cp.Partial) {
		t.Fatal(v, e)
	}
	v, e = c.cleanup(options{b: map[string]bool{"yes": true}})
	if e != nil || v.(cleanupSummary).Removed != 1 || present(cp.Partial) || present(records[0]) {
		t.Fatal(v, e)
	}
}

func TestCleanupDetachedIndex(t *testing.T) {
	c, _ := fetchFixture(t, 1, 0, zeroSource(1))
	p := syncPlan{owner: c, op: "cp", from: syncEnd{root: "source"}, to: syncEnd{root: "dest"}}
	j, e := p.openJournal(p.to, true, false, false)
	if e != nil {
		t.Fatal(e)
	}
	j.started = true
	if e = j.close(false); e != nil {
		t.Fatal(e)
	}
	changed := j.state
	changed.ID = hexID()
	if e = writeJSON(j.path, changed); e != nil {
		t.Fatal(e)
	}
	if reopened, err := p.openJournal(p.to, true, false, false); err == nil {
		reopened.close(false)
		t.Fatal("resumed with a different index owner")
	}
	if !present(j.index) || !present(j.path) {
		t.Fatal("discarded mismatched transfer records")
	}
	if e = os.Remove(j.path); e != nil {
		t.Fatal(e)
	}
	another := *c
	another.h.Realm = "unrelated"
	v, e := another.cleanup(options{b: map[string]bool{"yes": true}})
	if e != nil || v.(cleanupSummary).Removed != 0 || !present(j.index) {
		t.Fatal(v, e)
	}
	release, e := checkpointLock(j.path)
	if e != nil {
		t.Fatal(e)
	}
	v, e = c.cleanup(options{b: map[string]bool{"yes": true}})
	release()
	if e != nil || v.(cleanupSummary).Busy != 1 || !present(j.index) {
		t.Fatal(v, e)
	}
	rows, e := c.tasks(false)
	if e != nil || len(rows) != 1 || rows[0].Kind != "orphan-index" {
		t.Fatal(rows, e)
	}
	if e = writeJSON(j.path, j.state); e != nil {
		t.Fatal(e)
	}
	if e = c.discardGroup(rows[0], false); e == nil || !present(j.index) {
		t.Fatal("removed a reattached index", e)
	}
	if e = os.Remove(j.path); e != nil {
		t.Fatal(e)
	}
	v, e = c.cleanup(options{b: map[string]bool{"yes": true}})
	if e != nil || v.(cleanupSummary).Removed != 1 || present(j.index) {
		t.Fatal(v, e)
	}
}

func TestCleanupDamagedDetachedIndex(t *testing.T) {
	c, _, part := cleanupFixture(t)
	index := c.state("transfer-index", digestID("old"))
	if e := writeAtomic(index, []byte("damaged index"), 0600); e != nil {
		t.Fatal(e)
	}
	v, e := c.cleanup(options{b: map[string]bool{"yes": true}})
	if e == nil || v.(cleanupSummary).Retained != 1 || v.(cleanupSummary).Removed != 1 || present(part) || !present(index) {
		t.Fatal(v, e)
	}
}
