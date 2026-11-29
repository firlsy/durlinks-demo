//go:build windows

package main

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"syscall"
)

var k32 = syscall.NewLazyDLL("kernel32.dll")

// enableUTF8Console 把控制台代码页切到 UTF-8。
// 中文 Windows 默认是 cp936，直接输出 UTF-8 的中文日志会变成乱码；
// 双击 start.bat 时日志就打在窗口里，所以启动时先切一次。
// 没有控制台（作为服务运行、stdout 重定向到文件）时调用会失败，忽略即可。
func enableUTF8Console() {
	const cpUTF8 = 65001
	setOut := k32.NewProc("SetConsoleOutputCP")
	setIn := k32.NewProc("SetConsoleCP")
	_, _, _ = setOut.Call(uintptr(cpUTF8))
	_, _, _ = setIn.Call(uintptr(cpUTF8))
}

// detachConsole 让进程脱离当前控制台。
// Windows 关闭控制台窗口时会结束所有仍附着在该控制台上的进程，
// 所以「关掉 cmd 窗口、服务继续跑」只能靠脱离控制台实现。
func detachConsole() bool {
	free := k32.NewProc("FreeConsole")
	r, _, _ := free.Call()
	return r != 0
}

// enableDetachedLogging 在 DURLINKS_DETACH=1 时把日志同时写进 <程序目录>/logs/server.log。
// 脱离控制台、窗口一关，控制台里的输出就没了，之后排查只能靠这个文件。
func enableDetachedLogging(baseDir string) {
	if os.Getenv("DURLINKS_DETACH") == "" {
		return
	}
	dir := filepath.Join(baseDir, "logs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("日志目录创建失败（%v），后台运行后日志将不可见", err)
		return
	}
	// 老版本留下的是宽松 ACL；只改创建模式不会收紧已有项。
	if err := restrictPrivatePath(dir, 0o700); err != nil {
		log.Printf("日志目录权限收紧失败（%v），后台运行后日志将不可见", err)
		return
	}
	// 日志里可能包含运维排障信息；只让当前服务账户可读写。
	logPath := filepath.Join(dir, "server.log")
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		log.Printf("日志文件打开失败（%v），后台运行后日志将不可见", err)
		return
	}
	if err := restrictPrivatePath(logPath, 0o600); err != nil {
		log.Printf("日志文件权限收紧失败（%v），后台运行后日志将不可见", err)
		_ = f.Close()
		return
	}
	// 文件放在前面：控制台句柄失效后 MultiWriter 仍会先落盘，只是随后在 stdout 上报错
	log.SetOutput(io.MultiWriter(f, os.Stdout))
	log.Printf("日志同时写入 %s", f.Name())
}

// detachConsoleIfRequested 在两个端口都监听成功后脱离控制台，
// 之后关闭 cmd 窗口不会结束服务（停服务用 stop.bat）。
func detachConsoleIfRequested(logf func(string, ...any)) {
	if os.Getenv("DURLINKS_DETACH") == "" {
		return
	}
	if !detachConsole() {
		logf("后台运行：脱离控制台失败，关闭本窗口会停止服务")
		return
	}
	logf("服务已转入后台运行，关闭本窗口不影响服务；停止请双击 stop.bat")
}
