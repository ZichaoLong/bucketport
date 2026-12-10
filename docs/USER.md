# 使用 Bucketport

## 在公共站点放取文件

在服务器上运行 `bucketport --profile system shell` 打开本地系统服务。在笔记本上运行 `bucketport --host obs-site shell` 打开同一站点，其中 `obs-site` 代表自己的 OpenSSH 主机别名。远程交互会话一直使用一个 `ssh -T` 子进程。服务器根据 SSH 登录账户在服务器上的 UID 授权，笔记本登录名可以与服务器不同。会话从 `/home/<服务器登录名>` 开始。

```text
pwd
cd /home
ls
cd
put "./训练 输出.bin" "实验/输出.bin"
ls 实验
get "实验/输出.bin" "./取回的输出.bin"
mv "实验/输出.bin" "实验/最终.bin"
cp /public/datasets/example.tar "实验/公共样例.tar"
rm "实验/最终.bin"
exit
```

`cd` 无参数回自己的虚拟家目录。`ls /home` 只列出自己的名字。站点成员可浏览和下载 `/public`，发布和清理公共数据由站点管理员操作。请管理员把需要共同访问的数据发布到 `/public`，其他用户即可直接下载或在 OBS 内复制到自己的家目录。普通成员对自己的可写目录负责。

对象名中的 `/` 形成可浏览的前缀。`put` 可以直接写入新的子路径。`ls PATH` 列出这个前缀的一级子项，单个文件的信息用 `stat PATH`。`ls --limit 100` 控制每页的条数，后续使用输出中的 `--cursor` 和同一目录继续。交互进程缓存同一页 4 秒。`ls --refresh` 强制重读。普通浏览直接查询 OBS，不维护一份要随每次写入更新的全站文件清单。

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

- 默认保留上传源文件，已有目标需要 `--overwrite`。`put --remove-source LOCAL REMOTE` 会在上传完成后核对远端的大小和 SHA-256 元数据，并核对源文件的设备、inode、大小和时间戳，再删除本地源。用于稳定、已停止写入的源文件。
- 大于 16 MiB 的普通文件分段上传，分段通常为 8 MiB，超大对象会增大分段。下载以 8 MiB 为区间。断线后在原客户端、相同本地路径和远端目标重新执行原命令。上传可复用 OBS 已确认的分段。下载会重新验证已有部分，再取剩余区间。彻底放弃某次分段上传可用 `abort-put LOCAL REMOTE`。
- `get` 下载到目标盘的临时文件，完成校验后发布到目标路径。已有 SHA-256 元数据时校验整文件哈希。对外部工具写入的普通对象，结合 ETag、区间、长度和版本身份检查并输出计算出的 SHA-256。下载时需要容纳整份目标文件的本地空间。
- `put -r` 上传普通文件，`get -r` 下载前缀下的文件。重复执行时可跳过已存在且内容可验证一致的目标。逐文件上传的空目录没有对应对象，保留空目录可使用 `archive`。`put -r --remove-source` 按文件核对并删除，出现错误时先前已完成的文件可能已移走。`rm -r` 逐对象删除。`mv -r` 记录初始文件集合和进度，中断后在同一客户端以相同参数重试。
- 普通 `cp` 和 `mv` 默认使用精确目标对象名。目标以 `/` 结尾时在其下使用源的末级名称。对目录使用 `--recursive`。`mv` 分为云端复制、验证、删除源三个步骤。操作中的其他读者可能同时看到两份文件。

## 打包冷数据

```sh
bucketport --host obs-site archive ./dataset archives/run42 --shard-mib 128
bucketport --host obs-site restore archives/run42 ./dataset-restored
bucketport --host obs-site restore archives/run42 ./first-shard --shard 1
```

`archive` 在运行命令的客户端生成 tar 流，并直接分段上传。源目录包含大量小文件时，按分片存入 OBS 可减少对象数。本机无需为整份 tar 预留第二份空间。`--shard-mib` 是目标大小，单个大文件始终放在一个分片内。支持普通文件、空目录和带空格、中文的文件名。Linux 和 macOS 恢复普通权限位，Windows 使用本地文件系统的只读属性与继承的访问控制。符号链接、设备文件等特殊项会报错。目录权限、属主、ACL、硬链接关系和时间戳不属于归档格式。

`manifest.json` 最后发布到指定 OBS 目录，其中包含文件清单、SHA-256、所在分片、分片校验值和代号。分片位于其下的 `.bucketport-archives/<代号>/`。建议每个快照选新目录。使用 `--overwrite` 发布新清单时，上代的分片会保留，占用云端空间。确认整份归档可以删除后，可对归档目录运行 `rm --recursive`。

需要腾出本地配额时，可在**首次归档命令**加入 `--remove-source`。完成分片上传、核对已发布清单与分片身份、再次检查本地文件后，工具才逐个清理源文件。中断后以原路径、原参数重试。`archive-abort LOCAL_DIR REMOTE_DIR` 清理待发布代号中已跟踪的分段和对象。对已经发布的代号只放弃待完成的本地清理。整组源文件恢复一致依赖归档期间源数据稳定。

配额已经用尽时，管理员可在另一块有独立配额的文件系统为每个用户预建一个仅本人可写、可长期保留的目录（Linux 权限 `0700`）。在发起归档的账户中先运行 `export XDG_STATE_HOME=/实际分配的私有目录`，然后用 `archive` 上传，重试时沿用同一个目录。这里存放断点和清理记录，仍需要少量可用字节和 inode。使用 `--remove-source` 时，清理记录按文件数增长。可按已停止写入的项目分批归档，每批使用新的 OBS 目标目录。首次使用可先保留源，在有空间的另一台客户端试恢复一个分片。

恢复时会先检查目标盘的可用字节。Linux 文件系统允许读取用户配额时，还会考虑生效的限制。并发磁盘使用、inode 配额等仍可能使写入失败。已通过哈希检查的目标文件可以在默认模式下跳过。默认下载和恢复使用目标盘的硬链接能力安全发布新文件，Windows 建议使用 NTFS，macOS 建议使用 APFS。不同的同名文件需要 `--overwrite`。每个新文件校验后独立发布，失败后可以在同一目录继续。`--shard N` 恢复从 1 编号的指定分片。

## 用自己的 AK/SK 直连多区域

在自己的机器上绑定已存在的华为云访问密钥 CSV。文件只应对当前用户可读。个人模式直接使用已获授权的区域、桶和前缀，每个别名可以复用同一个凭据引用。

```sh
bucketport config bind mykey --credentials-file ~/.secrets/credentials.csv
bucketport config add east --region cn-east-4 --root obs://example-east/my-prefix/ --credential mykey --home research
bucketport config add southwest --region cn-southwest-2 --root obs://example-southwest/my-prefix/ --credential mykey --home research
bucketport config default east
bucketport --profile east shell
bucketport --profile southwest ls
bucketport config export ./bucketport-profiles.json
```

在另一台机器导入导出的 JSON，再绑定同名凭据引用。导出文件包含桶、前缀、逻辑家目录和引用名，凭据值与本地凭据文件路径只在各自机器上管理。`--home research` 固定虚拟路径为 `/home/research`，即便两台机器的 系统登录名不同，也能复用命令。相同区域、桶和实际前缀指向同一份数据。个人模式的家目录直接映射到选定的前缀。

```sh
bucketport config import ./bucketport-profiles.json
bucketport config bind mykey --credentials-file ~/.private/obs.csv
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

`system` 选本机的公共站点，`user-service` 选本机个人服务，`east` 等个人别名选该配置直连。`--host obs-site` 总是选择远端系统站点。显式选择优先。本地没有显式选择时，依次使用已配置默认值、已安装的系统站点、名为 `personal` 的别名、唯一的个人别名，最后尝试系统站点。指定或默认的入口连接失败会报错。个人服务已在运行时，更换其活动别名用 `restart --user --profile ALIAS`。导入配置可合并同名个人别名，原有默认配置保留。

## 站点和个人空间之间复制

同一站点内的 `cp /public/file my-copy` 由站点授权，在 OBS 内完成。在一个远程站点和一个本机个人别名之间，可以在复制命令中标明个人别名和虚拟路径。

```sh
bucketport --host obs-site cp /public/dataset.tar east:/home/research/dataset.tar
bucketport --host obs-site cp east:/home/research/result.tar result.tar
```

这些跨入口命令要求同区域，且执行 OBS 复制的个人身份对物理源有读权限、对物理目标有写权限。Bucketport 同时检查站点的虚拟路径权限。SSH 登录资格不会给个人 AK/SK 增加云端权限。只有站点身份能访问站点前缀时，可以在笔记本上从一个入口 `get` 到本地，再向另一个入口 `put`。两次文件传输都在该笔记本和 OBS 之间。跨区域同样可以显式取放。两个区域的别名独立管理，自动同步未实现。
