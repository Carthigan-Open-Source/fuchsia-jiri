// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package osutil

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCopyPathRecursive(t *testing.T) {
	srcDir := t.TempDir()
	dstDir := filepath.Join(t.TempDir(), "dst")

	// Create some files and subdirs in src.
	subDir := filepath.Join(srcDir, "sub")
	if err := os.Mkdir(subDir, 0755); err != nil {
		t.Fatal(err)
	}
	file1 := filepath.Join(srcDir, "file1")
	if err := os.WriteFile(file1, []byte("content1"), 0644); err != nil {
		t.Fatal(err)
	}
	file2 := filepath.Join(subDir, "file2")
	if err := os.WriteFile(file2, []byte("content2"), 0755); err != nil {
		t.Fatal(err)
	}
	// Symlink
	symlink := filepath.Join(srcDir, "link1")
	if err := os.Symlink("file1", symlink); err != nil {
		t.Fatal(err)
	}

	testTime := time.Date(2042, 7, 29, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(file2, testTime, testTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(subDir, testTime, testTime); err != nil {
		t.Fatal(err)
	}

	if err := CopyPath(srcDir, dstDir); err != nil {
		t.Fatalf("CopyPath failed: %v", err)
	}

	// Verify copy.
	if _, err := os.Stat(dstDir); os.IsNotExist(err) {
		t.Fatalf("Destination directory %s does not exist", dstDir)
	}
	c1, err := os.ReadFile(filepath.Join(dstDir, "file1"))
	if err != nil {
		t.Fatal(err)
	}
	if string(c1) != "content1" {
		t.Errorf("Expected content1, got %q", string(c1))
	}
	fi, err := os.Stat(filepath.Join(dstDir, "sub", "file2"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&0111 == 0 {
		t.Errorf("Expected executable permissions on file2")
	}
	if !fi.ModTime().Equal(testTime) {
		t.Errorf("Expected mtime %v, got %v for file2", testTime, fi.ModTime())
	}
	fiSub, err := os.Stat(filepath.Join(dstDir, "sub"))
	if err != nil {
		t.Fatal(err)
	}
	if !fiSub.ModTime().Equal(testTime) {
		t.Errorf("Expected mtime %v, got %v for subDir", testTime, fiSub.ModTime())
	}
	linkVal, err := os.Readlink(filepath.Join(dstDir, "link1"))
	if err != nil {
		t.Fatal(err)
	}
	if linkVal != "file1" {
		t.Errorf("Expected symlink to point to 'file1', got %q", linkVal)
	}
}

func TestCopyFile(t *testing.T) {
	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "src")
	dstFile := filepath.Join(tmpDir, "dst")

	if err := os.WriteFile(srcFile, []byte("file_content"), 0755); err != nil {
		t.Fatal(err)
	}

	testTime := time.Date(2042, 7, 29, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(srcFile, testTime, testTime); err != nil {
		t.Fatal(err)
	}

	if err := CopyFile(srcFile, dstFile); err != nil {
		t.Fatalf("CopyFile failed: %v", err)
	}

	content, err := os.ReadFile(dstFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "file_content" {
		t.Errorf("Expected file_content, got %q", string(content))
	}

	fi, err := os.Stat(dstFile)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&0111 == 0 {
		t.Errorf("Expected executable permissions on dstFile")
	}
	if !fi.ModTime().Equal(testTime) {
		t.Errorf("Expected mtime %v, got %v", testTime, fi.ModTime())
	}
}

func TestCopyPath(t *testing.T) {
	tmpDir := t.TempDir()

	// Test file copy via CopyPath
	srcFile := filepath.Join(tmpDir, "src_file")
	dstFile := filepath.Join(tmpDir, "dst_file")
	if err := os.WriteFile(srcFile, []byte("file"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := CopyPath(srcFile, dstFile); err != nil {
		t.Fatalf("CopyPath (file) failed: %v", err)
	}
	if _, err := os.Stat(dstFile); err != nil {
		t.Errorf("Expected dst_file to exist")
	}

	// Test dir copy via CopyPath
	srcDir := filepath.Join(tmpDir, "src_dir")
	dstDir := filepath.Join(tmpDir, "dst_dir")
	if err := os.Mkdir(srcDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "file"), []byte("dir_file"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := CopyPath(srcDir, dstDir); err != nil {
		t.Fatalf("CopyPath (dir) failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "file")); err != nil {
		t.Errorf("Expected dst_dir/file to exist")
	}

	// Test symlink copy via CopyPath
	srcLink := filepath.Join(tmpDir, "src_link")
	dstLink := filepath.Join(tmpDir, "dst_link")
	if err := os.Symlink("src_file", srcLink); err != nil {
		t.Fatal(err)
	}
	if err := CopyPath(srcLink, dstLink); err != nil {
		t.Fatalf("CopyPath (link) failed: %v", err)
	}
	linkVal, err := os.Readlink(dstLink)
	if err != nil {
		t.Fatal(err)
	}
	if linkVal != "src_file" {
		t.Errorf("Expected symlink to point to 'src_file', got %q", linkVal)
	}
}

func TestCopyFileSameFile(t *testing.T) {
	tmpDir := t.TempDir()
	file := filepath.Join(tmpDir, "file")
	if err := os.WriteFile(file, []byte("content"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := CopyFile(file, file); err == nil {
		t.Errorf("Expected error when copying file to itself, got nil")
	}
}

func TestCopyPathSameFile(t *testing.T) {
	tmpDir := t.TempDir()
	file := filepath.Join(tmpDir, "file")
	if err := os.WriteFile(file, []byte("content"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := CopyPath(file, file); err == nil {
		t.Errorf("Expected error when copying path to itself, got nil")
	}
}

func TestLinkPath(t *testing.T) {
	srcDir := t.TempDir()
	dstDir := filepath.Join(t.TempDir(), "dst")

	// Create some files and subdirs in src.
	subDir := filepath.Join(srcDir, "sub")
	if err := os.Mkdir(subDir, 0755); err != nil {
		t.Fatal(err)
	}
	file1 := filepath.Join(srcDir, "file1")
	if err := os.WriteFile(file1, []byte("content1"), 0644); err != nil {
		t.Fatal(err)
	}
	file2 := filepath.Join(subDir, "file2")
	if err := os.WriteFile(file2, []byte("content2"), 0755); err != nil {
		t.Fatal(err)
	}
	// Symlink
	symlink := filepath.Join(srcDir, "link1")
	if err := os.Symlink("file1", symlink); err != nil {
		t.Fatal(err)
	}

	testTime := time.Date(2042, 7, 29, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(subDir, testTime, testTime); err != nil {
		t.Fatal(err)
	}

	if err := LinkPath(srcDir, dstDir); err != nil {
		t.Fatalf("LinkPath failed: %v", err)
	}

	// Verify links.
	if _, err := os.Stat(dstDir); os.IsNotExist(err) {
		t.Fatalf("Destination directory %s does not exist", dstDir)
	}
	c1, err := os.ReadFile(filepath.Join(dstDir, "file1"))
	if err != nil {
		t.Fatal(err)
	}
	if string(c1) != "content1" {
		t.Errorf("Expected content1, got %q", string(c1))
	}

	// Verify hard link.
	// Modify src file1 and see if dst file1 changes.
	if err := os.WriteFile(file1, []byte("modified1"), 0644); err != nil {
		t.Fatal(err)
	}
	c1After, err := os.ReadFile(filepath.Join(dstDir, "file1"))
	if err != nil {
		t.Fatal(err)
	}
	if string(c1After) != "modified1" {
		t.Errorf("Expected modified1 (hard link), got %q", string(c1After))
	}

	fi, err := os.Stat(filepath.Join(dstDir, "sub", "file2"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&0111 == 0 {
		t.Errorf("Expected executable permissions on file2")
	}

	fiSub, err := os.Stat(filepath.Join(dstDir, "sub"))
	if err != nil {
		t.Fatal(err)
	}
	if !fiSub.ModTime().Equal(testTime) {
		t.Errorf("Expected mtime %v, got %v for subDir", testTime, fiSub.ModTime())
	}
	linkVal, err := os.Readlink(filepath.Join(dstDir, "link1"))
	if err != nil {
		t.Fatal(err)
	}
	if linkVal != "file1" {
		t.Errorf("Expected symlink to point to 'file1', got %q", linkVal)
	}
}
