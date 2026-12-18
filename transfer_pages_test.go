package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestVerifiedPageReplay(t *testing.T) {
	for _, op := range []string{"cp", "mv"} {
		t.Run(op, func(t *testing.T) {
			m, c := testTransfers(t)
			const prefix = "/home/alice/"
			for _, k := range []string{"one/a", "one/b", "two/z"} {
				m.data[prefix+"src/"+k] = []byte(k)
			}
			args := []string{op, "obs:src", "obs:target", "--jobs", "1"}
			if op == "cp" {
				args = append(args, "-r")
			}
			m.failCopy = prefix + "src/two/z"
			if _, e := v4run(c, args...); e == nil || m.writes != 2 {
				t.Fatal(e, m.writes)
			}
			m.failCopy = ""
			for _, root := range []string{"src/", "target/"} {
				k := prefix + root + "one/a"
				m.data[k] = []byte("other")
				if _, e := v4run(c, args...); e == nil || m.writes != 2 {
					t.Fatal("changed batch reused", root, e)
				}
				m.data[k] = []byte("one/a")
			}
			if got, e := v4run(c, args...); e != nil || got.Resumed != 2 || m.writes != 3 {
				t.Fatal(got, e, m.writes)
			}
			if (m.data[prefix+"src/one/b"] == nil) != (op == "mv") {
				t.Fatal("unexpected source state")
			}
		})
	}
}
func TestPageHashPinsPhysicalIdentity(t *testing.T) {
	p := proofPage{names: []string{"dir/a"}, pairs: []filePair{{Source: fileProof{Mark: &fileMark{Inode: 1}}, Destination: fileProof{Info: Info{Version: "first"}}}}}
	j := transferJournal{}
	p.raw, _ = j.packPage(&p)
	if p.check(true) != nil {
		t.Fatal("stable page")
	}
	p.pairs[0].Source.Mark.Inode++
	if p.check(true) == nil {
		t.Fatal("new inode")
	}
	p.pairs[0].Destination.Info.Version = "second"
	if p.check(false) == nil {
		t.Fatal("new version")
	}
}

// Exercise the real aggregate encoding, index and restart lookup without
// uploading payloads. No per-file transactions in the large synthetic run.
func TestPageIndexScale(t *testing.T) {
	total := 10000
	if os.Getenv("BUCKETPORT_TEST_PAGE_SCALE") == "1" {
		total = 100000000
	}
	dir := t.TempDir()
	db, e := bolt.Open(filepath.Join(dir, "journal"), 0600, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	j := transferJournal{db: db}
	if e = db.Update(func(tx *bolt.Tx) error { _, e := tx.CreateBucket(sealed); return e }); e != nil {
		t.Fatal(e)
	}
	start := time.Now()
	for _, limit := range []int{10000, 100000, 1233352, 10000000, 100000000} {
		if limit > total {
			break
		}
		count := 0
		for count < limit {
			b := make([]Info, min(1000, limit-count))
			for i := range b {
				b[i].Key = strconv.Itoa(count+i) + ".jpg"
			}
			pg, e := j.page("scene", b)
			if e != nil {
				t.Fatal(e)
			}
			pg.pairs = make([]filePair, len(b))
			for i := range b {
				pg.pairs[i].Source = fileProof{Info: Info{Size: 4096}, Mark: &fileMark{Inode: uint64(count + i)}}
				pg.pairs[i].Destination.Info = Info{Size: 4096, ETag: "123456789012345678901234567890ab", SHA: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
			}
			v, e := j.packPage(pg)
			if e != nil {
				t.Fatal(e)
			}
			if e = db.Update(func(tx *bolt.Tx) error { return tx.Bucket(sealed).Put(pg.key[:], v) }); e != nil {
				t.Fatal(e)
			}
			count += len(b)
			if count == limit {
				j.resuming = true
				now, e := j.page("scene", b)
				if e != nil {
					t.Fatal(e)
				}
				now.pairs = pg.pairs
				if e = now.check(true); e != nil {
					t.Fatal(e)
				}
				j.resuming = false
			}
		}
		stat, e := os.Stat(db.Path())
		if e != nil {
			t.Fatal(e)
		}
		t.Logf("summary-only files=%d index_length=%d elapsed=%v", limit, stat.Size(), time.Since(start))
		if stat.Size() > 100<<20 {
			t.Fatal("excessive index growth")
		}
	}
}
func TestPageIndexActiveReceipts(t *testing.T) {
	if os.Getenv("BUCKETPORT_TEST_PAGE_SCALE") != "1" {
		t.Skip("opt in")
	}
	dir := t.TempDir()
	for _, op := range []string{"cp", "mv"} {
		db, e := bolt.Open(filepath.Join(dir, op), 0600, nil)
		if e != nil {
			t.Fatal(e)
		}
		j := transferJournal{state: copyState{Op: op}, db: db}
		if e = db.Update(func(tx *bolt.Tx) error {
			if _, e := tx.CreateBucket(intents); e != nil {
				return e
			}
			if _, e := tx.CreateBucket(copied); e != nil {
				return e
			}
			_, e := tx.CreateBucket(sealed)
			return e
		}); e != nil {
			t.Fatal(e)
		}
		count := 0
		total := 100000
		if os.Getenv("BUCKETPORT_TEST_MILLION") == "1" {
			total = 1233352
		}
		for count < total {
			b := make([]Info, min(1000, total-count))
			for i := range b {
				b[i].Key = fmt.Sprintf("%09d.png", count+i)
			}
			pg, e := j.page("scene0707_00", b)
			if e != nil {
				t.Fatal(e)
			}
			for i, name := range pg.names {
				rec := filePair{Relative: name, Source: fileProof{Info: Info{Key: b[i].Key, Size: 4096}, Mark: &fileMark{Inode: uint64(count + i)}}, Destination: fileProof{Info: Info{Size: 4096, SHA: strings.Repeat("a", 64), ETag: strings.Repeat("f", 32)}}}
				if e = j.save(rec); e != nil {
					t.Fatal(e)
				}
			}
			if e = j.finishPage(pg); e != nil {
				t.Fatal(e)
			}
			count += len(b)
		}
		st, e := os.Stat(db.Path())
		if e != nil {
			t.Fatal(e)
		}
		t.Logf("detailed writes %s files=%d index_length=%d", op, count, st.Size())
		if e = db.Close(); e != nil {
			t.Fatal(e)
		}
		if j.encoder != nil {
			j.encoder.Close()
		}
	}
}

func TestUnconfirmedWriteRecovery(t *testing.T) {
	dir := t.TempDir()
	dest := t.TempDir()
	s, d := syncEnd{nil, dir}, syncEnd{nil, dest}
	db, e := bolt.Open(filepath.Join(t.TempDir(), "index"), 0600, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	j := transferJournal{index: db.Path(), db: db}
	if e = db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{intents, copied, sealed} {
			if _, e := tx.CreateBucket(b); e != nil {
				return e
			}
		}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	write := func(root, v string) {
		if err := os.WriteFile(filepath.Join(root, "part"), []byte(v), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(dir, "correct")
	info, e := s.proof("part")
	if e != nil {
		t.Fatal(e)
	}
	listing := []Info{info.Info}
	pg, e := j.page("", listing)
	if e != nil {
		t.Fatal(e)
	}
	j.resuming = true
	if ok, e := j.beginPage(pg, listing, false); ok || e != nil {
		t.Fatal("unexpected permission to reuse", e)
	}
	if ok, e := j.beginPage(pg, listing, true); ok || e != nil {
		t.Fatal(e)
	}
	if ok, e := j.beginPage(pg, listing, false); !ok || e != nil {
		t.Fatal(e)
	}
	write(dest, "another")
	if e = j.recoverWrite(s, d, "part", info.Info); e == nil {
		t.Fatal("wrong content")
	}
	write(dest, "correct")
	if e = j.recoverWrite(s, d, "part", info.Info); e != nil {
		t.Fatal(e)
	}
	if e = j.finishPage(pg); e != nil {
		t.Fatal(e)
	}
	if ok, e := j.beginPage(pg, listing, false); ok || e != nil {
		t.Fatal(e)
	}
	if again, e := j.page("", listing); e != nil || !again.replay() {
		t.Fatal(e)
	}
}

func TestPublishedDownloadRecovery(t *testing.T) {
	m, c := testTransfers(t)
	const key = "/home/alice/sample"
	data := []byte("finished")
	m.data[key] = data
	info, e := c.stat(key)
	if e != nil {
		t.Fatal(e)
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "sample")
	if e = os.WriteFile(target, data, 0600); e != nil {
		t.Fatal(e)
	}
	id := digestID("download-lock", "sample")
	marker := filepath.Join(dir, ".bucketport-"+id+".lock")
	if e = os.WriteFile(marker, []byte("Bucketport download lock "+id+"\n"), 0600); e != nil {
		t.Fatal(e)
	}
	db, e := bolt.Open(filepath.Join(t.TempDir(), "index"), 0600, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	j := transferJournal{db: db}
	if e = db.Update(func(tx *bolt.Tx) error { _, e := tx.CreateBucket(copied); return e }); e != nil {
		t.Fatal(e)
	}
	src, dst := syncEnd{c, "/home/alice"}, syncEnd{nil, dir}
	if e = j.recoverWrite(src, dst, "sample", info); e != nil {
		t.Fatal(e)
	}
	if present(marker) {
		t.Fatal("download lock leaked")
	}
	if e = os.WriteFile(marker, []byte("not a Bucketport lock"), 0600); e != nil {
		t.Fatal(e)
	}
	if e = j.recoverWrite(src, dst, "sample", info); e == nil || !present(marker) {
		t.Fatal("unrecognized lock removed")
	}
}
