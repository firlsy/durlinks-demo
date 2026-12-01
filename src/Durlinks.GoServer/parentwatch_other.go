//go:build !windows

package main

// watchParent is only needed on Windows (after double-clicking start.bat, closing the
// window must stop the service); other platforms delegate to systemd/the terminal.
func watchParent(quit chan<- struct{}, logf func(string, ...any)) {}
