//go:build !windows

package main

// enableUTF8Console only needs to switch the console code page on Windows; it is a no-op elsewhere.
func enableUTF8Console() {}

// enableDetachedLogging is only used in the Windows release package (logs are the only
// way to investigate after the window closes).
func enableDetachedLogging(string) {}

// detachConsoleIfRequested is only needed on Windows: on Linux/macOS, closing the
// terminal never stops a background process managed by systemd/nohup/setsid.
func detachConsoleIfRequested(func(string, ...any)) {}
