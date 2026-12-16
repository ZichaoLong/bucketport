# 可重复的目录恢复对照

本目录的 `matrix.py` 仅依赖 Python 3.9+ 标准库。选择特定工具时再安装该工具。生成的清单与文件数据分开放。恢复测试只读源目录，下载到每轮单独的临时目录，逐项核对相对路径、大小和 SHA-256。它不负责创建或删除远端空间。

## 本地先跑一轮

```sh
python3 benchmarks/matrix.py prepare fixture --count 1000
python3 benchmarks/matrix.py restore fixture --tool path --source fixture/data --results runs.jsonl --fsync
python3 benchmarks/matrix.py report runs.jsonl --output comparison
```

生成目录必须不存在。默认每 500 个文件一个子目录，轮换 0、256、4096、8192、32768 字节。加 `--size` 可固定每个文件的字节数。生成文件可大于内存，但磁盘应容纳源和临时副本。加 `--work` 选择本地临时盘。用新名称生成 HTML 与 CSV，避免覆盖已有记录。

## 对比多个入口

请先确认有权使用的独立测试前缀和容量。自行把 `fixture/data` 发布到该前缀。普通对象与 bundle 分开放。命令使用同一个清单，前缀应直接包含 `00000` 等目录。

```sh
bucketport put -r local:fixture/data obs:test/ordinary
bucketport bundle create local:fixture/data obs:test/packed
python3 benchmarks/matrix.py restore fixture --tool bucketport --source obs:test/ordinary --label ordinary --results runs.jsonl
python3 benchmarks/matrix.py restore fixture --tool shell --source obs:test/packed --label bundle --results runs.jsonl
python3 benchmarks/matrix.py restore fixture --tool path --source /path/to/mount/test/ordinary --label mount --results runs.jsonl
python3 benchmarks/matrix.py restore fixture --tool obsutil --source obs://example/test/ordinary/ --results runs.jsonl
python3 benchmarks/matrix.py restore fixture --tool moxing --source obs://example/test/ordinary/ --results runs.jsonl
```

- `bucketport` 和 `shell` 可加 `--profile`、`--host` 或 `--binary`。每轮新建会话。要测长连接延迟，额外在同一 shell 中重复执行相同的短命令，首条单列。
- `path` 走 Python 单线程 `copytree`，可比较本地、NFS、obsfs 与 Bucketport 挂载。若目标系统不支持文件属性复制，先解决环境限制再对照。
- `obsutil` 用递归平铺下载，可用 `--config` 指向私有配置。MoXing 使用已配置的 Python 环境。另有 `--tool sdk --factory 模块:函数`，工厂函数返回已授权的 OBS Python 客户端，按已知清单下载。该项省去了服务端列举。不要把密钥、签名链接或敏感信息放入命令、分组名或结果。
- `--repeat` 默认 3。每轮统计从调用到返回的时间。可选 `--fsync` 会在返回后逐文件同步并记录从调用开始的总时间。该值不包含额外 SHA-256 复核或父目录同步。错误轮次保留在 JSONL，进程返回非零。只有通过核验的轮次才进入中位数。
- 结果中的 `fixture` 是完整清单的摘要。对比时要同时核对清单、工具版本、并发、冷暖缓存、文件系统及持久化语义。独立挂载不用清全机缓存。轮换运行顺序，避免同时写同一块盘。完成后仅清理本次生成并确认归属的样本。

## 其他工作负载

[验收说明](../docs/ACCEPTANCE.md)列出了分页、同步、故障和真实站点测试。单个大文件计入本地哈希和最终同步，再独立验证下载内容。增量测试分别修改 0%、1% 和 10%，再做等长且时间不变的修改，校验所有目标文件。训练对照固定样本和输入顺序，记录首次与重复读取、p95、有效样本率、GET 次数和下载量。不要将未实现某种操作的工具记为零分。
