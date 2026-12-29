package main

import (
	"path"
	"path/filepath"
	"strings"
)

// Persist the encoder recipe with the source identity. Change the revision
// whenever a change in ordering, headers or encoder settings affects replay.
type tarPlan struct {
	Revision int    `json:"revision"`
	Codec    string `json:"codec"`
	Prefix   string `json:"prefix,omitempty"`
}

const tarUsage = "用法 tar -caf 归档 目录，tar -caf 归档 -C 目录 . 或 tar -xf 归档 -C 新目录"

func archiveSuffix(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".tar":
		return "tar"
	case ".zst", ".tzst":
		return "zstd"
	case ".gz", ".tgz":
		return "gzip"
	case ".xz", ".txz":
		return "xz"
	case ".bz2", ".tbz", ".tbz2":
		return "bzip2"
	}
	return ""
}

type tarArgs struct {
	create, extract, auto bool
	codec, archive, dir   string
}

var tarLong = map[string]string{
	"--create": "c", "--extract": "x", "--auto-compress": "a",
	"--file": "f", "--directory": "C", "--gzip": "z", "--xz": "J", "--bzip2": "j", "--zstd": "zstd",
}

// Consume only tar switches, leaving global flags and cp --exec arguments alone.
func (a *tarArgs) option(args []string, index *int) (bool, error) {
	s := args[*index]
	if s == "-" || !strings.HasPrefix(s, "-") {
		return false, nil
	}
	flags := s[1:]
	var inline string
	var eq bool
	if strings.HasPrefix(s, "--") {
		var key string
		key, inline, eq = strings.Cut(s, "=")
		if key == "--stdout" {
			return true, fail("请用 tar -cf - obs:目录 输出到管道")
		}
		flags = tarLong[key]
		if flags == "" {
			return false, nil
		}
		if eq && flags != "f" && flags != "C" {
			return true, fail("选项 %s 不接受值", key)
		}
	} else if s == "-h" {
		return false, nil
	}
	for len(flags) > 0 {
		f := flags[:1]
		if strings.HasPrefix(s, "--") {
			f = flags
		}
		flags = flags[len(f):]
		switch f {
		case "c", "x", "a":
			p := map[string]*bool{"c": &a.create, "x": &a.extract, "a": &a.auto}[f]
			if *p {
				return true, fail("重复选项 -%s", f)
			}
			*p = true
		case "z", "J", "j", "zstd":
			if a.codec != "" {
				return true, fail("只可指定一种压缩格式")
			}
			a.codec = map[string]string{"z": "gzip", "J": "xz", "j": "bzip2", "zstd": "zstd"}[f]
		case "f", "C":
			p := &a.archive
			if f == "C" {
				p = &a.dir
			}
			if *p != "" {
				return true, fail("重复选项 -%s", f)
			}
			if !eq {
				inline = flags
				flags = ""
				if inline == "" && *index+1 < len(args) {
					(*index)++
					inline = args[*index]
				}
			}
			if inline == "" || (inline != "-" && strings.HasPrefix(inline, "-")) {
				return true, fail("-%s 需要路径", f)
			}
			*p = inline
		default:
			return true, fail("不支持的 tar 选项 -%s。%s", f, tarUsage)
		}
	}
	return true, nil
}

func (a tarArgs) resolve(pos []string, o *options) ([]string, error) {
	if a.create == a.extract || a.archive == "" {
		return nil, fail(tarUsage)
	}
	o.tar = tarPlan{Revision: 2, Codec: a.codec}
	if a.extract {
		if a.auto || a.archive == "-" || a.dir == "" || a.dir == "-" || len(pos) != 1 {
			return nil, fail(tarUsage)
		}
		o.b["extract"] = true
		return []string{"tar", a.archive, a.dir}, nil
	}
	if len(pos) != 2 || (a.dir != "" && pos[1] != ".") {
		return nil, fail(tarUsage)
	}
	src := pos[1]
	if a.dir != "" {
		src = a.dir
	} else {
		space, name := location(src)
		root := path.Base(name)
		if space == "local" {
			root = filepath.Base(name)
		}
		if root != "." {
			if !validTarName(root) || strings.Contains(root, "/") {
				return nil, fail("请使用 -C 目录 . 打包该目录的内容")
			}
			o.tar.Prefix = root + "/"
		}
	}
	if src == "-" {
		return nil, fail(tarUsage)
	}
	if a.auto && a.codec != "" {
		return nil, fail("-a 和显式压缩选项不能同时使用")
	}
	if o.tar.Codec == "" {
		o.tar.Codec = "tar"
	}
	if a.archive == "-" {
		if a.auto {
			return nil, fail("管道没有后缀，请用 -cf -、-czf -、-cJf -、-cjf - 或 --zstd -cf -")
		}
		o.b["stdout"] = true
		return []string{"tar", src}, nil
	}
	format := archiveSuffix(a.archive)
	if a.auto {
		if format == "" {
			return nil, fail("无法选择压缩格式，请使用 .tar、.tar.zst、.tar.gz、.tar.xz 或 .tar.bz2")
		}
		o.tar.Codec = format
	} else if (format != "" && format != o.tar.Codec) || (format == "" && endsCompressed(a.archive)) {
		return nil, fail("归档后缀与打包选项不符，请用 -caf 自动选择格式")
	}
	if strings.HasSuffix(a.archive, "/") {
		return nil, fail("请指定归档文件名")
	}
	return []string{"tar", src, a.archive}, nil
}
