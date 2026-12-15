package main

import (
	"fmt"
	"io"
	"slices"
	"strings"
)

type commandDoc struct{ usage, description, flags, example string }

var commands = map[string]commandDoc{
	"object":             {"object stat|checksum KEY", "操作单个物理 OBS 对象，适用于 OMS。", "", "object stat inputs/data.bin"},
	"object stat":        {"object stat KEY", "查看实际对象身份。", "", "object stat inputs/data.bin"},
	"object checksum":    {"object checksum KEY", "按预期身份流式回读实际对象。", "etag version-id", "object checksum inputs/data.bin"},
	"dataset":            {"dataset ACTION", "制作、浏览和预取训练数据。", "", "help dataset create"},
	"dataset create":     {"dataset create LOCAL_DIR|TAR|obs:PATH DEST", "从目录或 tar、tar.zst 构建只读训练布局。", "layout shard-mib dry-run abort", "dataset create ./images training/v1 --layout layout.json"},
	"dataset show":       {"dataset show ROOT", "查看布局、内容版本和本机训练挂载路径。", "", "dataset show training/v1"},
	"dataset samples":    {"dataset samples ROOT [--order ORDER]", "输出含版本头的 JSONL 采样清单。", "order", "dataset samples training/v1"},
	"dataset save-order": {"dataset save-order ROOT DEST [--from FILE] [--seed SEED]", "仅发布采样记录，可使用记录了实际帧号的 JSONL。", "from seed", "dataset save-order training/v1 orders/epoch1 --from epoch.jsonl"},
	"dataset repack":     {"dataset repack ROOT DEST", "按样本顺序或布局重新写出完整数据，先用 --dry-run 估算。", "layout order shard-mib dry-run", "dataset repack training/v1 training/v2 --order orders/epoch1 --dry-run"},
	"dataset prefetch":   {"dataset prefetch ROOT PATH...", "按相对路径或清单预取文件到本机共享缓存。", "path files-from wait", "dataset prefetch /public/training/v1 scene/frame.jpg"},
	"dataset verify":     {"dataset verify ROOT", "核对索引、采样页、文件统计和全部分片身份。", "checksum-data", "dataset verify training/v1"},
	"tar":                {"tar REMOTE_DIR REMOTE.tar", "将普通 OBS 目录打成可下载的标准 tar。", "abort", "tar images exports/images.tar"},
	"mount":              {"mount DIRECTORY", "启动 Linux 站点只读 FUSE 挂载。", "cache-mib prefetch-jobs socket", "mount /mnt/bucketport --cache-mib 4096"},
	"shell":              {"shell", "进入交互终端，复用同一控制连接。", "", "--host my-site shell"},
	"pwd":                {"pwd", "显示当前 OBS 虚拟目录。", "", "pwd"},
	"cd":                 {"cd [REMOTE_DIR]", "切换目录，省略路径返回自己的家目录。", "", "cd /public"},
	"du":                 {"du [REMOTE_DIR]", "统计目录内当前可见 OBS 对象的总字节数和对象数，省略路径时统计当前目录。", "max-depth", "du --max-depth 1 ."},
	"ls":                 {"ls [REMOTE_DIR]", "浏览本身份可见的目录。归档根默认显示实际分片。", "refresh limit cursor shards", "ls /public"},
	"checksum":           {"checksum REMOTE", "分块读取指定对象并计算 SHA-256，返回实际读取的身份。", "etag version-id", "checksum runs/output.bin --json"},
	"stat":               {"stat REMOTE", "查看对象大小和身份。", "", "stat runs/log.txt"},
	"put":                {"put LOCAL REMOTE", "上传单个文件，-r 上传目录。默认保留源文件，--remove-source 在核验后清理。", "recursive overwrite remove-source jobs", "put -r ./runs runs"},
	"get":                {"get REMOTE LOCAL", "下载单个文件，-r 下载目录。已有不同内容的目标需要显式覆盖。", "recursive overwrite jobs", "get -r runs/exp01 ./exp01"},
	"pack":               {"pack REMOTE_DIR REMOTE.tar [--abort]", "将 OBS 目录流式打成同一空间内的单个未压缩 tar。中断后重复原命令续传。", "abort", "pack /public/datasets/example exports/example.tar"},
	"link":               {"link REMOTE", "生成单个文件的 HTTPS 下载链接。请在 30 分钟内用浏览器开始下载，IAM 限时较短时以显示的到期时间为准。", "", "link /public/datasets/sample.tar"},
	"cp":                 {"cp SOURCE TARGET", "在 OBS 上复制对象或整个前缀。", "recursive overwrite", "cp notes.txt notes-copy.txt"},
	"mv":                 {"mv SOURCE TARGET", "移动 OBS 对象，递归移动可用相同参数重试。", "recursive overwrite", "mv old.txt new.txt"},
	"rm":                 {"rm REMOTE", "删除对象或整个前缀。归档按整份回收。", "recursive", "rm -r old-snapshot"},
	"archive":            {"archive LOCAL_DIR REMOTE_DIR", "流式归档普通文件和空目录。交互时核验发布后可选择清理源。", "shard-mib overwrite remove-source", "archive ./dataset snapshots/v1"},
	"restore":            {"restore ARCHIVE [LOCAL_DIR]", "--list 查看清单。可重复 --path 选择成员，--dry-run 只读预演，--shard 按片恢复。", "list path shard dry-run overwrite", "restore snapshots/v1 ./out --path train --dry-run"},
	"verify":             {"verify ARCHIVE", "流式核验归档分片的 SHA-256。", "shard", "verify snapshots/v1 --shard 1"},
	"retire":             {"retire ARCHIVE --generation ID", "在上传和恢复任务已停用的操作窗口，显式回收指定非当前代。先用 --dry-run 列出对象。", "generation dry-run", "retire snapshots/v1 --generation ID --dry-run"},
	"view":               {"view files|shards", "在当前归档切换清单只读视图或实际分片视图（交互 shell）。", "", "view files"},
	"abort-put":          {"abort-put LOCAL REMOTE", "从当前客户端的断点记录取消未完成的上传。", "", "abort-put large.bin large.bin"},
	"archive-abort":      {"archive-abort LOCAL_DIR REMOTE_DIR", "放弃本机记录的归档或未完成清理。", "", "archive-abort ./dataset snapshots/v1"},
	"config":             {"config ACTION", "设置当前客户机的默认入口与个人直传并发。", "", "config default"},
	"config default":     {"config default [--profile NAME | --host SSH_ALIAS]", "查看或保存当前客户机的默认连接。", "", "config default --host obs-site"},
	"config jobs":        {"config jobs [N]", "查看或设置个人和 SSH 客户机的直传并发。", "", "config jobs 8"},
	"status":             {"status", "查看实际连接、身份来源、虚拟路径及传输并发。", "", "--profile system status"},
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
	"site configure":     {"site configure --region REGION --root URI --credentials-file CSV --admins LOGIN[,LOGIN]", "配置系统站点身份及访问范围。", "region root credentials-file admins members", "site configure --help"},
	"site limits":        {"site limits", "查看本机站点已生效的限额与占用。", "", "site limits --json"},
	"site limits set":    {"site limits set [--per-command N --per-user N --total N --control-uid N --control-total N]", "设置站点直传和控制请求限额，重启服务生效。", "per-command per-user total control-uid control-total", "site limits set --per-command 4 --per-user 8 --total 32"},
	"completion":         {"completion bash|zsh|powershell", "输出指定命令行的补全脚本。", "", "completion bash"},
	"version":            {"version", "显示版本。", "", "version"},
	"help":               {"help [COMMAND [ACTION]]", "查看命令的说明和示例。", "", "help profile add"},
	"install":            {"install --user|--system", "安装程序、补全和相应服务文件。", "user system", "install --user"},
	"uninstall":          {"uninstall --user|--system", "卸载程序，保留配置。", "user system dry-run", "uninstall --user --dry-run"},
	"purge":              {"purge --user|--system", "清除相应范围内由安装器管理的程序、配置和本地状态。", "user system dry-run checkpoints-only", "purge --user --dry-run"},
	"members":            {"members export|import FILE", "管理员管理站点 UID 绑定。", "", "members export bindings.json"},
	"service":            {"service ACTION --user|--system", "管理 Linux 服务。", "user system", "service status --system"},
	"bridge":             {"bridge", "SSH 控制通道入口。", "", "bridge --help"},
	"serve":              {"serve --user|--system", "启动服务前台进程。", "user system", "serve --system"},
	"exit":               {"exit", "退出交互 shell。", "", "exit"}, "quit": {"quit", "退出交互 shell。", "", "quit"},
}

func init() {
	for _, op := range strings.Fields("enable disable start stop restart status") {
		commands["service "+op] = commandDoc{"service " + op + " --user|--system", "对指定安装范围执行服务操作 " + op + "。", "user system", "service " + op + " --system"}
	}
	for _, op := range strings.Fields("export import") {
		commands["members "+op] = commandDoc{"members " + op + " FILE", "按 UID 和站点校验绑定记录。", "", "members " + op + " bindings.json"}
	}
}

const valueFlags = "max-depth host profile region root credential credentials-file file home admins members limit cursor shard-mib shard jobs per-command per-user total control-uid control-total path generation etag version-id layout order from files-from seed cache-mib prefetch-jobs socket"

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
	"seed":       "按种子在全数据集重排采样清单，仅排序元数据",
	"files-from": "每行一个相对路径的本地 UTF-8 文件", "layout": "本地布局规则 JSON", "order": "远端采样清单", "from": "本地 JSONL 清单", "wait": "等到预取完成", "checksum-data": "回读全部分片", "cache-mib": "驻留数据缓存 MiB", "prefetch-jobs": "后台并发数", "socket": "本机预取套接字",
	"max-depth": "0 仅显示总计（默认），1 同时按大小列出一级子目录",
	"abort":     "取消这次打包并回收未完成的分段", "recursive": "递归处理目录（-r）", "jobs": "同时工作的文件数", "overwrite": "覆盖目标", "remove-source": "上传核验成功后删除本地源",
	"refresh": "刷新目录列表", "limit": "每页条数", "cursor": "下一页标识", "shards": "查看归档实际分片", "shard-mib": "每个分片的目标大小（MiB）",
	"shard": "从 1 起的分片号", "path": "清单中的相对路径，可多次指定", "list": "仅查看目录与成员清单", "dry-run": "只读预演", "generation": "明确停用的归档代号", "etag": "期望读取的对象 ETag", "version-id": "指定保留的对象版本", "checkpoints-only": "仅清理本地传输断点",
	"file": "当前用户的 AK/SK CSV", "per-command": "本站本机每条命令的直传上限", "per-user": "同一 UID 的本站本机直传上限", "total": "本站本机所有 UID 的直传总上限", "control-uid": "每 UID 的站点在途控制请求上限", "control-total": "站点在途控制请求总上限",
	"region": "OBS 区域", "root": "OBS 桶和授权前缀", "credential": "凭据引用", "credentials-file": "本机 AK/SK CSV", "home": "个人空间的稳定目录名",
	"admins": "逗号分隔的管理员登录名", "members": "允许连接的登录名", "system": "Linux 系统范围", "user": "当前用户范围",
}

const shellHelp = "cd 切换目录   ls 列目录   du [目录] 查大小\n" +
	"put -r ./dir dir 上传目录   get -r dir ./dir 下载目录\n" +
	"tar dir dir.tar 将 OBS 目录打成 tar   link dir.tar 生成下载链接\n" +
	"cp 复制   mv 移动或改名   rm 删除   help 查看全部命令   exit 退出\n"

func printHelp(w io.Writer, a []string, inShell bool) error {
	if len(a) > 0 && a[0] == "help" {
		a = a[1:]
	}
	if len(a) == 0 {
		message := usage
		if inShell {
			message = shellHelp + "更多命令   " + fileCommands + " view   输入 help 命令名查看用法\n"
		}
		_, e := fmt.Fprint(w, message)
		return e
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
		if key == "status" {
			example = "status"
		} else if key == "help" {
			example = "help put"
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
		for _, f := range strings.Fields(d.flags) {
			fmt.Fprintf(w, "  --%-16s %s\n", f, flagHints[f])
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
	return key == "shell" || strings.HasPrefix(key, "dataset ") || strings.HasPrefix(key, "object ") || slices.Contains(strings.Fields(fileCommands), key)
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
	if topLevel && (sessionCommand(key) || key == "config default") {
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
	for f := range o.v {
		if !slices.Contains(allowed, f) {
			return fail("--%s does not apply to %s", f, key)
		}
	}
	return nil
}
