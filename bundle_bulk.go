package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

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
	e = visit(func(name string, f dsFile) error {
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
		key := fmt.Sprintf("%s/%020d/%s", x.Object.Hash, x.At, name)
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
	d.bulk = true
	defer func() { d.bulk = false }()
	return scanBolt(db, bucket, func(_, raw []byte) error {
		var f dsFile
		if e := json.Unmarshal(raw, &f); e != nil {
			return e
		}
		if e := f.validate(); e != nil {
			return e
		}
		return write(f.Path, f)
	})
}
