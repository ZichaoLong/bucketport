//go:build !linux

package main

func mountCommand([]string, options, []string) error {
	return fail("原生挂载需要 Linux 和 FUSE3，可使用 cp 或 cat 读取")
}
func mountWorker([]string) error { return clientOnly() }
func ownMounts() mountList       { return nil }
