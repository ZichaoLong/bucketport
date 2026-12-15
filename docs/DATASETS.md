# 训练数据集

共享站点将 OBS 挂载成 Linux 只读目录。可以在自己的 OBS 空间制作数据集。站点管理员可向 /public 发布，成员可读取公共目录和自己的目录。Linux 挂载也使用这个身份边界，读取、映射和预取都无需在用户目录落盘。

## 先选训练路径

每个数据版本的说明建议先写推荐训练路径、文件格式和可用的读取器，再列整套取回方式。已有布局可以在本机运行 `bucketport dataset show 站点路径` 查看 Linux 训练目录、可读取文件数和底层数据分片数。

| 数据格式 | 用户按什么路径训练 |
| --- | --- |
| 普通 Parquet 或 WebDataset tar | 将文件路径传给 PyArrow、Hugging Face 或 WebDataset 等对应的读取器。挂载直接呈现原文件。 |
| 许多图像、深度和标注小文件 | 制作者可用 `dataset create` 将同帧文件放到相邻位置。训练代码继续按原目录和文件名打开它们。 |
| 整套下载包 | 下载说明给出压缩包和校验方法。需要本地展开目录的读者按说明解包。 |

发布者先确定读取器会打开哪些文件，再决定是否制作 Bucketport 分片布局。分片影响相邻读取的成本，采样顺序由训练代码决定。语料可让现有读取器顺读多个分片，在已组成的文档之间打乱顺序。多帧视觉可把已选中的帧文件一起预取，保留原来的视角组合。

## 读取的三个层次

| 用法 | 随训练代码携带 | 何时适合 |
| --- | --- | --- |
| 换数据根目录 | 普通文件路径 | 直接运行原有 loader，可随机打开文件和只读 mmap |
| 提前预取 | 可选的相对路径提示 | loader 已确定下一批文件，希望合并相邻范围并提前下载 |
| 选择采样清单 | 样本记录，或布局加 seed、epoch、window | 希望提高片内利用率，或复现多帧抽样 |

第一层直接将根指向 `/mnt/bucketport/public/…` 或 `/mnt/bucketport/home/登录名/…`。也可运行 `bucketport ls training/v1/scene`、`bucketport get training/v1/scene/01.jpg ./01.jpg`。普通 OBS 对象也可从挂载点打开。

选用 Python 辅助函数时，将发行包的 `python/` 放到 PYTHONPATH。以下代码在本地盘、NFS 和 Bucketport 上使用同一份相对路径。预取默认在站点登记后立即返回。普通文件系统直接返回 0。预取队列已满或服务不可用时，Python 接口会抛出 OSError。只把预取作为优化的程序可捕获该错误，继续按路径读取。

```python
from pathlib import Path
from bucketport_dataset import prefetch, samples

root = Path(data_root)
for sample in samples(root, manifest="epoch.jsonl", seed=7, epoch=2, window=32):
    paths = sample["paths"]
    prefetch(root, paths)
    consume([root / p for p in paths])
```

可将预取放在消费当前批次之前的流水线中。对跨度大的稀疏请求，服务会拆分范围。实际吞吐取决于热点是否放得下、片内有效字节比例和解码时间。普通路径访问可采用自己的抽样策略。

普通 OBS 大文件支持按打开的文件自适应预读。连续读取会逐渐扩大窗口，跳到远处时恢复按需读取。知道下一组列块或行组位置的程序可额外提示字节范围，三元组依次为相对路径、从零开始的偏移和长度。预取和实际读取共享站点缓存及传输名额。

```python
prefetch(root, ranges=[("train/part-01.parquet", offset, length)])
```

手动预热一组文件可运行 `bucketport dataset prefetch 站点目录 --files-from paths.txt --wait`。清单为 UTF-8，每行一个相对该目录的文件路径。一次可提示最多 4,096 项，字节量受站点缓存预算约束。

## 制作布局与采样清单

```sh
bucketport dataset create ./images training/v1 --layout layout.json --dry-run
bucketport dataset create ./images training/v1 --layout layout.json
bucketport dataset show training/v1
bucketport dataset save-order training/v1 orders/seed-7 --seed 7
bucketport dataset samples training/v1 > epoch.jsonl
bucketport dataset save-order training/v1 orders/experiment --from epoch.jsonl
bucketport dataset samples training/v1 --order orders/experiment > replay.jsonl
bucketport dataset repack training/v1 training/v2 --order orders/experiment --dry-run
bucketport dataset verify training/v1
```

布局指定哪些文件放在一起，以及哪些文件组成一个默认样本。按顺序采用首个匹配的正则规则。group 决定物理排序，sample 给出样本标识，未匹配文件使用自己的相对路径。例如以下规则把场景内同帧的颜色、深度和位姿放在一起。

```json
{"rules":[{"match":"^([^/]+)/(color|depth|pose)/([^/.]+)\\.[^/]+$","group":"${1}/${3}","sample":"${1}/${3}"}]}
```

物理布局决定哪些文件相邻。采样清单决定读取顺序，用户也可以按任意顺序打开文件。全局随机访问分散在很多分片时，冷读仍可能受 OBS 请求延迟限制。

保存清单只写元数据，绑定源内容版本。加 --seed 7 会对整个样本流做可复现的随机排列，在索引暂存目录临时排序样本描述。相同输入和种子可复现同一排列，重复样本仍逐条保留。公开数据的读者可以把清单或新布局发布到自己的目录。原始清单记录 id、paths，非空样本可见首个分片号 shard（从 1 起）。自定义 loader 可以通过 `record_order(filename, data_version)` 写入实际采用的 id、scene、frame_ids 和 paths。使用 window=1 会逐条回放，window 大于 1 时在连续窗口内按 seed 和 epoch 重排。对本地盘或 NFS，携带同一份 JSONL。对挂载也可省略 manifest，或传入远端 order。应用负责按记录中的实际帧号解码。

repack 将清单中优先出现的成员排到前面，保留其余所有文件，写出完整的新布局。去掉 --dry-run 执行。改采样顺序通常只需 save-order。内容版本涵盖每个文件的路径、长度、摘要与目录，物理索引摘要单独记录。

## 构建、校验和运维

create 可以从本地目录、tar、tar.zst 或 `obs:虚拟路径.tar.zst` 流入数据。普通文件和空目录均保留。元数据排序使用私有临时数据库。可通过 BUCKETPORT_DATASET_TMPDIR 显式指定目录，本机 system 入口优先采用站点的 dataset_scratch，其余情况使用操作系统临时目录。成功或返回错误时自动清理。目录输入直接按排序读取，流式 tar 输入需在个人 OBS 暂存约一份解包大小，成功后清理。放弃 tar 构建时，从同一客户端以相同输入、目标和分片大小执行 dataset create 并加 --abort，可回收私有暂存。--dry-run 会给出文件数、解包字节、目标和暂存开销。分片默认 128 MiB，可用 --shard-mib 调整，大文件支持跨片。对普通 OBS 目录，可用 `bucketport tar 远端目录 导出名.tar` 生成通用 tar。

以新的版本目录作为目标。数据、索引、样本页先写入，描述文件最后按禁止覆盖条件创建。中断后重复同一命令会重扫输入并复用已有相同分片。verify 校验逻辑版本、索引和每个分片的云端身份，加 --checksum-data 可完整回读。删除布局前先停用使用它的作业，再用 rm -r 指定该版本的目录。

挂载安装、内存范围和回退见 [管理员手册](ADMIN.md)。
