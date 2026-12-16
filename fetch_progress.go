package main

import (
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"golang.org/x/term"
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
	stream                                  bool
	phase                                   atomic.Value
	size, download, upload, reused, checked atomic.Int64
}

func (m *fetchMeter) start(enabled bool) func() {
	if !enabled || !term.IsTerminal(int(os.Stderr.Fd())) {
		return func() {}
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		start := time.Now()
		ticker := time.NewTicker(400 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				fmt.Fprint(os.Stderr, "\r\x1b[2K")
				return
			case <-ticker.C:
			}
			seconds := time.Since(start).Seconds()
			up, down, reuse, size := m.upload.Load(), m.download.Load(), m.reused.Load(), m.size.Load()
			phase := m.phase.Load().(string)
			tail := ""
			if phase == "回读校验" {
				tail = fmt.Sprintf("  %s/%s", readableSize(m.checked.Load()), readableSize(size))
			} else if size > reuse+up && up > 0 {
				tail = fmt.Sprintf("  剩余约 %.0fs", seconds*float64(size-reuse-up)/float64(up))
			}
			reading := "下载"
			if m.stream {
				reading = "读取"
			}
			fmt.Fprintf(os.Stderr, "\r\x1b[2K%s  "+reading+" %s %.1f MiB/s  上传 %s %.1f MiB/s  复用 %s%s", phase, readableSize(down), float64(down)/(1<<20)/seconds, readableSize(up), float64(up)/(1<<20)/seconds, readableSize(reuse), tail)
		}
	}()
	return func() { close(stop); <-done }
}
