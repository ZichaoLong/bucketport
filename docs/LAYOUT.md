# 把经常一起读的文件放在一起

**只关心文件存放时，直接创建 bundle 即可。** 默认按路径自然排序，数字 2 排在 10 前。布局只改变分片里的先后次序。目录、空文件、未匹配文件都会保留。日常读取无需携带布局文件。

## 两个目录中同名的文件

在输入目录外保存 `layout.json`。

```json
{"together":["images/{id}.jpg","labels/{id}.txt"]}
```

```sh
bucketport bundle create local:./data obs:images --layout local:layout.json --dry-run
```

检查匹配和未匹配的文件数、完整组、缺项与示例、跨片组、预计片数和填充率。去掉 `--dry-run` 才发布。普通组能放进一片就尽量不拆。超过 `--shard-mib` 目标的组或大文件可以跨片。小片易于局部复用，大片有助于密集连续读取。

- 模板覆盖完整相对路径。每个占位符匹配一个路径段内的非空字符串。同组模板必须含相同名称的占位符，每个名称各出现一次。使用固定字符分隔。值逐字匹配，01 和 1 有区别。
- 多套关系可写成 `{"groups":[["a/{id}.jpg","b/{id}.png"],["{scene}/x/{i}.jpg","{scene}/y/{i}.txt"]]}`。同一文件匹配多个模板会报错。
- 模板能检查缺项。只有每一组确实恰好是一个训练样本时才加 `--samples`。此时缺项或全部未匹配会失败。未匹配的附属文件仍存入 bundle。多视角、共享文件、重复采样通常在加载器中处理。

## 复杂关系用 Python 描述

执行 `bucketport help python` 加载可选的辅助包。下面按每 8 帧一组排列，序号由文件名给出。

```python
from bucketport import layout

def key(p):
    if p.suffix in (".jpg", ".txt") and p.stem.isdecimal():
        return (int(p.stem) // 8,)
    return None

layout.build("./data", key, "plan.jsonl.gz")
```

回调收到相对路径 PurePosixPath。键由非空元组或列表给出，元素为字符串或有符号 64 位整数。键相同就放一起，键之间按元素依次排序，同组内按路径自然排序。None 表示使用默认排列，排在显式组之后。按不同场景分开时可返回 `(p.parts[0], int(p.stem) // 8)`。回调只在制作者端执行。

生成的文件同样交给 `--layout local:plan.jsonl.gz`。也可自行输出 JSONL，每行形如 `{"path":"images/9.jpg","key":[1]}`。只列出想指定的路径。重复、未知路径或不合法的键会报错。键已明确分组时，工具无法推断本来应有几个文件，制作者应自行核对完整性。

## 大清单的保存与转换

```python
layout.convert("plan.jsonl.gz", "readable.jsonl")
layout.convert("readable.jsonl", "copy.jsonl.gz")
layout.compile("plan.jsonl.gz", "./data", "plan.bin")
layout.export("plan.bin", "./data", "equivalent.jsonl.gz")
```

文本便于检查，gzip 压缩后仍可流式处理。二进制保存等效顺序和分组，约每个指定文件 4 字节，另有 88 字节固定开销。100 万条约 3.81 MiB。导出后键会变成顺序编号，原始命名和回调请另存。编译与导出依赖相同文件名集合，会使用 SQLite 临时磁盘。路径清单的摘要不校验文件正文。所有输出使用新文件，保存在输入目录外。

需要更精细的匹配也可在 JSON 使用 Go 正则。按先后选第一条命中，展开结果相同的文件成组。与模板同时命中会报错。

```json
{"rules":[{"match":"^([^/]+)/(image|mask)/([0-9]+)\\..+$","group":"${1}/${3}"}]}
```

## 对比后再重排

```sh
bucketport bundle index obs:images | gzip > existing.jsonl.gz
bucketport bundle repack obs:images obs:next --dry-run --layout local:layout.json --preview-index local:trial.jsonl.gz
python examples/trace.py trace.jsonl existing.jsonl.gz trial.jsonl.gz
```

用随包示例的实际路径替换 examples。trace.jsonl 由[读取记录](PYTHON.md)生成。预演写入指定的新文件，在 OBS 上不发布。模拟片号只对这次预演有效，不能当作上线后的映射。预演整包仍需遍历索引，tar 输入需解析归档。完整重排会重读源和写一份新数据，改动前检查空间与收益。按相同任务测量吞吐、等待、GET 和流量，再决定是否切换。
