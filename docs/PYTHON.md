# Python 辅助包

命令行、挂载读取和默认打包都可独立使用。需要生成布局或优化加载器时，在运行程序的机器执行 `bucketport help python`。它会显示安装目录、适合当前平台的环境命令、wheel 和示例路径。临时将 python 目录加入 PYTHONPATH，或把 wheel 安装到训练环境，任选一种。Python 3.9 及以上，仅用标准库。更换环境或升级后，确认实际加载的版本与位置。

```sh
python -c 'import bucketport as bp; print(bp.__version__, bp.__file__)'
```

[先读简版](TRAINING.md) · [布局生成](LAYOUT.md) · [示例目录](../examples) · [文件约定](FORMAT.md)

## 预取与原加载器

```python
import bucketport as bp

bp.prefetch(root, ["images/1.jpg", "labels/1.txt"])
bp.prefetch(root, ranges=[("text.parquet", offset, length)], wait=True)
before = bp.cache_stats(root)
for ids in bp.lookahead(batch_sampler, root, paths_for, ahead=3):
    train(load(ids))
after = bp.cache_stats(root)
```

- root 是挂载内的数据目录或本地目录。路径相对 root，使用正斜杠。范围单位是字节。调用方自行确定范围，Parquet 通常先试原生的列和行组选择。普通对象与 bundle 都可提示。
- 单次 prefetch 最多 4096 项，另受请求大小和缓存预算约束。默认异步，返回已接收数。wait 等待这次处理，但缓存仍可淘汰。大清单用 lookahead 分批提交。独立挂载可设 BUCKETPORT_PREFETCH_SOCKET。
- 本地盘和 NFS 上 prefetch 返回 0，cache_stats 返回 None，lookahead 透传。自定义容器须能看到站点的 FUSE 挂载和套接字。挂载统计由多人共享。比较前后 data_gets 和 downloaded_bytes 的差值时需考虑其他读者。
- 每个输入批次仅取一次。首次提示覆盖当批和后续 ahead 批，再按窗口去重。ahead=0 关闭。采样器与增强若共用随机数发生器，提前选择可能改变随机序列。使用独立的种子或先记录选择结果。默认遇到预取 I/O 故障会警告并继续正常读取。可用 errors="raise" 检验，或 "ignore" 忽略提示失败。实际读文件的错误仍会传递。

| 已有代码 | 接入位置 |
| --- | --- |
| 按索引随机访问 | 包装原 batch_sampler，传给 DataLoader。避免再传 shuffle 或 batch_size |
| 只能知道当前批 | 在 __getitems__ 内先提示整批，再读取 |
| 多视角随机选择 | 先确定场景和帧号，再提示并交给原来的 load_sequence，禁止重新抽样 |
| IterableDataset | 在 rank 和 worker 分流后包装各自的数据流，避免重复读取 |
| 多进程 DataLoader | 在主进程提供已选索引，worker 依然负责解码。框架的 prefetch_factor 会额外提前取批 |

完整函数见 [loaders.py](../examples/loaders.py)。[torch_demo.py](../examples/torch_demo.py)可在安装 PyTorch 的环境中直接运行。

## 记录真实输入与测算

```python
with bp.trace("trace.jsonl", data_version) as emit:
    for item in chosen:
        emit({"id": str(item.id), "paths": item.paths, "meta": {"label": item.label}})

records = list(bp.samples(root, manifest="trace.jsonl", data_version=data_version))
paths = [p for row in records[:32] for p in row["paths"]]
print(bp.analyze(root, paths, index="mapping.jsonl.gz"))
```

data_version 来自 `bucketport --json bundle info obs:images`。id 是相对路径形式的字符串，paths 是非空相对路径列表。可重复引用共享文件，其他业务字段放进 meta。record_order 与 trace 等效。默认 window=1 逐条回放，较大 window 会用 seed 和 epoch 对每个连续窗口分别打乱。无 manifest 时从站点挂载对应的 bundle 取采样清单，可指定 order="obs:orders/run1"。

```sh
bucketport bundle save-order obs:images obs:orders/run1 --from local:trace.jsonl
bucketport bundle samples obs:images --order obs:orders/run1 > replay.jsonl
bucketport bundle index obs:images | gzip > mapping.jsonl.gz
```

save-order 逐个检查路径和内容版本。加 `--seed 7` 会在元数据临时盘做全局洗牌。若已有明确生成的样本，可省略 --from。清单不复制数据。执行 `bundle repack` 加 `--order obs:orders/run1` 可按首次出现的位置重排，保留其余文件，成本见[布局](LAYOUT.md)。

analyze 将这批文件当作同一组冷读提示，按物理区间去重，估算片数、GET、有效字节、下载量和放大倍数。合并间距默认 128 KiB，可传 gap。实际结果受请求拆批、缓存、动态间距和其他读者影响，估算不包含索引、解码和进程开销。单个小分析优先用 `bundle index obs:images --path images/1.jpg` 等精确选取。重复分析大包宜先导出，避免重复请求全量索引。

## 按片打乱

```python
sampler = bp.shard_batches(dataset, root, index="mapping.jsonl.gz",
                           shards=4, batch_size=32, seed=7, epoch=epoch,
                           rank=rank, world_size=world_size, tail="drop")
loader = DataLoader(dataset, batch_sampler=sampler, num_workers=4)
```

dataset 提供长度和 paths_for(i)，也可以传入 paths_for 回调或带 paths 字段的记录列表。文件选择需在这一轮保持固定。每个样本按字节权重归属一片，共享文件的权重按引用数分摊。跨片文件按各部分计算，其他片上的输入也会照常读取。各组顺序和组内索引随 seed、epoch 打乱，批次可跨组。会提前提示当前和下一组，errors="off" 允许单测采样顺序。

同步作业所有 rank 使用相同数据、参数和种子，仅 rank 不同。各 rank 按全局序号轮流取样。每轮调用 set_epoch。默认 tail="keep" 保留所有样本，各 rank 步数可能不同。同步训练请明确选择 drop 丢弃最后不完整的全局批，或 pad 重复最后一个样本补齐。不要再叠加分布式采样器。

保存 `sampler.state_dict(consumed_batches=n)`，n 是这次迭代中已实际完成的本地批次数，不计 worker 提前取走的部分。各 rank 单独保存。重建后调用 `load_state_dict(state)`，继续该轮时不要再次 set_epoch。状态会核对版本、布局、路径序列和采样参数。标签、随机增强、数据划分和模型状态由应用自行核对及保存。

使用站点挂载可省略 index，自动调用 PATH 中的 bucketport 读取物理映射。加载已有索引会对照当前站点的内容和布局版本。本地盘或 NFS 请提供导出文件，建议传 data_version 和 layout_sha256。开始时要扫描映射，内存随所选文件、样本及引用数量增长。百万文件应先测启动与内存，再评估总训练收益。按片仅改变访问顺序，无法保证每次都命中内存或达到带宽上限。
