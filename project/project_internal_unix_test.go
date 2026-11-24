// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build unix

package project

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestCopyRegularFile_RejectsFIFO(t *testing.T) {
	t.Parallel()

	srcDir := t.TempDir()
	fifoPath := filepath.Join(srcDir, "pipe")
	if err := syscall.Mkfifo(fifoPath, 0644); err != nil {
		t.Fatal(err)
	}

	dstDir := t.TempDir()
	dstFile := filepath.Join(dstDir, "pipe")
	if err := os.WriteFile(dstFile, []byte("keep"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := copyRegularFile(fifoPath, filepath.Join(dstDir, "direct")); err == nil || !strings.Contains(err.Error(), "non-regular") {
		t.Fatalf("copyRegularFile(fifo) = %v, want non-regular error", err)
	}

	if err := copyDirectoryTreeWithOverwrite(srcDir, dstDir); err == nil || !strings.Contains(err.Error(), "non-regular") {
		t.Fatalf("copyDirectoryTreeWithOverwrite(fifo) = %v, want non-regular error", err)
	}
	if got, err := os.ReadFile(dstFile); err != nil || string(got) != "keep" {
		t.Errorf("existing destination file should remain intact on non-regular error: got %q (err=%v)", string(got), err)
	}

	if err := linkDirectoryTreeWithOverwrite(srcDir, dstDir); err == nil || !strings.Contains(err.Error(), "non-regular") {
		t.Fatalf("linkDirectoryTreeWithOverwrite(fifo) = %v, want non-regular error", err)
	}
}
