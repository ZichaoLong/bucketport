package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"strings"
	"time"
)

// Keep the checkpoint independent of the number of parts. Rebuild the ordered
// list from OBS, then check its size and receipt chain against the journal.
const maxFetchPart int64 = 64 << 20
const maxFetchBytes = 10000 * maxFetchPart

type fetchState struct {
	Group              string `json:",omitempty"`
	Integrity          string
	Format             int
	Path, ID, Expected string
	Overwrite, Verify  bool
	Original           *Info
	Size               int64 // -1 for an initially unknown length
	Identity, Tag      string
	Count              int
	Offset             int64
	Chain              string
	HashState          []byte
	SHA                string // nonempty only after source EOF, before publication
	Published          *Info
}

func (s *fetchState) step(number int) int64 {
	if s.Size < 0 {
		return block << min(3, (number-1)/1000)
	}
	return partSize(s.Size)
}
func extendChain(prev string, p Piece) string {
	return digestID(prev, fmt.Sprint(p.Number), fmt.Sprint(p.Size), strings.ToLower(p.ETag))
}

type fetchJob struct {
	beforeEOF  func() error
	input      io.Reader
	producer   []string
	publishing bool
	route      string
	c          *Client
	cp         fetchState
	journal    string
	meter      *fetchMeter
	pieces     []Piece
	extra      *Piece
}

func (j *fetchJob) listParts() error {
	s := &j.cp
	a, e := j.c.s.Call(Request{Op: "parts", Path: s.Path, ID: s.ID})
	if e != nil {
		return e
	}
	mismatch := fault("conflict", "OBS 分段与断点不一致，已停止合并")
	if len(a.Pieces) < s.Count || len(a.Pieces) > s.Count+1 {
		return mismatch
	}
	var total int64
	var chain string
	for i, p := range a.Pieces {
		if p.Number != i+1 || p.Size <= 0 || p.Size > s.step(i+1) || !validDigest(p.ETag, 16) {
			return mismatch
		}
		if i == s.Count {
			if s.SHA != "" {
				return mismatch
			}
			j.extra = &a.Pieces[i]
			break
		}
		if (s.SHA == "" || i < s.Count-1) && p.Size != s.step(i+1) {
			return mismatch
		}
		chain = extendChain(chain, p)
		total += p.Size
	}
	if chain != s.Chain || total != s.Offset {
		return mismatch
	}
	j.pieces = a.Pieces[:s.Count:s.Count]
	j.meter.reused.Store(total)
	return nil
}

func (j *fetchJob) prefix(r io.Reader, src *sourceResponse) (hash.Hash, error) {
	s := &j.cp
	h := sha256.New()
	if s.Offset == 0 {
		return h, nil
	}
	if src.offset > 0 {
		if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(s.HashState); err != nil {
			return nil, fail("无法还原断点的 SHA-256 状态")
		}
	} else {
		j.meter.phase.Store("复核前缀")
		if n, err := io.CopyN(h, r, s.Offset); err != nil || n != s.Offset {
			return nil, fault("source_retry", "重新读取已传部分时下载中断")
		}
		snapshot, _ := h.(encoding.BinaryMarshaler).MarshalBinary()
		if !bytes.Equal(snapshot, s.HashState) {
			return nil, fault("source_changed", "下载源前缀与已确认分段内容不一致，保留原断点")
		}
	}
	return h, nil
}

type fetchChunk struct {
	data []byte
	last bool
	err  error
}

// Only the reader can acquire buffers. It owns one while the uploader owns
// the other. On failure cancel the HTTP request and join the reader before retry.
func readFetchChunks(ctx context.Context, r io.Reader, cp fetchState, size int64, free chan []byte, out chan<- fetchChunk) {
	defer close(out)
	input := bufio.NewReaderSize(r, 64<<10)
	for number, offset := cp.Count+1, cp.Offset; ; number++ {
		var buf []byte
		select {
		case <-ctx.Done():
			return
		case buf = <-free:
		}
		want := cp.step(number)
		if size >= 0 {
			want = min(want, max(0, size-offset))
		}
		if int64(cap(buf)) < want {
			buf = make([]byte, want)
		}
		// A broken chunked response also returns ErrUnexpectedEOF. Preserve
		// the distinction from a clean EOF, even at a part boundary.
		n := 0
		var e error
		for int64(n) < want && e == nil {
			var count int
			count, e = input.Read(buf[n:want])
			n += count
		}
		offset += int64(n)
		if e == nil && (size < 0 || offset == size) {
			_, e = input.Peek(1)
			if e == nil && size >= 0 {
				e = fault("source_range", "下载源超出声明长度")
			}
		}
		last := e == io.EOF && (size < 0 || offset == size)
		if last {
			e = nil
		} else if e != nil && !isCode(e, "source_range") {
			e = fault("source_retry", "下载中断或文件未传完")
		}
		if number > 10000 && n > 0 {
			e = fail("超过 OBS 的 10000 段限制，未合并")
		}
		select {
		case <-ctx.Done():
			return
		case out <- fetchChunk{buf[:n], last, e}:
		}
		if e != nil || last {
			return
		}
	}
}

func (j *fetchJob) sendPart(buf []byte, h hash.Hash, last bool) error {
	s := &j.cp
	p := Piece{Number: s.Count + 1, Size: int64(len(buf))}
	md := md5String(buf)
	p.ETag = md5Hex(md)
	if j.extra != nil && j.extra.Size == p.Size && strings.EqualFold(j.extra.ETag, p.ETag) {
		p = *j.extra
		j.meter.reused.Add(p.Size)
	} else {
		et, err := j.c.send(Request{Op: "part", Path: s.Path, ID: s.ID, Number: p.Number, MD5: md}, bytes.NewReader(buf), p.Size)
		if err != nil {
			return err
		}
		if !strings.EqualFold(et, p.ETag) {
			return fault("conflict", "上传分段的 MD5 与 OBS 回执不同，未合并")
		}
		p.ETag = et
		j.meter.upload.Add(p.Size)
	}
	j.extra = nil
	j.pieces = append(j.pieces, p)
	s.Offset += p.Size
	s.Count++
	s.Chain = extendChain(s.Chain, p)
	if !last {
		// All non-final parts align to the SHA-256 compression block. There
		// are no pending source bytes in the serialised hash.
		var err error
		s.HashState, err = h.(encoding.BinaryMarshaler).MarshalBinary()
		if err != nil {
			return err
		}
		return j.save()
	}
	return nil
}

func (j *fetchJob) stream(ctx context.Context, cancel context.CancelFunc, src *sourceResponse) error {
	var r io.Reader = fetchReader{src.body, cancel, j.meter, 90 * time.Second}
	if j.input != nil {
		r = observedReader{src.body, func(n int64) { j.meter.download.Add(n) }}
	}
	h, err := j.prefix(r, src)
	if err != nil {
		return err
	}
	s := &j.cp
	s.Tag, s.Identity = src.tag, src.identity
	size := src.size
	if s.Size >= 0 {
		size = s.Size
	}
	if size >= 0 && size < s.Offset {
		return fault("source_changed", "下载源比断点短")
	}
	j.meter.size.Store(size)
	j.meter.phase.Store("传输")
	free := make(chan []byte, 2)
	free <- nil
	free <- nil
	chunks := make(chan fetchChunk)
	go readFetchChunks(ctx, r, *s, size, free, chunks)
	defer func() {
		cancel()
		if j.input != nil {
			return
		}
		for range chunks {
		}
	}()
	for {
		var chunk fetchChunk
		select {
		case <-ctx.Done():
			if j.input != nil {
				return ctx.Err()
			}
			return fault("source_retry", "下载中断")
		case part, open := <-chunks:
			if !open {
				return fault("source_retry", "读取已中断")
			}
			chunk = part
		}
		if chunk.last && j.beforeEOF != nil {
			if e := j.beforeEOF(); e != nil {
				return e
			}
			if s.Offset == 0 && len(chunk.data) == 0 {
				return fail("拒绝发布空输入，请检查程序输出")
			}
		}
		if chunk.err != nil {
			return chunk.err
		}
		if j.c.fetchContext.Err() != nil {
			return j.c.fetchContext.Err()
		}
		h.Write(chunk.data)
		if chunk.last && s.Expected != "" && hex.EncodeToString(h.Sum(nil)) != s.Expected {
			return fault("checksum_mismatch", "内容与 --sha256 不符，未发布。请检查来源")
		}
		if len(chunk.data) > 0 {
			if s.ID == "" {
				a, e := j.c.s.Call(Request{Op: "start", Path: s.Path, SHA: s.Expected, Overwrite: s.Overwrite})
				if e != nil {
					return e
				}
				if !validID(a.ID) {
					return fail("OBS 未返回上传 ID")
				}
				s.ID = a.ID
				if e = j.save(); e != nil {
					if j.input == nil {
						_, _ = j.c.s.Call(Request{Op: "abort", Path: s.Path, ID: s.ID})
					}
					return e
				}
			}
			if err = j.sendPart(chunk.data, h, chunk.last); err != nil {
				return err
			}
		}
		free <- chunk.data
		if chunk.last {
			if j.extra != nil {
				return fault("conflict", "下载源少于 OBS 已有的分段")
			}
			s.SHA = hex.EncodeToString(h.Sum(nil))
			s.HashState = nil
			return j.save()
		}
	}
}
