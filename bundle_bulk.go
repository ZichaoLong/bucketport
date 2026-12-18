package main

import (
	"encoding/json"
	"fmt"

	"sync"
)

// The directory index is ordered for lookup. For a full download regroup the
// small member descriptors by immutable shard, so files separated by many
// directories can share one range request. File data never enters this DB.
func (d *dsRead) inShardOrder(visit func(func(string, dsFile) error) error, write func(string, dsFile) error) error {
	runs := scratchSort{client: d.client}
	defer runs.close()
	var count int
	d.client.progress.phase("按分片排列", "文件", d.m.Files)
	e := visit(func(name string, f dsFile) error {
		if !f.Dir && len(f.Extents) > 0 {
			d.client.progress.advance(1)
		}
		if f.Dir || len(f.Extents) == 0 {
			return write(name, f)
		}
		x := f.Extents[0]
		key := fmt.Sprintf("%s/%020d/%s", x.Object.Owner+x.Object.Hash, x.At, name)
		data, err := json.Marshal(f)
		if err != nil {
			return err
		}
		count++
		return runs.add(key, data)
	})
	if e != nil {
		return e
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
	e = runs.scan(func(row scratchRow) error {
		raw := row.data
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
