# 接续开发与发布

Bucketport 的公共接口是可执行文件及其 CLI JSON。共享站点在 Linux 上根据内核身份授权。个人别名由运行命令的进程直接管理，也可以在 Linux 上交给个人服务。下游工具可以调用这三类入口。部署时从发布包安装，每个站点单独保管凭据和 UID 绑定。[上手说明](../README.md) · [接口文档](INTERFACE.md) · [管理员指南](ADMIN.md)

## 共享站点速查

维护 `docs/QUICKSTART.md`，用 Python 3.10+ 和 markdown-it-py 运行 `python3 scripts/render-guide.py`。发行前用 `--check` 检查，并确认下载标签与程序版本匹配。安装资源中的 `guide/index.html` 为独立的 UTF-8 静态正文，可由管理员嵌入站点，系统安装路径为 `/usr/local/share/bucketport/guide/index.html`。离线阅读使用 `docs/QUICKSTART.md`。站点升级后请刷新缓存页面并核对版本。

日常步骤优先展示，补充操作用三级标题生成可展开内容。会影响数据安全和共享权限的提醒紧跟相应操作。新增后台能力时检查是否需要使用者改变操作，低频排障留在对应帮助和专题手册。通用手册不依赖站点目录或部署名称。

## v7.2 只读挂载和平台范围

Linux 挂载默认 `--time obs`。客户端或系统进程通过 `client_mount_linux.go` 和 `dataset_mount_linux.go` 选择时间。`mount_metadata_linux.go` 在短期缓存的有序目录页中二分查找，只有同一授权范围内的有效文件行可提供属性。打开时仍须用 HEAD 取得身份。对照 `--time original`、旧版、目录分页、权限变化、陈旧属性与缓存失效。见[验收](ACCEPTANCE.md)。

发行矩阵和 CI 同步覆盖 Linux AMD64/ARM64、Windows AMD64/ARM64、macOS Intel。macOS ARM64 自 v7.2 起退出官方支持、构建和原生验收范围。保留历史发行包。

## v7.1 文件时间

`file_time.go` 和 `files.go` 控制列举、身份复核和显示。显式查询原始时间不能污染 shell 的目录页。检查三种 OBS 打包路径，包括 `bundle_mixed.go`。按身份固定时间后再计算头、长度和版本摘要。解包由 `member.go` 在发布本地临时文件之前设时间，OBS 小文件 PUT 和大文件分段初始化均写元数据。测旧归档断点拒绝、PAX 互读和只改时间的覆盖。

`mount_metadata_linux.go` 按授权空间合并请求并管理过期和 LRU。调整 `dataset_mount_linux.go` 时复核只取名称、冷属性、热属性、打开后读取和成员权限。离线和实挂步骤见[验收](ACCEPTANCE.md)。个人配额耗尽测试须隔离家目录、断点与索引，避免占用共享盘。

## v5 接续

- `bundle_radix.go` 管理页分裂、子树摘要和目录统计，`bundle_versions.go` 处理发布。改变分裂规则会影响内容标识。测试乱序新目录、分散插入、空目录和跨页分页。
- `bundle_transfer.go` 枚举当前可达对象。`bundle_mixed.go` 处理混合树和移动重试。`bundle_volume.go` 实现分卷、重试、导入和完整性检查。修改分卷参数要同步更新格式标识。
- `site_catalog_linux.go` 按虚拟路径授权后解析存储。OBS 快照是恢复依据。修改时同时验证重新绑定、冲突拒绝和从移动中断位置重放。恢复步骤见[管理手册](ADMIN.md#v5-站点登记与灾难恢复)。

- `sync.go` 保留原始路径的末尾斜杠，处理目的地解析、冲突和权限。`sync_walk.go` 使用有界分页，`sync_record.go` 管理可选批次记录和延后删除，`sync_guard.go` 复核目录变化，`transfer_journal.go` 将任务和已完成文件的身份绑定。清单不承担全局命名服务。
- `session.go` 与 `cloud.go` 使用协议 v4，分别检查分页起点与原修改时间。新旧客户端、控制服务不能混用。`bundle append` 保留旧分片，`bundle replace` 用完整新输入替换。更新示例时检查 `cp` 的目标是否已存在，以及 `sync` 源末尾的 `/`。


- `stream_put.go` 接入 `fetch_stream.go`。生成程序退出、输入摘要、合并和回读是四个独立阶段。测试须覆盖完整分段边界上的失败、空输入、冲突、取消、丢失确认和私密参数不落盘。
- `pending.go` 以连接空间、路径和任务身份核对本地记录。修改任务存储时同时检查锁、恢复、放弃、升级与 purge。不能在清理下载临时文件时重复取得目的文件锁。
- `client_mount_linux.go` 管理当前用户的后台挂载。`dataset_mount_linux.go` 共享文件读实现，站点的特权委托只保留在管理挂载中。Go 与 Python 按 mountinfo 实例选择根路径、连接入口和提示套接字。变更记录格式时同步验证多挂载、身份变更和重连。
- `bundle_publish.go` 负责索引编码和完整代比较。保留旧 JSON 页的读取，控制解码内存。发布前执行 `go test -race -count=1 ./...` 和[验收](ACCEPTANCE.md)。

## 按改动定位源码

| 改动 | 从哪里开始 | 需要一起检查的行为 |
| --- | --- | --- |
| 命令、参数、JSON 和终端 | `main.go`、`paths.go`、`files.go`、`display.go`、`command.go`、`help.go`、`completion.go`、`completions/` | 非交互命令与 shell 分别调度。更新帮助、补全和接口文档，并验证 stdout、stderr、退出码 |
| 配置、安装和服务 | `config.go`、`lifecycle.go`、`completion_install.go` | 系统与个人收据独立。配置导出仅带可移植字段。升级、卸载、重装和清除各有不同的状态保留范围 |
| 身份、SSH、云权限 | `server_linux.go`、`bindings_linux.go`、`session.go`、`cloud.go` | 从已连接的 Unix socket 取 UID，将虚拟路径解析到成员或公共前缀。SSH bridge 复用控制连接。数据票据限定对象、方法和有效期 |
| 并发、文件传输和云内复制 | `command.go`、`limits.go`、`limits_linux.go`、`progress.go`、`transfer.go`、`parallel.go`、`tree.go`、`sync.go` | 本机系统入口使用站点数据名额，个人和 SSH 入口使用客户机并发。站点另行调度控制请求。普通上传、下载的文件与分段共用名额。检查乱序返回、断点和身份变化。跨入口复制还要核对物理位置和云身份 |
| HTTPS 直链存入 OBS | `fetch.go`、`fetch_source.go`、`fetch_stream.go`、`fetch_progress.go` | 只在客户机打开来源。检查中断时已确认的 SHA-256 状态、OBS 分段回执链、发布与回读重试。运行 `go test -run Fetch ./...`，可选大文件测试见[验收](ACCEPTANCE.md) |
| OBS 目录容量 | `du.go`、`cloud.go`、`session.go` | 服务端逐页统计，客户机合并并排序。检查对象与标记的大小、虚拟根的权限、分组和控制消息内容。用 `go test -run DirectoryUsage ./...` 运行专项用例 |
| OBS 目录打包和浏览器链接 | `pack.go`、`pack_tar.go`、`tar_export.go`、`cloud.go`、`session.go` | 私有分页清单固定输入，分段回执与 OBS 列表核对后跳过正文。合并确认用对象上的任务 ID。浏览器签名独立于普通传输票据。对应测试见 `pack_test.go`、`pack_live_test.go` 和 `link_test.go` |
| 训练数据布局、挂载和采样 | `dataset_build.go`、`dataset_index.go`、`dataset_mount_linux.go`、`dataset_cache.go`、`dataset_order.go`、`dataset_shuffle.go`、`bundle_layout.go`、`bundle_map.go`、`bundle_stats.go`、`python/bucketport/` | 核对逻辑版本与布局摘要、只读挂载和预取的 UID 授权、全局排序临时空间，以及本地盘、NFS 与挂载回放的一致性。[训练数据集](TRAINING.md) |
| bundle 与恢复 | `bundle_versions.go`、`bundle_append.go`、`bundle_source.go`、`bundle_copy.go`、`bundle_restore.go`、`bundle_bulk.go`、`member.go`、`quota_linux.go` | 检查发布冲突、清理、恢复预演、整份和局部恢复 |

程序版本和控制协议号在 `config.go`，bundle 的格式和发布顺序见 `dataset_index.go` 和 `bundle_versions.go`。首次连接系统站点会持久化 UID、登录名和随机前缀的绑定。空家目录可立即浏览，首个对象写入时才在 OBS 中出现实际键。重建站点时，同一区域、桶和前缀还需配合原绑定才能找回原目录。[成员备份与恢复](ADMIN.md#保存账户绑定)

## 中断与冲突

安装收据记录 pending 状态，按文件身份恢复。分段下载在目标盘保留 .part.resume。重试时首先核对源与已经同步的前缀。bundle 各代可共享索引页和分片，按整包回收，描述文件使用仅创建 PUT 竞争修订。桶必须支持并实际执行禁止覆盖请求。冲突方保留本地源。发布结果未知时先用原参数重试，确认无活动发布者再清理。[生命周期](BUNDLE.md)

## 容量、运维与许可

以下边界来自源码审阅。

- **大量小文件。** 创建时监测临时索引和流式 tar 的 OBS 暂存量。恢复时检查下载量、磁盘块、配额和 inode。
- **控制连接的容量。** 并发池限制在途控制请求。连接建立、请求排队和慢客户端的响应写入有各自的资源开销。现版每连接限制 64 个待处理请求，接受连接处没有按 UID 的连接上限，控制响应写入没有独立截止时间。后续容量验收应覆盖缓慢或断开的客户端与正常用户同时使用站点的情况。
- **站点凭据轮换。** `site configure` 从本次命令重建成员与管理员名单。可增加只更新凭据的方式，并验证受限站点轮换后仍使用原成员范围。现版的轮换与重启步骤见[管理员指南](ADMIN.md#安装和配置)。
- **同时写入普通对象。** 无版本对象的 `mv` 和 `rm` 在最后一次身份复查与删除之间有时间窗口。既有真实 OBS 验收观察到该桶的 DELETE 忽略了不匹配的 `If-Match`。同一物理键有其他写入方时，应使用独立对象名或协调写入窗口。真实多版本桶和全量落盘恢复仍待验收。[并发写入与删除](ADMIN.md#并发写入与删除) · [实测范围](ACCEPTANCE.md#适用范围)
- **发行许可。** v0.3.1 包附有 Go、OBS SDK 及运行时依赖的许可和声明。仓库尚未声明 Bucketport 自身的再分发许可，许可证选择由项目所有者决定。

## v7 流式归档

`tar_options.go` 解析选项并记录格式、根目录和编码修订。`tar_codec.go` 管理编码关闭、文件头与解码限制，`tar_stats.go` 统计实际正文和复用量。`tar_upload.go` 和 `pack_tar.go` 分别处理本地与 OBS 输入。压缩成品在编码器成功关闭并确认尾段后才能合并。`tar_export.go` 和 `transfer.go` 复核本地前缀，完整编码标记与最终大小必须同时成立。`tar_extract.go` 在读完结束标记后继续核验压缩尾部。修改顺序、头或编码参数时更新 `tarPlan.Revision`，不得混用旧断点。对照 [v7 验收](ACCEPTANCE.md#v700-流式归档)。

## v6 维护要点

`task.go` 管理操作和取消，`cleanup.go` 合并任务，`site_jobs_linux.go` 处理身份和发布，`site_gc_linux.go` 回收。更改私有布局时同步检查引用枚举与回收逻辑。`scratch_sort.go` 和 `bundle_scratch.go` 只处理构建期数据。使用 `BP_SCALE=1000000 go test -count=1 -v -run '^TestScratchScale$' .` 检查排序临时文件，并比较布局摘要。设置 `BP_LIVE_CATALOG_PROFILE` 仅限已获授权的隔离测试前缀，启用真实 OBS 登记恢复和迟到写入测试。

## 验证与发行

[通用对照工具](https://github.com/ZichaoLong/bucketport/tree/main/benchmarks)可生成独立样本并核对每个恢复文件。性能验收分开记录程序返回和落盘耗时。先做小规模验证，再测目录、增量、单文件、训练与故障。发布包不包含任何站点的凭据、路径和原始记录。

1. 在 Linux 源码目录运行 `PYTHONPATH=python python3 tests/test_python.py`、 `go test -race -count=1 ./...`、`go vet ./...`、`go mod verify`。可用 `go test -cover -count=1 ./...` 查看当前平台的语句覆盖率。v0.3.1 本次 Linux AMD64 验证运行了 24 个顶层测试，覆盖率为 38.7%。另用隔离安装验证了升级、卸载保留配置、重装、清除和外部 CSV 保留。
2. 构建后在 Unix 运行 `python3 tests/terminal.py /path/to/bucketport` 检查真实终端输入、Tab、退出和管道 JSON。原生 CI 在上述五个平台运行源码测试和 vet。发布工作流还会下载对应平台的发行包，核对清单和版本，再用包内二进制验证终端及个人安装。[原生工作流](https://github.com/ZichaoLong/bucketport/actions/workflows/clients.yml)
3. 需要真实 OBS 回归时，在有授权的测试前缀运行 `python3 tests/bundle_live.py ./bin/bucketport PROFILE`、`PYTHONPATH=python python3 tests/layout_live.py ./bin/bucketport PROFILE`、`tests/managed_live.py`、`tests/publication_live.py` 或 `tests/live_transfer.py`。这些测试会写入和清理对象。核对数据直传、断点、权限和配额的用例及历次实测平台，见[验收记录](ACCEPTANCE.md)。
4. 发布新版本时同步程序版本、README 下载示例和固定版本链接，记录协议或 bundle 格式的变化。在对应提交上用 Linux、Go 1.26 或更新工具链及 GNU tar、gzip、zip 运行 `./scripts/release.sh`。产物位于 `dist/v<版本>/`。在产物目录运行 `sha256sum -c SHA256SUMS`，核对五个包名、包内版本和文档。
5. 把这次构建的五个包、可选 Python wheel 和同一份 `SHA256SUMS` 附在对应标签的 GitHub Release。打包脚本生成本地文件，发布事件随后触发原生包验收。维护已有站点时，使用已校验的包并保留原包，原位安装、重启和验证步骤见[管理员指南](ADMIN.md#原位升级)。

本次用 Go 1.27.4 在独立目录从 `v0.3.1` 标签重建，六个包的 SHA-256 与 GitHub 发布清单逐一相同。README 和 `docs/*.md` 随包分发，复核历史产物时应取当时标签上的文档。[v0.3.1 发行包验收](https://github.com/ZichaoLong/bucketport/actions/runs/48567364404)

## 进入、核验和退出

从仓库运行 `python3 -IB scripts/verify-install.py` 核对当前用户的 Linux 安装，加 `--system` 检查系统安装。按回执检查二进制、服务单元、补全和安装资产。错误退出保留现场。它不访问 OBS，不验证个人 shell 配置、服务账号绑定或云端身份。服务运行时另核对 systemd 的 MainPID 及其 /proc/PID/exe 与预期文件是否相同。未更新的挂载仍需单独处理。回执不是发行签名，新装与升级前另核对官方发行摘要。

中断时保留回执及 pending，使用同一发行包重试，先核对人工改动。卸载、清除本机配置、放弃未完成传输、清理未引用对象与撤销站点凭据分别确认。恢复演练用临时前缀，源站停写，按 [管理手册](ADMIN.md) 校验账户映射、位置登记和跨目录移动恢复。抽读当前发布代的小文件、大文件及追加内容，验证旧路径拒绝新请求。不要在同一前缀启动两个写入站点。记录软件版本、对象范围、摘要、未验证部分及可回退时点。

核验文件操作的用户语义时，先查 [文件操作](USER.md) 的尾斜杠、同名冲突和删除约束，再按 [整包操作](BUNDLE.md) 分别验证完整包、内部子树、混合树、跨站与分卷恢复。对比本地导出、挂载和 tar 的逻辑内容。只读挂载不能写入包。中断后区分本机断点、一次性索引、服务端任务和对象存储原生未完成分段。统计校准单独执行，避免因交接触发昂贵的对象列举。
