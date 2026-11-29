//go:build !windows

package main

// enableUTF8Console 仅 Windows 需要切控制台代码页，其他平台是空操作。
func enableUTF8Console() {}

// enableDetachedLogging 只在 Windows 发布包里用（关窗后靠日志文件排查）。
func enableDetachedLogging(string) {}

// detachConsoleIfRequested 只在 Windows 上需要：Linux/macOS 下关终端本来就不会
// 结束已用 systemd/nohup/setsid 托管的后台进程。
func detachConsoleIfRequested(func(string, ...any)) {}
