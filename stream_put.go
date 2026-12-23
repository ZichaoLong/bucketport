package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"strings"
	"syscall"

	"golang.org/x/term"
)

// A pipe is a single-use source. Only an independently known digest or a
// successful producer exit can authenticate its end without trusting EOF.
func (c *Client) streamPut(a []string, o options, in io.Reader) (any, error) {
	if c.shellScanner != nil || c.shellEditor != nil {
		return nil, fail("请从系统终端运行 bucketport cp --exec 或 --stdin")
	}
	if o.b["exec"] == o.b["stdin"] || o.b["remove-source"] || o.b["recursive"] || o.v["jobs"] != "" {
		return nil, fail("流式上传请选择 --exec 或 --stdin，不能指定 -r、--jobs 或 --remove-source")
	}
	expected, has := o.v["sha256"]
	if has && !validDigest(expected, 32) {
		return nil, fail("--sha256 需要 64 位十六进制摘要")
	}
	if o.b["trust-eof"] && (!o.b["stdin"] || has) {
		return nil, fail("--trust-eof 仅用于没有预期摘要的 --stdin")
	}
	if o.b["stdin"] {
		if len(a) != 1 || (!has && !o.b["trust-eof"]) {
			return nil, fail("无法得知管道上游是否成功。请改用 cp --exec obs:文件 -- 程序 参数，或为 --stdin 提供 --sha256，明确接受截断风险时才用 --trust-eof")
		}
		if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) && !o.b["dry-run"] {
			return nil, fail("请通过管道或重定向提供标准输入")
		}
	} else if len(a) < 3 || a[1] != "--" || a[2] == "" {
		return nil, fail("用法 cp --exec obs:目标 -- 程序 参数")
	}
	dst := a[0]
	if !strings.HasPrefix(dst, "obs:") || strings.HasSuffix(dst, "/") || path.Base(dst[4:]) == "." || path.Base(dst[4:]) == ".." {
		return nil, fail("请指定 obs:目标文件")
	}
	p, _, e := c.parsePath(dst, targetPath)
	if e != nil {
		return nil, e
	}
	p, e = c.path(p)
	if e != nil {
		return nil, e
	}
	if hiddenDatasetPath(p) {
		return nil, fail("bundle 存储受保护")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	worker := *c
	worker.fetchContext = ctx
	j := fetchJob{c: &worker, input: in, route: "stdin-to-obs", meter: &fetchMeter{stream: true}, cp: fetchState{Group: c.taskGroup, Path: p, Format: 1, Size: -1, Overwrite: o.b["overwrite"], Verify: o.b["verify"], Expected: strings.ToLower(expected)}}
	if o.b["exec"] {
		j.producer = a[2:]
		j.route = "command-to-obs"
	}
	v, err := j.run("", false, o.b["dry-run"], !o.b["json"])
	if isSpaceError(err) {
		if j.publishing {
			return nil, spaceState(err, "check_target", "请核对目标和断点后再操作。")
		}
		return nil, spaceState(err, "not_published", "本次未发布。输入流无法续传，请从头生成。")
	}
	if err != nil && j.publishing {
		return nil, fault(asFault(err).Code, "发布或回读结果待核对，请用 pending 查看。"+asFault(err).Message)
	}
	if err != nil && ctx.Err() != nil {
		return nil, fault("interrupted", "程序输出上传已中断。"+err.Error())
	}
	return v, err
}

func (j *fetchJob) pipe() error {
	ctx, cancel := context.WithCancel(j.c.fetchContext)
	defer cancel()
	var src io.ReadCloser = io.NopCloser(j.input)
	var cmd *exec.Cmd
	if len(j.producer) > 0 {
		cmd = exec.CommandContext(ctx, j.producer[0], j.producer[1:]...)
		isolateProducer(cmd)
		cmd.Stderr = os.Stderr
		pipe, err := cmd.StdoutPipe()
		if err != nil {
			return err
		}
		if err = cmd.Start(); err != nil {
			pipe.Close()
			return fault("producer_failed", "无法启动数据生成程序，请检查程序路径和权限")
		}
		src = pipe
		// A process can exit before a descendant closes its copy of stdout.
		closeOnStop := context.AfterFunc(ctx, func() { pipe.Close() })
		defer closeOnStop()
		defer func() {
			if cmd.ProcessState == nil {
				cancel()
				pipe.Close()
				_ = cmd.Wait()
			}
		}()
	}
	// Never checkpoint a publishable digest before Wait succeeds, even
	// when the final part ends exactly at a multipart boundary.
	j.beforeEOF = func() error {
		if cmd != nil {
			if err := cmd.Wait(); err != nil {
				return fault("producer_failed", fmt.Sprintf("数据生成程序失败（%v），未发布目标", err))
			}
		}
		return ctx.Err()
	}
	return j.stream(ctx, cancel, &sourceResponse{body: src, size: -1})
}
