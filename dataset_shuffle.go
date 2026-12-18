package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
)

// Store only sample descriptors. The ordinal distinguishes repeated observations
// of one sample and makes a rerun deterministic even when records are identical.
func (c *Client) shuffleDatasetOrder(seed string, read func(func(dsSample) error) error, emit func(dsSample) error) error {
	if seed == "" || len(seed) > 256 {
		return fail("seed must be 1..256 bytes")
	}
	runs := scratchSort{client: c}
	defer runs.close()
	var index uint64
	mac := hmac.New(sha256.New, []byte(seed))
	e := read(func(s dsSample) error {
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
		return runs.add(string(key), data)
	})
	if e != nil {
		return e
	}
	return runs.scan(func(v scratchRow) error {
		data := v.data
		var s dsSample
		if e := json.Unmarshal(data, &s); e != nil {
			return e
		}
		return emit(s)
	})
}
