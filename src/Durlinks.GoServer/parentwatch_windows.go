//go:build windows

package main

import (
	"os"
	"syscall"
	"time"
	"unsafe"
)

// parentProcessID 取当前进程的父进程 PID（Windows 用 Toolhelp32 快照）。
func parentProcessID() (uint32, error) {
	snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0, err
	}
	defer syscall.CloseHandle(snap)

	self := uint32(os.Getpid())
	var entry syscall.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for {
		if entry.ProcessID == self {
			return entry.ParentProcessID, nil
		}
		if err := syscall.Process32Next(snap, &entry); err != nil {
			return 0, err
		}
	}
}

// processAlive 用 SYNCHRONIZE 句柄判断进程是否还活着（不干扰目标进程）。
func processAlive(pid uint32) bool {
	const synchronize = 0x00100000
	h, err := syscall.OpenProcess(synchronize, false, pid)
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	// WAIT_TIMEOUT = 0x102：句柄还没信号，说明进程仍在运行
	ev, _ := syscall.WaitForSingleObject(h, 0)
	return ev == 0x102
}

// watchParent 盯住启动它的 cmd.exe：控制台窗口被关闭时 cmd 会先退出，
// 服务在 1 秒内跟着退出。Windows 下"关窗口但进程留在后台"就是靠这个兜住的。
func watchParent(quit chan<- struct{}, logf func(string, ...any)) {
	pid, err := parentProcessID()
	if err != nil {
		logf("窗口关闭自动停止：拿不到父进程 PID（%v），已跳过", err)
		return
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for range ticker.C {
		if !processAlive(pid) {
			logf("启动窗口已关闭，服务随之停止")
			select {
			case quit <- struct{}{}:
			default:
			}
			return
		}
	}
}
