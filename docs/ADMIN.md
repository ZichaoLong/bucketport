# 管理公共站点

一个系统服务管理一个华为云商用 OBS 区域、一个已有的桶及其中一个根前缀。站点管理员提供自己的 AK/SK。普通站点用户只需 Linux 账户或到该账户的 SSH 登录权。站点根前缀应选在已有授权范围内，留作本站专用。例如把 `obs://example-bucket/team/bucketport/` 作为站点根。

## 安装和配置

系统服务需要 Linux、systemd 247 或更新版本（使用 `LoadCredential`）、`useradd`、`userdel` 和标准的 UID 查询。静态二进制可通过系统的 `getent passwd` 查询 NSS 账户。远程客户端通过现有的 sshd 登录。服务器要能访问 IAM 与区域 OBS 的 HTTPS 端点，远程客户端要能直接访问 OBS 的 HTTPS 端点。机器时钟和 CA 信任库要可用。

```sh
sudo ./bucketport install --system
sudo /usr/local/bin/bucketport site configure \
  --region cn-east-4 \
  --root obs://example-bucket/team/bucketport/ \
  --credentials-file /root/.secrets/obs-credentials.csv \
  --admins root,storageadmin
sudo /usr/local/bin/bucketport service enable --system
bucketport service status --system --json
bucketport --profile system shell
```

`site configure` 接受华为云导出的单身份 CSV，表头含 `Access Key Id` 和 `Secret Access Key`，可另有 `User Name`。将原文件权限设为 `0600`。命令从文件读取凭据，将站点配置与凭据原子写入 `/etc/bucketport/site.json`（root 所有，`0600`）。systemd 将它交给以专用 `bucketport` 系统账户运行的进程。运行 `site configure` 重新全量配置或轮换凭据后，运行 `service restart --system` 使新配置生效。

`--admins` 是可向 `/public` 发布的 Linux 登录名列表，UID 0 也有发布权。默认接受可解析的本地 UID。站点登录名与个人逻辑家目录名最长 96 个字符，以字母、数字或下划线开头，后续还可以包含点和连字符。小范围试用可在配置命令中补充 `--members alice,bob`，此时只接受列出的成员、管理员和 UID 0。变更后重启会结束已有控制会话。已经签发的单对象 URL 仍可能在到期前使用。

现有站点轮换 AK/SK 时，沿用实际区域、桶、根前缀、管理员和成员范围。`site configure` 会重写这些字段，继承原并发策略与组共享配置。在使用成员名单的站点，省略 `--members` 会使站点在重启后向所有可解析的本地账户开放。

```sh
sudo bucketport --profile system cp local:./dataset-v1.tar obs:/public/datasets/v1.tar
sudo bucketport --profile system ls /public/datasets
sudo bucketport service stop --system
sudo bucketport service start --system
sudo bucketport service disable --system
```

`enable` 同时启用并启动，`disable` 同时停用并停止。`start`、`stop`、`restart` 只改变运行状态。`status --json` 输出 systemd 的加载、启用和运行状态。审计记录通过 `journalctl -u bucketport.service` 读取，成功连接后的请求记录登录名、操作、路径摘要及结果。临时签名 URL、请求体和凭据不进入这份操作日志。

## 并发配置

```sh
sudo bucketport site limits set --per-command 4 --per-user 8 --total 32 --control-uid 16 --control-total 128
sudo bucketport service restart --system
bucketport site limits --json
```

本站本机的 `--profile system` 使用这组数据名额。`--per-command` 限制每条命令，`--per-user` 汇总同一 Linux UID 的进程，`--total` 限制所有 UID 合计占用。设置须满足 `1 ≤ per-command ≤ per-user ≤ total`，单命令上限为 256，总上限为 65536。用户显式请求超过单命令上限时会得到错误。合法请求从 `/run/bucketport/limits.sock` 按内核提供的 UID、PID 取得名额。多名用户排队时，优先分给当前占用更少且尚可获准的 UID。连接关闭或进程退出会释放名额。

通过 SSH 使用本站时，发起命令的客户机直接连接 OBS，在自己的机器上用 `config jobs N` 或 给 `cp`、`mv`、`sync` 添加 `--jobs N` 设置文件与分段共用的并发上限。站点的 `control_per_uid` 与 `control_total` 分别限制同时处理的浏览、签名、分段等控制请求，默认 16、128。不同 SSH 会话按站点 UID 汇总。本站用户的个人 profile 同样使用客户机并发设置，签名使用个人绑定的 AK/SK。

普通文件传输和整包下载最多同时处理 16 份数据。普通上传每路常用 8、16 或 32 MiB 缓冲，下载以 8 MiB 为区间，进程还需要哈希、网络连接、运行时、目录索引等空间。站点上限大于 16 时，传输仍受该窗口限制。下载的已确认前缀需要先同步落盘。降级前请完成在途传输，旧版只接受最多 8 MiB 的未确认尾部。

用 `XDG_STATE_HOME` 可以给特定的 Bucketport 会话安排私有暂存目录。需要跨重启保留断点或清理收据时应分配持久的小额状态空间。为并行发布者选用不同的目标路径，清理与发布错开。

## 两种只读挂载

| | 站点共享 | Linux 个人 |
| --- | --- | --- |
| 启动 | 管理员维护的 `bucketport mount /绝对路径` | 用户运行 `bucketport --host obs-site mount obs:/ ~/obs` 或选择个人 profile |
| 身份 | FUSE 来访 UID，由特权前端向本地专用读服务委托 | SSH 登录身份、当前系统连接或个人凭据。客户机 UID 不参与远端授权 |
| 缓存 | 站点内按作用域隔离 | 每个挂载独立，默认 256 MiB 正文缓存 |
| 预取 | 共享套接字核验发起 UID | 私有运行目录和 0600 套接字 |
| 生命周期 | systemd 管理 | 后台进程，`bucketport mount` 列表，`bucketport unmount PATH` 卸载 |

私人挂载不会开放 `allow_other`。站点根目录保留可见成员名，个人电脑不会把服务器 UID 映射成本地授权。修改客户端或具有客户机 root 权限都不能要求站点按另一个 UID 签发票据。持有 SSH 身份、其他账户的票据或本地可读凭据的人可使用对应权限。控制本站私钥、凭据文件和主机信任配置，避免转发 SSH agent。已下载的数据、内核缓存和仍在有效期内的签名链接不能追溯撤回。

共享站点升级时保留站点配置、UID 绑定、断点目录及 systemd 覆盖项。确认无活跃传输和打开的挂载文件后再重启服务，先恢复控制服务再恢复挂载。个人挂载由各使用者重挂。旧客户端读取不了新格式索引，发布新版 bundle 前请升级所有读端。OBS 桶可配置未完成分段的生命周期，保留期应长于允许的断点恢复窗口。

`mkdir local:路径`、`rmdir local:路径`、`rm local:路径` 在发起端按运行用户的系统权限执行。SSH 站点不会代为删除服务器本地文件。共享挂载和个人挂载均保持只读。管理脚本使用 `rm -r` 前应检查规范化目标，脚本及 `--json` 不等候交互确认。

## 身份、目录和云权限

| 虚拟目录 | OBS 中相对站点根的位置 | 授权 |
| --- | --- | --- |
| `/`、`/home` | 由服务合成 | 根下可见 `home/`、`public/` 与获准访问的共享目录。成员可分页列举已绑定且仍符合本站准入条件的登录名 |
| `/home/<登录名>/` | `users/<随机标识>/` | 对应 UID 可读写，站点 UID 0 有命令行管理权 |
| `/public/` | `public/` | 所有成员可读，管理员可写 |
| 配置示例 `/share/` | `shares/share/` | 服务器按 Linux 组授予读写或只读权限 |

在服务器上，命令连接 `/run/bucketport/control.sock`。在笔记本上，OpenSSH 使用用户的主机别名和 SSH 配置登录，然后执行服务器的 `/usr/local/bin/bucketport bridge`。服务从套接字的 `SO_PEERCRED` 取得内核提供的 UID，每个请求在服务端解析和检查路径。只有单个对象与方法的临时签名 URL、所需 HTTP 头和控制信息通过 SSH。数据由调用命令的机器直接读写 OBS。签名请求会显示对应的桶和对象键，父前缀的读取和枚举仍受授权控制。普通用户通过工具的授权范围和直接持有云凭据时 IAM 授予的范围各自生效。

站点服务使用管理员现有身份查询、枚举、复制、删除和管理分段，并向华为云 IAM `POST /v3.0/OS-CREDENTIAL/securitytokens` 申请临时签名身份。普通传输的单对象票据有效期为 240 秒，需要刷新凭据时申请 900 秒。浏览器 `link` 优先签发 1,800 秒的单对象 GET 地址。站点复用剩余寿命充足的临时凭据，或申请 3,600 秒的凭据。IAM 拒绝较长的申请时依次尝试 1,800 秒和 900 秒。签发时以 IAM 实际返回的到期时间为上限。

管理员的长期密钥和临时签名密钥均留在服务端。完整下载地址是持有者凭据，可交给预期接收方。服务日志只记录签发者、操作、路径摘要及结果。临时身份受管理员原有的云授权限制，站点按 UID 进一步检查读取范围。使用此功能时客户机和提供授权的服务都需支持 `link`。[浏览器下载](USER.md#在只有浏览器的机器上下载)

开通前应确认现有身份能在目标前缀执行所需列举、对象读写、复制/删除和分段操作，并能申请上述临时身份。`ListBucket` 等桶级动作可以受到前缀条件限制。拥有 AK/SK 不代表可以创建桶、修改桶策略或给别的 IAM 身份授权。部署不需要新建桶或更改 IAM 策略。若组织禁止已有身份执行必要的操作，相应功能会返回云端错误。

## 按 Linux 组共享目录

由管理员选择站点专用前缀内未使用的名字，确认对应的 `shares/<名字>/` 没有待隔离的历史数据。备份 `/etc/bucketport/site.json`，保留原字段，在顶层加入以下字段。示例使用站点已有的组，服务器需要能通过 `/usr/bin/getent` 查询 passwd、group 和 initgroups。

```json
{
  "shares": {
    "/share": {"group": "research", "access": "rw"},
    "/reference": {"group": "readers", "access": "ro"}
  }
}
```

- 每个入口是一个顶层目录，名字沿用站点登录名的字符限制。保留 `home`、`public`、`users` 和 `shares`。未配置时只有原有空间。改组会让新组看到该入口已有的数据。移除配置会隐藏入口，云端对象仍然保留。
- 站点先核对成员资格，再按服务器主组和附加组授权。非成员看不到相应入口。组内 `rw` 包括覆盖、改名和删除其他组员的文件。组内 `ro` 仅能读取。UID 0 可经命令管理所有共享区。普通成员无法直接为组内对象创建公开链接，仍可复制其有权读取的数据。
- 配置文件保持 root 所有、0600。确认无在途传输、挂载读者和旧会话后重启控制服务及关联挂载。用不同成员的 `bucketport status`、`ls /`、复制到独立测试前缀及挂载读取验收。写入通过命令完成，挂载目录和文件只读。
- 组查询失败不沿用过期授权。服务缓存组关系约 3 秒，长连接约每 2 秒刷新权限，系统 NSS 还可能有独立缓存。撤权时还需考虑既有登录、打开的文件、缓存及已签发的短期票据。必要时关闭相关会话并等待票据过期。客户端报告的 UID、组名和路径不能扩大站点权限。

## 保存账户绑定

首次连接会把 Linux UID、当时的登录名及随机家目录标识存入 `/var/lib/bucketport/members/`。笔记本连接同一 SSH 账户时取得同一个绑定。管理员在允许改名、回收 UID 或重装前，应导出映射，并将备份保存在与安装目录分离的受保护位置。

`ls /home` 按绑定记录枚举并核对当前 UID、登录名和准入资格。尚未绑定的账户，以及已删除、改名或撤销资格的绑定均不出现在新列表中。目录项只包含名字和目录标记，路径授权仍由服务逐请求执行。站点 UID 0 的命令连接默认可管理这些成员家目录。按路径访问不会创建新绑定。仅列入 `--admins` 的普通账户没有跨家目录权限。站点挂载始终按家目录所属 UID 隔离。

```sh
sudo bucketport members export /root/backups/bucketport-members.json
```

在新装的机器上先安装程序并配置**相同区域、桶和站点根**。建立相同 UID 与登录名的 Linux 账户，导入映射后再开放服务。

```sh
sudo /usr/local/bin/bucketport members import /root/backups/bucketport-members.json
sudo /usr/local/bin/bucketport service enable --system
```

导入逐项验证所在站点、UID 与登录名，并拒绝冲突绑定。备份包含账户映射，不含 AK/SK 或对象数据。完整恢复还需要站点配置参数及凭据来源。`uninstall` 保留映射。`purge` 后仍可用备份恢复。站点已有 v5 记录时，缺失或冲突的本地绑定会阻止服务启动。同一个 UID 和同一个登录名都被再次分配时，内核身份无法区别前后两个人，应在复用账户前处理旧绑定和数据归属。

## v5 站点登记与灾难恢复

站点根下的 `.bucketport-site/v5/` 专供控制服务读写。站点必须有列举、读取、创建且禁止覆盖、复制及删除权限。请排除自动过期策略，保护全部登记、用户数据和公共数据。一个前缀只运行一套控制服务。个人 profile 应使用其他前缀，拥有站点完整 AK/SK 的账户可以绕开站点权限。

首次启动会把已有绑定和共享设置写入 OBS。新绑定、登记、移除和移动会追加小型快照，每份上限 32 MiB，保留旧快照。开销随账户和包数增长，与分片字节数无关。成员目录的 `catalog.db` 是本地缓存。站点只管理 bundle 的位置，普通文件仍使用原对象键。

整包移动先核对两端写权限，再记录意图、迁移入口并切换登记。中断后启动时重放，遇到不一致的入口会停止。完成后旧路径不能再申请该内容的访问权限。已签发的票据按原期限有效，已有缓存也可能继续可读。移动对象包括其保留的内部数据。如需只交付当前文件和布局，请复制到新路径。迁移与清理时请停止相关写入。

**原机器不可用时**，用可访问原桶和前缀的凭据在新机器执行以下步骤。保留站点参数与独立备份仍有必要。

1. 确认旧服务已离线。安装 v6，按上面的 `site configure` 恢复原区域、桶、前缀和准入配置，暂不启用服务。
2. 以 root 执行 `bucketport members recover /root/review.json --json`。输出包含绑定数、包数、共享配置和是否有待重放的移动。清单只写入新文件。核对 UID、登录名和真实用户归属，恢复 Linux 账户与组、共享设置、管理员和准入规则。未能确认身份时不要开放登录。
3. 执行 `bucketport members import /root/review.json`，再用 `bucketport service enable --system` 启动，按原配置恢复只读挂载。检查日志、用户隔离、旧路径拒读、`bundle info`、`bundle verify` 和抽样恢复。
4. 缺失 OBS 登记、快照比缓存更旧或重放失败时，保留现场并核对备份，避免初始化新站点或手工挪动内部前缀。旧站点尚未写过 v5 快照时需要原绑定备份。

## 卸载、彻底清除和回退

### 原位升级

v7.2 保留控制协议 v4、bundle v5 和 v7.1 的 tar 断点修订 2。Linux 系统和个人挂载的普通文件 mtime 默认改为 OBS 最后修改时间。若现有程序依赖原始时间，在挂载命令末尾加 `--time original`。通过 systemd 覆盖 ExecStart 时先清空该项，再写出原路径、全部站点参数与时间选项。切换前通知依赖 mtime 的使用者，核对读者后重挂。回退到 v7.1 时须先撤销新增的 `--time` 参数，重载 unit，再启动旧版挂载。

v7.1 保持控制协议 v4 和 bundle v5。时间处理改变了 tar 头、长度、清单摘要及解包行为，归档断点修订由 1 升到 2。升级和回退前使用创建任务的版本检查未完成的本地和 OBS 归档，确认能继续或已有处置授权。保留相应旧包。原有普通对象不需要迁移。

v6 使用控制协议 v4，继续读写 v5 bundle，原包无需重建。系统服务、桥接程序、客户机和挂载需在同一维护窗口升级。先逐项处理 `pending`，保存原安装包及配置，检查独立挂载命名空间中的读者。v6 在站点快照中增加任务记录。旧服务写入会丢失这些记录。升级后如有在途任务，先停写并用 v6 核验和清理，再考虑回退。不要用旧快照覆盖较新的登记。上传、下载脚本改用 `cp`，同步脚本先核对源末尾的 `/` 和默认更新行为。`sync` 对同大小对象可能读取元数据，`--delete` 还需要扫描目标并使用临时空间。批量导入按互不重叠的目标前缀分批，给任务记录、移动清单和索引留出空间。

在部署机查询当前版本、启用状态和传输占用，保存成员绑定、受保护的站点配置及其凭据来源，保留原版本安装包。选定可中断控制会话的时间，下载与该机系统及架构匹配的新包并核对发布清单。从**新包的解压目录**运行以下命令，适用于原本正在运行的系统站点。

```sh
sudo ./bucketport install --system
# 已启用共享挂载的站点先停止 bucketport-mount.service，控制服务恢复后再启动它
sudo /usr/local/bin/bucketport service restart --system
/usr/local/bin/bucketport --version
/usr/local/bin/bucketport service status --system --json
/usr/local/bin/bucketport --profile system status --json
/usr/local/bin/bucketport --profile system ls /public --limit 1 --json
```

`install` 更新磁盘文件并重载 unit。正在运行的进程在重启后使用新程序。`active` 表示服务已准备好接收连接，`ls /public` 验证该身份能列举云端前缀。要验收签名和数据通路，可从客户端用 `cp` 下载一个已知的非空测试对象并比对内容。仅使用个人直连或 SSH 客户端的机器运行 `./bucketport install --user` 即可。Linux 个人服务原本正在运行时，再执行 `bucketport service restart --user`。

v0.4.0 安装器在替换程序、unit 或补全前，会将已安装与拟安装的哈希一起写入安装收据。中断后，用同一个发行包重试，安装器会核对磁盘上的文件并完成安装。遇到第三种哈希会保留文件并报出路径。升级前若 v0.3.1 本身已经处在收据失配状态，需要先用原收据和可信旧包核对、恢复对应文件。

v2 升级前用原工具完成或取消在途任务。已有 bundle 可先 `bundle verify` 再按需[补目录统计](BUNDLE.md)。升级控制端、挂载、客户机和随包 Python 辅助包，导入改为 `from bucketport import prefetch`。v2 安装收据也管理手册、Python、wheel、示例、Skill 和系统挂载 unit。默认个人资源目录为 ~/.local/share/bucketport，遵循 XDG_DATA_HOME。系统资源目录为 /usr/local/share/bucketport。执行 `bucketport help python` 查实际位置。自行用 pip 安装的包在各 Python 环境内单独更新或卸载。

切换前确认挂载无读者，切换后检查使用独立挂载命名空间的进程。回退时仅恢复原程序、配置、辅助模块和 unit，保留数据与 UID 绑定。旧程序不能识别新发布的代，不要让旧客户端写入新布局。

### 移除安装

在停止服务、迁移或清除客户端前，先让正在进行的操作完成、续传或显式中止。保留解压目录中的发布二进制可以在卸载后继续执行 `purge`。

```sh
sudo ./bucketport uninstall --system --dry-run
sudo ./bucketport uninstall --system
sudo ./bucketport install --system
sudo /usr/local/bin/bucketport service start --system
```

`uninstall` 移除该范围安装的可执行文件和 unit，停止并撤销 unit 的启用状态，保留配置、检查点与安装收据。系统卸载保留服务账户，以便按原身份重装。需要清除本机记录时，可从原发布包执行相应范围的清除命令。

```sh
sudo ./bucketport purge --system --dry-run
sudo ./bucketport purge --system
./bucketport purge --user --dry-run
./bucketport purge --user
```

| 范围 | 程序与 unit | `purge` 额外处理 |
| --- | --- | --- |
| 系统 | `/usr/local/bin/bucketport`、`/etc/systemd/system/bucketport.service` | 站点配置含导入凭据副本、绑定、安装收据、工具自己创建的服务账户。systemd 释放运行目录 |
| 个人 | `~/.local/bin/bucketport`、`~/.config/systemd/user/bucketport.service` | 个人配置、所选服务别名、工具的本地传输与 bundle 记录、已记录且文件身份匹配的未完成下载、套接字和安装收据 |

个人状态目录默认为 `~/.local/state/bucketport`，收据在 `~/.local/share/bucketport/installer`。支持相应的 XDG 目录设置。系统安装收据在 `/var/lib/bucketport-installer`。安装器使用收据与哈希辨认自己管理的程序、unit 和账户。`purge` 只清除指定范围的本机资源。用户正常下载的文件、外部凭据源、导出的备份、OBS 对象、云端未完成分段及系统 journal 各有独立的生命周期。清除系统范围不代替每个用户的个人清除。需要回收未完成上传占用的云空间时，应在本机检查点和凭据仍可用时先运行 `pending`，确认后执行 `pending discard ID`。

## OBS 目录容量

成员可运行 `du` 查询已授权前缀，所需云权限与对象列举相同。远程客户机每次请求一页统计，站点先按 UID 核验路径，再列举和汇总。每页控制请求参与现有的控制并发调度，单次命令按顺序查询，SSH 应答中只含计数、所请求分组和续页标识。中断后，已经发出的那页可能完成，后续分页停止。统计按需运行，常规 `ls` 只列出目录项。[用户用法](USER.md#查看-obs-目录大小)

## OBS 打包任务

v7 的 `tar -caf obs:文件.tar.zst local:目录` 和 `tar -xf 归档 -C 新目录` 在发起端使用 `tar-jobs` 断点，记录来源身份和至多一个在途分段上传。解包用临时索引检测路径冲突，沿用 `BUCKETPORT_BUNDLE_TMPDIR`、站点 `bundle_scratch` 或系统临时目录。索引随成员数和路径长度增长。写到 OBS 的新任务会在本人 OBS 家目录下临时检查拒绝覆盖能力。重跑会复核已完成文件，可能再次读取源和目标。取消不撤销已发布文件。操作前后检查 `pending`，降级前用当前版本完成或处置这些断点。

将 OBS 目录打包到 OBS 时，清单、分段校验记录和任务回执在成员自己的 OBS 家目录 `.bucketport-packs/` 下，系统盘和用户配额盘都无需暂存数据。处理公共数据时，普通成员将成品写入自己有写权限的位置。打包需要同桶范围内的 HEAD、LIST、条件 GET、PUT、分段初始化、列举、上传、合并、中止和私有工作对象清理权限。创建任务会通过独立临时键验证桶能强制拒绝覆盖 PUT 和分段合并。配置不支持时在上传成品前报错。

向 OBS 打包时，原 tar 和成品各最多 625 GiB。根据清单选择 8 至 64 MiB 分段，未压缩小包按实际长度分配。压缩后长度未知，编码结束再提交尾段，累计最多 10,000 段。OBS 目录并发读取、按清单顺序输出，最多 16 个在途区间，每个至多 8 MiB。另计编解码、bundle 缓存、每页最多 128 项的清单和连接开销。每个进程分别分配内存。`--jobs` 可限制读写并发。本机系统入口的 HTTPS 请求仍占站点名额，SSH 入口由客户机直连 OBS。源和成品同时占 OBS 容量。需要一致数据集时请安排停写窗口。

v7 保留控制协议 v4 和 bundle 格式。升级前用原版本核对 `pending` 和全站清理预览，先完成或妥善处置在途 tar，再更新两端。压缩重试须从头读取并重压，已确认的分段或本地前缀按内容复核。不同的参数、层级或编码版本可能无法接续。回退前停写并核对新增断点和未完成事务，保留当前配置与绑定。未授权时不要丢弃断点或清理用户文件。旧脚本迁移见[文件操作](USER.md#打包与解包)。

退役或回收空间前，先让任务完成，或用 原命令加 `--abort` 取消。完成或取消会删除该代的分页清单和分段收据。每次任务保留两个小记录以区分并发世代和核对重试。对极端中断（例如 OBS 已创建上传 ID，进程在取得或登记 ID 前退出），桶端的“清理未完成分段上传”生命周期规则可兜底，设置的天数也决定长期停顿任务还能否续传。

## 清理中断任务

在服务器用 root 选择范围。下列命令只预览。实际执行可以去掉 `--dry-run` 后在终端确认，自动化需显式加 `--yes`。只有连同未收齐的分卷也要放弃时，才加 `--include-imports`。

```sh
sudo bucketport cleanup --system --older-than 30d --dry-run
sudo bucketport cleanup --system --all --dry-run
```

按组中的最新记录时间判断闲置天数。站点服务按账户登记 bundle 写入和分段上传。服务器端清理还会以各受管用户自己的身份核验服务器上 system 入口的本地断点。用户电脑上的断点、其他 profile、已导出的卷和用户文件需在原处处理。`purge` 用于卸载后的本机清除，平时请用 `cleanup`。

个别账户的目录、挂载或记录无法读取时，继续核对其余账户。查看 `retained_uids` 定位受影响的 UID，检查身份、访问权限和挂载。已登记的恢复半成品即使缺少进度文件，仍能依据原始文件身份回收。缺少主记录的目录索引只有在自身保存的入口、任务标识和路径匹配，且重新持锁核对后仍无主记录时才回收。早期格式缺少这些字段时保留索引。不要手动根据文件名批量删除用户目录中的临时文件。

- 同一 bundle 只允许一个独立写入，允许同一账户、同一导入计划的不同卷并行。写入租约为 120 秒，每 30 秒续期。崩溃后应先等租约到期。重启后租约失效，原任务记录仍在，重跑命令重新取得授权。确认发布由站点服务完成。
- 放弃后先持久化失效标记，再清理暂存和未完成分段。回收复用分片前核对每个已发布代及附加索引。缺少引用信息、清理冲突或网络不确定时保留记录。服务启动约 15 秒后复查，此后每 30 分钟复查，覆盖传输票据到期后的 24 小时。已放弃的任务可从用户列表消失，实际回收仍可能在重试。小型失效标记和登记日志保留。日志还报告登记超过 30 天未更新的非活动任务数量，不按年龄自动放弃。
- 旧版遗留、发起分段后回执丢失、第三方写入及缺少归属的对象不能靠猜测路径删除。可为专用前缀配置 OBS 的 `AbortIncompleteMultipartUpload`，期限应覆盖可接受的暂停时间。先核对现有规则、覆盖范围和权限，保留已有规则。不要设置普通对象到期。多版本桶的历史版本按桶策略另计。

## Linux 客户端的持久断点

共享机器可由管理员在 `/etc/bucketport/client.json` 选择强制策略。以下仅为配置示例。

```json
{
  "checkpoint_root": "/var/lib/bucketport-checkpoints",
  "bundle_scratch": "/mnt/scratch/{user}",
  "managed": true,
  "require_mounts": true
}
```

可在同一配置文件中添加 `"quota_command": "site quota"`，替换为本站查询个人配额的命令。仅在客户端写入本地目标或同步记录遇到容量限制时展示。命令只作为提示，不会自动运行。只接受由英文字母、数字、连字符和下划线组成的单词，首字符须为字母或数字，单词之间用一个空格，总长不超过 80 个字符。该配置只在本机生效，远程客户端自行检查本地磁盘。

管理员预建两个可信父目录和每人的 0700 子目录。断点子目录按数字 UID 命名。临时目录最后一段用 `{user}` 或 `{uid}`。`require_mounts` 要求每人的断点目录及临时目录的父级分别位于独立挂载，客户端通过与上级的设备号差异判断。仅有同盘 bind mount 时请另用系统策略验证挂载。目录容量、inode、启动顺序、账户开户和退役由管理员管理。

`managed` 开启后，非 root 客户端的断点和构建索引遵守该设置，忽略相应的 XDG 状态路径和临时目录覆盖。位置失效会报错。下载半成品仍在目标旁，成功后可原地提交。root 用于救援，按非强制策略解析路径。策略文件应可读且仅 root 可修改。要限制自行编译的程序及其他工具，仍需操作系统配额。

在发起传输的 Linux 客户机部署 root 所有、0644 的 `/etc/bucketport/client.json`，例如 `{"checkpoint_root":"/var/lib/bucketport-checkpoints"}`。客户端需能穿过 `/etc/bucketport`（如 0711），含凭据的 `site.json` 保持 root 所有、0600。仅部署私有服务配置的站点可沿用默认个人断点。断点池的父路径由 root 控制，其他用户不能写；为每个参与账户预建 `<根>/<数字 UID>`，归本人所有、0700。由部署方配置持久挂载、每用户容量和开户流程，并在复用 UID 前处置原身份数据。普通用户只需执行常用命令。显式绝对路径的 `XDG_STATE_HOME` 优先；没有分配子目录的账户沿用原 XDG 路径。凭据、配置、套接字继续使用原路径。

普通目录 `cp` 逐文件保存当前批次，整批成功后用路径和两端身份的 SHA-256 摘要替换明细。`mv` 还保存压缩路径、目录标记及当前删除批次的逐文件身份。每批最多 1,000 项，碎目录、长随机文件名、跳过冲突和并发任务会增加占用。启动每批前按可用空间估算，无法预留配额。默认没有统一的固定容量上限，实际取决于状态目录的文件系统和账户配额。

重跑会复核两端身份。对首次写入空目标时中断、缺少回执的文件，只有源批次仍可识别且重新读取两端的摘要一致，才会认作已复制。目录分页、源或目标变化可能导致保守停止。恢复时不要随意加入 `--overwrite`。超大目录可分批 `sync`，按需加 `--record`。在旧版回退前应完成新版在途任务，避免交叉操作断点。

首次使用站点断点时会迁移旧默认目录的已知记录，冲突时保留两份并报错。升级前让旧客户端退出。成功任务释放各自的日志，少量有界锁文件可以复用；中断记录保留到重试、显式中止或管理员清理。建议按并行数和目录清单规模制定上限，原子写入清单时需容纳新旧两份。

`purge --user --checkpoints-only` 清理本人在当前配置下的断点。`sudo bucketport purge --system --checkpoints-only` 清理站点受管 UID 的断点及其默认旧目录，处理本人文件时使用该 UID。两个范围均支持 `--dry-run`。活动断点操作会阻止清理。完整 `purge` 同时执行安装级清除。管理员另行管理站点提供的挂载和存储容量。自行指定的 XDG 目录须在对应环境执行个人清理。

### 直链任务的资源和清理

下载链接只交给发起进程。使用 SSH 入口时，来源 GET 和 OBS PUT 占用客户机的网络。使用系统入口时，OBS 分段上传及回读沿用本站数据名额，外部 HTTPS 下载受发起机器的网络策略约束。站点不代用户请求外部 URL。

`fetches` 保存私有断点。`purge --user --checkpoints-only --dry-run` 可列出记录。遇到尚有未确认分段的 fetch，清理会报错并保留记录，请由原账户在同一空间执行 `fetch --abort obs:目标文件` 或完成传输。无本地断点时，客户端无法找回尚未登记的上传，例如发起分段的回执丢失。建议为专用前缀配置适当的 OBS 未完成分段清理周期，覆盖预期最长暂停时间。清理后旧断点需放弃再重传。发布后回读失败时保留对象，先核验其身份再处理。

## 并发写入与删除

OBS 的移动由复制和删除组成。Bucketport 按大小、ETag、版本、修改时间复查身份，复制后核对目标，再删除源。遇到有真实版本 ID 的源会定址删除该版本。启用版本控制的桶可能因而重新显出更早的版本。外部应用需要同时写同一对象名时，请给不同代的数据使用不同对象名，特别是在运行 `mv`、`rm` 及源清理期间。在本次华东桶实测中，带不匹配 `If-Match` 的 DELETE 仍返回 204 并删除了测试对象。无版本对象最后一次检查与 DELETE 之间的并发覆盖无法得到原子保护。


## 站点只读挂载

安装 Linux 系统版时自动安装 bucketport-mount.service，不会主动启用挂载。启动 bucketport.service 后，按需执行 `sudo systemctl enable --now bucketport-mount`。用 systemctl edit 保存站点定制，避免直接修改收据管理的文件。默认挂载点 /mnt/bucketport，驻留数据上限 1024 MiB，进程预算 2 GiB。可用 systemctl edit 修改 ExecStart、GOMEMLIMIT 和 MemoryMax。cgroup v1 的机器设置 MemoryLimit 并读取对应 memory.limit_in_bytes 核实。为在途缓冲、索引、Go 堆和线程预留余量。应用自身的张量和内核文件页由操作系统记账。

未强制管理时，系统入口可在 `/etc/bucketport/client.json` 配置 `bundle_scratch`，环境变量 `BUCKETPORT_BUNDLE_TMPDIR` 优先。默认使用系统临时目录。

挂载和 CLI 在 /home 列出相同的已绑定成员。ls -l 可查看目录名、所属 UID 和 0500 权限，目录内的枚举、打开和预取仅对所属 UID 开放。FUSE 前端通过内核提供的 UID/PID 和仅 root 可委托的本地接口使用站点身份与传输名额。控制服务继续管理 OBS 凭据。预取默认最多四个在途请求，也受现有每命令、每 UID 和站点总上限约束。站点成员变更后重启控制服务及挂载以结束旧会话。挂载点须为空。检查 findmnt -T /mnt/bucketport 和普通成员实际文件读取，再用 bucketport --profile system prefetch /public 查看缓存计数。使用其他挂载点要同步修改 unit 的启动、停止路径。BUCKETPORT_PREFETCH_SOCKET 可为独立实例选择套接字。

挂载关闭 READDIRPLUS，列名称使用目录页。默认 `--time obs` 从同一授权范围内的有效目录页取普通文件大小和 OBS 最后修改时间。缓存未命中或行信息不完整时查 HEAD。`--time original` 逐文件查 HEAD，优先使用原始时间，缺失或无效时取 OBS 时间。冷遍历及耗时超过缓存有效期的重复扫描可能显著变慢。bundle 文件始终使用索引时间。打开普通文件需取得 HEAD 身份并与已知属性比对，读取句柄固定使用该身份。身份变化可能返回 ESTALE，重新打开可重新解析。

每个挂载最多保留 16,384 条 HEAD、64 页目录和 512 个 bundle 描述。默认模式在既有目录页中查找属性，每页最多 1,000 项。通过当前挂载的 `prefetch 路径 --json` 返回值中的 `time` 核对模式。相同作用域的同一请求可合并。普通属性和目录页的有效期为 2 秒，未找到为 1 秒，bundle 描述为 10 秒。命中不续期，查询时先移除过期项，再按最近最少使用顺序淘汰。新的目录记录发现不一致会使相应的旧身份失效。缓存仅在内存中，不写个人目录、断点盘或工作索引。条目限制不等于字节硬限，路径长度、在途请求、超大目录的枚举列表和内核缓存另计。`--cache-mib` 仅限制驻留的文件内容。

Linux 内核另有普通文件约 1 秒的属性和目录项缓存、页缓存及非组共享 bundle 的较长缓存。未承诺严格的跨进程可见时限。写入后若需立即判断最新版本，请通过 CLI 执行 `object stat` 和带身份的 `object checksum`。每个访问者先按 UID 获得授权，公共数据共享缓存，私有数据按空间隔离。

连续读取普通对象时，单个句柄最多提前发起六段，每段不超过 8 MiB。全挂载预测读取同时最多八段，与显式预取共享后台上限，再受站点调度。跳读恢复按需取数，已经在途的预读可能完成。检查效果见[挂载计数](PYTHON.md#挂载计数)。

卸载先结束读取作业，执行 systemctl disable --now bucketport-mount，确认 findmnt --mountpoint /mnt/bucketport 无记录，再由 uninstall --system 移除受管 unit 和配套资源，专用 drop-in 由管理员自行保管。只停用挂载时可保留控制服务。回退需恢复配套的二进制、收据、资源和 unit 后重启服务，避免使用不匹配的安装收据。回退前后的 OBS 数据均保留。

## 共享站点用量

在运行控制服务的主机上，以 root 执行 `bucketport site usage` 或 `bucketport site usage --json`。输出按个人空间、公共空间和各组共享空间分别列出逻辑字节数、文件数、校准时间、最近一次变化时间和待校准标记。普通用户和公共区发布者没有全站查询权限。此命令只查服务缓存。查询指定目录的最新内容仍可用 `du`。

新安装和丢失缓存的空间会显示未知。先选一个已登记的根校准。以下命令使用示例路径。

```bash
bucketport site usage refresh obs:/home/alice
bucketport site usage refresh obs:/public
bucketport site usage refresh --json
```

最后一条会逐个列举全站各空间。普通对象每次 LIST 至多 1000 个，bundle 读取当前发布清单，不展开成员，不下载文件内容。请求可能计费。校准期间尽量停止对同一空间的写入。检测到并行更新会中止当前空间的校准，保留已经完成的其他空间。产品不自动扫描，计划任务和执行周期由管理员选择。

服务复用上传后已有的核验请求、服务端复制与删除的结果，以及 bundle 发布和移动使用的汇总。上传授权本身不能证明上传成功。覆盖前大小未知、并发改写、未经服务的操作、未完成核验、缓存丢失和中断都可能产生偏差。服务异步保存到站点成员目录下的 usage.cache。重启后必要时手动校准。按所在空间归属，历史版本、内部副本和未完成分段不计入逻辑容量。请用云端账单核对计费存储量。该统计不用于扣费、配额或权限决策。
