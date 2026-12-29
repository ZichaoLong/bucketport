package main

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
)

func matchesListing(row, i Info) bool {
	return i.Size == row.Size && i.ETag == row.ETag && (row.Modified == "" || i.Modified == row.Modified) && (row.Version == "" || row.Version == i.Version)
}

// A stale LIST row and a fresh HEAD must never be shown as one object.
func (c *Client) headListed(full string, row Info) (Info, error) {
	i, err := c.stat(full)
	if err != nil {
		return Info{}, fault(asFault(err).Code, fmt.Sprintf("%q: %s", full, err))
	}
	if !matchesListing(row, i) {
		return Info{}, fault("conflict", fmt.Sprintf("列举后对象已变化 %q，请刷新后重试", full))
	}
	return i, nil
}

func showStamp(s string) string {
	if v := canonicalTime(s); v != "" {
		return v
	}
	return "-"
}

func printPage(w io.Writer, pg Page, mode string) error {
	original, obs := mode == "original" || mode == "both", mode == "obs" || mode == "both"
	width := columns(w)
	out := bufio.NewWriter(w)
	w = out
	var ow, mw int
	if mode != "" {
		ow, mw = len("ORIGINAL"), len("OBS")
		for _, i := range pg.Entries {
			ow = max(ow, len(i.Mtime))
			mw = max(mw, len(i.Modified))
		}
		if original {
			fmt.Fprintf(w, "%-*s  ", ow, "ORIGINAL")
		}
		if obs {
			fmt.Fprintf(w, "%-*s  ", mw, "OBS")
		}
		fmt.Fprintln(w, "        SIZE  NAME")
	}
	for _, i := range pg.Entries {
		suffix := ""
		if i.Dir {
			suffix = "/"
		}
		name := i.Key
		if badChars(name) {
			name = strconv.Quote(name)
		}
		if i.Bundle != "" && i.Dir {
			suffix += "  [bundle]"
		}
		size := readableSize(i.Size)
		if i.Dir && i.Bundle == "" {
			size = ""
		}
		if original {
			fmt.Fprintf(w, "%-*s  ", ow, showStamp(i.Mtime))
		}
		if obs {
			fmt.Fprintf(w, "%-*s  ", mw, showStamp(i.Modified))
		}
		if width < 36 && mode == "" {
			fmt.Fprintf(w, "%s%s  %s\n", name, suffix, size)
		} else {
			fmt.Fprintf(w, "%12s  %s%s\n", size, name, suffix)
		}
	}
	if pg.Next != "" {
		fmt.Fprintln(w, "--cursor", pg.Next)
	}
	return out.Flush()
}

func printStat(w io.Writer, i Info) error {
	var rows textRows
	add := func(label, value string) {
		if value != "" {
			rows = append(rows, [2]string{label, safeLabel(value)})
		}
	}
	add("路径", i.Key)
	if i.Dir {
		add("类型", "目录")
	} else {
		add("大小", fmt.Sprintf("%d 字节", i.Size))
	}
	add("原始修改时间", showStamp(i.Mtime))
	add("OBS 修改时间", showStamp(i.Modified))
	add("ETag", i.ETag)
	add("版本", i.Version)
	add("SHA-256", i.SHA)
	add("bundle", i.Bundle)
	add("打包标识", i.PackID)
	if i.UID != nil {
		add("UID", fmt.Sprint(*i.UID))
	}
	if i.Archive {
		add("归档", "是")
	}
	return rows.print(w)
}
