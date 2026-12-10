# 接续开发与发布

Bucketport 的公共接口是可执行文件及其 CLI JSON。共享站点在 Linux 上根据内核身份授权。个人别名由运行命令的进程直接管理，也可以在 Linux 上交给个人服务。下游工具可以调用这三类入口。部署时从发布包安装，每个站点单独保管凭据和 UID 绑定。[上手说明](../README.md) · [接口文档](INTERFACE.md) · [管理员指南](ADMIN.md)

## 按改动定位源码

| 改动 | 从哪里开始 | 需要一起检查的行为 |
| --- | --- | --- |
| 命令、参数、JSON 和终端 | `main.go`、`command.go`、`help.go`、`completion.go`、`completions/` | 非交互命令与 shell 分别调度。更新帮助、补全和接口文档，并验证 stdout、stderr、退出码 |
| 配置、安装和服务 | `config.go`、`lifecycle.go`、`completion_install.go` | 系统与个人收据独立。配置导出仅带可移植字段。升级、卸载、重装和清除各有不同的状态保留范围 |
| 身份、SSH、云权限 | `server_linux.go`、`bindings_linux.go`、`session.go`、`cloud.go` | 从已连接的 Unix socket 取 UID，将虚拟路径解析到成员或公共前缀。SSH bridge 复用控制连接。数据票据限定对象、方法和有效期 |
| 并发、文件传输和云内复制 | `limits.go`、`limits_linux.go`、`progress.go`、`transfer.go`、`tree.go` | 数据名额由执行 HTTPS 的机器分配，站点另行调度控制请求。递归传输按文件并发，单个大文件顺序分段。跨入口复制还要核对物理位置和云身份 |
| 归档、恢复和本机配额 | `archive.go`、`restore.go`、`views.go`、`localfs.go`、`quota_linux.go`、`platform_*.go` | 发布清单、源清理和旧代回收分别持有状态。目录视图、按路径 Range 恢复、整片校验和目标盘预演应使用同一份清单定义 |

程序版本和控制协议号在 `config.go`，归档格式版本在 `archive.go`。首次连接系统站点会持久化 UID、登录名和随机前缀的绑定。空家目录可立即浏览，首个对象写入时才在 OBS 中出现实际键。重建站点时，同一区域、桶和前缀还需配合原绑定才能找回原目录。[成员备份与恢复](ADMIN.md#保存账户绑定)

## v0.3.1 审阅发现

**高 · 命令可能作用在错误的入口。** shell 内的文件命令接受 `--profile`、`--host` 并沿用当前会话。安装、清除和配置等本机命令也接受 `--host`。双别名实测中，在第一个 shell 指定第二个别名的 `pwd` 仍返回第一个家目录。带 SSH 别名的清除预演列出本机路径。[参数校验](https://github.com/ZichaoLong/bucketport/blob/v0.3.1/help.go#L121) · [shell 调度](https://github.com/ZichaoLong/bucketport/blob/v0.3.1/main.go#L467)

现版在启动 shell 或独立文件命令时选入口，远程运维通过 SSH 到目标主机执行。修改参数校验后，用不同家目录验证入口选择，用 `--dry-run` 验证选错目标在产生副作用前报错。保留 Linux 个人服务的 `--profile` 语义。

**高 · 旧编码的 Linux 文件名可能合并。** Linux 允许文件名含无效 UTF-8 字节。递归上传的路径检查接受这种名称，站点的 JSON 协议随后将无效字节替换为 U+FFFD。隔离测试中，两个不同的名称解析为同一个对象键。覆盖并清理源时有丢数据风险。[文件名检查](https://github.com/ZichaoLong/bucketport/blob/v0.3.1/tree.go#L27) · [协议序列化](https://github.com/ZichaoLong/bucketport/blob/v0.3.1/session.go#L409)

对含旧编码路径的数据先保留原件，将名称转换为互不冲突的 UTF-8 名称。修复时在序列化前验证名称，在会清理源的递归操作开始前检查整棵树。回归用例应覆盖普通上传、归档清单及清源。

**高 · 同名归档并发覆盖会丢失一次发布。** 检查父版本与写入 `manifest.json` 分两步。隔离 HTTPS 测试用两份仅含空子目录的快照同时替换同一父版本，两次操作均返回成功。后一份成为当前清单，前一发布者的新代缺少退役记录。[发布清单](https://github.com/ZichaoLong/bucketport/blob/v0.3.1/archive.go#L525)

并行发布各用独立快照目录。同名覆盖、源清理与回收安排在只有一个发布者的时段。后续验收应覆盖两个独立客户端的竞争，并保证冲突方保留源和可恢复记录。涉及云端条件写时，需在目标 OBS 实证该条件生效。

**中 · 安装中断后可能无法重试。** 安装器在写新收据前已替换程序。个人安装从 v0.3.0 升到 v0.3.1，收据替换失败后，新程序配旧收据。恢复目录可写后重试仍报 `existing unmanaged or modified executable`。[安装与收据写入](https://github.com/ZichaoLong/bucketport/blob/v0.3.1/lifecycle.go#L147)

保留两个发布包、原收据和出错文件，逐项比对。隔离测试中确认仅程序被替换后，从旧包恢复与收据匹配的程序，再次升级成功。回归点包括程序、收据、补全和 unit 各自替换前后，并应保护用户修改过的文件。

**中 · 断点丢失会阻塞普通下载并占用配额。** 目标盘的临时文件与状态目录中的断点分开保存。隔离测试保留了 8 MiB 的 `.part` 并移除断点，原命令重试报文件已存在，状态清理也保留该文件。[下载临时文件](https://github.com/ZichaoLong/bucketport/blob/v0.3.1/transfer.go#L420)

跨会话续传选持久状态目录。若断点确已丢失，只处理经本人确认的单个临时文件。后续验收同时覆盖断点丢失和同名文件已被替换两种情况。[下载恢复](USER.md#可选的冷数据归档)

## 容量、运维与许可

以下边界来自源码审阅。

- **大量小文件的归档。** 清单按成员增长，128 MiB 上限在分片已上传后检查。仅调小分片尺寸不能减少成员数。大目录可按独立子树分别归档。后续可在发布第一片前估算清单大小。`ls` 的分片视图每页会读取清单并遍历各代分片，`--limit` 只限制返回条数。性能测试应分别记录首页延时、OBS 请求数和内存占用。
- **控制连接的容量。** 并发池限制在途控制请求。连接建立、请求排队和慢客户端的响应写入有各自的资源开销。现版每连接限制 64 个待处理请求，接受连接处没有按 UID 的连接上限，控制响应写入没有独立截止时间。后续容量验收应覆盖缓慢或断开的客户端与正常用户同时使用站点的情况。
- **站点凭据轮换。** `config site` 从本次命令重建成员与管理员名单。可增加只更新凭据的方式，并验证受限站点轮换后仍使用原成员范围。现版的轮换与重启步骤见[管理员指南](ADMIN.md#安装和配置)。
- **同时写入普通对象。** 无版本对象的 `mv` 和 `rm` 在最后一次身份复查与删除之间有时间窗口。既有真实 OBS 验收观察到该桶的 DELETE 忽略了不匹配的 `If-Match`。同一物理键有其他写入方时，应使用独立对象名或协调写入窗口。真实多版本桶和数百 GB 全量数据集仍待验收。[并发写入与删除](ADMIN.md#并发写入与删除) · [实测范围](ACCEPTANCE.md#适用范围)
- **发行许可。** v0.3.1 包附有 Go、OBS SDK 及运行时依赖的许可和声明。仓库尚未声明 Bucketport 自身的再分发许可，许可证选择由项目所有者决定。

## 验证与发行

1. 在 Linux 源码目录运行 `go test -race -count=1 ./...`、`go vet ./...`、`go mod verify`。可用 `go test -cover -count=1 ./...` 查看当前平台的语句覆盖率。v0.3.1 本次 Linux AMD64 验证运行了 24 个顶层测试，覆盖率为 38.7%。另用隔离安装验证了升级、卸载保留配置、重装、清除和外部 CSV 保留。
2. 构建后在 Unix 运行 `python3 tests/terminal.py /path/to/bucketport` 检查真实终端输入、Tab、退出和管道 JSON。原生 CI 在 Linux、macOS、Windows 的 AMD64、ARM64 上运行源码测试和 vet。发布工作流还会下载对应平台的发行包，核对清单和版本，再用包内二进制验证终端及个人安装。[原生工作流](https://github.com/ZichaoLong/bucketport/actions/workflows/clients.yml)
3. 需要真实 OBS 回归时，在有授权的测试前缀运行 `tests/managed_live.py` 或 `tests/live_transfer.py`。这些测试会写入和清理对象。核对数据直传、断点、权限和配额的用例及历次实测平台，见[验收记录](ACCEPTANCE.md)。
4. 发布新版本时同步程序版本、README 下载示例和固定版本链接，记录协议或归档格式的变化。在对应提交上用 Linux、Go 1.26 或更新工具链及 GNU tar、gzip、zip 运行 `./scripts/release.sh`。产物位于 `dist/v<版本>/`。在产物目录运行 `sha256sum -c SHA256SUMS`，核对六个包名、包内版本和文档。
5. 把这次构建的六个包和同一份 `SHA256SUMS` 附在对应标签的 GitHub Release。打包脚本生成本地文件，发布事件随后触发原生包验收。维护已有站点时，使用已校验的包并保留原包，原位安装、重启和验证步骤见[管理员指南](ADMIN.md#原位升级)。

本次用 Go 1.27.4 在独立目录从 `v0.3.1` 标签重建，六个包的 SHA-256 与 GitHub 发布清单逐一相同。README 和 `docs/*.md` 随包分发，复核历史产物时应取当时标签上的文档。[v0.3.1 发行包验收](https://github.com/ZichaoLong/bucketport/actions/runs/48567364404)
