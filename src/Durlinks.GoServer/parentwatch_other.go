//go:build !windows

package main

// watchParent 仅在 Windows 需要（双击 start.bat 后关窗口要停服），其他平台由 systemd/终端负责。
func watchParent(quit chan<- struct{}, logf func(string, ...any)) {}
