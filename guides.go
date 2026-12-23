package main

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

const guideNames = "all skill stream transfer training python layout sampling"

var guides = map[string]string{
	"transfer": `跨入口传输 · 先用 --dry-run 检查路径、方向和流量
  @cp -r source:/home/user/images target:/home/user/images --dry-run
  @sync source:/home/user/images/ target:/home/user/images/ --allow-relay

NAME:/绝对路径 中的 NAME 可用个人 profile 或 SSH 配置中明确登记的 Host。
跨区中转会使用本设备的下行和上行带宽。自动化命令需明确加 --allow-relay。
同站点直接移动整个 bundle 只改登记和描述文件。移动普通目录需复制和核验。

用移动硬盘搬运 bundle
  @bundle export obs:images local:./disk --dry-run
  @bundle export obs:images local:./disk --volumes 1-3
  @bundle import local:./disk obs:images
  @pending show obs:images

每卷最多 8 GiB，可在不同盘上导出不同卷号，按任意顺序导入到同一个新目标。
收齐并校验后才发布。需要普通目录用 cp -r，需要标准归档用 tar。
`,
	"stream": `上传程序输出 · 在系统终端执行
  bucketport cp --exec obs:images/env.tar -- docker save env:dev
  bucketport cp --exec obs:backup.tar -- tar -cf - ./project
  bucketport cat obs:images/env.tar | docker load

  -- 后直接写程序和参数。退出成功且输出非空才发布，错误输出保留在终端。
  只缓存在途分段。中断后从头生成。--verify 发布后从 OBS 回读一次。
  多级管道可显式运行 bash -o pipefail -c '命令 | 命令'。

已有标准输入
  generator | bucketport cp --stdin --sha256 "$EXPECTED_SHA256" obs:file
  仅在能接受截断风险时用 --trust-eof 替代 --sha256。管道结束不能证明上游成功。
  异常退出或结果不明时，运行 bucketport pending。
`,
	"bundle": `bundle · 大量小文件合并存储，保留目录结构

  @bundle create local:./images obs:images     创建
  @ls obs:images                               浏览
  @bundle info obs:images                      查看挂载位置
  @cp -r  obs:images local:./restored          取回目录

内部文件只读。追加用 @bundle append，替换用 @bundle replace。整包下载见 @help tar。
  @help bundle create     布局和预演
  @help training          训练读取
  @help bundle verify     校验
  @help bundle repack     重新布局
  @help transfer          在入口之间复制，或用移动硬盘分卷搬运
`,
	"training": `使用 OBS 上的数据训练

直接读取
  将数据根目录指向挂载路径。Parquet 和 tar 可沿用原有读取器。

保持训练顺序
  提前准备后续批次                 @help prefetch
  将经常一起读取的文件放在一起     @help layout

接受部分随机性限制
  按片分组、组内随机采样           @help sampling

  @help python                    加载辅助包和查看示例
`,
	"layout": `布局 · 经常一起读的文件尽量放在一起
默认按路径自然排序。可在源目录外创建 layout.json

  {"together":["images/{id}.jpg","labels/{id}.txt"]}

  @bundle create local:./data obs:data --layout local:layout.json --dry-run

先检查未匹配文件、缺项与跨片。去掉 --dry-run 发布。
默认保留所有文件。仅在每组确实是一个训练样本时加 --samples。
复杂排列可用 Python 生成清单。见 @help python
`,
	"sampling": `按片采样 · 在几个分片内打乱，下一轮重新分组
改变了样本顺序。先评估分布，想保留原顺序请用 @help prefetch。

  from bucketport import shard_batches
  batches = shard_batches(dataset, root, shards=4, batch_size=32)
  loader = DataLoader(dataset, batch_sampler=batches)

dataset.paths_for(i) 返回该样本已确定的相对路径。首次需读取映射。
多卡同步训练请显式选择尾批处理方式。见 @help python
`,
	"prefetch": `提前预取 · 在 Linux 站点挂载所在机器执行
  @prefetch obs:images --files-from local:paths.txt --wait
  @prefetch obs:images scene/ scene/1.jpg scene/2.jpg
  @prefetch obs:images data.bin --range 0,65536
  @prefetch obs:images --json

目录以 / 结尾，只预热目录项。--range 指定起点和长度，单位为字节。
省略路径可看挂载范围内的累计统计。

清单每行一个相对路径。--wait 等待本次读取完成，缓存仍可能被淘汰。
Python 使用挂载目录作为 root。执行 @help python 查看加载方式。

  from bucketport import prefetch, lookahead
  prefetch(root, ["scene/1.jpg", "scene/2.jpg"])
  for batch in lookahead(batches, root, paths_for, ahead=3):
      train(load(batch))

paths_for(batch) 返回这批将打开的相对路径。保留原批次顺序。
需同时提示目录或字节范围时，可返回含 paths、directories、ranges 的字典。
`,
}

func showGuide(w io.Writer, key string, inShell bool) (bool, error) {
	if key == "skill" {
		root := installedRoot()
		folder := filepath.Join(root, "skills", "bucketport")
		if !present(filepath.Join(folder, "SKILL.md")) {
			_, err := fmt.Fprintln(w, "请从与当前版本匹配的发行目录运行或安装 Bucketport，再查看 skills/bucketport/SKILL.md。")
			return true, err
		}
		_, err := fmt.Fprintf(w, "Bucketport %s · AI Skill\n  %s\n手册  %s\n示例  %s\n按客户端要求将 Skill 目录链接到个人 Skills 目录下的 bucketport。已有同名配置请先核对。\n本命令只显示位置，不修改配置。\n", version, filepath.Join(folder, "SKILL.md"), filepath.Join(root, "docs"), filepath.Join(root, "examples"))
		return true, err
	}
	if key == "python" {
		_, e := fmt.Fprint(w, pythonHelp())
		return true, e
	}
	body, ok := guides[key]
	if !ok {
		return false, nil
	}
	prefix := "bucketport "
	if inShell && key != "stream" {
		prefix = ""
	}
	_, e := fmt.Fprint(w, strings.ReplaceAll(body, "@", prefix))
	if e == nil && key != "bundle" && key != "stream" {
		_, e = fmt.Fprintln(w, "详细手册  "+filepath.Join(installedRoot(), "docs", map[string]string{"transfer": "BUNDLE.md", "layout": "LAYOUT.md", "training": "TRAINING.md", "sampling": "PYTHON.md", "prefetch": "PYTHON.md"}[key]))
	}
	return true, e
}
