# Bucketport

Bucketport 是华为云 OBS 的终端文件管理器。客户端支持 Linux、Intel Mac 和 Windows，共享站点运行在 Linux。用 `cp` 上传和下载，`mv` 移动，`sync` 单向更新普通目录。文件经 HTTPS 在运行命令的机器与 OBS 之间传输。

日常文件直接上传。大量小文件可合成一个 **bundle**，按原目录浏览、恢复和训练。Linux 只读挂载提供文件路径。见[存储方式选择](docs/PRODUCT.md)和[训练读取](docs/TRAINING.md)。

| 使用方式 | 适合谁 | 打开的空间 |
| --- | --- | --- |
| [共享站点](#共享站点) | 管理员提供 AK/SK，成员用服务器账户或 SSH 登录 | 个人目录、`/public` 和获准使用的组共享目录 |
| [个人多区域](#个人多区域) | 用户有自己的 AK/SK，希望从多台机器管理 OBS | 所选别名对应的区域、桶和个人前缀 |

首次使用可阅读[共享站点速查](docs/QUICKSTART.md)。

## 服务器已经安装时

在服务器的交互终端直接运行 `bucketport`，从自己的 OBS 家目录开始。已有其他默认入口时，用 `bucketport --profile system`。笔记本可以使用平时登录服务器的 SSH 别名，把它保存为这台客户机的默认入口。

```sh
bucketport config default --host obs-site
bucketport status
bucketport
```

```text
ls /public
pwd
cp -r local:./dir obs:dir
ls dir
cat dir/report.txt
cp -r obs:dir local:./dir-copy
help cp
exit
```

写明 `local:` 和 `obs:` 就能看出方向。`cp -r` 复制目录，目标是已有目录时会保留源目录名。只复制里面的内容用 `cp -r local:./dir/. obs:dir/`。同名文件在交互终端询问，脚本默认拒绝覆盖。大量稳定的小文件可用 [bundle](docs/BUNDLE.md) 保存。

**查看修改时间**　用 `ls --time obs` 查看对象最后修改时间，用 `ls --time both` 对照原始文件时间。只查一个文件用 `stat 文件名`。原始时间需要逐个查询普通对象，大目录可先加 `--limit 20`。[时间的来源](docs/USER.md#查看修改时间)

**管理本地和 OBS 文件**　`mkdir`、`rmdir`、`rm` 默认操作 OBS。用 `mkdir local:./downloads` 在运行命令的电脑上建目录。用 `rm -r local:./old --dry-run` 核对删除范围。交互终端递归删除需确认，脚本和 `--json` 不询问。[目录与删除](docs/USER.md#目录与删除)

**迁移 bundle**　`cp -r obs:images obs:copy` 保留布局，`cp -r obs:images local:./images` 恢复文件树。也可用 `bundle export` 和 `bundle import` 分卷搬运。[复制与迁移](docs/BUNDLE.md)

**反复备份同一个目录**　先用 `sync local:./runs/ obs:runs/ --dry-run` 看差异。去掉 `--dry-run` 后补齐缺少的文件，大小或修改时间不同就更新，目标独有的文件默认保留。分批上传时不要加 `--delete`。[单向同步与批次记录](docs/USER.md#单向同步普通目录)

**手上有下载链接，磁盘放不下整个文件**　运行 `bucketport --host obs-site fetch --url-stdin obs:downloads/data.bin`，按提示粘贴 HTTPS 文件直链。下载和上传都走发起端的网络。中断后重跑可续传。详见[直链存入 OBS](docs/USER.md#直链存入-obs)。

只有浏览器的机器也能下载文件。在站点终端输入 `link dir/report.txt`，或在可以 SSH 登录站点的客户机运行 `bucketport --host obs-site link dir/report.txt`。将输出的 HTTPS 地址复制到目标机器的浏览器，在 30 分钟内开始下载。若站点获得的 IAM 临时凭据有效期较短，请以终端显示的到期时间为准。持有链接的人均可直接从 OBS 下载这个文件。

要了解一个 OBS 目录有多大，再把它分享给浏览器用户，可在服务器的 `bucketport shell` 中执行以下命令。把示例路径换成实际目录。打包时服务器从 OBS 读、向 OBS 写，用户家目录即使已满也可执行。

```text
du --max-depth 1 /public/datasets/example
tar -caf exports/example.tar.zst /public/datasets/example
link exports/example.tar.zst
```

`du` 查看当前目录的总大小和对象数，加 `--max-depth 1` 可按大小列出一级子目录。笔记本上的脚本可用 `bucketport --host obs-site du /public/datasets --json` 获取精确字节数。普通目录由站点在每页 OBS 列表上加总，SSH 只返回小计、所选分组和续页标识。[目录容量](docs/USER.md#查看-obs-目录大小)

### 边传输边压缩和解压

在 Bucketport 交互终端里，下面两条命令把目录压缩上传，再下载解到新目录。两次都只传压缩归档，无需先在本地存一份归档。

```text
tar -caf obs:images.tar.zst local:./images
tar -xf obs:images.tar.zst -C local:./restored
```

`-caf` 按后缀选择 `.tar`、`.tar.zst`、`.tar.gz`、`.tar.xz` 或 `.tar.bz2`。`-xf` 按内容识别。打包和解包保留普通文件修改时间。默认保留 `images/`，只打包里面的内容用 `tar -caf obs:images.tar.zst -C local:./images .`。v7 调整了参数顺序，旧脚本需要修改。

处理器和带宽由运行命令的机器提供。`tar -caf local:./images.tar.zst obs:images` 要先从 OBS 读原文件。想省笔记本的下载流量，可在服务器上打包到 OBS，再下载压缩包。重跑原命令可恢复，压缩流可能从头读取。[用法、流量和限制](docs/USER.md#打包与解包)

## 直接上传程序输出

在运行 Docker 的机器上执行下列命令。Bucketport 读取标准输出，确认程序成功退出后才发布。恢复时 Docker 仍需要镜像和临时空间。

```sh
bucketport cp --exec obs:images/env.tar -- docker save env:dev
bucketport cp --exec obs:archives/project.tar -- tar -cf - ./project
bucketport cat obs:images/env.tar | docker load
```

[管道、校验和中断](docs/USER.md#直接上传程序输出) · `bucketport help stream` · `bucketport pending`

中断后，重跑原命令可检查进度。准备放弃时，先用 `bucketport cleanup --dry-run` 看范围，再用 `bucketport cleanup` 确认。已发布文件保留，运行中的任务和未收齐的分卷导入默认跳过。见[中断处理](docs/USER.md#中断后怎么办)。

## Linux 客户端挂载

```sh
bucketport --host obs-site mount obs:/ ~/obs
bucketport --profile east mount obs:. ~/east
bucketport mount
bucketport unmount ~/obs
bucketport unmount ~/east
```

程序需要文件路径时可用只读挂载。**从 v7.2 起，挂载默认使用 OBS 最后修改时间**。需要原始时间时，在创建挂载的命令后加 `--time original`。这会逐个查询普通对象的元数据，大目录的 `ls -l` 和递归扫描可能明显变慢。bundle 文件始终使用索引时间。浏览、同步和备份推荐直接使用 Bucketport 命令。

选用已配置的入口即可。挂载需要 FUSE3 和空目录，使用站点时需要可免交互登录的 SSH 别名。站点验证登录身份，文件正文由客户机直连 OBS 读取。[挂载与权限](docs/USER.md#挂载到自己的目录)

## 大量小文件与训练

- `bucketport help bundle` 查看保存与恢复。默认按自然顺序打包，读取时保留原目录。
- `bucketport help training` 从更换根目录开始。可按需选择[预取](docs/TRAINING.md)、[文件布局](docs/LAYOUT.md)或[按片采样](docs/PYTHON.md)。
- `bucketport help skill` 查看本次安装的 AI Skill 及注册方法。`bucketport help python` 显示随包 Python 路径、可选 wheel、[示例](examples)和 [AI Skill](skills/bucketport/SKILL.md)。默认操作无需 Python。

## 下载与安装

用浏览器下载与**操作系统和处理器**都匹配的包，以及同一版本的 [SHA256SUMS][checksums]。Linux 和 macOS 可用 `uname -m` 查看架构，Windows 在“设置 → 系统 → 系统信息”中查看系统类型。

| 操作系统 | Intel / AMD 64 位 | ARM64 |
| --- | --- | --- |
| Linux（客户端和服务端） | [Linux AMD64][linux-amd64] | [Linux ARM64][linux-arm64] |
| macOS（客户端） | [Intel Mac][darwin-amd64] | 不提供官方支持 |
| Windows（客户端） | [Windows x64][windows-amd64] | [Windows ARM64][windows-arm64] |

[查看 GitHub Release][release]

从 v7.2 起，macOS 仅支持 Intel Mac。Apple 芯片 Mac 不再提供官方构建、测试或兼容性保证。

当前发布包提供 SHA-256 校验。macOS 包尚未做 Apple Developer ID 公证，Windows 包尚未做 Authenticode 签名。

**Linux / macOS**　在下载目录核对安装包的 SHA-256。Linux 使用 `sha256sum 文件名`，macOS 使用 `shasum -a 256 文件名`。确认与清单中该文件名的值相同，再解压和安装。下面以 Linux AMD64 为例，其他平台替换第一行的包名。

```sh
package=bucketport-v7.2.0-linux-amd64
tar -xzf "$package.tar.gz" && cd "$package"
./bucketport install --user
export PATH="$HOME/.local/bin:$PATH"
bucketport --version
```

**Windows PowerShell**　在下载目录执行。以下为 x64 包，ARM 设备将 `amd64` 换为 `arm64`。

```powershell
$package = 'bucketport-v7.2.0-windows-amd64'
(Get-FileHash "$package.zip" -Algorithm SHA256).Hash
# 核对 SHA256SUMS 中的同名记录，再继续
Expand-Archive "$package.zip" -DestinationPath .
Set-Location $package
.\bucketport.exe install --user
$env:Path = "$HOME\.local\bin;$env:Path"
bucketport --version
```

安装器同时放置离线手册、Python 目录、wheel、示例和 Skill。Unix 还可使用 `man bucketport`。升级时从新包再次执行相同的安装命令。安装中断后，使用同一个包、同一安装范围重试即可。共享站点在原位安装后重启系统服务。

个人安装将程序放在用户主目录的 `.local/bin`。请把该目录加入用户的 PATH，使新终端也能找到程序。共享站点的管理员在 Linux 上使用下节的 `install --system`。Windows 和 macOS 可通过 OpenSSH 连接站点，也可直接用个人配置连接 OBS。

**Tab 补全**　在启用 bash-completion 的 Bash 中，安装后可补全命令、选项和个人别名。Linux 系统安装同时提供 Zsh 函数。macOS 的个人安装会为 Zsh 配置补全，Windows 会为已安装的 PowerShell 配置补全。重新打开终端即可使用。也可在 Bash 临时执行 `eval "$(bucketport completion bash)"`，在 Zsh 执行 `source <(bucketport completion zsh)`，在 PowerShell 执行 `bucketport completion powershell | Out-String | Invoke-Expression`。进入 `bucketport shell` 后，Tab 会按参数位置补全本机路径或当前身份可见的 OBS 路径。例如输入 `cp local:./` 补全本地文件，输入 `cp obs:` 补全 OBS 路径。用 `help shell` 查看移动、删除和历史搜索快捷键。按 Ctrl+C 取消当前输入或中断任务，输入 `exit`、`quit` 或在空行按 Ctrl+D 返回原终端。

## 共享站点

### 管理员在服务器上初始化

准备一个已经获授权的 OBS 桶和专用于站点的前缀，以及华为云导出的 AK/SK CSV 文件。CSV 应只有当前凭据所有者可读，表头含 `Access Key Id` 和 `Secret Access Key`。服务器需要 systemd 247 或更高版本，能够访问 IAM 和区域 OBS。该云身份需要有目标前缀的对象管理权限，并能申请 IAM 临时凭据。

从服务器的解压目录运行。将示例中的区域、OBS 根路径和 CSV 路径换成实际值。

```sh
sudo ./bucketport install --system
sudo /usr/local/bin/bucketport site configure \
  --region cn-east-4 \
  --root obs://example-team/bucketport/ \
  --credentials-file /root/.secrets/obs.csv \
  --admins root
sudo /usr/local/bin/bucketport site limits set --per-command 4 --per-user 8 --total 32
sudo /usr/local/bin/bucketport service enable --system
bucketport service status --system --json
bucketport --profile system ls /public
```

`enable` 会立即启动服务并设为开机启动。`ActiveState` 为 `active` 表示服务已就绪，新站点的 `/public` 可以为空。默认向服务器上的 Linux 账户开放，首次连接会自动绑定 UID 和个人目录。`--admins` 填有权发布公共文件的登录名，例如 `root,storageadmin`。轮换凭据时重新执行完整的 `site configure` 命令。可选的组共享在[站点配置](docs/ADMIN.md#按-linux-组共享目录)中设置。确认空闲后执行 `sudo bucketport service restart --system`。

选择本机 `--profile system` 时，站点按上例分配数据名额，每条命令最多 4 路，同一 UID 最多 8 路，本站合计 32 路。`--host` 使用 SSH 办理浏览、签名和分段控制，客户机通过 HTTPS 与 OBS 直传。站点限制其在途控制请求，客户机用自己的 `config jobs` 或 `--jobs` 决定直传并发。个人 profile 在同一台服务器上也使用个人并发设置。

### 成员在服务器或笔记本上使用

在服务器上直接运行 `bucketport`。在已完成个人安装的笔记本上，用平时可以登录服务器的 SSH 别名替换 `obs-site`。成员只需 SSH 登录权和到 OBS 的 HTTPS 网络连接，管理员的 AK/SK 留在服务器上。

```sh
ssh obs-site id -un
bucketport --host obs-site
```

如果 SSH 登录名为 `alice`，`pwd` 会显示 `/home/alice`。从安装包的解压目录启动终端，可以用随包的 README 完成一次上传和下载。

```text
pwd
ls /home
ls /public
cp local:./README.md obs:notes/readme.md
cp obs:notes/readme.md local:./readme-from-obs.md
exit
```

`ls /home` 列出本站已绑定且仍有资格访问的成员目录名。普通成员只能进入和读写自己的家目录。站点 root 可用命令管理已绑定的成员目录。所有成员都可下载 `/public` 中的文件，管理员可向其中上传。管理员还可[按 Linux 组共享目录](docs/ADMIN.md#按-linux-组共享目录)。用 `ls /` 查看入口，`status` 查看共享权限。从笔记本运行命令时，`local:` 指笔记本。脚本可执行 `bucketport --host obs-site ls /public --json`。

## 个人多区域

### 在第一台机器配置区域别名

在任意受支持的客户端绑定自己的 AK/SK CSV。共享服务器上可以直接使用系统已安装的程序，配置保存在当前用户的账户中。每个 profile 对应一个区域、桶和前缀，多个 profile 可以复用同一个个人凭据引用。将下面的桶和前缀替换为自己有权访问的位置。

```sh
bucketport credential bind mykey --file ~/.secrets/obs.csv
bucketport profile add east --region cn-east-4 \
  --root obs://example-east/work/ --credential mykey --home work
bucketport profile add southwest --region cn-southwest-2 \
  --root obs://example-southwest/archive/ --credential mykey --home work

bucketport config jobs 4
bucketport --profile east
```

退出终端后，运行 `bucketport --profile southwest ls` 即可浏览另一区域。运行 `bucketport config default --profile east` 可将个人华东空间设为本机默认值，`bucketport config default --profile system` 可将默认值设为本机共享站点。无参数的 `config default` 查看保存的选择，`status` 显示实际连接的入口、身份、路径和并发。单次显式选择优先。没有保存默认值时使用已安装的本机系统站点，否则提示选择入口。

同一文件名 `notes/readme.md` 在以上示例中对应以下位置。各入口独立选择存储位置，跨区域数据需要显式复制或迁移。

| 入口 | 终端中的路径 | 实际 OBS 对象 |
| --- | --- | --- |
| 共享站点，SSH 用户 `alice` | `/home/alice/notes/readme.md` | `obs://example-team/bucketport/users/<绑定标识>/notes/readme.md` |
| 个人别名 `east` | `/home/work/notes/readme.md` | `obs://example-east/work/notes/readme.md` |
| 个人别名 `southwest` | `/home/work/notes/readme.md` | `obs://example-southwest/archive/notes/readme.md` |

### 在其他机器复用同一布局

在第一台机器导出配置，将 JSON 文件复制到其他客户端。导出文件只保存别名、区域、桶、前缀、逻辑家目录和凭据引用等配置，密钥值与凭据文件路径留在各自机器上。

```sh
bucketport profile export ./bucketport-profiles.json
```

在第二台机器完成个人安装后，导入配置并绑定当地的凭据文件。`--home work` 使两台机器都能用 `/home/work` 访问同一别名下的对象，即使本机登录名不同。各客户端独立直连 OBS，无需互相 SSH。

```sh
bucketport profile import ./bucketport-profiles.json
bucketport credential bind mykey --file ~/.private/obs.csv
bucketport --profile east ls /home/work
bucketport --profile southwest ls /home/work
```

个人模式可以直接运行。需要个人后台服务时，在有用户 systemd 的机器上执行 `bucketport service enable --user --profile east`，之后用 `bucketport --profile user-service shell` 连接。

## 卸载与彻底清除

以下命令在原安装包的解压目录执行，选择对应的安装范围。卸载会移除程序和托管的补全配置，在 Linux 还会停用并移除已安装的服务。用户配置保留以便重装。Windows 请从解压目录运行 `.\bucketport.exe uninstall --user` 或 `.\bucketport.exe purge --user`。彻底清除还会移除该范围的本机配置、检查点，以及系统站点的账户绑定。OBS 对象和外部凭据 CSV 继续由其所有者管理。

| 安装范围 | 卸载并保留配置 | 彻底清除本机记录 |
| --- | --- | --- |
| 当前用户 | `./bucketport uninstall --user` | `./bucketport purge --user` |
| 系统站点 | `sudo ./bucketport uninstall --system` | `sudo ./bucketport purge --system` |

两种操作均可加 `--dry-run` 预览。需要在重建后找回原用户目录时，清除站点前运行 `sudo bucketport members export /root/bucketport-members.json`。在新站点配置好相同 OBS 根和 Linux 账户后，先运行 `sudo bucketport members import /root/bucketport-members.json`，再启用服务。

## 更多文档

- 日常命令和断点续传见[用户指南](docs/USER.md)。大量小文件的创建、恢复与回收见[bundle 操作](docs/BUNDLE.md)。
- 站点权限、凭据和备份见[管理员指南](docs/ADMIN.md)。
- 非交互命令及 JSON 输出见[接口文档](docs/INTERFACE.md)。平台覆盖和实测数据见[验收记录](docs/ACCEPTANCE.md)。
- 接续开发、准备发行包或排查升级中断时，见[维护指南](docs/MAINTENANCE.md)。

使用 Go 1.26 或更新版本构建源码，可运行 `go test -race -count=1 ./...`、`go vet ./...` 和 `./scripts/release.sh`。离线包与校验清单生成在 `dist/` 下的版本目录。

[release]: https://github.com/ZichaoLong/bucketport/releases/tag/v7.2.0
[linux-amd64]: https://github.com/ZichaoLong/bucketport/releases/download/v7.2.0/bucketport-v7.2.0-linux-amd64.tar.gz
[linux-arm64]: https://github.com/ZichaoLong/bucketport/releases/download/v7.2.0/bucketport-v7.2.0-linux-arm64.tar.gz
[darwin-amd64]: https://github.com/ZichaoLong/bucketport/releases/download/v7.2.0/bucketport-v7.2.0-darwin-amd64.tar.gz
[windows-amd64]: https://github.com/ZichaoLong/bucketport/releases/download/v7.2.0/bucketport-v7.2.0-windows-amd64.zip
[windows-arm64]: https://github.com/ZichaoLong/bucketport/releases/download/v7.2.0/bucketport-v7.2.0-windows-arm64.zip
[checksums]: https://github.com/ZichaoLong/bucketport/releases/download/v7.2.0/SHA256SUMS
