package main

import (
	"os"
	"path/filepath"
	"testing"
)

// kvmAt judges KVM by opening it read-write, as a VM would. Mutation: testing
// only that the path exists accepts a directory or an unreadable file.
func TestKVMAvailable(t *testing.T) {
	if kvmAt(filepath.Join(t.TempDir(), "missing")) {
		t.Fatal("a missing /dev/kvm was accepted")
	}
	if kvmAt(t.TempDir()) {
		t.Fatal("a directory was accepted as /dev/kvm")
	}
	f := filepath.Join(t.TempDir(), "kvm")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !kvmAt(f) {
		t.Fatal("a readable, writable /dev/kvm was refused")
	}
}
