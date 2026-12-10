# Bucketport

Bucketport 是面向 Linux 用户的华为云 OBS 文件管理工具。它让公共服务器上的用户把冷文件移出本地配额，也能让一台可 SSH 登录该服务器的笔记本访问同一份文件。`get` 和 `put` 读写运行命令的那台机器的磁盘，文件内容通过 HTTPS 在那台机器和 OBS 之间传输。

| 你手上有什么 | 入口 | 目录和身份 |
| --- | --- | --- |
| 公共服务器上的普通账户 | 在服务器运行 `bucketport shell` | Linux UID 对应的 `/home/<登录名>`，另有共享的 `/public` |
| 可 SSH 登录服务器的笔记本 | 在笔记本运行 `bucketport --host ascend shell` | 与登录服务器时相同，复用 OpenSSH 配置 |
| 自己的 AK/SK | `bucketport --profile east shell` | 使用本机绑定的凭据访问该别名配置的区域、桶和前缀 |
| 自己的 AK/SK 和 user systemd | `bucketport --profile user-service shell` | 个人服务使用已选定的个人别名 |

## 第一次使用

按 `uname -m` 选离线包。`x86_64` 对应 `amd64`，`aarch64` 对应 `arm64`。示例使用 amd64。两个包和 `SHA256SUMS` 放在同一目录时可以校验整个发布。

```sh
sha256sum -c SHA256SUMS
tar -xzf bucketport-v0.1.0-linux-amd64.tar.gz
cd bucketport-v0.1.0-linux-amd64
./bucketport install --user
~/.local/bin/bucketport --version
~/.local/bin/bucketport --host ascend shell
```

`ascend` 是用户自己已有的 OpenSSH 主机别名。服务器需先完成站点部署。个人安装无需 sudo，`~/.local/bin` 加入 `PATH` 后即可直接调用。也可以从解压目录直接运行客户端。

```text
pwd
ls /public
put ./checkpoint.bin checkpoint.bin
get checkpoint.bin ./restored.bin
exit
```

在笔记本执行上述示例，`./checkpoint.bin` 和 `./restored.bin` 都是笔记本上的文件。在 ascend 执行则使用 ascend 的磁盘。训练程序需要本地文件时，先用 `get` 或 `restore` 取回。

- [用户指南](docs/USER.md) 包括断点续传、个人多区域配置、目录归档和跨账户共享。
- [管理员指南](docs/ADMIN.md) 包括 Linux 与 IAM 前提、系统服务、备份、重装及清除范围。
- [命令与机器接口](docs/INTERFACE.md) 定义了供脚本和 modelartsctl 调用的接口。
- [发布验收记录](docs/ACCEPTANCE.md) 列出实测平台、SSH 字节计数、恢复验证和云端限制。

## 构建

```sh
go test -race -count=1 ./...
go vet ./...
./scripts/release.sh
```

使用 Go 1.26 或更新版本、Bash、GNU tar 和 gzip 构建。依赖由 `go.mod`、`go.sum` 锁定。发布目录 `dist/v0.1.0/` 包含两种 Linux 架构的静态可执行文件包及校验清单。运行包使用系统的 CA 信任库，远程控制使用本机 `ssh`。Bucketport 独立于 modelartsctl 安装、配置和升级。
