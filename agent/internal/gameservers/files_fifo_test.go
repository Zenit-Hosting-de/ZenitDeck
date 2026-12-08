package gameservers

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestReadFileFIFODoesNotBlock: the instance user can replace a file the
// agent reads (e.g. the Steam app manifest) with a FIFO. readFile must fail
// at once instead of blocking until a writer opens it.
func TestReadFileFIFODoesNotBlock(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "steamapps"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "steamapps", "appmanifest_1.acf"), 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	ifs, err := openInstanceFS(dir, os.Getuid(), os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	defer ifs.Close()
	done := make(chan error, 1)
	go func() {
		_, err := ifs.readFile("steamapps/appmanifest_1.acf", 1024)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("FIFO read without error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("readFile blocked on a FIFO")
	}
}
