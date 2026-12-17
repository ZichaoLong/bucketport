package main

import (
	"fmt"
	"io"
	"os"
	"strings"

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
	widest := 0
	for _, row := range rows {
		widest = max(widest, uniseg.StringWidth(row[0]))
	}
	return rows.render(w, columns(w), widest)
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
func welcome(w io.Writer) error {
	fmt.Fprintln(w, "Bucketport\n\n  local  本地文件\n  obs    OBS 文件，默认操作位置")
	fmt.Fprintln(w)
	rows := textRows{
		{"ls   cd   pwd   cat   less", "浏览文件"},
		{"put 本地路径 OBS路径", "上传"},
		{"get OBS路径 本地路径", "下载"},
		{"sync local:源目录 obs:目标目录", "单向同步，也可反向"},
		{"fetch 链接 obs:目标文件", "从 HTTPS 直链传入 OBS"},
		{"cp   mv   rm   mkdir", "管理文件"},
	}
	if e := rows.print(w); e != nil {
		return e
	}
	fmt.Fprintln(w, "\n  put 和 get 上传下载目录需加 -r 参数\n  [bundle] 内部只读。大量小文件如何打包，见 help bundle")
	_, e := fmt.Fprint(w, "\n  help all 查看更多命令，help <命令> 查看用法\n\n")
	return e
}
