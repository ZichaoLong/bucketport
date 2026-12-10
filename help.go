package main

import (
	"fmt"
	"io"
	"slices"
	"strings"
)

type commandDoc struct{ usage, description, flags, example string }

var commands = map[string]commandDoc{
	"shell":          {"shell", "进入交互终端，复用同一控制连接。", "", "--host my-site shell"},
	"pwd":            {"pwd", "显示当前 OBS 虚拟目录。", "", "pwd"},
	"cd":             {"cd [REMOTE_DIR]", "切换目录，省略路径返回自己的家目录。", "", "cd /public"},
	"ls":             {"ls [REMOTE_DIR]", "浏览本身份可见的目录。归档根默认显示实际分片。", "refresh limit cursor shards", "ls /public"},
	"stat":           {"stat REMOTE", "查看对象大小和身份。", "", "stat runs/log.txt"},
	"put":            {"put LOCAL REMOTE", "上传单个文件，-r 上传目录。默认保留源文件，--remove-source 在核验后清理。", "recursive overwrite remove-source jobs", "put -r ./runs runs"},
	"get":            {"get REMOTE LOCAL", "下载单个文件，-r 下载目录。已有不同内容的目标需要显式覆盖。", "recursive overwrite jobs", "get -r runs/exp01 ./exp01"},
	"cp":             {"cp SOURCE TARGET", "在 OBS 上复制对象或整个前缀。", "recursive overwrite", "cp notes.txt notes-copy.txt"},
	"mv":             {"mv SOURCE TARGET", "移动 OBS 对象，递归移动可用相同参数重试。", "recursive overwrite", "mv old.txt new.txt"},
	"rm":             {"rm REMOTE", "删除对象或整个前缀。归档按整份回收。", "recursive", "rm -r old-snapshot"},
	"archive":        {"archive LOCAL_DIR REMOTE_DIR", "流式归档普通文件和空目录。交互时核验发布后可选择清理源。", "shard-mib overwrite remove-source", "archive ./dataset snapshots/v1"},
	"restore":        {"restore ARCHIVE [LOCAL_DIR]", "--list 查看清单。可重复 --path 选择成员，--dry-run 只读预演，--shard 按片恢复。", "list path shard dry-run overwrite", "restore snapshots/v1 ./out --path train --dry-run"},
	"verify":         {"verify ARCHIVE", "流式核验归档分片的 SHA-256。", "shard", "verify snapshots/v1 --shard 1"},
	"retire":         {"retire ARCHIVE --generation ID", "在上传和恢复任务已停用的操作窗口，显式回收指定非当前代。先用 --dry-run 列出对象。", "generation dry-run", "retire snapshots/v1 --generation ID --dry-run"},
	"view":           {"view files|shards", "在当前归档切换清单只读视图或实际分片视图（交互 shell）。", "", "view files"},
	"abort-put":      {"abort-put LOCAL REMOTE", "从当前客户端的断点记录取消未完成的上传。", "", "abort-put large.bin large.bin"},
	"archive-abort":  {"archive-abort LOCAL_DIR REMOTE_DIR", "放弃本机记录的归档或未完成清理。", "", "archive-abort ./dataset snapshots/v1"},
	"config":         {"config ACTION", "管理本机配置、凭据引用和传输策略。", "", "help config"},
	"config add":     {"config add ALIAS --region REGION --root obs://BUCKET/PREFIX/ --credential REF", "添加个人区域别名。", "region root credential home", "config add east --region cn-east-4 --root obs://example/work/ --credential mykey"},
	"config bind":    {"config bind REF --credentials-file CSV", "将凭据引用绑定到本机私有 CSV 文件。", "credentials-file", "config bind mykey --credentials-file ./keys.csv"},
	"config site":    {"config site --region REGION --root URI --credentials-file CSV --admins LOGIN[,LOGIN]", "配置 Linux 系统站点身份及访问范围。", "region root credentials-file admins members home", "config site --help"},
	"config show":    {"config show", "查看个人别名和传输偏好。", "", "config show"},
	"config jobs":    {"config jobs N", "设置本机个人默认并发。受管机服从本机策略。", "", "config jobs 4"},
	"config limits":  {"config limits [--jobs N --per-uid N --total N --control-uid N --control-total N]", "管理员更新系统站点策略，重启服务生效。", "jobs per-uid total control-uid control-total", "config limits --jobs 4 --per-uid 8 --total 32"},
	"config status":  {"config status", "显示个人默认并发、本机生效的站点限额与活动数量。", "", "config status"},
	"config default": {"config default ALIAS", "选择默认连接。", "", "config default system"},
	"config remove":  {"config remove ALIAS", "删除本机个人别名。", "", "config remove east"},
	"config export":  {"config export FILE", "导出可移植配置。", "", "config export profiles.json"},
	"config import":  {"config import FILE", "导入个人别名。", "", "config import profiles.json"},
	"completion":     {"completion bash|zsh|powershell", "输出指定命令行的补全脚本。", "", "completion bash"},
	"version":        {"version", "显示版本。", "", "version"},
	"help":           {"help [COMMAND [ACTION]]", "查看命令的说明和示例。", "", "help config add"},
	"install":        {"install --user|--system", "安装程序、补全和相应服务文件。", "user system", "install --user"},
	"uninstall":      {"uninstall --user|--system", "卸载程序，保留配置。", "user system dry-run", "uninstall --user --dry-run"},
	"purge":          {"purge --user|--system", "清除相应范围内由安装器管理的程序、配置和本地状态。", "user system dry-run", "purge --user --dry-run"},
	"members":        {"members export|import FILE", "管理员管理站点 UID 绑定。", "", "members export bindings.json"},
	"service":        {"service ACTION --user|--system", "管理 Linux 服务。", "user system", "service status --system"},
	"bridge":         {"bridge", "SSH 控制通道入口。", "", "bridge --help"},
	"serve":          {"serve --user|--system", "启动服务前台进程。", "user system", "serve --system"},
	"exit":           {"exit", "退出交互 shell。", "", "exit"}, "quit": {"quit", "退出交互 shell。", "", "quit"},
}

func init() {
	for _, op := range strings.Fields("enable disable start stop restart status") {
		commands["service "+op] = commandDoc{"service " + op + " --user|--system", "对指定安装范围执行服务操作 " + op + "。", "user system", "service " + op + " --system"}
	}
	for _, op := range strings.Fields("export import") {
		commands["members "+op] = commandDoc{"members " + op + " FILE", "按 UID 和站点校验绑定记录。", "", "members " + op + " bindings.json"}
	}
}

const valueFlags = "host profile region root credential credentials-file home admins members limit cursor shard-mib shard jobs per-uid total control-uid control-total path generation"

func docKey(a []string) string {
	if len(a) == 0 {
		return ""
	}
	if len(a) > 1 {
		key := a[0] + " " + a[1]
		if _, ok := commands[key]; ok {
			return key
		}
	}
	return a[0]
}

var flagHints = map[string]string{
	"recursive": "递归处理目录（-r）", "jobs": "同时工作的文件数", "overwrite": "覆盖目标", "remove-source": "上传核验成功后删除本地源",
	"refresh": "刷新目录列表", "limit": "每页条数", "cursor": "下一页标识", "shards": "查看归档实际分片", "shard-mib": "每个 tar 分片的目标 MiB",
	"shard": "从 1 起的分片号", "path": "清单中的相对路径，可多次指定", "list": "仅查看目录与成员清单", "dry-run": "只读预演", "generation": "明确停用的归档代号",
	"per-uid": "同一 UID 的本机传输上限", "total": "整机传输上限", "control-uid": "每 UID 的站点在途控制请求上限", "control-total": "站点在途控制请求总上限",
	"region": "OBS 区域", "root": "OBS 桶和授权前缀", "credential": "凭据引用", "credentials-file": "本机 AK/SK CSV", "home": "个人空间的稳定目录名",
	"admins": "逗号分隔的管理员登录名", "members": "允许连接的登录名", "system": "Linux 系统范围", "user": "当前用户范围",
}

func printHelp(w io.Writer, a []string) error {
	if len(a) > 0 && a[0] == "help" {
		a = a[1:]
	}
	if len(a) == 0 {
		_, e := fmt.Fprint(w, usage)
		return e
	}
	key := docKey(a)
	d, ok := commands[key]
	if !ok {
		return fail("unknown command %q", key)
	}
	fmt.Fprintf(w, "bucketport %s\n%s\n", d.usage, d.description)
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
	if sessionCommand(key) {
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
	fmt.Fprintf(w, "  bucketport %s\n", d.example)
	return nil
}
func sessionCommand(key string) bool {
	return key == "shell" || slices.Contains(strings.Fields(fileCommands), key)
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
	if topLevel && sessionCommand(key) {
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
