package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"golang.org/x/term"
)

type rangeReader func([]byte, int64) (int, error)

func (c *Client) readText(op, p string, d *dsRead, rel string, o options) (any, error) {
	if d != nil {
		f, e := d.lookup(rel)
		if e != nil {
			return nil, e
		}
		if f.Dir {
			return nil, fail("需要文件，目录请用 ls")
		}
		d.cache = newDatasetCache(16 << 20)
		return display(op, f.Bytes, func(buf []byte, off int64) (int, error) { return d.readAt(f, buf, off) }, o)
	}
	i, e := c.stat(p)
	if e != nil {
		return nil, e
	}
	if op == "cat" && !term.IsTerminal(int(os.Stdout.Fd())) && !o.b["json"] && i.Size > 256<<10 {
		return streamedOutput{}, c.catObject(p, i, os.Stdout)
	}
	return display(op, i.Size, func(buf []byte, off int64) (int, error) {
		e := c.readBlockInto(p, i, off, buf, nil)
		return len(buf), e
	}, o)
}
func streamText(op string, size int64, read rangeReader, lines int, out io.Writer) error {
	buf := make([]byte, min(int64(256<<10), size))
	at := int64(0)
	if op == "tail" {
		end := size
		for end > 0 {
			start := max(0, end-int64(len(buf)))
			b := buf[:end-start]
			if _, e := read(b, start); e != nil {
				return e
			}
			for i := len(b) - 1; i >= 0; i-- {
				if b[i] == '\n' && start+int64(i) != size-1 {
					lines--
					if lines == 0 {
						if _, e := out.Write(b[i+1:]); e != nil {
							return e
						}
						at = end
						break
					}
				}
			}
			if lines == 0 {
				break
			}
			if start == 0 {
				if _, e := out.Write(b); e != nil {
					return e
				}
				at = end
			}
			end = start
		}
	}
	for at < size {
		b := buf[:min(int64(len(buf)), size-at)]
		if _, e := read(b, at); e != nil {
			return e
		}
		if op == "head" {
			rest := b
			for lines > 0 {
				i := bytes.IndexByte(rest, '\n')
				if i < 0 {
					break
				}
				lines--
				rest = rest[i+1:]
				if lines == 0 {
					_, e := out.Write(b[:len(b)-len(rest)])
					return e
				}
			}
		}
		if _, e := out.Write(b); e != nil {
			return e
		}
		at += int64(len(b))
	}
	return nil
}
func display(op string, size int64, read rangeReader, o options) (any, error) {
	lines, e := intOpt(o, "lines", 10, 1, 100000000)
	if e != nil {
		return nil, e
	}
	if o.b["json"] {
		return nil, fail("文本输出不支持 --json，请使用重定向")
	}
	if op == "less" && term.IsTerminal(int(os.Stdout.Fd())) && term.IsTerminal(int(os.Stdin.Fd())) {
		pager := exec.Command("less", "-FX")
		for _, v := range os.Environ() {
			if !strings.HasPrefix(v, "LESS") {
				pager.Env = append(pager.Env, v)
			}
		}
		pager.Env = append(pager.Env, "LESSSECURE=1", "LESSHISTFILE=-")
		pager.Stdout = os.Stdout
		pager.Stderr = os.Stderr
		in, err := pager.StdinPipe()
		if err != nil {
			return nil, err
		}
		if err = pager.Start(); err != nil {
			return nil, fail("无法运行 less，可使用 head 或 cat")
		}
		err = streamText(op, size, read, lines, in)
		in.Close()
		wait := pager.Wait()
		if err != nil && !errors.Is(err, io.ErrClosedPipe) && !errors.Is(err, os.ErrClosed) && !errors.Is(err, syscall.EPIPE) {
			return nil, err
		}
		return streamedOutput{}, wait
	}
	return streamedOutput{}, streamText(op, size, read, lines, os.Stdout)
}

// Bound out-of-order data and only write complete, identity-checked ranges.
func (c *Client) catObject(p string, i Info, out io.Writer) error {
	type slot struct{ buf []byte }
	reader := *c
	reader.jobs = min(c.jobs, 8)
	return pump(&reader, int((i.Size+block-1)/block), func(k int, s *slot) error {
		n := min(i.Size-int64(k)*block, block)
		if int64(cap(s.buf)) < n {
			s.buf = make([]byte, n)
		}
		s.buf = s.buf[:n]
		return nil
	}, func(w *Client, k int, s *slot) error { return w.readBlockInto(p, i, int64(k)*block, s.buf, nil) }, func(_ int, s *slot) error {
		n, e := out.Write(s.buf)
		if e == nil && n != len(s.buf) {
			return io.ErrShortWrite
		}
		return e
	})
}

func renderTransfer(r map[string]any) bool {
	if n, ok := r["volumes"].(int); ok {
		fmt.Printf("bundle 迁移 · 共 %d 卷\n", n)
		if r["dry_run"] == true {
			fmt.Println("预演，未写入数据")
		}
		if total, ok := r["total_bytes"].(int64); ok {
			fmt.Printf("全部 %s · 本次 %s · 可用 %s\n", readableSize(total), readableSize(r["selected_bytes"].(int64)), readableSize(int64(r["available_bytes"].(uint64))))
			if rec, _ := r["recommended_volumes"].(string); rec != "" && r["dry_run"] == true {
				fmt.Println("本盘建议  --volumes", rec)
			}
		} else if r["discarded"] == true {
			fmt.Println("已放弃未发布的导入")
		} else if r["published"] == true {
			fmt.Println("已校验并发布到", r["path"])
		} else if missing, _ := r["missing_volumes"].(string); missing != "" {
			fmt.Println("尚未发布，缺卷", missing)
		} else if n, ok := r["selected_bytes"].(int64); ok {
			fmt.Println("本次选择", r["selected"], "卷，共", readableSize(n))
		}
		return true
	}
	if r["type"] == "bundle" && r["transferred_bytes"] != nil {
		route := map[string]string{"metadata": "站内移动，仅更新元数据", "cloud-copy": "云内复制", "client-relay": "经本设备下载再上传"}[fmt.Sprint(r["route"])]
		if r["dry_run"] == true {
			fmt.Print("预演 · ")
		}
		if r["unchanged"] == true {
			route = "内容和布局相同，已跳过"
		}
		fmt.Printf("%s · %v 个文件 · 传输 %s\n", route, r["files"], readableSize(r["transferred_bytes"].(int64)))
		return true
	}
	return false
}
