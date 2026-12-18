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
func safeLabel(v string) string {
	if strings.IndexFunc(v, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return strconv.QuoteToGraphic(v)
	}
	return v
}
func welcome(w io.Writer) error {
	fmt.Fprintln(w, "Bucketport\n\n  local:  运行 Bucketport 的机器\n  obs:    OBS 文件，省略前缀时的默认位置")
	fmt.Fprintln(w)
	rows := textRows{
		{"ls   cd   pwd   cat   less", "浏览本地或 OBS 文件"},
		{"cp local:文件 obs:目录/", "上传"},
		{"cp obs:文件 local:目录/", "下载"},
		{"cp   mv   rm   mkdir", "管理文件"},
		{"sync local:源目录/ obs:目标目录/", "单向同步，也可反向"},
		{"fetch 链接 obs:目标文件", "从 HTTPS 直链传入 OBS"},
		{"link obs:文件", "生成临时下载链接"},
		{"tar local:目录 obs:文件.tar", "打包，可反向或在 OBS 内"},
		{"tar -x obs:文件.tar local:新目录", "解包，也支持 .tar.zst"},
	}
	if e := rows.print(w); e != nil {
		return e
	}
	fmt.Fprintln(w, "\n  cp 复制目录加 -r。sync 默认更新同名文件，详见 help sync\n  [bundle] 内部只读。大量小文件如何打包，见 help bundle")
	_, e := fmt.Fprint(w, "\n  help all 查看更多命令，help <命令> 查看用法\n\n")
	return e
}
