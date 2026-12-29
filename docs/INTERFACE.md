# CLI v7.2 与控制协议 v4

脚本和应用可通过子进程调用已安装的 `bucketport`，将命令、路径、标志分别作为参数传递。推荐显式选择 `--host SSH_ALIAS` 或 `--profile ALIAS`，加 `--json` 并检查退出码。路径默认相对于本次会话的虚拟家目录。下例的 `obs-site` 是用户在 OpenSSH 中配置的主机别名。仅当标准输入、输出、错误均为终端时，裸命令或只选入口会进入 shell。其他场景无命令时显示帮助。每个非交互命令独立运行。`shell` 在一个进程内维护 `cd` 的状态。

```sh
bucketport --version --json
bucketport --profile system status --json
bucketport --host obs-site pwd --json
bucketport --host obs-site ls /public/datasets --limit 100 --json
bucketport --host obs-site du /public/datasets --max-depth 1 --json
bucketport --host obs-site stat /public/datasets/v1.tar --json
bucketport --host obs-site cp obs:/public/datasets/v1.tar local:./v1.tar --json
bucketport --profile east cp local:./output.bin obs:runs/output.bin --json
```

| 命令 | 成功输出 |
| --- | --- |
| `version`、`pwd` | 版本字符串 / 含 local 和 obs 的对象 |
| `ls [PATH] [--time MODE]` | `entries` 数组。每项有 `name`、`size`，目录标记为 `directory: true`。bundle 目录含 bundle 路径。仍有下一页时含 `next` 字符串 |
| `du [PATH] [--max-depth 0或1]` | `path` 为虚拟或本地绝对路径，`bytes`、`objects` 为总字节数和数量（本地按普通文件）。`--max-depth 1` 时有一级分组则附上 `directories`，其中每行同样返回 `path`、`bytes`、`objects`。按字节数降序、路径升序排列 |
| `stat PATH` | 普通对象含 `size`、`etag`、`modified`，可有 `mtime`、`version`、`sha256`。本地普通文件和 bundle 成员可有 `mtime` |
| `checksum [--etag ETAG] [--version-id ID] PATH` | `path`、`bytes`、`sha256`、实际 GET 的 `etag` 与可用的 `version`。有版本时按版本寻址，每个数据块都带 If-Match。身份不符即失败。显式版本须是不可变 ID；未版本化时只可用 ETag 判断同一内容标识 |
| `cp [-r]`、`mv` 普通文件或目录 | 操作摘要。`--overwrite` 授权替换已有文件。脚本冲突时不询问 |
| `cp --exec obs:FILE -- PROGRAM [ARG...]` 或 `cp --stdin --sha256 HASH obs:FILE` | `route` 为 `command-to-obs` 或 `stdin-to-obs`，返回 `path`、`bytes`、`sha256`、`etag`、可用的 `version`、`verified` 和传输计数。`previous_stream: true` 表示本次核对了先前提交的流，未再次生成 |
| `pending`、`pending show ID` | 本机及当前站点身份的任务数组。含 `id`、`kind`、`target`、`busy`、`next`，可有 `completed_bytes`（断点已确认的字节数）和 `progress`（运行中的展示文本，可能省略，不适合解析或判断成功）。`discard ID` 只清理匹配代号的临时数据并返回说明字符串 |
| `mount`、`mount obs:ROOT DIR [--time MODE]` | Linux 个人挂载数组。每项含 `dir`、`root`、`target`、`realm`、`name`、`socket`。v7.2 创建的挂载另含 `time`，旧记录省略。`unmount DIR` 只卸载匹配的个人挂载 |
| `sync SOURCE DESTINATION [--dry-run] [--ignore-existing 或 --size-only] [--delete] [--jobs N]` | 目录差异和执行摘要，见下文 |
| `fetch URL obs:FILE` 或 `fetch --url-stdin obs:FILE` | `path`、`bytes`、`sha256`、`etag`、可用的 `version`、`route`、`verified`、`downloaded_bytes`、`uploaded_bytes`、`reused_bytes` |
| `fetch --dry-run` | `dry_run`、`path`、`bytes`（未知为 -1）、`range`、`strong_etag`、`part_bytes`、`max_buffer_bytes` |
| `cleanup [--dry-run] [--include-imports] [--yes]` | `preview`、`interrupted`、`busy`、`imports`、`removed`、`queued`、`reclaiming`、`retained`、`failed`。管理员还可见 `retained_uids`。`--json` 默认预览。执行后 `imports` 是保留的导入数，错误需检查退出码并重新列出任务 |
| `fetch --abort obs:FILE` | `path`、`aborted: true`。只处理当前空间和目标的断点 |
| `tar -caf obs:文件.tar.zst local:目录`、`tar -xf 归档 -C 新目录`、任意文件目标的 `tar --dry-run` | `target`、`files`、`bytes`（内容总量）、`dry_run`，可有 `reused_files`。断点为 `tar-upload`、`tar-extract`。`--abort` 返回说明字符串，保留已发布的文件 |
| `tar -caf local:文件.tar.gz OBS_DIR` | `path`、`bytes`（归档大小）、`source_bytes`、`files` 和 `route: obs-to-local-tar`，断点为 `tar-local`。`--abort` 返回说明字符串。`-cf -` 或显式压缩后输出到 `-` 时只有归档流，不能加 `--json` |
| `tar -caf OBS.tar.xz OBS_DIR` | 发布回执含 `path`、`files`、`source_bytes`、`tar_bytes`、`etag`。`--abort` 成功取消返回 `aborted: true`。取消前若已完成发布则返回成品回执 |
| `link OBS` | `url` 为浏览器可直接 GET 的 HTTPS 地址，`expires_at` 为签名中的 UTC 截止时间（RFC 3339），`expires_in_seconds` 为签发时的有效秒数，通常为 1800。默认标准输出只有 URL，到期提示写标准错误。`--json` 返回上述字段 |
| `mkdir PATH`、`rmdir PATH` | 成功返回带 `local:` 或 `obs:` 的完整路径字符串。本地只创建一层，`rmdir` 仅删除空目录 |
| `rm [-r] PATH` | `removed` 为实际删除的项数。本地含选中的根目录、子目录、文件和链接。OBS 按删除的对象计数 |
| `rm [-r] PATH --dry-run` | `dry_run`、`remove`（完整路径）、`recursive`、`bundle`、`files`、`directories`、`bytes`。本地有链接时另列 `links`。普通 OBS 目录只计实际目录标记，bundle 按逻辑内容统计 |
| 整包 `cp -r`、`mv`、`sync` | 成功回执可含 `route`（metadata、cloud-copy 或 client-relay）、`transferred_bytes`、`reused_bytes`、`unchanged`。只迁移当前内容。筛选成员需先选择 `--expand` |
| `bundle export` | plan、volumes、total_bytes、selected_bytes、required_bytes、available_bytes、recommended_volumes、dry_run |
| `bundle import`、`pending show obs:目标` | plan、volumes、missing_volumes、published。导入单卷成功仍可能缺卷，以 published 为准。重复导入已发布的相同包可返回 unchanged |
| `bundle create`、`bundle append`、`bundle replace`、`bundle info` | `type` 为 bundle，另有 path、generation、revision、data_version、layout_sha256、files、directories、bytes、shards、samples |
| `bundle append` | 新增时另有 added_files、added_bytes、added_shards、skipped_files。未变时有 unchanged、added_bytes 和 skipped_files。预演数字为本批净增量，previous_files 为之前的文件数 |
| `bundle verify` | verified_files、verified_directories、verified_bytes、verified_unique_shards、checked_payload_sha256、data_version |
| `cp -r` 下载 bundle | files、bytes、local。加 --dry-run 时返回 destination、estimated_disk_bytes、estimated_new_inodes、available_bytes、quota_checked 等 |
| `status` | `entry` 含 `profile` 或 `host`，`identity` 是 `site` 或 `personal`，`home`、`path` 是虚拟家目录和当前路径。`transfer.jobs` 是本次入口的默认并发，`transfer.source` 是 `local-site` 或 `client`。站点可有 `shares`（目录到 `ro` 或 `rw` 的映射）及 `manage_homes`。本机系统入口另有 `transfer.station`，结构同 `site limits` |
| `config default [--profile NAME 或 --host SSH_ALIAS]` | 保存或读取当前客户机的选择，例如 `{"host":"obs-site"}`。未设置时，查询返回 `null` |
| `config jobs [N]` | 客户机个人和 SSH 入口的并发整数，范围 1–256，默认 4 |
| `profile list`、`profile show NAME` | 名称到个人 profile 的 JSON 对象，或指定 profile 的 `region`、`bucket`、`prefix`、`home`、`credential`。最后一项是个人凭据引用名 |
| `profile export FILE`、`profile import FILE` | 文件包含 `{"profiles":{...}}`，传递个人定义。默认入口、并发、凭据文件路径和密钥留在各客户机 |
| `site limits` | `limits` 含 `jobs`、`per_uid`、`total`、`control_per_uid`、`control_total`。顶层 `host_active`、`uid_active`、`host_waiting`、`control_active` 是本站本机数据与站点控制请求的即时计数 |
| `site limits set` | 返回保存的上述五个限额字段，重启系统服务后生效 |
| `members import FILE` | `bindings` 表示导入文件中的绑定数 |
| `service status` | `ActiveState`、`SubState`、`LoadState`、`UnitFileState`、`MainPID` 等 systemd 字符串字段 |
| `uninstall --dry-run`、`purge --dry-run` | 可能处理的本机路径数组，按指定安装范围返回 |
| 其他无专用回执的配置、安装、服务变更、传输中止 | `{"ok":true}` |

`ls --time` 接受 `obs`、`original` 和 `both`。JSON 沿用 `modified`（OBS Last-Modified）和 `mtime`（原始修改时间）两个 UTC RFC 3339 字段。终端列选择不会过滤 JSON 中已有的字段。未知字段值省略，终端相应列显示 `-`。默认和 `obs` 无需单独查询每个普通文件，`original` 和 `both` 对当前页至多并发 8 个元数据请求。目录上的 bundle 检查仍会执行。并发改写造成可见身份冲突会报错，刷新后重试。继续分页时带上同样的模式和 `--cursor`。

`mount --time` 在创建 Linux 挂载时接受 `obs`（默认）和 `original`。指定 `original` 时，文本模式在启动前向标准错误提示逐文件 HEAD 的开销，JSON 模式不打印提示。无参数的 `mount` 列出个人挂载，不能用 `--time` 改变已有挂载。`prefetch ROOT --json` 不带子路径时由 v7.2 挂载返回顶层字段 `time`。普通对象的 mtime 由挂载模式决定，bundle 成员沿用索引时间。[具体时间与复制行为](USER.md#挂载到自己的目录)

退出 `0` 表示成功，`3` 表示站点虚拟权限拒绝，其他操作错误返回 `1`。`--json` 时，命令结果写标准输出，失败对象写标准错误，例如 `{"error":{"code":"denied","message":"public space is read-only"}}`。ssh 与 systemd 的外部诊断也可能出现在标准错误。程序应以退出码决定成败，并允许诊断文本出现在 JSON 错误之前。`--help` 输出供人阅读的用法。`shell` 内逐条加 `--json` 可获得逐行结果。

写入空间不足时按 `error.code` 区分 `checkpoint_space`（断点）、`index_space`（临时索引）、`destination_space`（本地目标）和 `record_space`（显式同步记录）。`error.space.reason` 标识容量、inode、配额或无法细分的空间不足。预检时可附带所需量与可用量。仅在有依据时设置 `error.space.state`，范围限于出错的写入。目录命令仍可能在标准输出给出部分结果。[字段和处置建议](USER.md#空间不足时怎么办)

常见错误码包括 `not_found`、`exists`、`conflict`、`path`、`denied`、`route`、`iam`、`iam_transport`、`obs`、`obs_transport`、`data_http`、`data_transport` 和通用 `error`。普通成员写入公共目录会收到可用个人目录的提示。成员访问其他家目录时，错误消息与该目录是否存在无关。云端 IAM 拒绝与 Bucketport 虚拟权限拒绝分别报告。新版本可添加字段。读取方按需要选用字段。`next` 作为不透明游标原样传给相同入口及目录的 `--cursor`。`--limit` 范围 1–1000，默认 500。

```json
{"entries":[{"name":"v1.tar","size":1048576,"etag":"0123456789abcdef0123456789abcdef"}]}
```

## tar 回执

v7.1 通过 tar 的 mtime 与 PAX 小数秒保留普通成员的修改时间。普通 OBS 文件按有效 `mtime`、`modified` 的顺序取值，解包写入本地文件属性或 OBS 自定义元数据。归档断点的 `revision` 为 2，旧任务与新编码不可拼接。

v7 的 `tar` 命令将归档放在 `-f` 后。创建用 `-caf 归档 目录`，只打包目录内容用 `-caf 归档 -C 目录 .`。解包用 `-xf 归档 -C 新目录`。支持的短选项、显式格式、管道和重试见[文件操作](USER.md#打包与解包)。

- `compression` 为 `tar`、`zstd`、`gzip`、`xz` 或 `bzip2`。`files` 只计普通文件。`tar_stream_bytes` 为含头和填充的未压缩 tar 流大小。`tar_bytes` 为存储的归档字节数，本地导出用 `bytes`。`compression_ratio` 为归档大小除以 tar 流大小，可大于 1。
- 创建预演不产生 `sha256`，压缩时还省略 `tar_bytes` 和 `compression_ratio`。`sha256` 针对归档原始字节，解包预演也会计算。OBS 目录直接打成未压缩的 OBS tar 只返回 `etag`，可用 `checksum` 另行回读。进度显示在终端 stderr。检查退出码后再使用结果。
- `uploaded_bytes`、`downloaded_bytes` 是本次成功传输的 OBS 正文字节，可能包含复核读取，不计任务私有页、失败请求或协议开销。`reused_bytes` 为复用的分段、已确认的本地前缀或已核验成员字节。压缩重放和解包仍可从头读源，不能用复用量直接推算网络节省或云端账单。

## 单向目录同步

普通文件的 `cp`、`mv` 和普通目录的 `sync` 至少一端是 OBS。跨空间写明 `local:` 与 `obs:`。OBS 到 OBS 可用 `NAME:/绝对路径`，要求同一区域、有可访问两端的身份、物理前缀互不包含。`cp` 和 `mv` 遇到已有目标目录时保留源名，`cp -r 源/. 目标` 合并内容。`sync` 源末尾的 `/` 决定仅复制内容，省略时带上目录名。始终检查解析后的目标。

`sync` 按大小、修改时间比较。上传在 `x-obs-meta-bucketport-mtime` 中保留源文件时间，采用 UTC RFC 3339，保留可表示的小数秒。下载恢复到目标文件系统精度。缺失或无效时采用 OBS 最后修改时间。`modified`、版本和 ETag 仍指物理对象。相同大小可能需要 HEAD，默认比较阶段不读取文件正文。`--checksum` 改为比较摘要。可重复使用 `--exclude`，含斜线的模式按相对路径匹配，其他按末级名称匹配。时间相同且长度相同无法发现等长改写。`--ignore-existing` 跳过已有文件，`--size-only` 跳过同大小文件，二者互斥。`--delete` 只在源完整且允许清理目标时选用。清理阶段会扫描目标、重新核对源和待删项。

| JSON 字段 | 含义 |
| --- | --- |
| `operation`、`destination`、`dry_run`、`seconds` | 操作、最终路径、是否预演和遍历耗时 |
| `scanned`、`created`、`updated`、`skipped` | 扫描文件数、新增、更新、跳过数。预演时为预计值 |
| `unchanged`、`ignored`、`resumed` | 快速匹配、策略跳过、已完成任务复用，均计入跳过 |
| `verified` | 写入后完成传输核对或查验记录时匹配的文件数。核对方式随操作而定 |
| `directories_created`、`bytes`、`verification_bytes` | 新建逻辑目录数，传输内容字节数，比较时额外从 OBS 回读的字节数 |
| `deleted`、`deleted_directories`、`deleted_bytes` | 已清理的文件、目录和文件字节数，预演时为预计值 |
| `conflicts`、`failed`、`issues`、`preview` | 冲突与失败数，问题与预演变更各最多列举 20 个样例 |

`sync --record local:新文件` 在树外写 JSONL，首行绑定入口和两端根路径，每次处理文件写一行，完成时追加记录数及前面所有行的 SHA-256。`sync 原源路径 原目标路径 --check-record local:文件` 单独使用，只读复查本批实际写入的目标身份。无需仍能枚举源。跳过项只核算分类。记录有完整性检查，不提供防篡改签名或逐字节回读保证。独立审计可用 `checksum`。

冲突、传输或清理失败时退出非零。已开始遍历时标准输出仍可能有摘要，标准错误含错误对象。参数、权限或入口检查失败可能只有标准错误。源和目标没有跨操作的整体快照。`mv` 的清理阶段、`sync --delete` 及 `rm -r` 均可能部分完成。

## 传输与集成边界

**程序输出**　所有 Bucketport 参数放在 `--` 前，后面的参数按原样传给程序。仅在系统终端运行。回执走 stdout，上游 stderr 原样透传，因此程序在 stderr 输出的日志不属于 JSON 错误协议。`--stdin` 没有上游退出状态，必须提供独立 SHA-256 或显式 `--trust-eof`。不接受空输入、递归、删除源和文件并发选项。只重传仍在内存中的分段。单段 8、16、32、64 MiB 分别用于第 1 至 1000、1001 至 2000、2001 至 3000、3001 至 10000 段。实际对象大小还受云端限制。详见[上传和恢复](USER.md#直接上传程序输出)。

**处理不确定结果**　上游非零退出、输入损坏或校验失败时不请求合并。若已尝试合并但未收到结果，重跑时先检查分段和目标身份。已找不到分段但目标可能已发布时，完整回读匹配 SHA-256 后才认定成功。`pending discard` 对已发布的对象不作删除。断点不存原命令、输入流、下载链接或签名 URL。

两端完整指定为 `NAME:/绝对路径` 时可直接选择 profile 或 SSH Host，重名和未登记的别名会被拒绝。其他情况，脚本在**启动进程**时为文件操作选择一个站点或个人 profile。显式选择优先，其次是当前用户在本机保存的默认入口，再其次是已安装的本机系统站点。没有入口或所选入口不可用时返回错误。shell 内的文件命令重新指定入口会报错。`config default --host SSH_ALIAS` 在本机保存 SSH 别名，站点运维通过 SSH 在目标机器上执行。查询站点数据名额用 `ssh obs-site 'bucketport site limits --json'`。管理 Linux 个人服务时，`serve --user` 和 `service enable/start/restart --user` 接受 `--profile ALIAS` 指定该服务管理的个人空间。路径采用有效 UTF-8。

`--host` 建立一个 OpenSSH 标准输入/输出会话，远端固定运行 `/usr/local/bin/bucketport bridge`。在同机使用 `--profile system` 直接连接系统 Unix socket。`--profile user-service` 连接仅属于当前 UID 的个人 socket。用户选择个人别名时，CLI 进程自身完成授权。账户身份由传输端确定，控制协议没有可由客户端声明的 UID 参数。

共享站点在 `ls /home` 返回已绑定、UID 与登录名仍匹配且有准入资格的成员目录，按名排序，沿用 `limit`、`next` 与 `cursor`。普通成员访问其他成员目录由服务返回 `denied`。站点 UID 0 的命令连接可管理已绑定且仍有效的家目录。个人 profile 在该位置只列自己的逻辑家目录。

站点握手中的 `tasks: true` 表示支持任务列表、独占写入和服务端发布。`task-list` 和 `task-discard` 受会话身份约束。`task-open` 取得临时写入权，`task-renew` 续期，`task-stage` 绑定暂存目录，`task-publish` 校验目标及发布代，`task-close` 释放写入权。分段上传按上传 ID 登记，`task-pulse` 和 `task-pause` 维护活动状态。控制服务私有字段不应作为 CLI 脚本的状态接口。

`cleanup` 的 `reclaiming` 是扫描时已有的后台回收及复查记录数。`queued` 是本次放弃并转入后台的操作组数，与 `removed` 分列。后台记录数和操作组数不能直接相加。`retained` 为无法核验的记录或账户数，不受时间筛选影响。执行时有保留或失败项会输出部分结果并返回非零退出码。站点需同步更新才能报告后台状态。

控制协议每行一个 JSON 请求，每行一个响应，同一连接允许多个在途请求，响应按完成顺序返回。客户端发送单调递增的 `seq`，用回传的同一 `seq` 匹配响应。请求带 `"v":4` 与 `"op"`。握手 `{"v":4,"seq":1,"op":"hello"}` 返回 `hello` 中的 `home`、`realm`、`admin`、`site` 和 `protocol`。可选 `manager` 表示站点家目录管理权，`group_site` 表示站点配置了组共享，`shares` 将授权目录映射到 `gid` 和可选 `write`。`managed_bundles` 表示支持 v5 站点登记，`station` 区分站点，路径仍由服务端鉴权。协议版本不符会报错。目录与对象操作传入规范化的绝对虚拟路径。数据操作以 `ticket` 返回短期 URL 和必要 HTTP 头。分段与复制、查询、删除分别通过控制操作办理。请求和响应可能含临时访问能力，禁止作为普通调试跟踪保存。

对接层应优先使用上面的 CLI JSON 接口，从而复用路径解析、校验、重试、续传及本机清理。交互控制和文件正文走不同连接。`mkdir`、`rmdir`、`rm` 省略路径前缀时使用 OBS，显式 `local:` 才操作本地文件。`rm -r` 在交互终端需要输入 `y`。非交互或 `--json` 直接执行，请先用 `--dry-run` 查看范围。`cp`、`mv`、`sync`、`tar` 的本地路径始终在发起 CLI 的机器解析。`--host` 不提供服务端文件系统入口。跨区域用 `--allow-relay` 允许分段中转。原生复制要求同一区域，且执行复制的云身份对源、目标均有相应权限。

支持目录容量的服务在 `hello` 中返回 `directory_usage: true`。`du` 控制请求指定已授权的实际虚拟目录、`max_depth`（0 或 1）和可选的 `marker`。每次处理一页最多 1,000 项的 OBS LIST。`usage` 响应含本页的 `bytes`、`objects`、可选的一级目录 `groups` 和用于下一页的私有标识 `next`。标识绑定身份、前缀和分组深度，客户端只在本次统计中使用。虚拟根按身份展开到可管理的家目录、公共目录和可读共享目录。扫描成功时才输出最终 JSON；中断或列举失败时可重新运行命令。

支持浏览器链接的服务在 `hello` 中返回 `download_links: true`。`link` 按普通用户的读取权限解析对象，控制响应的 `link` 字段包含上述 URL 和有效期。客户端检查对应能力，没有该能力时返回 `upgrade_required`。

支持打包的服务在 `hello` 中返回 `pack: true`。`pack-list` 按原始键序分页返回授权前缀内的相对路径，`start` 接受随机 `pack_id`，`pack-finish` 在 OBS 端禁止覆盖。对象身份上的 `pack_id` 用于提交响应丢失后的归属核对。传输请求仍经原有数据票据和调度。

普通传输的 `--jobs` 是同时传输的文件和分段总数上限。单个大文件、目录和整包恢复的窗口最多 16 路。大文件下载以 8 MiB 为区间，乱序完成，顺序校验和写入。多路时最多每 32 MiB 同步确认前缀。普通递归下载中，新建且不超过 1 MiB 的小文件用列表的 ETag 约束读取，并在发布前核对实际返回版本、最新对象身份和已有摘要。重试可以核对已发布的相同内容。普通文件命令输出统一操作摘要，程序输出流保留单对象回执。

## 逻辑路径与物理对象

`obs:` 指定当前连接的虚拟路径，`local:` 指客户机路径。JSON 回执使用解析后的路径。命令位置、补全和方向由 paths.go 统一定义。shell 及非交互命令共享参数规则。cat、less、head、tail 输出文件内容。bundle samples 输出带版本头的 JSONL。

物理对象消费者使用 `object stat obs:PATH`、`object checksum obs:PATH`，成功回执和错误码沿用 stat、checksum。它们只查询实际键。普通 stat、checksum、ls、cp 可解析逻辑文件。需要 OMS 或下载链接时，先把成员复制为普通对象，或用 tar 导出。

Linux system 入口的 `bundle info obs:ROOT --json` 在当前挂载命名空间可见该站点挂载时增加 mount_path。`ls /home --json` 在成员目录项给出 uid。`prefetch obs:ROOT` 不带子路径时返回挂载累计计数。可指定普通对象及 bundle 相对文件名，末尾带 `/` 表示目录。单文件加 `--range OFFSET,LENGTH` 提示字节范围。挂载 socket 支持 `paths`、`directories` 和 `ranges`，上限合计 4096 项、请求最多 1 MiB。目录只准备元数据。异步返回 `accepted`，同步成功返回 `complete`。见[训练接口](TRAINING.md)。

## 布局、容量和训练

`du --json` 对 bundle 的逻辑口径返回 `logical_files: true`，objects 指文件数。普通对象的响应字段不变。bundle info 返回 data_version、layout_sha256、generation、revision 等，采样清单与物理映射分别依赖内容版本、内容与布局版本。`bundle index` 和 `bundle samples` 输出 JSONL，不要只解析第一行。见[格式](FORMAT.md)和 [Python](PYTHON.md)。

`bundle create` 或 `bundle repack` 加 `--dry-run --json` 可检查 layout 中的 matched_files、unmatched_files、complete_groups、incomplete_groups、split_groups、estimated_shards 和 fill_ratio。只有模板能检查缺项。预演可加 `--preview-index local:trial.jsonl.gz` 写出模拟区间供分析。对接端应处理退出码与不完整的管道输出。

## fetch 传输边界

`--url-stdin` 读取一行 URL，管道式 shell 中紧跟命令行提供。链接及重定向目标均需 HTTPS，无内嵌账户或密码。下载端使用系统信任的证书和标准 HTTPS 代理环境，要求 identity 编码。HTTP 请求使用 GET。预演尝试 `bytes=0-0`，正式传输直接读取正文。短读、连接中断和部分临时 HTTP 错误最多额外重试三次，等待响应头最多 45 秒，等待读取进展最多 90 秒。来源错误和控制会话均不包含原链接。

`route` 为 `https-to-client-to-obs`。`downloaded_bytes` 为本次从来源读到的正文，含重读和重试。`uploaded_bytes` 统计本次确认成功的新分段，`reused_bytes` 统计复用的分段。`verified` 仅表示已将 OBS 内容完整回读并比对成功。进度写到交互终端 stderr。显式 `--sha256` 会把预期值记录到新对象元数据。未提供时请读取成功回执的 `sha256`，后续可用 `checksum` 重新计算，`stat` 可能没有该字段。

已知长度时选择能在 10000 段内完成的最小 8 MiB 整数倍，单段最多 64 MiB，总长最多 625 GiB。未知长度时每 1000 段依次使用 8、16、32 MiB，然后固定 64 MiB，最多 10000 段。`part_bytes` 是首段容量，`max_buffer_bytes` 是两块数据缓冲的容量上限，进程还需要 TLS、运行时和分段清单等内存。空文件用一次普通 PUT。

断点按当前空间及虚拟绝对路径定位。只记录最终 URL 和强 ETag 的指纹、上传 ID、参数、分段回执链及已确认前缀的 SHA-256 状态。每段使用 Content-MD5，并核对 OBS 分段回执。客户端用实际分段列表复核断点，未确认部分可能重新下载。合并前持久化完整摘要。合并回执丢失且分段上传已不存在时，对候选对象按 ETag 和可用版本完整回读。客户端不会因为回读出错自动删除对象或恢复旧版本。默认禁止覆盖，`--overwrite` 的最终身份检查与合并之间仍有并发窗口。

常见可判断的错误有 `source_auth`（链接失效或无权限）、`source_changed`、`source_range`、`source_retry`（重试耗尽）、`checksum_mismatch`、`exists`、`conflict`、`denied` 和 `interrupted`。重试应沿用原参数。修改内容或目标策略前先核对现有对象，再决定是否放弃断点。命令示例见[用户指南](USER.md#直链存入-obs)。
