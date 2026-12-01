//go:build !windows

package main

import "os"

// restrictPrivatePath tightens file / directory permissions by mode bits on Unix-like systems.
func restrictPrivatePath(path string, mode os.FileMode) error {
	return os.Chmod(path, mode)
}
