package main

import (
	"fmt"
	"io"
	"slices"
	"strings"
)

type commandDoc struct{ usage, description, flags, example string }

var commands = map[string]commandDoc{
	"bundle export": {"bundle export obs:ROOT local:DIR", "导出可迁移的编号卷，每卷不超过 8 GiB。先用 --dry-run 看卷数、空间和建议范围。重复导出核验后跳过。", "volumes dry-run", "bundle export obs:images local:./disk --dry-run"},
	"bundle import": {"bundle import local:DIR obs:ROOT", "将盘上的卷导入新目标，支持乱序、多盘和重复导入。收齐并校验后自动发布。缺卷见 pending show obs:目标。", "volumes dry-run", "bundle import local:./disk obs:images"},

	"fetch":           {"fetch URL obs:FILE", "在运行命令的设备上边下载边上传，不落地完整文件。仅支持 HTTPS 文件直链。\n  签名链接请用 fetch --url-stdin obs:FILE，避免写入命令历史和进程参数。\n  中断后用同一目标和选项重跑，可更换过期链接。缺少可靠标识时会重读已传部分。\n  建议传入发布方提供的 --sha256。默认不覆盖。--verify 会多读一遍 OBS 文件。\n  fetch --abort obs:FILE 放弃未完成的分段，保留已发布对象。", "url-stdin sha256 verify overwrite dry-run abort", "fetch --url-stdin obs:downloads/data.bin"},
	"bundle abort":    {"bundle abort local:SOURCE|obs:SOURCE obs:DEST", "放弃当前客户端的未发布构建，保留已经发布的版本。", "shard-mib", "bundle abort local:./images obs:images"},
	"bundle retire":   {"bundle retire obs:ROOT --generation ID", "仅限旧格式。v5 共享不可变分片，请用 repack 制作紧凑副本。", "generation dry-run", "bundle retire obs:images --generation ID --dry-run"},
	"cat":             {"cat PATH", "输出文件原始内容。向管道或文件输出时，普通大对象按顺序交付并行读取的区间。", "jobs", "cat README.md"},
	"less":            {"less PATH", "分页阅读文本，非交互终端直接输出。", "", "less README.md"},
	"head":            {"head PATH", "显示开头若干行，默认 10 行。", "lines", "head -n 20 README.md"},
	"tail":            {"tail PATH", "显示结尾若干行，默认 10 行。", "lines", "tail -n 20 run.log"},
	"mkdir":           {"mkdir [local:|obs:]目录", "创建空目录。省略前缀时在 OBS 创建。创建本地目录时，父目录必须已存在。", "", "mkdir local:./results"},
	"rmdir":           {"rmdir [local:|obs:]目录", "只删除空目录。省略前缀时操作 OBS。删除非空目录见 help rm。", "", "rmdir local:./results"},
	"object":          {"object stat|checksum KEY", "操作单个物理 OBS 对象，适用于 OMS。", "", "object stat inputs/data.bin"},
	"object stat":     {"object stat KEY", "查看实际对象身份。", "", "object stat inputs/data.bin"},
	"object checksum": {"object checksum KEY", "按预期身份流式回读实际对象。", "etag version-id", "object checksum inputs/data.bin"},
	"bundle":          {"bundle ACTION", "bundle 是可像目录一样浏览的只读文件集合，适合大量小文件。", "", "help bundle create"},

	"bundle create":     {"bundle create local:SOURCE|obs:SOURCE obs:DEST", "从本地或 OBS 目录、tar、tar.zst 创建新 bundle。布局见 help layout。", "preview-index samples layout shard-mib dry-run remove-source jobs", "bundle create local:./images obs:training/v1 --layout local:./layout.json"},
	"bundle append":     {"bundle append local:DIR|obs:DIR obs:ROOT", "追加到已有 bundle，保留原分片。同名同内容跳过，不同内容停止。", "layout shard-mib dry-run jobs", "bundle append local:./batch02 obs:images"},
	"bundle replace":    {"bundle replace local:SOURCE|obs:SOURCE obs:ROOT", "以本次完整输入替换已有 bundle。未包含的旧文件将不再可见。", "preview-index samples layout shard-mib dry-run jobs", "bundle replace local:./images obs:images --dry-run"},
	"bundle index":      {"bundle index ROOT", "逐行输出文件与物理区间映射，--path 可重复指定包内相对路径。", "path", "bundle index obs:images --path scene/a.jpg"},
	"bundle reindex":    {"bundle reindex ROOT", "补目录统计与压缩映射，复核逻辑内容，不改数据分片。", "dry-run", "bundle reindex obs:images --dry-run"},
	"bundle info":       {"bundle info ROOT", "查看布局、内容版本和本机训练挂载路径。", "", "bundle info training/v1"},
	"bundle samples":    {"bundle samples ROOT [--order ORDER]", "输出含版本头的 JSONL 采样清单。", "order", "bundle samples training/v1"},
	"bundle save-order": {"bundle save-order ROOT DEST [--from FILE] [--seed SEED]", "仅发布采样记录，可使用包含 id、paths 和 meta 的 JSONL。", "from seed", "bundle save-order obs:training/v1 obs:orders/epoch1 --from local:./epoch.jsonl"},
	"bundle repack":     {"bundle repack obs:ROOT obs:DEST", "按样本顺序或布局重新写出完整数据，先用 --dry-run 估算。", "preview-index samples layout order shard-mib dry-run", "bundle repack obs:training/v1 obs:training/v2 --order obs:orders/epoch1 --dry-run"},
	"prefetch":          {"prefetch ROOT [PATH...]", "预取相对路径，目录以 / 结尾，只预热目录项。省略路径看缓存统计。", "path files-from range wait", "prefetch /public/training/v1 scene/frame.jpg"},
	"bundle verify":     {"bundle verify ROOT", "核对索引、采样页、文件统计和全部分片身份。", "checksum-data", "bundle verify training/v1"},
	"tar":               {"tar -caf 归档 目录", "tar -xf 归档 -C 新目录\n创建按后缀选择 .tar、.tar.zst (.tzst)、.tar.gz (.tgz)、.tar.xz (.txz)、.tar.bz2 (.tbz2/.tbz)。解包自动识别。\n-c 创建，-x 解包，-a 自动压缩，-f 指定归档，-C 指定目录。可用 -cf、--zstd -cf、-czf、-cJf、-cjf。\n至少一端为 OBS，省略前缀时默认 OBS。默认保留顶层目录，用 -C 目录 . 只打包内容。\n保留普通文件修改时间。写入新路径，解包逐文件可见，失败可能留下部分文件。保持两端不变重跑，压缩流可能从头读取。解包预演读取整个归档。", "extract dry-run abort stdout jobs", "tar -caf local:./images.tar.gz obs:images"},
	"mount":             {"mount [obs:目录 本地空目录 [--time obs|original]]", "Linux 只读挂载。无参数列出个人挂载及时间模式。obs:/ 查看站点，obs:. 仅挂自己的目录。\n  bucketport --profile east mount obs:. ~/east --time original\n  bucketport unmount ~/obs\n  默认显示 OBS 最后修改时间。original 优先原始修改时间，缺失时使用 OBS 时间。bundle 文件始终使用索引时间。\n  使用免交互 SSH。程序可按路径读取，浏览、同步和备份推荐直接用 Bucketport 命令。", "cache-mib prefetch-jobs socket time", "--host my-site mount obs:/ ~/obs"},
	"unmount":           {"unmount DIRECTORY", "卸载本用户创建的 Bucketport 挂载。", "", "unmount ~/obs"},
	"shell":             {"shell", "进入交互终端，复用同一控制连接。", "", "--host my-site shell"},
	"pwd":               {"pwd", "显示 local 和 obs 工作目录。", "", "pwd"},
	"cd":                {"cd [DIR]", "切换工作目录。两边互相独立，pwd 查看两边。无参数回到 OBS 家目录。", "", "cd /public"},
	"du":                {"du [DIR]", "统计大小和数量。本地统计普通文件，OBS 统计对象，bundle 统计逻辑文件。", "max-depth", "du --max-depth 1 ."},
	"ls":                {"ls [PATH] [--time obs|original|both]", "浏览本身份可见的目录。[bundle] 目录内只读。\n  obs 显示对象最后修改时间。original 和 both 会逐个查询普通对象的原始时间。缺失显示 -。", "refresh limit cursor shards time", "ls /public --time obs"},
	"checksum":          {"checksum OBS", "分块读取指定对象并计算 SHA-256，返回实际读取的身份。", "etag version-id", "checksum runs/output.bin --json"},
	"stat":              {"stat PATH", "查看文件或目录的属性，区分原始修改时间与 OBS 最后修改时间。", "", "stat runs/log.txt"},

	"sync": {"sync SOURCE DESTINATION", "单向维护目录副本。OBS 之间整包同步保留 bundle，--expand 可展开。\n  默认按大小和修改时间判断是否更新，保留目标独有文件。目标 bundle 有独有项时会停止。\n  源目录末尾 / 表示只同步内容，省略 / 会带上目录名。分批导入不要加 --delete。", "size-only ignore-existing delete dry-run jobs record check-record checksum expand allow-relay exclude", "sync local:./project/ obs:project/ --dry-run"},

	"link": {"link OBS", "生成单个文件的 HTTPS 下载链接。请在 30 分钟内用浏览器开始下载，IAM 限时较短时以显示的到期时间为准。", "", "link /public/datasets/sample.tar"},

	"cp": {"cp SOURCE TARGET", "上传、下载或在 OBS 内复制。跨空间写明两端，已有目录下保留源名。\n  cp -r local:./images/. obs:data/ 仅复制目录内容。冲突时询问，非交互默认拒绝覆盖。\n  OBS 之间保留完整 bundle，展开加 --expand。跨入口见 help transfer。\n  在系统终端可直接上传程序输出，见 help stream。\n    bucketport cp --exec obs:images/env.tar -- docker save env:dev", "recursive overwrite dry-run jobs exec stdin sha256 verify trust-eof expand allow-relay", "cp local:./notes.txt obs:notes.txt"},

	"mv":              {"mv SOURCE TARGET", "同一受管站点移动整个 bundle 只改元数据。其他移动先复制、核验再清理源。同名非空目录不合并。\n  请保持两端稳定，中断后重跑原命令。重复同步或分批导入请用 sync。", "overwrite dry-run jobs allow-relay", "mv obs:old obs:new"},
	"rm":              {"rm [-r] [local:|obs:]路径", "删除文件，目录加 -r。省略前缀时操作 OBS。删除本地文件必须写 local:。\n本地路径在运行命令的机器上解析。符号链接只删除链接本身。bundle 仅可整份删除。\n递归删除会在交互终端确认。脚本和 --json 不询问。中断后已删除的内容无法自动恢复。\n先用 --dry-run 核对路径、数量和大小。", "recursive dry-run", "rm -r local:./old --dry-run"},
	"view":            {"view files|shards", "在当前 bundle 中切换文件或分片视图（交互 shell）。", "", "view files"},
	"cleanup":         {"cleanup [--dry-run | --yes] [--include-imports]", "清理当前入口下自己的中断任务和临时文件，保留活动任务和已发布文件。默认保留未收齐的分卷导入。\n  终端询问后执行，脚本和 --json 默认只预览。用 --dry-run 查看后台回收和无法核验的记录。\n  站点管理员可用 --system --all 或 --system --older-than 30d。", "dry-run yes include-imports system all older-than", "cleanup --dry-run"},
	"pending":         {"pending [show ID | discard ID]", "查看本机断点和同一站点账户登记的云端任务。可续传的任务用原命令恢复。discard 清理断点和未发布分段，保留已经发布的文件。移动操作不会回滚。", "", "pending"},
	"pending show":    {"pending show ID", "查看任务进度和恢复方式。跨设备查看缺卷用 pending show obs:目标。", "", "pending show ID"},
	"pending discard": {"pending discard ID", "取消未完成传输，清理对应临时数据。放弃未发布的分卷导入用 pending discard obs:目标。已发布的文件和已经完成的移动保持原状。", "", "pending discard ID"},

	"config":             {"config ACTION", "设置当前客户机的默认入口与个人直传并发。", "", "config default"},
	"config default":     {"config default [--profile NAME | --host SSH_ALIAS]", "查看或保存当前客户机的默认连接。", "", "config default --host obs-site"},
	"config jobs":        {"config jobs [N]", "查看或设置个人和 SSH 客户机的直传并发。", "", "config jobs 8"},
	"status":             {"status", "查看当前身份、路径、组共享权限与传输并发。", "", "--profile system status"},
	"profile":            {"profile ACTION", "管理个人 OBS 空间。", "", "profile list"},
	"profile add":        {"profile add NAME --region REGION --root obs://BUCKET/PREFIX/ --credential REF", "登记个人空间，同名配置将更新。", "region root credential home", "profile add east --region cn-east-4 --root obs://example/work/ --credential mykey"},
	"profile list":       {"profile list", "列出本机配置的个人空间。", "", "profile list --json"},
	"profile show":       {"profile show NAME", "查看区域、桶、前缀、家目录和凭据引用。", "", "profile show east --json"},
	"profile remove":     {"profile remove NAME", "删除个人空间配置。", "", "profile remove east"},
	"profile export":     {"profile export FILE", "导出个人空间定义。默认入口和凭据路径属于各客户机。", "", "profile export profiles.json"},
	"profile import":     {"profile import FILE", "导入个人空间定义。", "", "profile import profiles.json"},
	"credential":         {"credential ACTION", "管理当前用户的凭据引用。", "", "help credential bind"},
	"credential bind":    {"credential bind REF --file CSV", "将引用绑定到当前用户的 AK/SK 文件。", "file", "credential bind mykey --file ./keys.csv"},
	"site":               {"site ACTION", "管理当前 Linux 机器上的共享站点。", "", "site limits"},
	"site configure":     {"site configure --region REGION --root URI --credentials-file CSV --admins LOGIN[,LOGIN]", "配置站点身份和准入范围。按 Linux 组共享目录见管理手册的 shares 配置。", "region root credentials-file admins members", "site configure --help"},
	"site usage":         {"site usage [obs:/目录]", "站点 root 查询已缓存的逻辑用量估算。", "", "site usage --json"},
	"site usage refresh": {"site usage refresh [obs:/目录]", "手动校准一个空间或全站，列举 OBS 对象会产生请求。", "", "site usage refresh obs:/public"},
	"site limits":        {"site limits", "查看本机站点已生效的限额与占用。", "", "site limits --json"},
	"site limits set":    {"site limits set [--per-command N --per-user N --total N --control-uid N --control-total N]", "设置站点直传和控制请求限额，重启服务生效。", "per-command per-user total control-uid control-total", "site limits set --per-command 4 --per-user 8 --total 32"},
	"completion":         {"completion bash|zsh|powershell", "输出指定命令行的补全脚本。", "", "completion bash"},
	"version":            {"version", "显示版本。", "", "version"},
	"help":               {"help [COMMAND [ACTION]]", "查看命令的说明和示例。", "", "help profile add"},
	"install":            {"install --user|--system", "安装程序、补全和相应服务文件。", "user system", "install --user"},
	"uninstall":          {"uninstall --user|--system", "卸载程序，保留配置。", "user system dry-run", "uninstall --user --dry-run"},
	"purge":              {"purge --user|--system", "清除相应范围内由安装器管理的程序、配置和本地状态。", "user system dry-run checkpoints-only", "purge --user --dry-run"},
	"members":            {"members export|recover|import FILE", "管理站点 UID 绑定。recover 从 OBS 生成待核对的恢复清单。", "", "members export bindings.json"},
	"service":            {"service ACTION --user|--system", "管理 Linux 服务。", "user system", "service status --system"},
	"bridge":             {"bridge", "SSH 控制通道入口。", "", "bridge --help"},
	"serve":              {"serve --user|--system", "启动服务前台进程。", "user system", "serve --system"},
	"exit":               {"exit", "退出交互 shell。也可以在空行按 Ctrl+D。", "", "exit"}, "quit": {"quit", "退出交互 shell。也可以在空行按 Ctrl+D。", "", "quit"},
}

func obsOnlyFlag(key, flag string) bool {
	return key == "ls" && slices.Contains([]string{"refresh", "cursor", "shards"}, flag) || key == "cat" && flag == "jobs"
}
func optionHint(key, flag string) string {
	if key == "mount" && flag == "time" {
		return "obs（默认）或 original。original 需逐文件查询 HEAD，大目录遍历可能明显变慢"
	}
	h := flagHints[flag]
	if obsOnlyFlag(key, flag) {
		return h + "（仅 OBS）"
	}
	return h
}
func init() {
	for name, roles := range pathsFor {
		if len(roles) != 1 || roles[0] != browsePath {
			continue
		}
		d := commands[name]
		example := "local:./README.md"
		if name == "cd" || name == "du" || name == "ls" {
			example = "local:."
		}
		d.description += "\n  支持 obs: 和 local:，默认操作 OBS。例如 " + name + " " + example
		commands[name] = d
	}
	for _, op := range strings.Fields("enable disable start stop restart status") {
		commands["service "+op] = commandDoc{"service " + op + " --user|--system", "对指定安装范围执行服务操作 " + op + "。", "user system", "service " + op + " --system"}
	}
	for _, op := range strings.Fields("export import recover") {
		commands["members "+op] = commandDoc{"members " + op + " FILE", "按 UID 和站点校验绑定记录。", "", "members " + op + " bindings.json"}
	}
}

const valueFlags = "time older-than volumes exclude record check-record range sha256 preview-index lines max-depth host profile region root credential credentials-file file home admins members limit cursor shard-mib shard jobs per-command per-user total control-uid control-total path generation etag version-id layout order from files-from seed cache-mib prefetch-jobs socket"

func docKey(a []string) string {
	if len(a) == 0 {
		return ""
	}
	for n := min(len(a), 3); n > 1; n-- {
		key := strings.Join(a[:n], " ")
		if _, ok := commands[key]; ok {
			return key
		}
	}
	return a[0]
}

var flagHints = map[string]string{
	"time": "obs、original 或 both。查看原始时间会增加普通对象的 HEAD 请求",
	"yes":  "无需确认，立即清理", "include-imports": "包含未收齐的分卷导入", "all": "检查全站任务", "older-than": "仅处理闲置指定天数的任务，例如 30d",
	"allow-relay": "允许跨入口经本设备下载再上传，不落完整副本", "expand": "在 OBS 目标展开为普通目录", "volumes": "从 1 起的卷号，如 1-50,60,101-", "exclude": "排除相对路径或名称模式，可重复", "checksum": "回读两端等长文件并比较 SHA-256",
	"url-stdin": "从标准输入读一行链接，终端不回显，推荐用于签名链接", "verify": "发布后从 OBS 完整回读并比对 SHA-256", "sha256": "提供预期 SHA-256，发布前比对",
	"preview-index": "预演时导出候选布局区间到新文件",
	"lines":         "行数（-n）",
	"seed":          "按种子在全数据集重排采样清单，仅排序元数据",
	"range":         "文件内的起始字节,字节数", "files-from": "每行一个相对路径的本地 UTF-8 文件", "samples": "额外将完整匹配组登记为训练样本", "layout": "本地模板或清单，见 help layout", "order": "OBS 采样清单", "from": "本地 JSONL 清单", "wait": "等到预取完成", "checksum-data": "回读全部分片", "cache-mib": "驻留数据缓存 MiB", "prefetch-jobs": "后台并发数", "socket": "本机预取套接字",
	"max-depth":       "0 仅显示总计（默认），1 同时按大小列出一级子目录",
	"size-only":       "同大小即跳过。会遗漏等长更新，如模型权重",
	"ignore-existing": "已有文件全部跳过，不证明内容一致",
	"delete":          "传输全部成功后删除目标独有项，先用 --dry-run 检查",
	"record":          "将本批文件及处理结果写到新的 local:文件",
	"extract":         "解包到新目录（-x），只接受普通文件和目录",
	"check-record":    "只读复核记录中的目标身份，跳过项不算已核验", "stdout": "输出原始 tar 流，仅限系统终端，不支持续传",
	"exec": "上传 -- 后的程序输出，成功退出才发布", "stdin": "接收标准输入，需 --sha256 或 --trust-eof", "trust-eof": "明确接受输入结束即代表内容完整", "abort": "清理本次任务的断点及未完成的分段", "recursive": "递归处理目录（-r）", "jobs": "文件和分段共用的并发上限", "overwrite": "覆盖目标", "remove-source": "上传核验成功后删除本地源",
	"refresh": "刷新目录列表", "limit": "OBS 每页条数，local 只列前 N 项", "cursor": "下一页标识", "shards": "查看 bundle 数据分片", "shard-mib": "每个分片的目标大小（MiB）",
	"shard": "从 1 起的分片号", "path": "清单中的相对路径，可多次指定", "list": "仅查看目录与成员清单", "dry-run": "只读预演", "generation": "明确停用的 bundle 代号", "etag": "期望读取的对象 ETag", "version-id": "指定保留的对象版本", "checkpoints-only": "仅清理本地传输断点",
	"file": "当前用户的 AK/SK CSV", "per-command": "本站本机每条命令的直传上限", "per-user": "同一 UID 的本站本机直传上限", "total": "本站本机所有 UID 的直传总上限", "control-uid": "每 UID 的站点在途控制请求上限", "control-total": "站点在途控制请求总上限",
	"region": "OBS 区域", "root": "OBS 桶和授权前缀", "credential": "凭据引用", "credentials-file": "本机 AK/SK CSV", "home": "个人空间的稳定目录名",
	"admins": "逗号分隔的管理员登录名", "members": "允许连接的登录名", "system": "Linux 系统范围", "user": "当前用户范围",
}

func printHelp(w io.Writer, a []string, inShell bool) error {
	if len(a) > 0 && a[0] == "help" {
		a = a[1:]
	}
	if len(a) == 0 {
		if inShell {
			return welcome(w)
		}
		_, e := fmt.Fprint(w, usage)
		return e
	}
	if len(a) == 1 {
		if a[0] == "all" {
			return printCommandGroups(w, inShell)
		}
		if ok, e := showGuide(w, a[0], inShell); ok {
			return e
		}
	}
	key := docKey(a)
	d, ok := commands[key]
	if !ok {
		return fail("unknown command %q", key)
	}
	prefix := "bucketport "
	example := d.example
	inside := inShell && (shellOnly(key) || key == "help" || (key != "shell" && sessionCommand(key)))
	if inside {
		prefix = ""
	}
	if key == "shell" {
		shortcuts := "\n  ←/→ 移动    Ctrl+←/→、Alt+B/F 跳词    Ctrl+A/E 行首、行尾\n  Ctrl+W 删除前一段    Ctrl+U/K 删到行首、行尾    Ctrl+Y 粘回\n  Tab 补全    ↑/↓ 历史    Ctrl+R 搜索    Ctrl+L 清屏\n  Ctrl+C 取消输入或中断任务    空行 Ctrl+D 退出"
		if inShell {
			_, err := fmt.Fprintln(w, "交互快捷键"+shortcuts)
			return err
		}
		d.description += shortcuts
	}
	if key == "rm" {
		d.description += "\n  " + prefix + "rm obs:old.txt\n  " + prefix + "rm -r obs:old --dry-run"
	}
	if key == "tar" {
		d.flags = "dry-run abort jobs"
		for _, cmd := range []string{"tar -caf obs:images.tar.zst local:./images", "tar -caf obs:exports/images.tar -C obs:images .", "tar -xf obs:images.tar.zst -C local:./restored", "tar -xf local:./images.tar.xz -C obs:restored", "tar -xf obs:images.tar.bz2 -C obs:restored --dry-run"} {
			d.description += "\n  " + prefix + cmd
		}
		if inside {
			d.description += "\n  管道输出请在系统终端运行 bucketport help tar"
		} else {
			d.description += "\n  bucketport tar --zstd -cf - obs:images > images.tar.zst\n  管道请启用 pipefail 并检查退出状态，中断后需重新导出。"
		}
	}
	if key == "bundle create" {
		d.description += "\n  首批直接创建。后续只增加新文件，同名同内容跳过，不同内容停止。\n  " + prefix + "bundle append local:./batch-02 obs:training/v1\n  bundle replace 完整替换。清理本地数据前请核对回执并执行 bundle verify。"
	}
	if inside {
		if key == "cp" {
			d.description, _, _ = strings.Cut(d.description, "在系统终端")
			d.description = strings.TrimSpace(d.description) + "\n  上传程序输出请在系统终端执行，见 help stream。"
			d.flags = "recursive overwrite jobs dry-run"
		}
		if key == "status" {
			example = "status"
		} else if key == "help" {
			example = "help cp"
		}
	} else if inShell {
		fmt.Fprintln(w, "在系统终端中执行下列命令。")
	}
	fmt.Fprintf(w, "%s%s\n%s\n", prefix, d.usage, d.description)
	var children []string
	for k := range commands {
		if strings.HasPrefix(k, key+" ") {
			children = append(children, strings.TrimPrefix(k, key+" "))
		}
	}
	if len(children) > 0 {
		slices.Sort(children)
		fmt.Fprintln(w, strings.Join(children, "  "))
	}
	if shellOnly(key) && !inside {
		fmt.Fprintf(w, "  在 bucketport shell 内执行 %s\n", d.example)
		return nil
	}
	if !inside && sessionCommand(key) {
		fmt.Fprintln(w, "  在启动命令或 shell 时选用 --host SSH_ALIAS 或 --profile ALIAS。")
	} else if personalService(key) {
		fmt.Fprintln(w, "  --user 可配合 --profile ALIAS 选择个人服务管理的空间。")
	}
	if d.flags != "" {
		var rows textRows
		for _, f := range strings.Fields(d.flags) {
			rows = append(rows, [2]string{"--" + f, optionHint(key, f)})
		}
		if e := rows.print(w); e != nil {
			return e
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintf(w, "  %s%s\n", prefix, example)
	return nil
}
func shellOnly(key string) bool {
	return key == "cd" || key == "view" || key == "exit" || key == "quit"
}
func sessionCommand(key string) bool {
	return key == "shell" || strings.HasPrefix(key, "pending ") || strings.HasPrefix(key, "bundle ") || strings.HasPrefix(key, "object ") || slices.Contains(strings.Fields(fileCommands), key)
}

func personalService(key string) bool {
	return key == "serve" || key == "service enable" || key == "service start" || key == "service restart"
}

func validateFlags(a []string, o options, topLevel bool) error {
	key := docKey(a)
	d, ok := commands[key]
	if !ok {
		return fail("unknown command %q", key)
	}
	allowed := strings.Fields(d.flags + " json help version")
	if topLevel && (sessionCommand(key) || key == "mount" || key == "unmount" || key == "config default") {
		allowed = append(allowed, "host", "profile")
	} else if topLevel && personalService(key) && o.b["user"] && !o.b["system"] {
		allowed = append(allowed, "profile")
	}
	for _, k := range []string{"host", "profile"} {
		if v, ok := o.v[k]; ok && v == "" {
			return fail("--%s requires a non-empty value", k)
		}
	}
	if o.v["host"] != "" && o.v["profile"] != "" {
		return fail("choose one of --host and --profile")
	}
	for f := range o.b {
		if !slices.Contains(allowed, f) {
			return fail("--%s does not apply to %s", f, key)
		}
	}
	if mode, ok := o.v["time"]; ok && key == "ls" && mode != "obs" && mode != "original" && mode != "both" {
		return fail("--time 需要 obs、original 或 both")
	}
	if mode, ok := o.v["time"]; ok && key == "mount" {
		if mode != "obs" && mode != "original" {
			return fail("mount --time 需要 obs 或 original")
		}
		if len(a) == 1 {
			return fail("只能在创建挂载时指定 --time")
		}
	}
	for f := range o.v {
		if !slices.Contains(allowed, f) {
			return fail("--%s does not apply to %s", f, key)
		}
	}
	return nil
}

func printCommandGroups(w io.Writer, shell bool) error {
	var rows textRows
	for _, g := range []struct {
		name, words string
		terminal    bool
	}{
		{"浏览", "pwd ls du stat cat less head tail checksum", false},
		{"传输", "cp mv sync fetch cleanup pending", false},
		{"管理", "mkdir rmdir rm link tar", false},
		{"小文件与训练", "bundle prefetch", false},
		{"连接", "status", false},
		{"交互终端", "cd view exit quit", false},
		{"终端命令", "shell mount unmount profile credential config", true},
		{"系统与安装", "install uninstall purge service site members completion version", true},
		{"自动化", "object", false},
		{"使用说明", "help", false},
	} {
		if shell && g.terminal {
			continue
		}
		rows = append(rows, [2]string{g.name, g.words})
	}
	if err := rows.print(w); err != nil {
		return err
	}
	_, err := fmt.Fprintln(w, "\n  help 命令名    选项和示例      help stream    直接上传程序输出\n  help training  训练读取        help python    Python 接入")
	return err
}
