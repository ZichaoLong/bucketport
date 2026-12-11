# 使用 Bucketport

## 在公共站点放取文件

在服务器上运行 `bucketport shell`。如果已将个人区域设为默认，运行 `bucketport --profile system shell` 选择共享站点。在笔记本上运行 `bucketport --host obs-site shell` 打开同一站点，其中 `obs-site` 代表自己的 OpenSSH 主机别名。远程交互命令复用一个 `ssh -T` 子进程。服务器根据 SSH 登录账户在服务器上的 UID 授权，笔记本登录名可以与服务器不同。会话从 `/home/<服务器登录名>` 开始。

```text
pwd
cd /home
ls
cd
put -r ./dir dir
get -r dir ./dir-copy
put "./训练 输出.bin" "实验/输出.bin"
ls 实验
get "实验/输出.bin" "./取回的输出.bin"
mv "实验/输出.bin" "实验/最终.bin"
cp /public/datasets/example.tar "实验/公共样例.tar"
rm "实验/最终.bin"
exit
```

`cd` 在 shell 内切换目录，无参数回自己的虚拟家目录。共享站点的 `ls /home` 按登录名排序，列出已绑定且仍有访问资格的成员。其他成员的目录名可见，进入、列举和读写该目录均返回 `denied`。个人 profile 的 `/home` 只列出该 profile 的逻辑家目录。站点成员可浏览和下载 `/public`，发布和清理公共数据由站点管理员操作。

对象名中的 `/` 形成可浏览的前缀。`put` 可以直接写入新的子路径。`ls PATH` 列出这个前缀的一级子项，单个文件的信息用 `stat PATH`。`ls --limit 100` 控制每页的条数，后续使用输出中的 `--cursor` 和同一目录继续。交互进程缓存同一页 4 秒。`ls --refresh` 强制重读。普通浏览直接查询 OBS，不维护一份要随每次写入更新的全站文件清单。

## 查看 OBS 目录大小

在 `bucketport shell` 中运行 `du` 或 `du .` 查看当前目录的合计。要找出哪个子目录最大，可执行以下命令。

```text
du --max-depth 1 /public/datasets
```

每行列出大小、对象数和目录。一级子目录按字节数从大到小排列，同大小按路径排序。直属文件计入最后一行合计。普通零字节文件和真实的目录标记各算一个对象。刚分配的空家目录显示 0 字节、0 个对象。一个 tar 相当于一个对象，冷归档的分片、清单和仍保留的代按其实际 OBS 对象计入。在归档文件清单视图可输入 `view shards` 返回实际对象视图，再运行 `du`。

站点按登录身份统计。共享站点的 `du /home` 统计本人家目录，`du /` 合计本人家目录与公共目录，个人别名的根只含该别名的家目录。无访问权的路径返回 `denied`。对子目录的统计以该路径加斜杠为前缀；单个文件可用 `stat` 查询。

`du` 依次列举当前对象，每页最多 1,000 项，正文读取量为 0。耗时和 LIST 请求数主要取决于对象数量。选择一级分组时，客户端会保留每个一级子目录的小计供排序。终端显示已扫描对象数，按 Ctrl+C 可中断。若这次中断也关闭了 SSH，交互 shell 会重连同一站点并保留当前目录。扫描期间发生写入时，结果反映各页遍历所见。历史对象版本、未完成的分段上传和云存储账单有各自的统计口径。

脚本可执行 `bucketport --host obs-site du /public/datasets --json`，获取精确字节数。站点随每页 LIST 汇总，客户机经 SSH 收到小计、请求的一级分组及续页标识。个人别名可用 `bucketport --profile east du --max-depth 1 .` 直接统计该区域。

## 在只有浏览器的机器上下载

在服务器运行 `bucketport --profile system link /public/datasets/example.tar`，或从已有 SSH 登录权的客户机运行下面的命令。在交互 shell 中直接输入 `link 文件路径` 即可。

```sh
bucketport --host obs-site link /public/datasets/example.tar
```

把输出的 HTTPS 地址复制到目标机器，在浏览器中打开。接收方只需能访问该区域的 OBS。站点成员可为自己目录和 `/public` 中有权读取的单个对象签发链接。个人 profile 也可以为自己区域内的文件生成链接。清单中的归档成员可用 `get` 或 `restore` 提取。

请在 **30 分钟内开始下载**。如果 IAM 将临时凭据限制在 15 分钟，终端会显示相应的实际截止时间。OBS 在收到每个 HTTP 请求时检查签名。已开始的响应通常可以跨过截止时间继续传输，过期后重连或新发起分段请求需要重新领取链接。普通 `bucketport get` 为每个分段和重试单独申请 4 分钟的票据，整个文件可以下载超过 4 分钟。

持有完整地址的人可以在到期前重复下载同一对象。桶提供不可变版本号时，链接固定到签发时的版本。未版本化的对象在有效期内被同名覆盖后，链接可能读到新内容。

## 将 OBS 目录打成单个 tar

在服务器的 `bucketport shell` 中，下面两条命令将公共数据集放进自己的 OBS 目录，然后为只有浏览器的机器生成下载链接。

```text
pack /public/datasets/example exports/example.tar
link exports/example.tar
```

目标与源目录属于同一个站点或个人别名。选一个在源目录外、自己有写权限的文件名。成品是单个未压缩的 POSIX tar，成员从源目录的下一层开始，保留原始相对路径、文件内容、OBS 修改时间和空目录标记。下载后可用 `tar -tf example.tar` 浏览，用 `tar -xf example.tar` 解包。源目录中的对象保留。分享结束后用 `rm exports/example.tar` 回收这份副本。

打包进程只使用内存和 OBS 空间。服务器本地执行时，源数据和成品分别经过服务器到 OBS 的下载和上传链路。在笔记本运行 `bucketport --host obs-site pack ...` 时，这两段流量都走笔记本到 OBS 的 HTTPS。希望由服务器承担流量时，可 SSH 登录后执行，或运行 `ssh obs-site bucketport --profile system pack /public/datasets/example exports/example.tar`。个人配置同样支持 `bucketport --profile east pack data exports/data.tar`。

每条 `pack` 复用一块上传缓冲，源文件按最多 8 MiB 的区间直接读进这块内存。分段通常为 8 MiB，随成品大小按需增加，上限为 64 MiB。例如 200 GiB 的 tar 使用 24 MiB 分段。进程总内存还包括 Go 运行时、网络连接、分页清单和分段收据。Linux ARM64 上打包 256 MiB 单文件时，实测打包进程峰值约 50 MiB。[实测记录](ACCEPTANCE.md#v080-目录容量与打包内存)

终端显示文件数、字节和速度。重复原命令可在能访问同一空间的另一台机器继续，已核验的分段直接复用。对同一份未变的成品再次运行会返回原回执。其他同名文件会阻止发布。要放弃任务并回收已上传的分段，在原命令加 `--abort`。取消与最终发布同时发生时，以 OBS 已完成的操作为准，回执会显示成品或取消状态。打包记录在本人 OBS 家目录的 `.bucketport-packs/`，完成或取消后只保留小型任务与结果回执。

清单按页固定各文件的版本号或 ETag。一次扫描由多次 OBS 请求组成，需要同一时间点的数据集时，请在源目录停止写入后开始。未版本化的待读文件发生内容变化会显示具体文件名；可以取消，再按新清单打包。单包上限 625 GiB，更大的目录可按子目录分别打包。`pack` 处理实际 OBS 对象，打包已有 Bucketport 冷归档会收录其清单和 tar 分片。要从冷归档提取原始成员请使用 `restore`。

## 脚本和大文件

```sh
bucketport --host obs-site put ./samples.bin runs/samples.bin --json
bucketport --host obs-site get runs/samples.bin ./local-samples.bin --json
bucketport --host obs-site put --recursive ./weights runs/weights
bucketport --host obs-site get --recursive runs/weights ./weights-copy
bucketport --host obs-site mv --recursive runs/weights archived/weights
bucketport --host obs-site rm --recursive archived/weights
```

每条非交互命令独立运行。需要在多条命令间保持目录和 SSH 会话时，可以用 `bucketport --host obs-site shell` 读取标准输入。如果已设置 OpenSSH 的 `ControlMaster`、`ControlPath` 与 `ControlPersist`，独立命令也可以复用 SSH 传输连接。

进入交互终端后，首屏列出常用命令。在里面输入 `help put` 或 `help get`，可看到能直接输入的示例。提示符显示本次会话的入口与当前目录，输入 `status` 可查看当前身份和并发。切换站点或个人区域时，请先 `exit`，再执行 `bucketport --host obs-site shell` 或 `bucketport --profile east shell`。

站点以 UTF-8 传递文件名。Linux 上若有沿用旧编码的文件名，不同名称可能在上传时映射到同一对象键。迁移这类目录应先保留原件，确认名称已转换为互不冲突的 UTF-8，再上传和清理源。

- 默认保留上传源文件，已有目标需要 `--overwrite`。`put --remove-source LOCAL REMOTE` 会在上传完成后核对远端的大小和 SHA-256 元数据，并核对源文件的设备、inode、大小和时间戳，再删除本地源。用于稳定、已停止写入的源文件。
- 大于 16 MiB 的普通文件分段上传，分段通常为 8 MiB，超大对象会增大分段。下载以 8 MiB 为区间。断线后在原客户端、相同本地路径和远端目标重新执行原命令。上传可复用 OBS 已确认的分段。下载会重新验证已有部分，再取剩余区间。彻底放弃某次分段上传可用 `abort-put LOCAL REMOTE`。
- `get` 下载到目标盘的临时文件，完成校验后发布到目标路径。已有 SHA-256 元数据时校验整文件哈希。对外部工具写入的普通对象，结合 ETag、区间、长度和版本身份检查并输出计算出的 SHA-256。下载时需要容纳整份目标文件的本地空间。
- `put -r` 上传普通文件，`get -r` 下载前缀下的文件。重复执行时可跳过已存在且内容可验证一致的目标。逐文件上传的空目录没有对应对象，保留空目录可使用 `archive`。路径使用 UTF-8，可包含中文。遇到旧编码名称时，请先给相应文件或目录改名。`put -r --remove-source` 先检查整棵源目录的名称及条目类型，再按文件核对并删除，出现错误时先前已完成的文件可能已移走。`rm -r` 逐对象删除。`mv -r` 记录初始文件集合和进度，中断后在同一客户端以相同参数重试。
- 普通 `cp` 和 `mv` 默认使用精确目标对象名。目标以 `/` 结尾时在其下使用源的末级名称。对目录使用 `--recursive`。`mv` 分为云端复制、验证、删除源三个步骤。操作中的其他读者可能同时看到两份文件。

### 并发与进度

`put -r` 和 `get -r` 以文件为单位并发。终端在扫描时显示已发现的数量，扫描完成后显示总数，以及已核验、跳过和复用的进度。大文件显示哈希、等待名额、授权、传输或最终核验阶段。速度为本次命令的平均值。重试的已完成部分计入复用字节。进度写入交互终端的标准错误，`--json` 和重定向标准错误适合脚本。

```sh
bucketport --profile system status
bucketport config jobs 12
bucketport --host obs-site get -r runs ./runs --jobs 6
bucketport put --help
bucketport help profile add
```

| 本次入口 | 由谁签名 | 直传并发 |
| --- | --- | --- |
| 本机 `--profile system` | 系统站点按 Linux UID 授权 | 使用站点单命令上限，可用 `--jobs` 调低。同一 UID 和本站整体各有共享上限 |
| 个人 `--profile NAME` 或 `user-service` | 当前用户绑定的云身份 | 使用这台客户机的 `config jobs`，`put/get --jobs N` 可临时覆盖 |
| `--host SSH_ALIAS` | 远端站点按 SSH 登录用户的 UID 授权 | 客户机按个人并发设置与 OBS 直传。远端站点调度浏览、签名与分段等控制请求 |

个人并发默认 4，可设 1–256。即使各入口使用的云身份相同，并发仍按所选入口执行。请求超过站点单命令上限会报错，合法请求遇到名额占满时会排队。单个大文件按顺序传输各段。`bucketport site limits --json` 中的 `host_active` 是正在持有本站本机数据名额的数量。

## 可选的冷数据归档

对需要经常改动、按文件取放的数据，使用 `put -r` 和 `get -r`。大量小文件已经停止写入、逐个传输时间较长时，可在同一终端运行以下命令。

```text
archive ./dataset snapshots/run42 --shard-mib 128
ls snapshots/run42
cd snapshots/run42
view files
ls
view shards
cd
restore snapshots/run42 --list --path train
restore snapshots/run42 ./out --path train --dry-run
restore snapshots/run42 ./out --path train
verify snapshots/run42 --shard 1
```

`archive` 默认按约 128 MiB 将普通文件写入未压缩的 tar 分片。文件数随大小变化，单个大文件可以独占一个更大的分片。上传从本机生成 tar 流，恢复逐个写入校验后的成员，两端均无需暂存整份 tar。空目录进入清单。文件保存普通权限位，Windows 采用本机支持的权限。符号链接、设备文件等特殊项会报错。

**分片与文件浏览。** 在归档根目录执行 `ls` 默认列出实际分片、版本和状态。`current` 表示清单引用了该对象，且列举得到的大小和 ETag 相符，`changed`、`missing` 表示需要核对，`unreferenced` 表示当前清单没有引用，清单不可读时使用 `unknown`。`verify` 会进一步核对对象版本并读取分片验证 SHA-256。交互命令 `view files` 会提示进入只读清单视图，显示原始目录。在这个视图中可以 `cd`、`ls`、`stat`、`get` 或 `get -r`。文件视图内的 `get -r train ./out` 将 train 的内容放入 ./out，`view shards` 返回归档根目录。

**按需恢复。** `restore snapshots/run42 ./out --path train/a.bin --path labels` 保留成员相对路径，例如生成 `./out/train/a.bin`。索引记录成员的分片、字节偏移和 SHA-256。选择路径时，用 HTTPS Range 获取相应区间，相邻成员间最多合并 4096 字节间隔。完整恢复或 `--shard 1` 按片流式解包并核验整片。已存在且哈希相同的成员可复用，不同内容需显式 `--overwrite`。

**恢复前的配额估算。** `restore --list` 列清单，`restore ARCHIVE LOCAL --dry-run` 可与 `--path` 或 `--shard` 组合，显示将出现的相对路径、新增文件数、逻辑字节、估计占用的磁盘块和 inode、可用量与预计分片读取量。预演只读取清单和已有目标的必要信息。可将本机家目录的符号链接作为目标路径的一部分，工具先解析用户选定的目标根目录，再逐级检查其中的成员路径。实际恢复只为输出文件分配数据空间。Linux 可查询的用户配额参与估算，其他进程仍可能同时占用空间。硬链接发布需要目标文件系统支持，Windows 可用 NTFS。

**清理与回收。** 交互归档发布后会询问是否清理本地源，直接回车保留。脚本显式使用 `--remove-source` 才会执行清理。工具核对当前清单、所有分片身份和本地源文件身份，再清理已记录文件。中断后以同样路径和 `--remove-source` 重试。同一目录里，基于同一父版本同时发起的归档只有一份能成为下一版。收到 `conflict` 时，源文件保留，在发起命令的机器运行 `archive-abort LOCAL_DIR ARCHIVE` 可回收这次未发布的数据。发布中断可用原参数重试。`archive --overwrite` 在同一个目录发布新版本，旧分片继续保留。确认相应读写任务结束后，用 `retire ARCHIVE --generation ID --dry-run` 查看有退役记录的旧分片，去掉 `--dry-run` 执行。放弃未完成归档可运行 `archive-abort LOCAL_DIR ARCHIVE`。整份归档可以用 `rm -r ARCHIVE` 删除，已有其他文件的目录也会被递归删除，请选准归档根目录。

**断点记录。** Linux 站点可为每位用户预留持久断点空间。直接进入 `bucketport shell` 即可使用；中断后对同一对象、同一本地文件重试原命令，成功后释放对应的记录。单文件分段上传只记录分段身份，目录或归档的空间随条目数增加。下载的文件正文和未完成文件需要目标盘有可用配额。未配置站点空间时，默认状态目录是 `~/.local/state/bucketport`。配额紧张且 Linux 会话提供用户独占的运行目录时，可以运行以下命令，将该会话的断点记录放入 tmpfs。普通 `get` 和 `get -r` 在目标目录保存未完成文件和很小的校验记录。即使 tmpfs 被清空，使用同一入口、对象和目标路径重试，也会校验已经落盘的前缀，从最后一个已确认区块继续。发布完成后会清理记录。上传、归档及清源的断点仍需沿用同一状态目录。需要这些操作跨重启恢复时，应选择本人独占、留有字节和 inode 的持久目录（模式 `0700`）。

```sh
XDG_STATE_HOME="${XDG_RUNTIME_DIR:?需要私有运行目录}" bucketport shell
```

v0.3.1 遗留的 `.part` 在原状态记录仍在时可直接续用。若旧记录也已丢失，程序会点名无法确认归属的临时文件并保留内容。结束相关下载、核实文件后，可将它移开，再按原命令下载。同一文件系统内改名仍占用原有配额。

## 用自己的 AK/SK 直连多区域

在自己的机器上绑定已存在的华为云访问密钥 CSV。文件只应对当前用户可读。个人模式直接使用已获授权的区域、桶和前缀，每个别名可以复用同一个凭据引用。

```sh
bucketport credential bind mykey --file ~/.secrets/credentials.csv
bucketport profile add east --region cn-east-4 --root obs://example-east/my-prefix/ --credential mykey --home research
bucketport profile add southwest --region cn-southwest-2 --root obs://example-southwest/my-prefix/ --credential mykey --home research
bucketport config default --profile east
bucketport --profile east shell
bucketport --profile southwest ls
bucketport profile export ./bucketport-profiles.json
```

在另一台机器导入导出的 JSON，再绑定同名凭据引用。导出文件包含桶、前缀、逻辑家目录和引用名，凭据值与本地凭据文件路径只在各自机器上管理。`--home research` 固定虚拟路径为 `/home/research`，即便两台机器的系统登录名不同，也能复用命令。相同区域、桶和实际前缀指向同一份数据。个人模式的家目录直接映射到选定的前缀。

```sh
bucketport profile import ./bucketport-profiles.json
bucketport credential bind mykey --file ~/.private/obs.csv
bucketport --profile east ls /home/research
```

每台机器都能在进程内完成个人模式的授权和传输，无需互相 SSH，也无需常驻进程。希望使用个人 systemd 服务时先 `install --user`，然后选定服务使用的别名。

```sh
bucketport service enable --user --profile east
bucketport --profile user-service ls
bucketport --profile system ls /public
bucketport service restart --user --profile southwest
bucketport service disable --user
```

`--profile` 和 `--host` 每次只选一个。选择顺序是本次显式入口、当前用户在本机保存的默认入口、已安装的本机系统站点。三者均无时，命令提示选择入口。所选站点不可用、默认 profile 被删除或缺少绑定凭据时，命令报错并停止。

```sh
bucketport profile list
bucketport profile show east
bucketport config default --profile system
# 在另一台客户机使用其 OpenSSH 别名作为默认入口
bucketport config default --host obs-site
bucketport config default
bucketport status
```

`profile import` 合并个人定义并更新同名项，各客户机独立保存默认入口、并发和凭据文件路径。系统站点的内置密钥由服务保管，建立个人 profile 需要绑定用户自己可读的凭据文件。个人服务已在运行时，用 `service restart --user --profile ALIAS` 更换其活动 profile。

## 站点和个人空间之间复制

同一站点内的 `cp /public/file my-copy` 由站点授权，在 OBS 内完成。在一个远程站点和一个本机个人别名之间，可以在复制命令中标明个人别名和虚拟路径。

```sh
bucketport --host obs-site cp /public/dataset.tar east:/home/research/dataset.tar
bucketport --host obs-site cp east:/home/research/result.tar result.tar
```

这些跨入口命令要求同区域，且执行 OBS 复制的个人身份对物理源有读权限、对物理目标有写权限。Bucketport 同时检查站点的虚拟路径权限。SSH 登录资格不会给个人 AK/SK 增加云端权限。只有站点身份能访问站点前缀时，可以在笔记本上从一个入口 `get` 到本地，再向另一个入口 `put`。两次文件传输都在该笔记本和 OBS 之间。跨区域同样可以显式取放。两个区域的别名独立管理，自动同步未实现。

核验已上传的单个对象可用 `bucketport checksum REMOTE --json`。指定 `--etag ETAG` 或 `--version-id ID` 可约束读取的对象，SHA-256 按块计算。清理本人的断点可先用 `bucketport purge --user --checkpoints-only --dry-run` 检查，再去掉 `--dry-run` 执行。放弃上传时，先用 `abort-put` 或 `archive-abort` 回收云端未完成的分段。
