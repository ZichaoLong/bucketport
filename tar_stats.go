package main

import (
	"fmt"
	"strings"
	"sync/atomic"
)

// Count successful payload transfers for this invocation. Private job pages,
// probes and retries of failed HTTP requests are not user data.
type tarMeter struct{ up, down, reused atomic.Int64 }

func (m *tarMeter) record(key string, n int64, upload bool) {
	if m == nil || strings.Contains(key, "/"+packSpace+"/") {
		return
	}
	if upload {
		m.up.Add(n)
	} else {
		m.down.Add(n)
	}
}
func (m *tarMeter) reuse(n int64) {
	if m != nil {
		m.reused.Add(n)
	}
}

type tarStats struct {
	Compression string  `json:"compression,omitempty"`
	StreamBytes int64   `json:"tar_stream_bytes,omitempty"`
	Uploaded    int64   `json:"uploaded_bytes"`
	Downloaded  int64   `json:"downloaded_bytes"`
	ReusedBytes int64   `json:"reused_bytes"`
	Ratio       float64 `json:"compression_ratio,omitempty"`
}

func (s *tarStats) finish(m *tarMeter, size int64) {
	if m != nil {
		s.Uploaded = m.up.Load()
		s.Downloaded = m.down.Load()
		s.ReusedBytes = m.reused.Load()
	}
	if size > 0 && s.StreamBytes > 0 {
		s.Ratio = float64(size) / float64(s.StreamBytes)
	}
}
func (s tarStats) printStats() {
	if s.Ratio > 0 && s.Compression != "tar" {
		fmt.Printf("归档为原 tar 的 %.1f%%\n", 100*s.Ratio)
	}
	if s.Uploaded+s.Downloaded+s.ReusedBytes > 0 {
		fmt.Printf("本次上传 %s  下载 %s  复用 %s\n", readableSize(s.Uploaded), readableSize(s.Downloaded), readableSize(s.ReusedBytes))
	}
}

type tarExportReceipt struct {
	receipt
	tarStats
	Files       int64 `json:"files"`
	SourceBytes int64 `json:"source_bytes"`
}

func (r tarExportReceipt) print() {
	fmt.Printf("完成  %s  %d 个文件  内容 %s  归档 %s  %s\n", safeLabel(r.Path), r.Files, readableSize(r.SourceBytes), readableSize(r.Size), r.Compression)
	r.printStats()
	fmt.Println("归档 SHA-256", r.SHA)
}
