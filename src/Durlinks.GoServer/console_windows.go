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

// enableUTF8Console switches the console code page to UTF-8.
// Chinese Windows defaults to cp936, so UTF-8 log output would be garbled;
// when start.bat is double-clicked the logs print into the window, hence the switch at startup.
// Without a console (running as a service, stdout redirected to a file) the call fails — ignore it.
func enableUTF8Console() {
	const cpUTF8 = 65001
	setOut := k32.NewProc("SetConsoleOutputCP")
	setIn := k32.NewProc("SetConsoleCP")
	_, _, _ = setOut.Call(uintptr(cpUTF8))
	_, _, _ = setIn.Call(uintptr(cpUTF8))
}

// detachConsole detaches the process from the current console.
// On Windows, closing a console window terminates every process still attached to it,
// so "close the cmd window and keep the service running" is only possible by detaching.
func detachConsole() bool {
	free := k32.NewProc("FreeConsole")
	r, _, _ := free.Call()
	return r != 0
}

// enableDetachedLogging writes logs to <baseDir>/logs/server.log when DURLINKS_DETACH=1.
// Once the console is detached and the window closed, console output is gone;
// this file is the only way to investigate afterwards.
func enableDetachedLogging(baseDir string) {
	if os.Getenv("DURLINKS_DETACH") == "" {
		return
	}
	dir := filepath.Join(baseDir, "logs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("日志目录创建失败（%v），后台运行后日志将不可见", err)
		return
	}
	// Older versions left a loose ACL; changing only the creation mode does not tighten
	// existing entries.
	if err := restrictPrivatePath(dir, 0o700); err != nil {
		log.Printf("日志目录权限收紧失败（%v），后台运行后日志将不可见", err)
		return
	}
	// Logs may contain operational troubleshooting info; only the current service account
	// may read/write them.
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
	// File first: after the console handle dies, MultiWriter still persists to disk first,
	// only reporting an error on stdout afterwards.
	log.SetOutput(io.MultiWriter(f, os.Stdout))
	log.Printf("日志同时写入 %s", f.Name())
}

// detachConsoleIfRequested detaches from the console after both ports are listening,
// so closing the cmd window does not stop the service (use stop.bat to stop it).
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
