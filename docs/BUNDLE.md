# bundle 操作

在 `bucketport shell` 中，`ls` 给这样的目录加上 `[bundle]`。进入后看到原文件名，可以读取、下载或复制到外部。里面的文件由底层分片共同保存，整个 bundle 按代发布和删除。仅有首版的包可以直接移动。

## 从目录创建

```text
bundle create local:./images obs:images --dry-run
bundle create local:./images obs:images
bundle info obs:images
bundle verify obs:images --checksum-data
```

也可以用 `local:./images.tar`、`local:./images.tar.zst` 或 `obs:images.tar.zst`。创建期间请保持输入不变。支持普通文件、空文件和目录，拒绝链接和特殊文件。按路径自然排序是默认行为，分片目标为 128 MiB，可用 `--shard-mib` 调整。大文件可跨片。可选的 `--layout` 见[文件布局](LAYOUT.md)。默认不创建训练样本。

目录输入直接读取文件，排序使用临时索引。tar 输入在个人 OBS 暂存约一份解包大小，完成后清理。预演会扫描输入，估算索引、暂存和新数据量。普通 `verify` 检查目录索引、逻辑版本、采样页、文件计数和分片身份。`--checksum-data` 另从 OBS 完整回读每个不同分片，核对 SHA-256，产生相应的下载流量。

## 复制与移动

`cp -r obs:images obs:copy` 把完整的当前版本复制到新路径。独立分片可由 OBS 直接复制。同一空间内，引用前代分片的包会经客户端重打整个包，先用 `--dry-run` 看规模。只复制成员或子目录会得到普通文件。跨入口复制有继承分片的包时，先用 `bundle repack` 在原空间创建独立副本。

包内成员只读。`mv` 只接受没有历史版本的完整 bundle。已有多代时请复制、核对读者与内容，再决定是否删除原包。`bundle replace` 需要完整输入。`bundle create` 的 `--remove-source` 仅限本地普通目录，发布成功后逐个核对并删除源文件，分批导入时建议保留源供复核。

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
- **规模取舍。** 新正文随本批增长，合并索引和目录统计随累计文件数增长，旧代索引也保留。100 份等大批次累计要写约 50.5 份最终索引的条目。超大数据集建议按日期、场景或批次创建多个独立 bundle，避免反复重建全量索引。
- **使用范围。** 追加支持本地或 OBS 普通目录。tar 或 tar.zst 请创建独立 bundle。先升级全部读端、挂载和管理客户端至 3.1 或更新版本。没有独立代号的早期包或带采样清单的包请先用 `bundle repack` 发布到新路径，按需要重新生成采样清单。旧 order 绑定原内容版本。当前包依赖的旧代不能回收。要恢复独立存储或复制整包，用 `bundle repack obs:images obs:images-new`。这会读写全量正文。

## 看容量和加速索引

`du --max-depth 1 obs:images` 显示逻辑总量和子目录，读取目录统计页。Linux 的 du 在挂载中会逐项访问元数据，耗时和流量可能大得多。普通 OBS 父目录按真实对象计数，包含索引和未清理的旧代。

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

单个成员没有独立的 OBS 链接。先复制为普通对象即可分享。分享整份内容可用 `tar obs:images obs:images.tar` 和 `link obs:images.tar`。独立存储的 bundle 可用 `cp -r obs:images obs:copy` 复制当前代并保留 bundle 形态。跨桶复制若不能保留分片身份，可在同一空间用 `bundle repack` 重建，或下载后重建。含 bundle 的普通父目录需分开处理。

## 更新、重试与清理

- 建议每次发布选用新路径。已有 bundle 可用 `bundle replace local:./images obs:images` 申请更新。重新计算的内容、布局、索引、样本页及对象身份与当前代完全相同时保留代号，返回 `unchanged: true`。改变内容或布局会完整写新代。对照会读取源并检查 OBS 中的对象，改变后的输入可能读两遍。挂载可短时缓存目录，已经打开的文件仍依赖原代。记录旧代号后再更新。
- 构建中断时，在同一客户机用相同参数重试。重扫输入时可复用已上传的相同分片。若要放弃未发布的构建，用 `bundle abort local:./images obs:images`。自定义分片大小时带上同样的选项。请在中止和发布完成前保留断点。
- 只有本地目录输入支持 `--remove-source`。发布并复核后逐个检查源文件身份与内容，再清理清单中的普通文件。遇到变化停止，之前已清理的文件不会回滚。空目录可以保留。重要数据建议先做独立恢复验证。
- 确认旧读者全部退出后，用 `bundle retire obs:images --generation ID --dry-run` 检查旧代，再去掉预演参数执行。回收保留小型发布记录。当前代受保护。
- `rm -r obs:images` 会删除整个前缀，包括保留的旧代。普通父目录含 bundle 时会拒绝递归删除。先单独核对每个 bundle。先执行 `rm -r obs:images --dry-run` 确认路径。不要同时发布、移动和清理同一前缀。启用对象版本控制的桶还需按桶策略处理历史版本。

`data_version` 标识目录及文件内容，`layout_sha256` 标识布局，`generation` 标识一次发布。换布局可保留同一内容版本。管理版本时请使用发布代号。
