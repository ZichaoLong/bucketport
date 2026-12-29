package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/rivo/uniseg"
)

// A phase describes work already required by the operation. Zero totals
// mean "not known": never walk the source a second time for a percentage.
type progressStep struct {
	label, unit                                                string
	value, total, bytes, shards, reusedShards, reused, members int64
	since                                                      time.Time
}
type progressFrame struct {
	progressStep
	elapsed          time.Duration
	rate             float64
	detail, name     string
	input, inputRate string
}

const byteUnit = "B"

type progressSink struct{ p *progress }

func (s progressSink) Write(data []byte) (int, error) {
	s.p.advance(int64(len(data)))
	return len(data), nil
}

func (p *progress) phase(label, unit string, total int64) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.flow = ""
	p.step = progressStep{label: label, unit: unit, total: total, since: time.Now()}
	p.mu.Unlock()
}

func (p *progress) advance(n int64) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.step.value += n
	p.mu.Unlock()
}

func (p *progress) found(size int64) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.step.value++
	p.step.bytes += size
	p.mu.Unlock()
}

func (p *progress) tarReused(size int64) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.step.reused += size
	p.mu.Unlock()
}

func (p *progress) tarFile() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.step.members++
	p.mu.Unlock()
}

func (p *progress) shard(n int64, reused bool) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.step.shards++
	p.step.value += n
	if reused {
		p.step.reusedShards++
	}
	p.mu.Unlock()
}

func (p *progress) transfer(label string, tree bool) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.tree, p.flow = tree, label
	p.step = progressStep{since: time.Now()}
	p.mu.Unlock()
}

func (p *progress) frame(now time.Time) progressFrame {
	f := progressFrame{elapsed: max(0, now.Sub(p.since)), progressStep: p.step}
	switch {
	case p.scannedObjects != nil:
		f.value = p.scannedObjects.Load()
	case p.meter != nil:
		p.meter.describe(&f, now)
		return f
	case p.flow != "":
		p.describeTransfer(&f)
	}
	if m := p.tarMeter; m != nil {
		for _, v := range []struct {
			label string
			n     int64
		}{{"上传", m.up.Load()}, {"下载", m.down.Load()}, {"复用", m.reused.Load()}} {
			if v.n > 0 {
				f.detail += " " + v.label + shortBytes(v.n)
			}
		}
	}
	f.setRate(now)
	return f
}

func (a *activity) describe(f *progressFrame) {
	f.label, f.name, f.since = a.phase, a.name, a.since
	switch a.phase {
	case "计算本地哈希":
		f.unit, f.value, f.total = byteUnit, a.position, a.size
	case "核验本地断点":
		f.unit, f.value, f.total = byteUnit, a.position, a.checkSize
	case "上传", "下载":
		if a.p.flow == "计算 SHA-256" {
			f.label = a.p.flow
		}
		f.since = a.transferring
		f.unit, f.value, f.total, f.reused = byteUnit, a.committed+a.attempt+a.reused, a.size, a.reused
	default:
		if a.size > 0 {
			f.detail = shortBytes(a.size)
		}
	}
}

func (p *progress) describeTransfer(f *progressFrame) {
	count, reused := p.accepted, p.reused
	var focus *activity
	for a := range p.activities {
		count += a.committed + a.attempt
		reused += a.reused
		if focus == nil || a.size > focus.size || a.size == focus.size && a.name < focus.name {
			focus = a
		}
	}
	f.label = p.flow
	if p.flow == "扫描目录" {
		f.value, f.unit, f.bytes = p.files, "文件", p.bytes
		return
	}
	if !p.tree && focus != nil && !strings.HasPrefix(p.flow, "预演") {
		focus.describe(f)
		return
	}
	if !p.tree {
		return
	}
	if !p.scanned && p.files == 0 && !strings.HasPrefix(p.flow, "预演") {
		f.label = "扫描目录"
	}
	if focus != nil && len(p.activities) == 1 {
		if focus.phase == "计算本地哈希" || focus.phase == "核验本地断点" {
			focus.describe(f)
			f.detail = fmt.Sprintf("已处理 %d 文件", p.done)
			return
		}
		f.name = focus.name
		if focus.phase != "检查文件" && focus.phase != f.label {
			f.label += " · " + focus.phase
		}
	}
	f.unit, f.value = "文件", p.done
	if p.scanned {
		f.total = p.files
	}
	if !p.scanned {
		f.detail = fmt.Sprintf("已发现 %d", p.files)
	}
	if p.skipped > 0 {
		f.detail += fmt.Sprintf(" 跳过 %d", p.skipped)
	}
	if p.bytes > 0 && (p.scanned || count > 0 && focus != nil && focus.size >= 64<<20) && count+reused > 0 {
		f.unit, f.value, f.reused = byteUnit, count+reused, reused
		f.total = 0
		if p.scanned {
			f.total = p.bytes
		}
		f.detail = fmt.Sprintf("%d 文件 ", p.done) + f.detail
	} else if count > 0 {
		f.bytes = count
	}
}

func (f *progressFrame) setRate(now time.Time) {
	f.rate = float64(f.value-f.reused) / max(0.001, now.Sub(f.since).Seconds())
}

func shortBytes(n int64) string {
	s, u, _ := strings.Cut(readableSize(n), " ")
	return strings.TrimSuffix(s, ".00") + u
}
func clockText(d time.Duration) string {
	n := int64(max(0, d) / time.Second)
	if n < 3600 {
		return fmt.Sprintf("%02d:%02d", n/60, n%60)
	}
	return fmt.Sprintf("%d:%02d:%02d", n/3600, n/60%60, n%60)
}

func (f progressFrame) render(width int, showName bool) string {
	line := f.label
	add := func(s string) {
		if s != "" && uniseg.StringWidth(line)+2+uniseg.StringWidth(s) <= width {
			line += "  " + s
		}
	}
	var rate string
	if f.unit != "" {
		n := fmt.Sprint(f.value)
		if f.total > 0 {
			n += fmt.Sprintf("/%d", f.total)
		}
		if f.unit == byteUnit {
			n = shortBytes(f.value)
			if f.total > 0 {
				n += "/" + shortBytes(f.total)
			}
			if f.rate >= 1 {
				rate = shortBytes(int64(f.rate)) + "/s"
			}
		} else {
			n += " " + f.unit
			if f.rate > 0 {
				rate = fmt.Sprintf("%.1f %s/s", f.rate, f.unit)
			}
		}
		add(n)
		if f.total > 0 {
			percent := 100 * float64(f.value) / float64(f.total)
			if f.value < f.total {
				percent = min(percent, 99.9)
			}
			add(fmt.Sprintf("%.1f%%", percent))
		}
	}
	add("用时 " + clockText(f.elapsed))
	if f.members > 0 {
		add(fmt.Sprintf("已读 %d 文件", f.members))
	}
	add(strings.TrimSpace(f.detail))
	add(rate)
	add(f.input)
	if f.rate > 0 && f.total > f.value && float64(f.value-f.reused) >= f.rate*3 {
		left := float64(f.total-f.value) / f.rate
		if left < 365*86400 {
			add("约余 " + clockText(time.Duration(left+0.999)*time.Second))
		}
	}
	if f.shards > 0 {
		add(fmt.Sprintf("%d 片", f.shards))
		if f.reusedShards > 0 {
			add(fmt.Sprintf("复用 %d 片", f.reusedShards))
		}
	}
	if f.bytes > 0 {
		add(shortBytes(f.bytes))
	}
	if n := f.reused; n > 0 {
		add("复用 " + shortBytes(n))
	}
	add(f.inputRate)
	if showName && f.name != "" && f.name != "." {
		add(clipped(safeLabel(f.name), width-uniseg.StringWidth(line)-2))
	}
	return clipped(line, width)
}
