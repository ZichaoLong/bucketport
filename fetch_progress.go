package main

import (
	"fmt"
	"sync/atomic"
	"time"
)

type fetchReceipt struct {
	Previous   bool   `json:"previous_stream,omitempty"`
	Path       string `json:"path"`
	Route      string `json:"route,omitempty"`
	Bytes      int64  `json:"bytes"`
	SHA        string `json:"sha256,omitempty"`
	ETag       string `json:"etag,omitempty"`
	Version    string `json:"version,omitempty"`
	Verified   bool   `json:"verified"`
	Aborted    bool   `json:"aborted,omitempty"`
	Downloaded int64  `json:"downloaded_bytes"`
	Uploaded   int64  `json:"uploaded_bytes"`
	Reused     int64  `json:"reused_bytes"`
}
type fetchPlan struct {
	Path        string `json:"path"`
	DryRun      bool   `json:"dry_run"`
	Bytes       int64  `json:"bytes"`
	Range       bool   `json:"range"`
	StrongETag  bool   `json:"strong_etag"`
	PartBytes   int64  `json:"part_bytes"`
	BufferBytes int64  `json:"max_buffer_bytes"`
}

func (p fetchPlan) print() {
	length := readableSize(p.Bytes)
	mode := "中断后可能需要重读前缀"
	if p.Bytes < 0 {
		length = "未知，分段逐步增大"
	}
	if p.Range && p.StrongETag {
		mode = "同一链接和强 ETag 可按偏移续传"
	}
	fmt.Printf("预演  obs:%s  %s\nRange %t  强 ETag %t  %s\n首段上限 %s  双缓冲上限 %s  无文件暂存\n", p.Path, length, p.Range, p.StrongETag, mode, readableSize(p.PartBytes), readableSize(p.BufferBytes))
}
func (r fetchReceipt) print() {
	if r.Aborted {
		fmt.Println("已清理 fetch 断点，保留已发布的对象。")
		return
	}
	if r.Route == "stdin-to-obs" || r.Route == "command-to-obs" {
		fmt.Printf("obs:%s  %s  SHA-256  %s\n", r.Path, readableSize(r.Bytes), r.SHA)
	} else {
		fmt.Printf("obs:%s  %s  下载 %s  上传 %s  复用 %s\nSHA-256  %s\n", r.Path, readableSize(r.Bytes), readableSize(r.Downloaded), readableSize(r.Uploaded), readableSize(r.Reused), r.SHA)
	}
	if r.Verified {
		fmt.Println("OBS 回读校验通过")
	}
}

type fetchMeter struct {
	stream                                              bool
	phase                                               atomic.Value
	size, download, upload, reused, checked, checkStart atomic.Int64
}

// Keep stream reads, uploaded parts and verified bytes distinct. A transfer
// need not have a known length, and resumed bytes are not a bandwidth sample.
func (m *fetchMeter) describe(f *progressFrame, now time.Time) {
	f.label = m.phase.Load().(string)
	size := m.size.Load()
	if f.label == "回读校验" {
		f.value, f.total, f.unit = m.checked.Load(), size, byteUnit
		f.rate = float64(f.value) / max(0.001, now.Sub(time.Unix(0, m.checkStart.Load())).Seconds())
		return
	}
	f.unit = byteUnit
	up, down, reuse := m.upload.Load(), m.download.Load(), m.reused.Load()
	f.value, f.total, f.reused = up+reuse, size, reuse
	f.rate = float64(up) / max(0.001, f.elapsed.Seconds())
	label := "下载"
	if m.stream {
		label = "读取"
	}
	if f.label == "传输" {
		f.label = "上传"
	}
	f.input = label + " " + shortBytes(down)
	if down > 0 {
		f.inputRate = label + "速度 " + shortBytes(int64(float64(down)/max(0.001, f.elapsed.Seconds()))) + "/s"
	}
}
