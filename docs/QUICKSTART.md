# Bucketport

## 第一次使用

在已开通服务的服务器终端运行 `bucketport`，从自己的 OBS 目录开始。在交互终端里试试下面的命令。

```text
pwd
ls /
ls /public
help cp
```

`local:` 指运行 Bucketport 的机器，`obs:` 指当前 OBS 空间。`pwd` 同时显示两边的位置。用 `status` 查看共享权限，`exit` 退出。

## 上传和下载

```text
cp local:./model.pt obs:model.pt
cp obs:model.pt local:./copy.pt
cp -r local:./project obs:project
cp -r obs:project local:./restored
```

用 `stat model.pt` 对照原始修改时间和 OBS 最后修改时间。浏览目录用 `ls --time obs`。需要两种时间时用 `ls --time both --limit 20`，会逐个查询普通文件。

先写来源，再写目标。上传下载目录需加 `-r` 参数。目标目录已存在时会保留源目录名。

### 边传输边压缩和解压

```text
tar -caf obs:project.tar.zst local:./project
tar -xf obs:project.tar.zst -C local:./unpacked
```

第一条命令压缩上传，第二条下载并解到新目录 `unpacked/project/`。两次都传压缩后的数据，本地无需另存压缩包。打包和解包保留普通文件的修改时间。只打包里面的内容用 `tar -caf obs:contents.tar.gz -C local:./project .`。

`-caf` 支持 `.tar`、`.tar.zst`、`.tar.gz`、`.tar.xz` 和 `.tar.bz2`。`-xf` 自动识别。目标要用新路径。解包中断可能留下部分文件，保持两端不变后重跑原命令。解包预演也会读完整个归档。详见 `help tar`。

### 目录同步与文件管理

只复制里面的内容，可用 `cp -r local:./project/. obs:project/`。

用 `cd` 切换目录，`cat` 阅读文本，`mv` 移动文件。反复备份同一个目录时先用 `sync local:./project/ obs:project/ --dry-run` 预览差异。删除前用 `help rm` 确认范围。

## 在个人电脑上使用

从 [GitHub 官方仓库](https://github.com/ZichaoLong/bucketport) 查看安装说明，或[下载与本手册配套的客户端](https://github.com/ZichaoLong/bucketport/releases/tag/v7.2.0)。根据操作系统和处理器选择 Linux、Intel Mac 或 Windows 安装包。

安装后，在电脑终端把 `my-server` 换成平时登录服务器的 SSH 别名。

```sh
bucketport --host my-server
```

SSH 用于身份验证和请求授权，无需个人 AK/SK。上传下载由电脑通过 HTTPS 直连 OBS，使用电脑的网络带宽。此时 `local:` 指电脑上的文件。

### 设置默认入口或使用个人 AK/SK

若经常使用同一站点，可退出交互终端后保存默认入口。以后直接运行 `bucketport` 即可。

```sh
bucketport config default --host my-server
```

有自己的 AK/SK 时，也可以在任意客户端配置独立的个人 OBS 空间。配置仅保存在当前用户的客户端，不会向共享站点登记或展示。访问范围由你的云端授权决定。详见 `bucketport help profile add`。

## 直接读取文件

站点提供只读挂载时，程序可以直接通过文件路径读取。个人目录只对本人开放，`/public` 提供公共数据。组共享目录由站点配置，有写权限的成员可以覆盖或删除其他成员的文件。浏览、同步和备份推荐直接使用 Bucketport 命令。

从 v7.2 起，普通文件默认显示 OBS 最后修改时间。系统 `cp -p` 和 `rsync -a` 保留挂载显示的时间。程序需要原始时间时，在创建个人挂载的命令后加 `--time original`。逐个查询普通对象的元数据会让大目录扫描变慢。bundle 文件沿用索引时间。

### 在 Linux 客户端自行挂载

需要 FUSE3、空目录和可免交互登录的 SSH 别名。详见 `bucketport help mount`。

## 管理大文件

普通文件传输中断后，保持源和目标不变，重新执行原命令。

在系统终端直接上传程序的输出，省去在本地另存完整归档的空间。例如将镜像存入个人 OBS 目录。

```sh
bucketport cp --verify --exec obs:project-v1.tar -- podman save --format docker-archive localhost/project:v1
```

将示例标签换成自己的镜像。`--verify` 会完整回读一次。生成程序仍可能使用临时空间，输出流中断后需重新生成。详见 `bucketport help stream`。

### 查看中断任务和分享文件

用 `pending` 查看进度。用 `cleanup` 放弃中断的传输，核对清单后再确认。已发布文件会保留。用 `link` 创建临时下载链接，持有链接的人均可下载。

## 大量小文件与训练数据

在交互终端中将大量小文件存为一个 `bundle`，可以继续按原目录浏览和读取。

```text
bundle create local:./images obs:images
ls obs:images
```

先通过挂载路径直接读，再按需要选择预取、调整布局或按分片采样。用 `bucketport help bundle` 查看存储方式，`bucketport help training` 了解训练读取优化。
