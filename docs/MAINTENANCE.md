# 接续开发与发布

Bucketport 的公共接口是可执行文件及其 CLI JSON。共享站点在 Linux 上根据内核身份授权。个人别名由运行命令的进程直接管理，也可以在 Linux 上交给个人服务。下游工具可以调用这三类入口。部署时从发布包安装，每个站点单独保管凭据和 UID 绑定。[上手说明](../README.md) · [接口文档](INTERFACE.md) · [管理员指南](ADMIN.md)

## 按改动定位源码

| 改动 | 从哪里开始 | 需要一起检查的行为 |
| --- | --- | --- |
| 命令、参数、JSON 和终端 | `main.go`、`command.go`、`help.go`、`completion.go`、`completions/` | 非交互命令与 shell 分别调度。更新帮助、补全和接口文档，并验证 stdout、stderr、退出码 |
| 配置、安装和服务 | `config.go`、`lifecycle.go`、`completion_install.go` | 系统与个人收据独立。配置导出仅带可移植字段。升级、卸载、重装和清除各有不同的状态保留范围 |
| 身份、SSH、云权限 | `server_linux.go`、`bindings_linux.go`、`session.go`、`cloud.go` | 从已连接的 Unix socket 取 UID，将虚拟路径解析到成员或公共前缀。SSH bridge 复用控制连接。数据票据限定对象、方法和有效期 |
| 并发、文件传输和云内复制 | `command.go`、`limits.go`、`limits_linux.go`、`progress.go`、`transfer.go`、`tree.go` | 本机系统入口使用站点数据名额，个人和 SSH 入口使用客户机并发。站点另行调度控制请求。递归传输按文件并发，单个大文件顺序分段。跨入口复制还要核对物理位置和云身份 |
| OBS 目录容量 | `du.go`、`cloud.go`、`session.go` | 服务端逐页统计，客户机合并并排序。检查对象与标记的大小、虚拟根的权限、分组和控制消息内容。用 `go test -run DirectoryUsage ./...` 运行专项用例 |
| OBS 目录打包和浏览器链接 | `pack.go`、`pack_tar.go`、`cloud.go`、`session.go` | 私有分页清单固定输入，分段回执与 OBS 列表核对后跳过正文。合并确认用对象上的任务 ID。浏览器签名独立于普通传输票据。对应测试见 `pack_test.go`、`pack_live_test.go` 和 `link_test.go` |
| 训练数据布局、挂载和采样 | `dataset_build.go`、`dataset_index.go`、`dataset_mount_linux.go`、`dataset_cache.go`、`dataset_order.go`、`dataset_shuffle.go`、`python/bucketport_dataset.py` | 核对逻辑版本与布局摘要、只读挂载和预取的 UID 授权、全局排序临时空间，以及本地盘、NFS 与挂载回放的一致性。[训练数据集](DATASETS.md) |
| 归档、恢复和本机配额 | `archive.go`、`publication.go`、`restore.go`、`views.go`、`localfs.go`、`quota_linux.go`、`platform_*.go` | 发布清单、源清理和旧代回收分别持有状态。目录视图、按路径 Range 恢复、整片校验和目标盘预演应使用同一份清单定义 |

程序版本和控制协议号在 `config.go`，归档索引和发布记录版本分别在 `archive.go` 和 `publication.go`。首次连接系统站点会持久化 UID、登录名和随机前缀的绑定。空家目录可立即浏览，首个对象写入时才在 OBS 中出现实际键。重建站点时，同一区域、桶和前缀还需配合原绑定才能找回原目录。[成员备份与恢复](ADMIN.md#保存账户绑定)

## v0.4.0 修复与接续

| 问题 | 实现和回归入口 |
| --- | --- |
| 选错命令入口 | `validateFlags` 区分顶层与会话内命令，补全使用相同的命令范围。`TestEntryOptions`、`tests/terminal.py` 覆盖参数、管道和终端 |
| 旧编码名称合并 | CLI、交互分词、协议和归档清单在转换前验证 UTF-8。`put -r --remove-source` 预先遍历名称和类型。`TestUTF8BeforeRemovalAndSerialization` 覆盖两个不同旧编码名称 |
| 并发覆盖归档 | 每代独立清单，按父修订竞争一个仅创建的发布记录。读取最新记录使用 OBS 排序及一次刷新列表。中止不确定提交前先裁定该修订。`tests/publication_live.py` 覆盖独立客户端的首次发布、覆盖、丢失确认、中止及回收 |
| 安装中断 | `install.json` 的 `pending` 保存目标版本，直至所有托管文件和服务配置完成。`TestInstallRecoveryAtEachManagedFile` 覆盖新旧哈希组合和外部修改 |
| 下载断点丢失 | `.part.resume` 与数据在同一目标目录，持有源身份指纹、临时文件身份、已同步长度和前缀哈希。目标名加文件锁。`tests/live_transfer.py` 检查 tmpfs 断点丢失后实际请求的 Range 数量和不同状态目录的并发下载 |

用原参数重试中断的工作。归档冲突后需要放弃本机候选时使用 `archive-abort`，退役只对明确停用的代执行。受测桶会忽略 PUT 的 `If-Match` 和 `If-None-Match: *`，发布依靠签名的 `x-obs-forbid-overwrite: true`。历史复现记录见 [v0.3.1 审阅](https://github.com/ZichaoLong/bucketport/blob/5dce1c1/docs/MAINTENANCE.md#v031-审阅发现)。

## 容量、运维与许可

以下边界来自源码审阅。

- **大量小文件的归档。** 清单按成员增长，128 MiB 上限在分片已上传后检查。仅调小分片尺寸不能减少成员数。大目录可按独立子树分别归档。后续可在发布第一片前估算清单大小。`ls` 的分片视图每页会读取清单并遍历各代分片，`--limit` 只限制返回条数。性能测试应分别记录首页延时、OBS 请求数和内存占用。
- **控制连接的容量。** 并发池限制在途控制请求。连接建立、请求排队和慢客户端的响应写入有各自的资源开销。现版每连接限制 64 个待处理请求，接受连接处没有按 UID 的连接上限，控制响应写入没有独立截止时间。后续容量验收应覆盖缓慢或断开的客户端与正常用户同时使用站点的情况。
- **站点凭据轮换。** `site configure` 从本次命令重建成员与管理员名单。可增加只更新凭据的方式，并验证受限站点轮换后仍使用原成员范围。现版的轮换与重启步骤见[管理员指南](ADMIN.md#安装和配置)。
- **同时写入普通对象。** 无版本对象的 `mv` 和 `rm` 在最后一次身份复查与删除之间有时间窗口。既有真实 OBS 验收观察到该桶的 DELETE 忽略了不匹配的 `If-Match`。同一物理键有其他写入方时，应使用独立对象名或协调写入窗口。真实多版本桶和数百 GB 全量数据集仍待验收。[并发写入与删除](ADMIN.md#并发写入与删除) · [实测范围](ACCEPTANCE.md#适用范围)
- **发行许可。** v0.3.1 包附有 Go、OBS SDK 及运行时依赖的许可和声明。仓库尚未声明 Bucketport 自身的再分发许可，许可证选择由项目所有者决定。

## 验证与发行

1. 在 Linux 源码目录运行 `go test -race -count=1 ./...`、`go vet ./...`、`go mod verify`。可用 `go test -cover -count=1 ./...` 查看当前平台的语句覆盖率。v0.3.1 本次 Linux AMD64 验证运行了 24 个顶层测试，覆盖率为 38.7%。另用隔离安装验证了升级、卸载保留配置、重装、清除和外部 CSV 保留。
2. 构建后在 Unix 运行 `python3 tests/terminal.py /path/to/bucketport` 检查真实终端输入、Tab、退出和管道 JSON。原生 CI 在 Linux、macOS、Windows 的 AMD64、ARM64 上运行源码测试和 vet。发布工作流还会下载对应平台的发行包，核对清单和版本，再用包内二进制验证终端及个人安装。[原生工作流](https://github.com/ZichaoLong/bucketport/actions/workflows/clients.yml)
3. 需要真实 OBS 回归时，在有授权的测试前缀运行 `tests/managed_live.py`、`tests/publication_live.py` 或 `tests/live_transfer.py`。这些测试会写入和清理对象。核对数据直传、断点、权限和配额的用例及历次实测平台，见[验收记录](ACCEPTANCE.md)。
4. 发布新版本时同步程序版本、README 下载示例和固定版本链接，记录协议或归档格式的变化。在对应提交上用 Linux、Go 1.26 或更新工具链及 GNU tar、gzip、zip 运行 `./scripts/release.sh`。产物位于 `dist/v<版本>/`。在产物目录运行 `sha256sum -c SHA256SUMS`，核对六个包名、包内版本和文档。
5. 把这次构建的六个包和同一份 `SHA256SUMS` 附在对应标签的 GitHub Release。打包脚本生成本地文件，发布事件随后触发原生包验收。维护已有站点时，使用已校验的包并保留原包，原位安装、重启和验证步骤见[管理员指南](ADMIN.md#原位升级)。

本次用 Go 1.27.4 在独立目录从 `v0.3.1` 标签重建，六个包的 SHA-256 与 GitHub 发布清单逐一相同。README 和 `docs/*.md` 随包分发，复核历史产物时应取当时标签上的文档。[v0.3.1 发行包验收](https://github.com/ZichaoLong/bucketport/actions/runs/48567364404)
