//go:build windows

package main

import (
	"os"
	"syscall"
	"time"
	"unsafe"
)

// parentProcessID returns the current process's parent PID (Windows uses a Toolhelp32 snapshot).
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

// processAlive checks whether the process is still running via a SYNCHRONIZE handle
// (without disturbing the target process).
func processAlive(pid uint32) bool {
	const synchronize = 0x00100000
	h, err := syscall.OpenProcess(synchronize, false, pid)
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	// WAIT_TIMEOUT = 0x102: the handle is not signaled yet, meaning the process is still running
	ev, _ := syscall.WaitForSingleObject(h, 0)
	return ev == 0x102
}

// watchParent watches the cmd.exe that launched the service: when the console window is
// closed, cmd exits first and the service follows within 1 second. This is what makes
// "close the window but leave the process running in the background" possible on Windows.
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
