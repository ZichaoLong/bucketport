# bundle 操作

在 `bucketport shell` 中，`ls` 给这样的目录加上 `[bundle]`。进入后看到原文件名，可以读取、下载或复制到外部。里面的文件由底层分片共同保存，包内按路径只读。整包可复制、移动、同步和删除。

## 从目录创建

```text
bundle create local:./images obs:images --dry-run
bundle create local:./images obs:images
bundle info obs:images
bundle verify obs:images --checksum-data
```

也可以用 `local:./images.tar`、`local:./images.tar.zst` 或 `obs:images.tar.zst`。创建期间请保持输入不变。支持普通文件、空文件和目录，拒绝链接和特殊文件。按路径自然排序是默认行为，分片目标为 128 MiB，可用 `--shard-mib` 调整。大文件可跨片。可选的 `--layout` 见[文件布局](LAYOUT.md)。默认不创建训练样本。

创建 bundle 的归档输入限于 tar 和 tar.zst。导出文件树的 [tar 命令](USER.md#打包与解包) 还支持 gzip、xz、bzip2，默认保留顶层目录。

目录输入直接读取文件，排序使用临时索引。tar 输入在个人 OBS 暂存约一份解包大小，完成后清理。预演会扫描输入，估算索引、暂存和新数据量。普通 `verify` 检查目录索引、逻辑版本、采样页、文件计数和分片身份。`--checksum-data` 另从 OBS 完整回读每个不同分片，核对 SHA-256，产生相应的下载流量。

## 复制、移动和同步

| 想得到什么 | 命令 |
| --- | --- |
| 保留分片布局的独立副本 | `cp -r obs:images obs:copy` |
| 让副本跟随源包更新 | `sync obs:images/ obs:copy --dry-run` |
| 在同一站点换目录或改名 | `mv obs:images obs:project/photos` |
| 在 OBS 展开为普通文件 | `cp -r obs:images obs:files --expand` |
| 恢复全部或部分文件到本地 | `cp -r obs:images/scene local:./scene` |
| 给其他工具使用的标准 tar | `tar -caf local:./images.tar obs:images` |

示例中的新名称应当不存在。已有普通目录按命令的目录规则处理。普通父目录可混放文件和 bundle。整包在 OBS 之间默认保留格式，取子目录或成员、写到本地或装入 tar 时按原路径展开。普通目录不能覆盖 bundle，也不能向包内写入。要把本地文件树重新制成包，用 `bundle create`。

**同步。** 两端为整包时同步当前内容和布局，目标独有项会使操作停止。确认以源为准后才能加 `--delete`。目标中的相同对象会复用，源未变时可快速跳过。变化后仍需查索引和对象身份。按文件筛选或同步到普通 OBS 目录时加 `--expand`。批次记录只适用于普通文件。v5 记录源文件修改时间，恢复精度受输入和目标文件系统限制。怀疑相同时间和大小掩盖改写时用 `sync --checksum`。

**移动。** 同一受管站点、同一身份单独移动整个包只改入口和站点登记。可以跨个人、公共和组目录，必须有两端的写权限。移动后由新位置的权限决定谁能访问。自管空间、跨站以及混合父目录中的包按复制、核验、清理处理，可能有临时双份开销。目录操作分步完成，请保持两端稳定。

**跨入口。** 用 `cp -r east:/home/me/images west:/home/me/images --dry-run` 预演。名称对应个人 profile 或 SSH Host。需要客户机中转时，确认流量和费用后加 `--allow-relay`。分段经过本设备，无需本地展开。原样复制和迁移仅传当前包引用的对象。旧格式请先用 `bundle repack obs:old obs:new` 或直接展开读取。

## 用一块或多块硬盘迁移

能同时访问两端时优先用上面的复制。分开访问时可携带 `.bpvol` 文件，目标可为另一站点或个人桶。迁移卷只供导入，挂载和训练读取发布后的 OBS 路径。

```text
bundle export obs:images local:./disk --dry-run
bundle export obs:images local:./disk --volumes 1-3
bundle import local:./disk obs:images
pending show obs:images
bundle verify obs:images --checksum-data
```

预演列出总卷数、字节数、可用空间和建议卷号。每卷至多 8 GiB，使用能保存大文件的文件系统。小包省略 `--volumes` 即可。大包可选 `1-50,60,101-`，不同磁盘可并行导出互不重叠的卷号。保持源包不变，使用独立目录并核对计划摘要。

在目标端用同一身份、同一新路径依次导入每块盘，顺序不限。默认读取盘上全部迁移卷，也能用 `--volumes` 选择。导入结果列出缺卷，最后一卷通过校验后自动发布。中断可重试原命令，换电脑可继续导入。损坏的卷请重新导出。确认放弃时，`pending discard obs:images` 清理未发布的导入。核验成功前保留源包。

## 已有 OBS 目录

```text
bundle create obs:datasets/images obs:training/images --dry-run
bundle create obs:datasets/images obs:training/images
```

输入可来自只读公共目录，输出需要写权限，两者不能互相包含。源根目录的**内容**进入 bundle。已有 bundle 请用 `bundle repack`。包含嵌套 bundle、内部保留名称或同名文件和目录的输入需先拆开。

普通 OBS 目录只在执行端暂存索引。文件经执行端下载、合并后上传，不必在本地展开，也不额外写一份 OBS 暂存正文。尽量在靠近桶的机器运行。预演会列目录。执行时按列表中的 ETag 和大小检查读取结果，发布前再比对清单。多次列举没有全局快照保证，请保持源目录稳定。

## 本地只能容纳一批

先选保存方式。希望单独增删每个文件时，反复执行 `sync local:./batch/ obs:images/`。目标独有的名字会保留。同名普通文件默认按大小和修改时间更新。需要按原路径读取大量稳定小文件时，可分批加入同一个 bundle。

```text
bundle create local:./batch01 obs:images
bundle verify obs:images
bundle append local:./batch02 obs:images --dry-run
bundle append local:./batch02 obs:images
bundle verify obs:images
```

- **每批保留相对路径。** `batch01/a/1.jpg` 和 `batch02/a/2.jpg` 合并成 `a/1.jpg` 和 `a/2.jpg`。同名同内容跳过，内容或类型冲突会停止发布。目录可合并。想保留批次名，需将它放在输入根目录里面。
- **先核对，再释放空间。** 对照预演、成功回执和 `bundle info` 的计数。`verify` 会核验累计索引和分片身份。抽取新旧文件比对 SHA-256，重要数据保留独立副本。全量回读加 `--checksum-data`。只有确认完整并且不再需要本地副本时才自行清理本批。追加和 `--remove-source` 互斥。
- **追加保留旧分片。** 新批次从新分片开始，`--layout` 只用于本批，同一组文件尽量放在同一批。单个文件不能分批追加。重复提交相同批次会重读重名输入来核对摘要，文件与目录都没有变化时不会新建发布代。`bundle replace` 用本次完整输入替换目录，未包含的旧文件将不再可见。
- **批次安排。** 按日期、场景等新目录成批追加，可复用旧索引的大部分页面。分散到很多旧目录的小批次可能反复改写索引。数据较小且有完整输入时，直接 `bundle replace` 更简单。
- **使用范围。** 追加支持本地或 OBS 普通目录。旧格式和带采样清单的包请先重打为不含采样页的新包。内容变化后需要重新生成与新内容匹配的采样清单。

## 看容量和加速索引

`du --max-depth 1 obs:images` 显示逻辑总量和子目录，读取目录统计页。Linux 的 du 在挂载中会逐项访问元数据，耗时和流量可能大得多。混合父目录按可见文件汇总，账单还包括索引、暂存和保留的旧内容。

新包自动生成目录统计。旧包的子目录在没有汇总时会遍历文件索引。拥有写权限时可用 `bundle reindex obs:images --dry-run` 检查，再去掉预演参数补齐元数据。该操作还为反复使用 `bundle index` 的任务生成压缩映射，不重写文件正文。对大型包需要一次全量元数据读取。目录统计、映射与数据绑定关系见[格式约定](FORMAT.md)。

## 浏览、恢复和分享

```text
ls
cd images
ls
view shards
view files
cd ..
cp obs:images/scene/01.jpg local:./01.jpg
cp -r obs:images/scene local:./scene --dry-run
cp -r obs:images/scene local:./scene
cp obs:images/scene/01.jpg obs:preview.jpg
link obs:preview.jpg
```

`view` 切回当前 bundle 根目录。分片视图列出实际数据对象及大小，分片内的字节需配合索引读取。单次查看可用 `ls obs:images --shards`。发布代号、逻辑文件数、分片数和布局摘要见 `bundle info`。

`cp -r` 可以指定整个 bundle 或任意子目录。已有目标目录下保留源名，源末尾加 `/.` 可只复制内容。按需下载只读取相关范围，整份恢复按分片安排读取。预演统计字节、磁盘块、可用空间和可查询的 inode、配额。已有同长度文件可能需要额外替换空间，实际恢复还会核对内容。请预留余量。中断后重复命令，已验证相同的文件可复用。普通文件会恢复所记录的普通权限位，属主、ACL、扩展属性等系统信息不在备份范围内。

单个成员没有独立的 OBS 链接。先复制为普通对象即可分享。分享整份内容可用 `tar -caf obs:images.tar obs:images` 和 `link obs:images.tar`。

## 更新、重试与清理

- 建议每次发布选用新路径。已有 bundle 可用 `bundle replace local:./images obs:images` 申请更新。重新计算的内容、布局、索引、样本页及对象身份与当前代完全相同时保留代号，返回 `unchanged: true`。更改后发布新索引，同一包内可复用相同内容对象。对照会读取源并检查 OBS 中的对象，改变后的输入可能读两遍。挂载可短时缓存目录，已经打开的文件仍依赖原代。更新或移动前请安排读者退出。
- v6 沿用 v5 的 OBS 格式。临时工作索引用压缩块分批排序、归并，空间取决于文件数量、路径和布局，不能只按数据总字节估算。可先用 `--dry-run --json` 查看 `index_scratch_estimate_bytes`，归并阶段需留余量。Linux 打开工作文件后尽早取消目录项，进程退出时释放。Windows 下次启动会尝试回收同一临时根内带专用标识且无人持锁的工作文件。
- 放弃构建可用 `cleanup` 或 `pending discard ID`。站点服务核对已发布内容后回收未引用的分片。个人 profile 缺少跨客户端协调，追加、替换时会保留可能共用的内容，必要时用 `repack` 制作紧凑副本。停止并发写入后再清理。
- 构建中断时，在同一客户机用相同参数重试。重扫输入时可复用已上传的相同分片。若要放弃未发布的构建，用 `bundle abort local:./images obs:images`。自定义分片大小时带上同样的选项。请在中止和发布完成前保留断点。
- 只有本地目录输入支持 `--remove-source`。发布并复核后逐个检查源文件身份与内容，再清理清单中的普通文件。遇到变化停止，之前已清理的文件不会回滚。空目录可以保留。重要数据建议先做独立恢复验证。
- 发布代用于内部复用。v5 不支持按代浏览或回收。频繁替换可能积累未引用对象。如需压缩存储，复制当前包到新路径，或用 `bundle repack` 重建布局。核对新副本，确认旧读者退出后再删除原包。
- `rm -r obs:images --dry-run` 预览整包删除。删除含 v5 bundle 的父目录也会删除里面的包。请勿同时发布、移动或清理同一前缀。桶版本控制仍按其自身策略保留历史对象。

`data_version` 标识目录及文件内容，`layout_sha256` 标识布局，`instance` 区分独立副本，`generation` 标识一次发布。
