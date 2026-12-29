package main

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"unicode"

	"github.com/rivo/uniseg"
	"golang.org/x/term"
)

func padCells(s string, n int) string {
	return s + strings.Repeat(" ", max(0, n-uniseg.StringWidth(s)))
}
func columns(w io.Writer) int {
	if file, ok := w.(*os.File); ok {
		if n, _, e := term.GetSize(int(file.Fd())); e == nil && n > 0 {
			return n
		}
	}
	return 100
}

func clipped(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if uniseg.StringWidth(s) <= n {
		return s
	}
	g := uniseg.NewGraphemes(s)
	end, used := 0, 0
	for g.Next() {
		used += g.Width()
		if used >= n {
			break
		}
		_, end = g.Positions()
	}
	return s[:end] + "…"
}

type textRows [][2]string

func (rows textRows) print(w io.Writer) error {
	return rows.render(w, columns(w), rows.labelWidth())
}
func (rows textRows) labelWidth() int {
	widest := 0
	for _, row := range rows {
		widest = max(widest, uniseg.StringWidth(row[0]))
	}
	return widest
}
func (rows textRows) render(w io.Writer, width, widest int) error {
	for _, row := range rows {
		sep := strings.Repeat(" ", widest+2-uniseg.StringWidth(row[0]))
		if widest+4+uniseg.StringWidth(row[1]) > width {
			sep = "\n    "
		}
		if _, e := fmt.Fprintf(w, "  %s%s%s\n", row[0], sep, row[1]); e != nil {
			return e
		}
	}
	return nil
}
func safeLabel(v string) string {
	if strings.IndexFunc(v, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return strconv.QuoteToGraphic(v)
	}
	return v
}
func welcome(w io.Writer) error {
	return renderWelcome(w, columns(w))
}

func renderWelcome(w io.Writer, width int) error {
	fmt.Fprintln(w, "Bucketport\n\n  local:  本地文件或目录\n  obs:    OBS 文件或目录，默认位置")
	fmt.Fprintln(w)
	rows := textRows{
		{"ls   cd   pwd   cat   less", "浏览本地或 OBS 文件"},
		{"cp local:文件 obs:目录/", "上传"},
		{"cp obs:文件 local:目录/", "下载"},
		{"cp   mv   rm   mkdir", "复制、移动、删除、创建目录"},
		{"sync local:源目录/ obs:目标目录/", "单向同步，可交换源和目标"},
		{"fetch 链接 obs:目标文件", "从 HTTPS 链接直接下载到 OBS"},
		{"link obs:文件", "生成浏览器临时下载链接"},
	}
	widest := rows.labelWidth()
	if err := rows.render(w, width, widest); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(w, tarHint(width, widest)); err != nil {
		return err
	}
	if err := (textRows{{"cleanup", "清理我的中断任务和临时文件"}}).render(w, width, widest); err != nil {
		return err
	}
	fmt.Fprintln(w)
	// Break only between complete hints when the terminal is narrow.
	notes := func(sep string, items ...string) error {
		line := "  " + items[0]
		for _, item := range items[1:] {
			if uniseg.StringWidth(line+sep+item) > width {
				if _, err := fmt.Fprintln(w, line); err != nil {
					return err
				}
				line = "  " + item
			} else {
				line += sep + item
			}
		}
		_, err := fmt.Fprintln(w, line)
		return err
	}
	if err := notes("", "cp 复制目录加 -r。", "sync 按大小和修改时间更新，", "默认保留目标独有文件。"); err != nil {
		return err
	}
	fmt.Fprint(w, "\nbundle · 大量小文件的高性能存储与读取\n\n")
	if err := notes("", "将大量小文件合并存储，", "保留原有目录结构，", "批量读取时可减少 OBS 请求。"); err != nil {
		return err
	}
	if err := notes("", "ls 中标记为 [bundle] 的目录内部只读。", "创建和使用方法见 help bundle。"); err != nil {
		return err
	}
	fmt.Fprintln(w)
	if err := notes("    ", "help all 查看全部命令", "help <命令> 查看用法", "exit 或 Ctrl+D 退出"); err != nil {
		return err
	}
	_, e := fmt.Fprintln(w)
	return e
}

// Keep both directions together even in a split terminal.
func tarHint(width, labelWidth int) string {
	label := padCells("tar -caf 归档 目录", labelWidth)
	for _, text := range []string{"打包，-xf 解包。支持本地 ↔ OBS 和 OBS 内操作", "打包，-xf 解包。双向及 OBS 内"} {
		line := "  " + label + "  " + text
		if uniseg.StringWidth(line) <= width {
			return line
		}
	}
	for _, line := range []string{"  tar -caf 归档 目录  打包，-xf 解包。双向及 OBS 内", "  tar -caf 打包，-xf 解包，双向及 OBS 内"} {
		if uniseg.StringWidth(line) <= width {
			return line
		}
	}
	return "  tar -caf 打包 -xf 解包"
}
