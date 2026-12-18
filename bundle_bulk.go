package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	bolt "go.etcd.io/bbolt"
)

// The directory index is ordered for lookup. For a full download regroup the
// small member descriptors by immutable shard, so files separated by many
// directories can share one range request. File data never enters this DB.
func (d *dsRead) inShardOrder(visit func(func(string, dsFile) error) error, write func(string, dsFile) error) error {
	scratch, e := d.client.datasetTemp("bucketport-restore-")
	if e != nil {
		return e
	}
	defer os.RemoveAll(scratch)
	db, e := bolt.Open(filepath.Join(scratch, "ranges"), 0600, &bolt.Options{NoSync: true, FreelistType: bolt.FreelistMapType})
	if e != nil {
		return e
	}
	defer db.Close()
	bucket := []byte("ranges")
	if e = db.Update(func(tx *bolt.Tx) error { _, err := tx.CreateBucket(bucket); return err }); e != nil {
		return e
	}
	var tx *bolt.Tx
	defer func() {
		if tx != nil {
			tx.Rollback()
		}
	}()
	var count int
	d.client.progress.phase("按分片排列", "文件", d.m.Files)
	e = visit(func(name string, f dsFile) error {
		if !f.Dir && len(f.Extents) > 0 {
			d.client.progress.advance(1)
		}
		if f.Dir || len(f.Extents) == 0 {
			return write(name, f)
		}
		if tx == nil {
			var err error
			tx, err = db.Begin(true)
			if err != nil {
				return err
			}
		}
		x := f.Extents[0]
		key := fmt.Sprintf("%s/%020d/%s", x.Object.Owner+x.Object.Hash, x.At, name)
		data, err := json.Marshal(f)
		if err != nil {
			return err
		}
		if err = tx.Bucket(bucket).Put([]byte(key), data); err != nil {
			return err
		}
		count++
		if count%2048 == 0 {
			err = tx.Commit()
			tx = nil
			return err
		}
		return nil
	})
	if e != nil {
		return e
	}
	if tx != nil {
		e = tx.Commit()
		tx = nil
		if e != nil {
			return e
		}
	}
	d.client.progress.phase("恢复文件", "文件", int64(count))
	d.bulk = true
	defer func() { d.bulk = false }()
	// Keep a bounded, shard-ordered queue. Adjacent workers share the same
	// range cache and join the first read of a shard. Drain before clearing bulk.
	work := make(chan dsFile)
	var wg sync.WaitGroup
	failed := make(chan error, 1)
	countWorkers, window := transferWindows(d.client.jobs)
	prev := d.client
	worker := *prev
	worker.dataWindow = window
	d.client = &worker
	defer func() { d.client = prev }()
	for range countWorkers {
		wg.Go(func() {
			for f := range work {
				if err := write(f.Path, f); err != nil {
					select {
					case failed <- err:
					default:
					}
					return
				}
			}
		})
	}
	// Within a small batch, send the first member of each shard first.
	// This overlaps cold shard reads without consuming another data slot,
	// forcing downloads for existing targets, or holding the entire index.
	var first, rest []dsFile
	var last string
	var bytes, encoded int64
	flush := func() error {
		for _, group := range [][]dsFile{first, rest} {
			for _, f := range group {
				select {
				case work <- f:
				case err := <-failed:
					return err
				}
			}
		}
		first, rest = nil, nil
		last, bytes, encoded = "", 0, 0
		return nil
	}
	e = scanBolt(db, bucket, func(_, raw []byte) error {
		var f dsFile
		if e := json.Unmarshal(raw, &f); e != nil {
			return e
		}
		if e := f.validate(); e != nil {
			return e
		}
		if len(f.Extents) == 0 {
			return fail("missing shard for bulk download")
		}
		x := f.Extents[0].Object
		if len(first)+len(rest) >= 256 || encoded >= 4<<20 || x.Hash != last && (len(first) >= 4 || bytes+x.Bytes > 64<<20) {
			if e := flush(); e != nil {
				return e
			}
		}
		encoded += int64(len(raw))
		if x.Hash != last {
			first = append(first, f)
			bytes += x.Bytes
			last = x.Hash
		} else {
			rest = append(rest, f)
		}
		return nil
	})
	if e == nil {
		e = flush()
	}
	close(work)
	wg.Wait()
	if e != nil {
		return e
	}
	select {
	case err := <-failed:
		return err
	default:
		return nil
	}
}
