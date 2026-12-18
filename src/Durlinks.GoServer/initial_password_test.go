package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// PostgreSQL mode leaves DB.path empty; the random initial admin password must
// still land in ./data/admin-initial-password.txt instead of being lost.
func TestWriteInitialPasswordPostgresFallback(t *testing.T) {
	t.Chdir(t.TempDir())
	d := &DB{pg: true}
	p := d.writeInitialPassword("test-pwd-123")
	if p == "" {
		t.Fatal("writeInitialPassword returned empty path in postgres mode")
	}
	body, err := os.ReadFile(filepath.Join("data", "admin-initial-password.txt"))
	if err != nil {
		t.Fatalf("read password file: %v", err)
	}
	if !strings.Contains(string(body), "test-pwd-123") {
		t.Fatalf("password file missing password: %q", body)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("password file permissions too open: %v", info.Mode().Perm())
	}
}
