# 使用 Bucketport

## 在公共站点放取文件

在服务器的交互终端直接输入 `bucketport`。已有其他默认入口时，用 `bucketport --profile system` 选择共享站点。在笔记本上运行 `bucketport --host obs-site` 打开同一站点，其中 `obs-site` 代表自己的 OpenSSH 主机别名。远程交互命令复用一个 `ssh -T` 子进程。服务器根据 SSH 登录账户在服务器上的 UID 授权，笔记本登录名可以与服务器不同。会话从 `/home/<服务器登录名>` 开始。

```text
pwd
cd /home
ls
cd
cp -r local:./dir obs:dir
cp -r obs:dir local:./dir-copy
cp "local:./训练 输出.bin" "obs:实验/输出.bin"
ls 实验
cp "obs:实验/输出.bin" "local:./取回的输出.bin"
mv "实验/输出.bin" "实验/最终.bin"
cp /public/datasets/example.tar "实验/公共样例.tar"
rm "实验/最终.bin"
exit
```

`cd` 在 shell 内切换目录，无参数回自己的虚拟家目录。共享站点的 `ls /home` 按登录名排序，列出已绑定且仍有访问资格的成员。普通成员能看到其他成员的目录名，只能进入自己的目录。站点 root 可用命令管理已绑定的成员目录。个人 profile 的 `/home` 只列出该 profile 的逻辑家目录。站点成员可浏览和下载 `/public`，发布和清理公共数据由站点管理员操作。

用 `ls /` 查看可用空间。运行 `status` 可看到组共享目录的权限。假如站点提供 `/share`，可用 `ls /share` 查看，用 `cp local:./report.pdf obs:/share/report.pdf` 上传。**有写权限的组员都能修改或删除其中的文件。** 私人资料请留在自己的目录。组共享文件不向普通成员提供 `link` 外链。挂载始终只读。

`bucketport shell` 仍可显式使用。输入、输出或错误流被重定向时，裸命令打印帮助。脚本请调用具体子命令。

对象名中的 `/` 形成可浏览的前缀。`cp` 可以直接写入新的子路径。`ls PATH` 列出这个前缀的一级子项，单个文件的信息用 `stat PATH`。`ls --limit 100` 控制每页的条数，后续使用输出中的 `--cursor` 和同一目录继续。交互进程可缓存普通目录页 4 秒，根目录和组共享目录每次查询。`ls --refresh` 强制重读。普通浏览直接查询 OBS，不维护一份要随每次写入更新的全站文件清单。

### 查看修改时间

| 交互命令 | 显示内容 | 普通 OBS 目录的开销 |
| --- | --- | --- |
| `ls runs` | 文件名、大小和目录标记 | 保持默认浏览行为 |
| `ls --time obs runs` | `OBS` 对象最后修改时间 | 沿用 LIST 的时间 |
| `ls --time original runs` | `ORIGINAL` 原始文件修改时间 | 对本页的普通文件逐个发 HEAD 请求 |
| `ls --time both runs --limit 20` | 并排显示两种时间 | 与 original 相同 |
| `stat runs/model.pt` | 两种时间及文件属性 | 查询这一个文件的元数据 |

时间采用 UTC，末尾的 `Z` 表示零时区。今天上传昨天编辑的文件，`ORIGINAL` 可以是昨天，`OBS` 是今天。重新上传、复制或更换对象元数据也可能更新 OBS 的时间。目录、bundle 逻辑成员和本地文件不一定有独立的 OBS 时间。缺失的列显示 `-`，不借用另一列。bundle 中的原始时间来自索引。列表与最新属性不一致时用 `--refresh` 重新查询。

日常浏览、管理、同步和备份推荐直接使用 Bucketport 命令。需要保留原始时间时，从 `obs:` 路径执行 `bucketport cp`、`sync` 或 `tar`。程序需要 Linux 文件路径时，再选择[只读挂载与时间模式](#挂载到自己的目录)。

## local 和 obs

`pwd` 同时显示两边。通过 SSH 使用站点时，`local:` 仍指运行 Bucketport 的客户机。`cd local:./work` 只改变客户端工作目录。`cd obs:/public` 只改变 OBS 工作目录。`ls`、`cd`、`stat`、`du`、`cat`、`less`、`head`、`tail` 均可加 `local:` 或 `obs:`。本地 `ls --limit N` 只显示前 N 项。裸路径默认指 OBS。跨空间时写出两端前缀。

| 目的 | 在 shell 中输入 |
| --- | --- |
| 读说明、翻页或看日志末尾 | `cat README.md`、`less README.md`、`tail -n 20 train.log` |
| 查看本地文件开头 | `head local:./notes.txt` |
| 存到 OBS | `cp local:./notes.txt obs:notes.txt` |
| 从 HTTPS 链接存到 OBS | `fetch --url-stdin obs:downloads/data.bin`，再粘贴链接 |
| 下载到客户机 | `cp obs:notes.txt local:./copy.txt` |
| OBS 内复制、改名 | `cp notes.txt draft.txt`、`mv draft.txt final.txt` |
| 跨空间复制或移动 | `cp -r local:./weights obs:weights`、`mv obs:final.txt local:./final.txt` |
| 创建、删除本地空目录 | `mkdir local:./experiments`、`rmdir local:./experiments` |
| 创建、删除 OBS 空目录 | `mkdir experiments`、`rmdir experiments` |
| 预演递归删除 | `rm -r local:./old --dry-run` 或 `rm -r obs:old --dry-run` |

`cat` 输出原始内容。长文本可用 `less`，交互翻页需安装该程序。跨空间 `cp`、`mv` 必须写出两端前缀。移动分步执行，过程中请暂停修改源与目标。预演不会锁定对象。挂载只读，Linux 写入操作会收到系统的只读或权限错误。用 `stat local:/mnt/bucketport/public/示例路径` 查看对应的 OBS 路径和 bundle 归属，再用上述命令管理。

## 目录与删除

**省略前缀时始终操作 OBS。** 即使刚执行过 `cd local:./work`，`rm report.txt` 也会删除 OBS 当前目录里的文件。删除本地文件用 `rm local:report.txt`。不确定位置时先运行 `pwd`。

- `mkdir local:./downloads` 创建一层目录，父目录需已存在。`rmdir` 只删除空目录。OBS 目录沿用对象前缀和空目录标记。
- `rm -r obs:old --dry-run` 查看目标路径、数量和内容大小。确认范围后去掉 `--dry-run` 执行。预演不会锁定目录，操作期间请暂停修改目标。
- 交互终端递归删除会显示完整路径，输入小写 `y` 才执行，回车默认取消。**脚本和 `--json` 直接执行，不询问。** 删除逐项进行，中断或出错后先核对剩余文件，已删除的内容无法自动恢复。
- 本地递归删除不跟随目录内的符号链接。单独删除链接时去掉末尾的 `/`。拒绝删除文件系统根目录、家目录、当前工作目录及其上级目录。Linux 下还会检查挂载点和嵌套挂载。设备和命名管道等特殊文件会使操作停止。
- OBS 空间根目录受保护。递归删除普通目录也会删除其中的 v5 bundle。bundle 只能整份删除，预演显示其中的逻辑文件和目录数量。

## 挂载到自己的目录

在 Linux 系统终端选一行运行。安装 FUSE3，确认可以访问 `/dev/fuse` 并能执行 `fusermount3`。挂载点可自动创建，也可以使用已有空目录的真实路径。

```sh
bucketport --host obs-site mount obs:/ ~/obs
bucketport --host obs-site mount obs:. ~/my-files
bucketport --host obs-site mount obs:/public/datasets ~/datasets
bucketport --profile east mount obs:. ~/east
bucketport --profile east mount obs:. ~/east-original --time original
```

**选择文件时间**　从 v7.2 起，新挂载默认使用 `--time obs`。程序依赖原始修改时间时，在挂载命令中显式选择 `--time original`。已运行的挂载不会改变，切换模式需先卸载再挂载。无参数的 `bucketport mount` 会列出个人挂载及其时间模式。

| 挂载模式 | 普通文件的修改时间 | 列目录后查看属性的开销 |
| --- | --- | --- |
| `obs`（默认） | OBS 对象最后修改时间 | 有效目录页可直接提供属性。单独查路径、缓存未命中或打开文件仍可能发 HEAD |
| `original` | 原始修改时间，缺失或无效时回退到 OBS 时间 | 逐文件查询 HEAD。大目录的 `ls -l`、时间排序和递归扫描可能显著变慢 |

bundle 文件始终使用索引中的时间。目录不从子项推算时间。一个挂载只提供一种 mtime，比较两种时间请用 `bucketport ls --time both`。内核和挂载进程都可能缓存属性，确认最新状态请用 `bucketport stat obs:路径`。

**复制时间的区别**　系统 `cp -p`、`cp -a`、`rsync -a` 以及从挂载目录打包的系统 tar 使用当前挂载提供的时间。把挂载路径作为 Bucketport 的 `local:` 输入也一样。普通 `cp` 通常把新文件时间设为复制时刻。按时间同步可能漏过同大小同时间的改写。从 v7.1 升级或切换时间模式后，请先预演依赖时间的同步任务。

- `obs:/` 展示站点的 `home/`、`public/` 和获准访问的组共享目录。`home/` 可以看到已绑定成员的名字，只有自己的目录可进入。`obs:.` 从个人目录开始。也可单独挂载一个 bundle 或其中的子目录。
- 个人挂载默认只有发起者能用。文件可用 `ls`、`cat`、`cp` 读到本地。写入、删除和移动请用 `bucketport shell`。`stat local:/实际路径` 能帮助判断路径属于哪个 bundle。
- 用完先退出该目录，关闭打开的文件，再执行 `bucketport unmount ~/obs`。替换客户端前请先卸载，升级后重新挂载。重启后按需重新挂载。
- 使用 SSH 入口需预先完成主机身份确认和免交互登录。SSH 传递请求、元数据与短期票据，文件正文走客户机到 OBS 的 HTTPS。断线后读取会尝试重连，身份或授权空间变化时需要重新挂载。
- 每个个人挂载默认使用 256 MiB 数据缓存、4 个预取线程。通过 `--cache-mib` 和 `--prefetch-jobs` 调整。索引、在途缓冲和内核缓存另计。不在磁盘保存整份文件。挂载不需要安装 Python。

命令行预取使用同一连接入口，例如 `bucketport --host obs-site prefetch obs:/public/datasets README.md --wait`。多处挂载覆盖同一路径时优先选择范围最小的挂载。Python 辅助包直接按传入的本地挂载路径选择。见[训练读取](TRAINING.md)。

## 查看 OBS 目录大小

在 `bucketport shell` 中运行 `du` 或 `du .` 查看当前目录的合计。要找出哪个子目录最大，可执行以下命令。

```text
du --max-depth 1 /public/datasets
```

每行列出大小、对象数和目录。一级子目录按字节数从大到小排列，同大小按路径排序。直属文件计入最后一行合计。普通零字节文件和真实的目录标记各算一个对象。刚分配的空家目录显示 0 字节、0 个对象。混合父目录将 bundle 按可见文件汇总，存储账单还包括内部对象。直接对 bundle 运行 du 时显示逻辑文件数与总字节。新包按目录查汇总。旧包可由发布者用 [bundle reindex](BUNDLE.md) 补齐。挂载路径下的 Linux du 仍会递归访问文件名和元数据。

站点按登录身份统计。普通成员的 `du /home` 统计本人家目录，站点 root 统计所有现有成员目录。`du /` 还包括公共目录和获准访问的组共享目录。个人别名的根只含该别名的家目录。无访问权的路径返回 `denied`。对子目录的统计以该路径加斜杠为前缀；单个文件可用 `stat` 查询。

普通目录的 `du` 依次列举当前对象，每页最多 1,000 项。遇到 bundle 会读取描述信息，无需下载文件正文。耗时和 LIST 请求数主要取决于对象数量。选择一级分组时，客户端会保留每个一级子目录的小计供排序。终端显示已扫描对象数，按 Ctrl+C 可中断。若这次中断也关闭了 SSH，交互 shell 会重连同一站点并保留当前目录。扫描期间发生写入时，结果反映各页遍历所见。历史对象版本、未完成的分段上传和云存储账单有各自的统计口径。

脚本可执行 `bucketport --host obs-site du /public/datasets --json`，获取精确字节数。站点随每页 LIST 汇总，客户机经 SSH 收到小计、请求的一级分组及续页标识。个人别名可用 `bucketport --profile east du --max-depth 1 .` 直接统计该区域。

## 复制与移动

- **一次复制**用 `cp`，目录加 `-r`。目标不存在时，直接用目标名。目标已是目录时，放到该目录下并保留源名。例如 `cp -r local:./images obs:data` 可能生成 `data/images`。要始终把内容直接放进 `data`，用 `cp -r local:./images/. obs:data/`。
- **移动**用 `mv`，目录也不用加 `-r`。同名非空目录不能合并。移动普通文件或目录依次复制、核对、清理。中途其他人可同时看到两份。避免两端被同时改写。
- **同名文件**会在交互终端询问，可覆盖、跳过、应用到后续冲突或停止。脚本、管道和 `--json` 默认拒绝覆盖，确定全部覆盖才加 `--overwrite`。按遍历进度处理，遇到冲突时之前的复制可能已经完成。需要先看范围时加 `--dry-run`。
- 目录源末尾单独一个 `/` 在 `cp` 中不去掉目录名。文件复制到以 `/` 结尾的路径时，目标目录必须已经存在。`sync` 有自己的目录规则。

## 单向同步普通目录

反复更新副本用 `sync`。**源决定同名文件，目标独有文件默认保留**。源目录末尾加 `/` 只同步内容，去掉 `/` 会带上目录名。例如下面的第一条写入 `runs/latest.pt`，若把源写成 `local:./runs` 则写入 `runs/runs/latest.pt`。

```sh
bucketport sync local:./runs/ obs:runs/ --dry-run
bucketport sync local:./runs/ obs:runs/
bucketport sync obs:runs/ local:./restored/
bucketport sync obs:runs/ obs:backup/runs/
```

| 需求 | 选择 | 已有文件如何处理 |
| --- | --- | --- |
| 日常更新、训练检查点 | 默认 | 大小或修改时间不同就更新，即使源更旧 |
| 目标已有文件一律保留 | `--ignore-existing` | 跳过同名文件，包括大小不同的文件 |
| 内容固定、时间不可信 | `--size-only` | 同名同大小跳过，会漏掉等长更新 |
| 时间和大小不足以判断内容 | `--checksum` | 比对内容摘要，可能额外读文件 |
| 略过临时文件和子目录 | `--exclude '*.tmp' --exclude cache` | 可重复指定，被排除项也受删除保护 |
| 让目标移除源中没有的文件 | 另加 `--delete` | 传输成功后再清理，先用 `--dry-run` 看范围 |

默认比较不读文件正文。上传会记录源修改时间，下载会还原它。其他工具写的对象缺少该记录时使用 OBS 的最后修改时间。同大小同时间的改写仍可能漏过。需要严格确认时用 `checksum` 对照独立摘要。

`--delete` 只适合源是完整副本的情形。它要遍历整个目标，复核源，并为待删项准备临时清单。源缺失、读写失败、出现类型冲突或发现源变化时会阻止清理。如果某个源目录为空，程序也会阻止清空对应目标。运行前核对挂载和路径，运行中保持两端稳定。操作不能整体回滚。请单独处理符号链接和特殊文件。完整 bundle 的同步规则见[整包操作](BUNDLE.md#复制移动和同步)。

### 分批上传，核对后腾出本地空间

每批用独立路径，例如 `obs:images/batch-001/`。切换批次只需更换目标和记录名。已有大目录也可直接汇入，先确保不同批次的相对路径互不冲突。**分批汇入时不要用 `--delete`**。

```sh
bucketport sync local:./batch/ obs:images/batch-001/ --record local:./batch-001.jsonl
bucketport sync local:./batch/ obs:images/batch-001/ --check-record local:./batch-001.jsonl
```

记录可选，放在两端范围外，使用新文件名。第二条命令只检查本次实际写入的目标身份，不需要本地批次仍然存在。检查退出码、失败、冲突和跳过数。跳过项没有核验内容。中断记录不能当作完成凭据，重跑时换新记录名，并单独核对跳过项。清理本地数据始终由你决定。

大量小文件可用 [bundle 分批追加](BUNDLE.md)，旧分片保留，只更新涉及的索引页。按日期或来源分批加入新目录更高效。

## 直接上传程序输出

没有空间先写完整 tar 时，在系统终端运行下面的命令。

```sh
bucketport cp --exec obs:images/env.tar -- docker save env:dev
bucketport cp --exec obs:archives/project.tar -- tar -cf - ./project
```

`--` 后写程序及参数。直接执行，不经过 shell。标准输出作为对象内容，标准错误显示在终端。生成程序退出码为 0、输入非空且预期摘要匹配后才申请合并。`--dry-run` 只检查目标。默认拒绝覆盖。`--verify` 会在发布后从 OBS 完整回读一次。不要在程序参数里放密钥。

**恢复镜像**　以下任选一种。导入仍需 Docker 自己的存储空间。使用 Bash 时可启用 `pipefail` 以便发现读取错误。

```sh
set -o pipefail
bucketport cat obs:images/env.tar | docker load
docker load -i /path/to/mount/images/env.tar
```

**只能用已有管道时**　提供独立取得的预期 SHA-256。只有明确接受上游提前退出也可能生成截断文件的风险时，才用 `--trust-eof` 代替 `--sha256`。裸 `--stdin` 会拒绝上传。`pipefail` 能让调用者发现失败，无法让下游进程提前获知上游的退出状态。

```sh
generator | bucketport cp --stdin --sha256 "$EXPECTED_SHA256" obs:file
```

在途分段可重试。正文使用两块缓冲，单块从 8 MiB 逐渐增长至 64 MiB。流无法倒带，程序中断通常需从头生成。上传成功的回执包含实际字节数、SHA-256 和对象身份。流的最终摘要通常无法提前写入 OBS 元数据，请保留回执。

## 中断后怎么办

```sh
bucketport cleanup --dry-run
bucketport cleanup
bucketport pending
bucketport pending show ID
bucketport pending discard ID
```

1. 回到原电脑和原入口。普通文件、直链和 bundle 先重跑原命令。目录操作可能有多个子任务，已完成的文件不会自动回滚。
2. 程序失败或正常取消会尝试清理未发布的分段。若强制退出或清理失败，用 `pending` 找到记录。未读完的流先放弃旧记录，再从头生成。若已读完但发布结果不明，重跑原命令会先核对上次结果，可能直接完成上次任务。
3. `discard` 可清理指定未完成任务的临时数据。它不会删除已发布的对象，也不会撤销已完成的移动。先核对 ID 和目标，等活动任务退出后再操作。

**只想从头再来**　运行 `cleanup`，核对数量，输入 `y`。默认跳过活动任务和没收齐的分卷导入。连这些卷也不要了，才选 `--include-imports`。无交互终端或使用 `--json` 时默认只预览，实际执行需加 `--yes`。如有失败，保留提示并重试。

`pending` 把同一操作的相关断点合并显示。共享站点还可在不同电脑上查看和放弃同一账户登记的云端写入。换电脑不会带走本机文件、下载半成品或本机断点。放弃后请在原电脑再运行 `cleanup`。个人 profile 依靠本机记录，选对入口后再清理。找不到可靠归属的历史记录或孤立分段需另行核对。

普通文件已完成的部分、发布成功的 bundle、导出完的卷及解包到目标目录的文件会保留。工作索引随进程退出释放。`cleanup` 不会清空系统临时目录或卸载程序。

看到“后台回收或复查”时可以继续其他工作，站点会复查迟到的上传。稍后用 `cleanup --dry-run` 查看待处理的记录数。某条记录损坏时，其他可核验的任务仍会处理。若看到“已保留”，先用 `pending` 查看问题，确认原来的目标盘已经挂载且目录可访问。请保留断点供后续核验。

## 直链存入 OBS

在网络较快的电脑上运行。电脑一边下载、一边上传，磁盘只需容纳小型断点。`--host` 通过 SSH 取得站点授权，文件正文直接经过这台电脑。使用个人空间时可换成 `--profile east`。若在服务器上运行，就会占用服务器的下载和上传带宽。

```sh
bucketport --host obs-site fetch --url-stdin obs:downloads/data.bin
```

看到提示后粘贴 HTTPS 文件直链。带签名的链接应使用 `--url-stdin`，终端不会回显，链接也不会进入命令历史或进程参数。公开链接可直接写在命令里。在 `bucketport shell` 中可这样操作。

```text
fetch https://example.org/data.bin obs:downloads/data.bin --dry-run
fetch https://example.org/data.bin obs:downloads/data.bin
checksum obs:downloads/data.bin
```

- **先看能否续传**　`--dry-run` 发起小范围 GET 并检查目标，报告文件大小、Range、强 ETag 和缓冲预算。它会访问来源，可能消耗一次性链接。不会上传或写入断点。
- **确认下载对不对**　发布方给了 SHA-256 时，加 `--sha256` 和 64 位十六进制摘要。合并前比对，不符就停止。每次成功都会显示流式计算的 SHA-256。`--verify` 在发布后额外从 OBS 完整读一遍并核对，可以与 `--sha256` 同用。稍后也可在靠近 OBS 的机器上单独运行 `checksum`。
- **中断后继续**　在原客户机用相同账户、空间、目标文件名、`--sha256` 和 `--overwrite` 选项重跑。链接过期时粘贴新链接。来源支持 Range，且最终 URL 和强 ETag 一致时，从已确认分段后继续。有预期整文件摘要时，换签名链接也可按偏移继续。条件不足时先下载并复核已传部分，匹配后接着上传。文件已发布、仅回读中断时只需重做校验。
- **放弃任务**　运行 `fetch --abort obs:downloads/data.bin` 清理远端未合并分段和客户端断点。已发布对象会保留。想改用不同内容或不同预期摘要时，先确认旧任务可以放弃。

目标必须是带 `obs:` 的普通文件名。默认拒绝覆盖，同名替换需加 `--overwrite` 并避免其他程序同时写入。仅接受 HTTPS 文件直链和 HTTPS 跳转，登录页面、浏览器验证码、自动解压及后台代下载均不支持。常见文件使用两个 8 MiB 缓冲，随文件增大调整。当前上限见[传输接口](INTERFACE.md#fetch-传输边界)。

## 在只有浏览器的机器上下载

在服务器运行 `bucketport --profile system link /public/datasets/example.tar`，或从已有 SSH 登录权的客户机运行下面的命令。在交互 shell 中直接输入 `link 文件路径` 即可。

```sh
bucketport --host obs-site link /public/datasets/example.tar
```

把输出的 HTTPS 地址复制到目标机器，在浏览器中打开。接收方只需能访问该区域的 OBS。站点成员可为自己目录和 `/public` 中有权读取的单个对象签发链接。个人 profile 也可以为自己区域内的文件生成链接。bundle 成员先用 `cp` 复制为普通 OBS 对象，再生成链接。

请在 **30 分钟内开始下载**。如果 IAM 将临时凭据限制在 15 分钟，终端会显示相应的实际截止时间。OBS 在收到每个 HTTP 请求时检查签名。已开始的响应通常可以跨过截止时间继续传输，过期后重连或新发起分段请求需要重新领取链接。普通 `bucketport cp` 下载 为每个分段和重试单独申请 4 分钟的票据，整个文件可以下载超过 4 分钟。

持有完整地址的人可以在到期前重复下载同一对象。桶提供不可变版本号时，链接固定到签发时的版本。未版本化的对象在有效期内被同名覆盖后，链接可能读到新内容。

## 打包与解包

在 Bucketport 交互终端中，`-caf` 按归档名选择格式，`-xf` 按内容解包。系统终端中在命令前加 `bucketport`。`local:` 指运行命令的电脑，省略前缀按 OBS 处理。至少一端是 OBS，两个 OBS 路径需在同一入口，目标必须是新路径且不能与源相互包含。

| 方向 | 把一个目录打包 | 把一个归档解到新目录 |
| --- | --- | --- |
| 本地到 OBS | `tar -caf obs:images.tar.zst local:./images` | `tar -xf local:./images.tar.gz -C obs:restored` |
| OBS 到本地 | `tar -caf local:./images.tar.xz obs:images` | `tar -xf obs:images.tar.zst -C local:./restored` |
| OBS 到 OBS | `tar -caf obs:exports/images.tar.bz2 obs:images` | `tar -xf obs:exports/images.tar.bz2 -C obs:restored` |

**目录层级**　第一行打包后再用第二行解包，会得到 `restored/images/…`。只取目录里的内容，用 `tar -caf obs:images.tar.zst -C local:./images .`。源是 `.` 时也只取内容。空目录会保留。普通目录里的 bundle、整份 bundle 或其子目录都按可见的文件树打包。

**普通文件的时间**　v7.1 打包时保留本地修改时间、bundle 索引时间或普通对象的原始修改时间。普通对象缺失有效记录时使用 OBS 最后修改时间。需要小数秒时使用 PAX 扩展。解包到本地受目标文件系统精度和日期范围限制，解包到 OBS 会将成员时间写进对象元数据。解包不会还原目录时间。归档没有记录的历史时间无法补回。v7.0 未完成的 tar 任务应在原版本上继续或按任务核对后放弃。

**从 v6 迁移**　原来的 `tar 源 目标` 改为 `tar -caf 目标 -C 源 .` 可保持原有层级，原来的 `tar -x 归档 目标` 改为 `tar -xf 归档 -C 目标`。`--stdout` 改用 `-cf -`。旧语法会报错。Bucketport 支持下表中的 tar 选项，纯本地、多个输入或按成员筛选请使用系统 tar。

### 选择压缩格式

| 格式 | `-caf` 识别的末尾后缀 | 显式打包 | 解包时要求指定格式 |
| --- | --- | --- | --- |
| 未压缩 tar | `.tar` | `-cf` | `-xf` 自动识别所有支持的格式 |
| Zstandard | `.zst`、`.tzst` | `--zstd -cf` | `--zstd -xf` |
| gzip | `.gz`、`.tgz` | `-czf` | `-xzf` |
| xz | `.xz`、`.txz` | `-cJf` | `-xJf` |
| bzip2 | `.bz2`、`.tbz2`、`.tbz` | `-cjf` | `-xjf` |

推荐写完整后缀，如 `.tar.zst`。`-a` 只在创建时使用，未知后缀会报错。显式创建时不要混用 `-a` 或指定冲突的后缀。`-xf` 按文件头识别压缩格式，未压缩数据冒用压缩后缀会被拒绝。也可用 `--create`、`--extract`、`--auto-compress`、`--file`、`--directory`、`--gzip`、`--xz`、`--bzip2`。`-f` 后紧跟归档，`-C` 后紧跟目录。内置编解码，无需另装压缩程序。

通常先试 Zstandard。需要兼顾较旧的解包工具时可选 gzip。xz 和 bzip2 也能流式处理，可能明显增加 CPU 时间，xz 还需要较多内存。图片、视频、压缩包或高熵数据可能越压越大，可选 `.tar`。`--jobs` 调整读写并发，不会并行压缩单个流。

### 流量和空间

- **磁盘配额**　在为断点和工作索引提供了独立空间的站点，家目录配额已满时仍可从现有文件打包上传。断点空间、解包的路径索引和下载目标各自需要有可用容量。普通安装的断点默认在客户机个人状态目录。

- **压缩上传、解压下载**　从本地目录直接创建 OBS 压缩包，上传压缩后的字节。从已有 OBS 压缩包直接解到本地，下载压缩后的字节。两种操作均无需在本地先存完整归档。解到本地需要能容纳展开的文件和临时路径索引。
- **下载目录时再打包**　从 OBS 目录到本地压缩包会下载原文件，节省的是本地成品空间。反过来，本地压缩包解到 OBS 会上传展开后的文件。OBS 到 OBS 的打包或解包有下载、上传两段流量，源和成品同时占 OBS 空间。
- **选择执行端**　在笔记本运行 `bucketport --host obs-site tar …` 时，笔记本负责压缩和 HTTPS 数据传输。要节省笔记本的下载流量，可先在靠近 OBS 的服务器上执行 `bucketport --profile system tar -caf exports/example.tar.zst /public/datasets/example`，再在笔记本运行 `bucketport --host obs-site tar -xf exports/example.tar.zst -C local:./restored`。也可用 `link exports/example.tar.zst` 分享给浏览器用户。
- **预演与核算**　在原命令后加 `--dry-run`。打包预演只扫描清单，给出文件数、内容总量和未压缩 tar 大小。压缩后大小须等实际写完才知道。解包预演会读完整个归档并检查路径，**从 OBS 预演解包会产生下载流量**。成功时可用 `--json` 查看归档 SHA-256、压缩比例及本次上传、下载和复用量，见[接口](INTERFACE.md#tar-回执)。

### 从 OBS 目录导出

直接写本地新文件只需 OBS 读取权限。本地成品使用目标盘上的临时文件，核验后发布。也可在 Bash 里将 OBS 目录输出给管道，标准输出只含归档，进度写到标准错误。未压缩用 `-cf -`，要压缩则显式指定格式。管道不能用 `-a`、`--dry-run`、`--abort` 或 `--json`，中断后需重新导出，失败时不要把部分输出当作成品。

```bash
set -o pipefail
bucketport tar --zstd -cf - obs:images | zstd -dc | tar -tf -
```

### 重试、取消与限制

保持源和目标不变，使用同一版本、相同参数重跑。`pending` 可查看任务。在原命令加 `--abort` 放弃，或用 `pending discard ID` 处置对应断点。放弃不会撤销已发布文件。

- **本地上传与导出**　同一台电脑、同一入口重试。本地打包上传会重读源，对已上传分段重算校验值。本地导出会核验已有文件前缀。未压缩 tar 可跳过已确认范围。压缩流须从头读取并重压，复用匹配的分段或本地前缀，不能保证节省重读流量。
- **OBS 目录打包到 OBS**　清单逐页固定版本或 ETag，需要一致快照时应先停写。支持能访问同一空间的另一台电脑继续。未压缩时已核验的分段可跳过正文。完成或取消后，个人目录 `.bucketport-packs/` 只保留小型任务与结果回执。取消和最终发布同时发生时，以 OBS 已完成的操作为准。目标已存在会拒绝覆盖。
- **解包**　文件逐个可见，退出成功前不要将目标当作完整副本。损坏的尾部、磁盘不足或中断都可能留下部分文件。在同一电脑和入口重跑，会从头读归档并复核已完成文件，可能重读 OBS 目标。解到 OBS 时小文件可用 `--jobs` 并发写入，大文件按分段上传。只读整包另见 [bundle](BUNDLE.md)。
- **安全**　仅接受普通文件和目录。拒绝越界、重复路径、文件与目录冲突、链接、设备和稀疏成员。按目标端的安全权限新建，不还原归档中的用户和权限。先对不熟悉的归档预演。
- **容量**　向 OBS 打包时，原 tar 流和成品各最多 625 GiB，最多 10,000 段。上传缓冲通常 8 MiB，至多 64 MiB。OBS 目录读取最多 16 个在途区间，每个至多 8 MiB，另有编解码、清单和 bundle 缓存。内存紧张时可用 `--jobs 2`。本地和管道输出不受 OBS 分段上限约束。
- **解码**　单次最多 1,000 万项、展开的 tar 流最多 8 TiB，单个 OBS 成品至多 625 GiB。仅接受完整的 tar 结束标记及其后至多 16 MiB 的零填充。Zstandard 窗口上限 256 MiB，xz 字典上限 128 MiB，使用标准 LZMA2 流，附加预处理过滤器可能不支持。更大的集合请分批处理。

## 脚本和大文件

```sh
bucketport --host obs-site cp local:./samples.bin obs:runs/samples.bin --json
bucketport --host obs-site cp obs:runs/samples.bin local:./local-samples.bin --json
bucketport --host obs-site cp -r local:./weights obs:runs/weights
bucketport --host obs-site cp -r obs:runs/weights local:./weights-copy
bucketport --host obs-site mv --recursive runs/weights archived/weights
bucketport --host obs-site rm --recursive archived/weights
```

每条非交互命令独立运行。需要在多条命令间保持目录和 SSH 会话时，可以用 `bucketport --host obs-site shell` 读取标准输入。如果已设置 OpenSSH 的 `ControlMaster`、`ControlPath` 与 `ControlPersist`，独立命令也可以复用 SSH 传输连接。

进入交互终端后，首屏先列常用命令，再简要介绍 bundle。用 `help` 重看首页，`help all` 查看完整命令，输入 `exit` 或在空行按 Ctrl+D 退出。输入 `help cp` 或 `help sync`，可看到能直接输入的示例。提示符显示本次会话的入口与当前目录，输入 `status` 可查看当前身份和并发。切换站点或个人区域时，请先 `exit`，再执行 `bucketport --host obs-site shell` 或 `bucketport --profile east shell`。

用 `help shell` 查看常用快捷键。编辑方式接近 Bash 的默认键位，中文、带重音的字母和组合表情都可以整字退格。

| 操作 | 按键 |
| --- | --- |
| 跳到行首、行尾 | Ctrl+A、Ctrl+E |
| 向左、向右跳词 | Ctrl+←、Ctrl+→ 或 Alt+B、Alt+F |
| 向左删除一段文字 | Ctrl+W，向左删到空白处。Alt+退格还会按路径分隔符等标点分词 |
| 从光标删到行首、行尾 | Ctrl+U、Ctrl+K。Ctrl+Y 粘回刚删掉的文本 |
| 查找当前会话的命令 | ↑、↓ 浏览，Ctrl+R 搜索，再按一次继续向前查找 |
| 补全、清屏重绘 | Tab、Ctrl+L |

按 Ctrl+C 放弃当前输入。任务执行时按 Ctrl+C 请求中断，已完成的复制或删除不会回滚。空行按 Ctrl+D 退出，有输入时则删除光标处的字符。确认和隐藏输入时，Ctrl+C 或 Ctrl+D 会取消这次操作。

历史只在当前会话的内存中保留最近 100 条，跳过包含 `://` 的命令、确认回答和隐藏输入。敏感下载链接请用 `fetch --url-stdin` 输入。支持括号粘贴的终端一次只接受一条命令，粘贴后按回车执行。

站点以 UTF-8 传递文件名。Linux 上若有沿用旧编码的文件名，不同名称可能在上传时映射到同一对象键。迁移这类目录应先保留原件，确认名称已转换为互不冲突的 UTF-8，再上传和清理源。

- `cp` 保留源。`mv` 适用于已经停止写入的文件和目录。源和目标可能暂时同时可见，移动普通目录时需等全部复制和核验成功才开始清理。单独移动同站点的完整 v5 bundle 可直接切换路径。选择跳过会保留源。
- 大于 16 MiB 的普通文件分段上传，小于 128 MiB 时每段 8 MiB，从 128 MiB 起每段 16 MiB，从 512 MiB 起每段 32 MiB，超大文件按分段数量上限继续增大。下载以 8 MiB 为区间。断线后在原客户端、相同本地路径和远端目标重新执行原命令。上传可复用 OBS 已确认的分段。下载会重新验证已有部分，再取剩余区间。放弃任务见[中断后怎么办](#中断后怎么办)。
- 下载在目标盘完成校验后发布。已有 SHA-256 元数据时校验整文件哈希。外部工具写入的对象结合 ETag、区间、长度和版本身份检查。下载时需要容纳整份目标文件的本地空间。
- 普通目录保留空目录。超大目录分批导入优先用 `sync`。`cp` 和 `mv` 按批保存断点，`mv` 还记录待清理的路径。断点空间不足时先用 `pending` 核对进度。中断后在同一客户机、同一入口按原参数重试。改目标或覆盖选项前先看 `pending`。
- 清理中断可能留下部分源文件。重试会核对目标和剩余源文件。`pending discard` 不回滚已完成的复制和删除。`rm -r` 会逐对象删除，执行前先用 `--dry-run` 查看范围。

### 空间不足时怎么办

先看报错指出的写入位置。下载中的文件和恢复进度可能占用不同的磁盘。

| 提示 | 可以做什么 | `--json` 的 `error.code` |
|---|---|---|
| 断点空间 | 运行 `bucketport pending` 查看进度，用 `bucketport cleanup --dry-run` 预览。只放弃确定不需要的任务 | `checkpoint_space` |
| 临时索引空间 | 等其他索引任务结束。若单次构建仍然过大，可将互不重叠的目录分批创建和追加到 bundle | `index_space` |
| 本地目标空间 | 检查目标目录所在磁盘的容量、个人配额和剩余文件数，腾出空间后核对目标再重试 | `destination_space` |
| 同步记录所在磁盘空间 | 检查已复制的文件，给 `--record` 指定一个新的可写文件 | `record_space` |

目录操作可能已有部分结果。`mv` 和 `cp` 要在同一入口、相同参数下重试，先保留断点。流式输入无法回放，若提示未发布且需要重新生成，请从源头重新运行。切勿仅凭命令失败就覆盖目标或清理源文件。

独立命令遇到这些错误时退出码非零，`--json` 把错误写到标准错误。`error.space.reason` 为 `bytes`、`inodes`、`quota` 或 `no_space`。系统只报告配额不足时，可能是容量或文件数量达到限制。`no_space` 表示无法进一步区分。可用时附带 `required_bytes`、`available_bytes`、`required_inodes` 和 `available_inodes`。`state` 仅描述报错的那次写入，可能为 `published`、`not_published` 或 `check_target`。字段缺失时仍需核查。`published` 也可能尚未完成回读校验。

### 大量短命令

连接远程站点时，频繁查看文件建议在同一个 `bucketport shell` 中执行，避免每条命令重新建立 SSH 连接。每条 `stat` 命令仍会重新检查对象和所属 bundle，不会把先前的「不存在」作为下一次判断依据。程序化获取批量结果可在 shell 的各条命令后分别加 `--json`，自动化任务若依赖单条命令的退出码请用独立进程。

### 并发与进度

`cp` 默认并行传输大文件。递归传输时，多个文件及其分段共用同一组名额。例如 `cp -r obs:runs local:./runs --jobs 4` 总共最多同时传 4 份数据。

耗时操作会在终端显示当前阶段和用时。扫描目录时只报已发现和已处理的数量。有明确总量时显示本阶段的百分比，速度稳定后估算剩余时间。窄屏会省略次要信息。

- 单文件分别显示哈希、等待名额、授权、传输和核验。移动文件还会显示核验两端及清理源的进度。
- 解包显示已读归档字节和已读文件数。压缩归档按压缩后的大小计量，读完后还需等待写入和核验完成。
- 制作 bundle 时依次显示扫描、排列、生成分片、构建索引和发布。生成分片按已确认的分片大小计数，包含复用的分片。速度表示处理速度，不能直接当作网络带宽。
- 另开终端，在同一台电脑用同一账户和入口运行 `bucketport pending`，再用 `bucketport pending show ID` 查看有断点的任务。运行进度约每两秒更新，断点另行保存。`sync` 没有整个目录的断点，传输中的大文件可能单独列出。

动态进度只写到终端的标准错误。`--json` 或重定向标准错误时不显示。请以命令结束时的结果为准。

```sh
bucketport --profile system status
bucketport config jobs 12
bucketport --host obs-site cp -r obs:runs local:./runs --jobs 6
bucketport cp --help
bucketport help profile add
```

| 本次入口 | 由谁签名 | 直传并发 |
| --- | --- | --- |
| 本机 `--profile system` | 系统站点按 Linux UID 授权 | 使用站点单命令上限，可用 `--jobs` 调低。同一 UID 和本站整体各有共享上限 |
| 个人 `--profile NAME` 或 `user-service` | 当前用户绑定的云身份 | 使用这台客户机的 `config jobs`，`cp、mv 或 sync 的 --jobs N` 可临时覆盖 |
| `--host SSH_ALIAS` | 远端站点按 SSH 登录用户的 UID 授权 | 客户机按个人并发设置与 OBS 直传。远端站点调度浏览、签名与分段等控制请求 |

个人并发默认 4，可设 1–256。即使各入口使用的云身份相同，并发仍按所选入口执行。请求超过站点单命令上限会报错，合法请求遇到名额占满时会排队。普通文件传输和整包下载最多同时处理 16 份数据。选择 `--jobs 1` 可减少内存占用。下载按顺序校验和落盘，多路下载通常每 32 MiB 记录一次已确认进度。断电后会再次核对未确认的尾部。`bucketport site limits --json` 中的 `host_active` 是正在持有本站本机数据名额的数量。

## 大量小文件

在 shell 中用 `bundle create local:./images obs:images` 创建。用 `cd images` 和 `ls` 浏览，`cat README.md` 读说明，`cp -r obs:. local:./out` 取回全部内容。默认保留源。单个成员可以下载、读取、复制为普通 OBS 对象，整份内容可发布新版。查看底层数据分片用 `view shards`，返回文件列表用 `view files`。[bundle 操作与空间预演](BUNDLE.md) · [训练、预取和采样](TRAINING.md)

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

也可在两端写出 `名称:/绝对路径`，名称取自已登记的个人 profile 或用户 SSH 配置中直接声明的 Host 别名。同名会报错，请为两类入口使用不同名称。用 `--dry-run` 先查看路径和传输方式。

```sh
bucketport cp -r obs-site:/public/images west:/home/research/images --dry-run
bucketport cp -r obs-site:/public/images west:/home/research/images --allow-relay
```

同一区域的云内复制需要执行复制的云身份对两端均有相应权限。跨区域或站点与个人入口间中转时，文件经过运行命令的设备，会产生下载和上传流量。交互时先确认，脚本加 `--allow-relay`。同区不同个人凭据也可以加该选项选择中转。SSH 只负责站点控制请求。不能同时访问两端时，用[分卷迁移](BUNDLE.md#用一块或多块硬盘迁移)搬运 bundle。

核验已上传的单个对象可用 `bucketport checksum OBS --json`。指定 `--etag ETAG` 或 `--version-id ID` 可约束读取的对象，SHA-256 按块计算。清理本人的断点可先用 `bucketport purge --user --checkpoints-only --dry-run` 检查，再去掉 `--dry-run` 执行。放弃上传时，先用 `pending discard ID` 回收相应的未完成数据。
