# 从原来的训练代码开始

| 目标 | 改哪里 | 会改变样本顺序吗 |
| --- | --- | --- |
| 直接读 | 把数据根目录换成站点挂载路径 | 沿用原采样器 |
| 提前准备 | 已确定的批次交给 `lookahead` | 输出顺序保持，采样决策会提前 |
| 减少分散请求 | 发布时将一起读的文件排在一起 | 仅改变文件存放位置 |
| 尽量连续读 | 允许在几片数据内打乱，再切换下一组 | 会，需检查分布 |

## 先改根目录

在 Linux 站点用 `bucketport bundle info obs:images` 查看挂载位置。程序继续用原来的 open、图片库或框架读取。共享目录只读，日志和检查点写在其他位置。普通 OBS 文件同样可读。客户机通过 SSH 使用 CLI 时，挂载路径属于站点。

普通文件的 `stat` 默认显示 OBS 最后修改时间，可复用刚列出的目录页。依赖原始时间的程序可在创建挂载时使用 `--time original`，缺失时仍用 OBS 时间。此模式的冷遍历会逐文件查询 HEAD。只要文件名时先用 `os.listdir`，有类型需求时可用 `os.scandir`。目录很大或扫描耗时过长时，重复访问也可能错过缓存。bundle 文件始终使用索引时间。用[挂载计数](PYTHON.md#挂载计数)比较两种模式。

- 图片、深度图及标注已经以文件形式存在时，bundle 保留原目录结构。由任务代码选择样本、视角、配对和训练集划分。
- Parquet 直接按普通对象存放，用 PyArrow 等选择列、行组与批量大小。已有 WebDataset tar 可继续使用其读取器和打乱策略。语料分片可按文件打乱，再在有限窗口内打乱记录。结构化语料的制作与编码交给数据工具。
- 仅需保存或恢复大量小文件时，到[文件操作](BUNDLE.md)即可。后续步骤按需选择。

## 不改变选样，先试预取

执行 `bucketport help python`，复制显示的环境设置，或在自己的环境安装随包 wheel。只用命令行可执行 `bucketport help prefetch`。

```python
from bucketport import lookahead

def paths_for(ids):
    return [f"images/{i}.jpg" for i in ids]

for ids in lookahead(batches, root, paths_for, ahead=3):
    train(load(ids))
```

这里的 batches 已经选好了样本。paths_for 返回相对于 root 的文件名，应包含标注等实际输入。在本地盘或 NFS，包装器直接传递原批次。在挂载上比较提前 0、1、3、8 批。窗口越大，抢带宽和提前淘汰的风险越高。

加载器还会扫描目录或先读标定文件时，把它们一起提示。解码耗时明显时，可用已有的加载线程或 `buffered` 提前处理。见[预热目录与加载示例](PYTHON.md#预热目录和初始化文件)。

如果一个样本要读多处小文件，可独立改用[布局模板](LAYOUT.md)。先用真实批次预演，比较每批涉及的片数、预计 GET 和多下载的字节。布局与预取可叠加，均不要求改采样算法。

读 Parquet 等大文件时，先让原来的读取库决定所需的列和行组。如果能准确给出文件偏移和长度，可用 `prefetch(..., ranges=...)`。显式范围提示只合并相邻或重叠区间，命中的缓存块会抑制自动顺序预读。实际文件系统仍可能按页读取额外字节。比较首批时间、GET 次数和真实下载量，少读数据也可能带来更多请求。不要把整个文件都交给路径预取再比较局部读取。

## 接受顺序变化，再试按片采样

```python
from bucketport import shard_batches
from torch.utils.data import DataLoader

batches = shard_batches(dataset, root, shards=4, batch_size=32, seed=7)
loader = DataLoader(dataset, batch_sampler=batches, num_workers=4)
for epoch in range(epochs):
    batches.set_epoch(epoch)
    for batch in loader:
        train(batch)
```

dataset 提供 `paths_for(i)` 返回选好的样本路径。每轮打乱分片次序，每次取四片对应的样本混排，同时提示预取。常一起用的数据能合并请求。实际按需下载，跨片和共享文件仍可读取。稀疏访问时不会因设置了四片就总下载四整片。

每片若集中同类标签、同一场景或同一时间段，短时间内看到的数据会更相似。请检查每批、每个 rank 和整轮分布。分布敏感的任务优先保留原采样器。同步训练需选尾批策略，见[接口与恢复](PYTHON.md)。

## 查例子或交给 AI

`bucketport help python` 显示示例和 Skill 路径。[快速示例](../examples/quick.py)只需 Python 标准库。[加载器适配](../examples/loaders.py)包含 PyTorch、迭代流、多视角、分布式、Parquet 和 WebDataset。[完整小测试](../examples/torch_demo.py)用 CPU 验证多进程加载和续跑。

让 AI 读取[随包说明](../skills/bucketport/SKILL.md)和你的实际采样代码。可以提出这样的要求。

> 先固定同一批已选样本，检查标签、训练划分和共享文件。给出最小改动的预取接法，再用读取记录对比现有布局和候选布局。保持原样本与顺序，单独报告改采样顺序的代价。给出可复现的冷读、重复读与正确性测试，未经确认不要重写数据。
