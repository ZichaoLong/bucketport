package main

import (
	"bytes"
	"github.com/klauspost/compress/zstd"
	"reflect"
	"sync"
)

// Each page is independently addressable. Verify its stored digest first,
// bound decompression and charge the cache for the decoded representation.
var indexEncoder = sync.OnceValues(func() (*zstd.Encoder, error) {
	return zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithEncoderLevel(zstd.SpeedFastest))
})
var indexDecoder = sync.OnceValues(func() (*zstd.Decoder, error) {
	return zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(datasetPageMax), zstd.WithDecoderMaxWindow(datasetPageMax))
})

func encodeIndexPage(raw []byte) ([]byte, error) {
	if len(raw) > datasetPageMax {
		return nil, fail("index page too large")
	}
	if len(raw) < 512 {
		return raw, nil
	}
	w, e := indexEncoder()
	if e != nil {
		return nil, e
	}
	encoded := w.EncodeAll(raw, nil)
	if len(encoded) < len(raw) {
		return encoded, nil
	}
	return raw, nil
}
func decodeIndexPage(data []byte) ([]byte, error) {
	if len(data) > datasetPageMax {
		return nil, fail("index page too large")
	}
	if !bytes.HasPrefix(data, []byte{0x28, 0xb5, 0x2f, 0xfd}) {
		return data, nil
	}
	r, e := indexDecoder()
	if e != nil {
		return nil, e
	}
	return r.DecodeAll(data, nil)
}

// Rebuild against a strictly read-only view of the current immutable generation.
// Every referenced shard, index and sampling page must already exist with the
// computed hash and size. No inference from timestamps, names or logical IDs.
func (b *dsBuild) samePublication(root string, old dsManifest, shardMiB int) (bool, error) {
	if old.Format != portableFormat || old.Files != b.files || old.Dirs != b.dirs || old.Bytes != b.bytes || old.ShardMiB != shardMiB {
		return false, nil
	}
	probe := *b
	check := *b.c
	probe.root = old.storage(root)
	check.immutableDataset = probe.root
	probe.c = &check
	probe.packed = dsPacker{c: &check, root: probe.root, target: b.packed.target}
	defer probe.packed.drain()
	defer probe.results.close()
	e := probe.makeData()
	var candidate dsManifest
	if e == nil {
		candidate, e = probe.makeIndex(shardMiB)
	}
	if isCode(e, "conflict") {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	candidate.Instance = old.Instance
	candidate.Generation = old.Generation
	candidate.Revision = old.Revision
	if !reflect.DeepEqual(old, candidate) {
		return false, nil
	}
	latest, e := latestPublication(b.c, root)
	if e != nil {
		return false, e
	}
	if !reflect.DeepEqual(old, latest) {
		return false, fault("conflict", "检查期间发布版本已变更，请重试")
	}
	return true, nil
}
