//go:build !windows

package main

import "os"

// restrictPrivatePath 在类 Unix 系统上按位收紧文件 / 目录权限。
func restrictPrivatePath(path string, mode os.FileMode) error {
	return os.Chmod(path, mode)
}
