# Bucketport

Bucketport 是华为云 OBS 的 Linux 终端文件管理器。可以像用 FTP 一样执行 `cd`、`ls`、`put`、`get`、`cp`、`mv` 和 `rm`，也可以从脚本调用同一套命令。文件通过 HTTPS 在运行命令的机器和 OBS 之间传输。

| 使用方式 | 适合谁 | 打开的空间 |
| --- | --- | --- |
| [共享站点](#共享站点) | 管理员提供 AK/SK，成员用服务器账户或 SSH 登录 | 站点分配的个人目录和全站共享的 `/public` |
| [个人多区域](#个人多区域) | 用户有自己的 AK/SK，希望从多台机器管理 OBS | 所选别名对应的区域、桶和个人前缀 |

## 下载与安装

在每台要运行 Bucketport 的 Linux 机器上用 `uname -m` 查看架构。用浏览器下载匹配的安装包和 `SHA256SUMS`，放入同一目录。服务端与客户端共用一个二进制，离线包内含使用指南。

| `uname -m` | 浏览器下载 |
| --- | --- |
| `x86_64` | [Linux AMD64 安装包][amd64] |
| `aarch64` 或 `arm64` | [Linux ARM64 安装包][arm64] |

[下载 SHA256SUMS][checksums] · [查看 GitHub Release][release]

在下载目录执行以下命令。ARM64 用户将第一行的 `amd64` 改为 `arm64`。

```sh
package=bucketport-v0.1.1-linux-amd64
sha256sum --ignore-missing -c SHA256SUMS &&
  tar -xzf "$package.tar.gz" &&
  cd "$package"
./bucketport --version
```

在笔记本或普通 Linux 账户中，从解压目录执行个人安装。把 `~/.local/bin` 加入 shell 的 `PATH` 后即可直接调用 `bucketport`。

```sh
./bucketport install --user
export PATH="$HOME/.local/bin:$PATH"
```

共享站点的管理员在服务器上使用下节的 `install --system`。

## 共享站点

### 管理员在服务器上初始化

准备一个已经获授权的 OBS 桶和专用于站点的前缀，以及华为云导出的 AK/SK CSV 文件。CSV 应只有当前凭据所有者可读，表头含 `Access Key Id` 和 `Secret Access Key`。服务器需要 systemd 247 或更高版本，能够访问 IAM 和区域 OBS。该云身份需要有目标前缀的对象管理权限，并能申请 IAM 临时凭据。

从服务器的解压目录运行。将示例中的区域、OBS 根路径和 CSV 路径换成实际值。

```sh
sudo ./bucketport install --system
sudo /usr/local/bin/bucketport config site \
  --region cn-east-4 \
  --root obs://example-team/bucketport/ \
  --credentials-file /root/.secrets/obs.csv \
  --admins root
sudo /usr/local/bin/bucketport service enable --system
bucketport service status --system --json
bucketport --profile system ls /public
```

`enable` 会立即启动服务并设为开机启动。`ActiveState` 为 `active` 表示服务已就绪，新站点的 `/public` 可以为空。默认向服务器上的 Linux 账户开放，首次连接会自动绑定 UID 和个人目录。`--admins` 填有权发布公共文件的登录名，例如 `root,storageadmin`。管理员轮换凭据或修改站点配置后，重新执行完整的 `config site` 命令，再运行 `sudo bucketport service restart --system`。

### 成员在服务器或笔记本上使用

在服务器上直接运行 `bucketport --profile system shell`。在已完成个人安装的笔记本上，用平时可以登录服务器的 SSH 别名替换 `obs-site`。成员只需 SSH 登录权和到 OBS 的 HTTPS 网络连接，管理员的 AK/SK 留在服务器上。

```sh
ssh obs-site id -un
bucketport --host obs-site shell
```

如果 SSH 登录名为 `alice`，`pwd` 会显示 `/home/alice`。从安装包的解压目录启动终端，可以用随包的 README 完成一次上传和下载。

```text
pwd
ls /home
ls /public
put ./README.md notes/readme.md
get notes/readme.md ./readme-from-obs.md
exit
```

`ls /home` 只列出自己的目录。所有成员都可下载 `/public` 中的文件，管理员可向其中上传。笔记本上的 `put` 读取笔记本文件，`get` 也写回笔记本。一次交互会话复用同一条 SSH 连接进行授权和浏览，文件正文由笔记本直连 OBS 传输。脚本可执行 `bucketport --host obs-site ls /public --json`。

## 个人多区域

### 在第一台机器配置区域别名

完成 `install --user` 后，绑定自己的 AK/SK CSV。每个别名对应一个区域、桶和前缀，多个别名可以复用同一个凭据引用。将下面的桶和前缀替换为自己有权访问的位置。

```sh
bucketport config bind mykey --credentials-file ~/.secrets/obs.csv
bucketport config add east --region cn-east-4 \
  --root obs://example-east/work/ --credential mykey --home work
bucketport config add southwest --region cn-southwest-2 \
  --root obs://example-southwest/archive/ --credential mykey --home work

bucketport --profile east shell
```

退出终端后，运行 `bucketport --profile southwest ls` 即可浏览另一区域。希望平时默认使用华东时，可执行 `bucketport config default east`。在同时提供共享站点的机器上，用 `--profile system` 选择本机站点，用 `--profile east` 选择个人华东空间。

同一文件名 `notes/readme.md` 在以上示例中对应以下位置。各入口独立选择存储位置，跨区域数据需要显式复制或迁移。

| 入口 | 终端中的路径 | 实际 OBS 对象 |
| --- | --- | --- |
| 共享站点，SSH 用户 `alice` | `/home/alice/notes/readme.md` | `obs://example-team/bucketport/users/<绑定标识>/notes/readme.md` |
| 个人别名 `east` | `/home/work/notes/readme.md` | `obs://example-east/work/notes/readme.md` |
| 个人别名 `southwest` | `/home/work/notes/readme.md` | `obs://example-southwest/archive/notes/readme.md` |

### 在其他机器复用同一布局

在第一台机器导出配置，将 JSON 文件复制到其他客户端。导出文件只保存别名、区域、桶、前缀、逻辑家目录和凭据引用等配置，密钥值与凭据文件路径留在各自机器上。

```sh
bucketport config export ./bucketport-profiles.json
```

在第二台机器完成个人安装后，导入配置并绑定当地的凭据文件。`--home work` 使两台机器都能用 `/home/work` 访问同一别名下的对象，即使 Linux 登录名不同。各客户端独立直连 OBS，无需互相 SSH。

```sh
bucketport config import ./bucketport-profiles.json
bucketport config bind mykey --credentials-file ~/.private/obs.csv
bucketport --profile east ls /home/work
bucketport --profile southwest ls /home/work
```

个人模式可以直接运行。需要个人后台服务时，在有用户 systemd 的机器上执行 `bucketport service enable --user --profile east`，之后用 `bucketport --profile user-service shell` 连接。

## 卸载与彻底清除

以下命令在原安装包的解压目录执行，选择对应的安装范围。卸载会停用服务、移除程序与 unit，并保留配置以便重装。彻底清除还会移除该范围的本机配置、检查点，以及系统站点的账户绑定。OBS 对象和外部凭据 CSV 继续由其所有者管理。

| 安装范围 | 卸载并保留配置 | 彻底清除本机记录 |
| --- | --- | --- |
| 当前用户 | `./bucketport uninstall --user` | `./bucketport purge --user` |
| 系统站点 | `sudo ./bucketport uninstall --system` | `sudo ./bucketport purge --system` |

两种操作均可加 `--dry-run` 预览。需要在重建后找回原用户目录时，清除站点前运行 `sudo bucketport members export /root/bucketport-members.json`。在新站点配置好相同 OBS 根和 Linux 账户后，先运行 `sudo bucketport members import /root/bucketport-members.json`，再启用服务。

## 更多文档

- 断点续传、归档和目录恢复见[用户指南](docs/USER.md)。
- 站点权限、凭据和备份见[管理员指南](docs/ADMIN.md)。
- 非交互命令及 JSON 输出见[接口文档](docs/INTERFACE.md)。平台覆盖和实测数据见[验收记录](docs/ACCEPTANCE.md)。

使用 Go 1.26 或更新版本构建源码，可运行 `go test -race -count=1 ./...`、`go vet ./...` 和 `./scripts/release.sh`。离线包与校验清单生成在 `dist/` 下的版本目录。

[release]: https://github.com/ZichaoLong/bucketport/releases/tag/v0.1.1
[amd64]: https://github.com/ZichaoLong/bucketport/releases/download/v0.1.1/bucketport-v0.1.1-linux-amd64.tar.gz
[arm64]: https://github.com/ZichaoLong/bucketport/releases/download/v0.1.1/bucketport-v0.1.1-linux-arm64.tar.gz
[checksums]: https://github.com/ZichaoLong/bucketport/releases/download/v0.1.1/SHA256SUMS
