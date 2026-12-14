package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"

	bolt "go.etcd.io/bbolt"
)

// Store only sample descriptors. The ordinal distinguishes repeated observations
// of one sample and makes a rerun deterministic even when records are identical.
func (c *Client) shuffleDatasetOrder(seed string, read func(func(dsSample) error) error, emit func(dsSample) error) error {
	if seed == "" || len(seed) > 256 {
		return fail("seed must be 1..256 bytes")
	}
	dir, e := c.datasetTemp("bucketport-order-")
	if e != nil {
		return e
	}
	defer os.RemoveAll(dir)
	db, e := bolt.Open(filepath.Join(dir, "order.db"), 0600, &bolt.Options{NoSync: true, FreelistType: bolt.FreelistMapType})
	if e != nil {
		return e
	}
	defer db.Close()
	bucket := []byte("samples")
	if e = db.Update(func(tx *bolt.Tx) error { _, err := tx.CreateBucket(bucket); return err }); e != nil {
		return e
	}
	var tx *bolt.Tx
	var index uint64
	mac := hmac.New(sha256.New, []byte(seed))
	defer func() {
		if tx != nil {
			tx.Rollback()
		}
	}()
	e = read(func(s dsSample) error {
		if tx == nil {
			var err error
			tx, err = db.Begin(true)
			if err != nil {
				return err
			}
		}
		data, e := json.Marshal(s)
		if e != nil {
			return e
		}
		ordinal := binary.BigEndian.AppendUint64(nil, index)
		index++
		mac.Reset()
		mac.Write(ordinal)
		mac.Write([]byte(s.ID))
		key := append(mac.Sum(nil), ordinal...)
		if e = tx.Bucket(bucket).Put(key, data); e != nil {
			return e
		}
		if index%1024 == 0 {
			e = tx.Commit()
			tx = nil
			return e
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
	return scanBolt(db, bucket, func(_, data []byte) error {
		var s dsSample
		if e := json.Unmarshal(data, &s); e != nil {
			return e
		}
		return emit(s)
	})
}
