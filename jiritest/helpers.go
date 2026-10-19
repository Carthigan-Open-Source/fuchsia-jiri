// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package jiritest

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// InstallFakeCIPDACL replaces the CIPD binary at cipdPath with a shell script
// that grants acl-check read access to "allowed/*" packages, denies all other
// packages, and returns a function reporting how many times each package path
// was checked.
func InstallFakeCIPDACL(t *testing.T, cipdPath string) func() map[string]int {
	t.Helper()
	logDir := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(cipdPath), 0o755); err != nil {
		t.Fatal(err)
	}

	// Remove any existing (potentially hardlinked) CIPD binary before writing
	// the fake script so a shared cached binary in os.TempDir() is not modified.
	if err := os.Remove(cipdPath); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}

	script := fmt.Sprintf(`#!/bin/sh
set -eu
out=""
pkg=""
while [ "$#" -gt 0 ]; do
	case "$1" in
		-json-output)
			out="$2"
			shift 2
			;;
		*)
			pkg="$1"
			shift
			;;
	esac
done
call_file=$(mktemp %q/call.XXXXXX)
printf '%%s' "$pkg" > "$call_file"
case "$pkg" in
	allowed/*)
		printf '{"result":true}\n' > "$out"
		;;
	*)
		printf '{"result":false}\n' > "$out"
		;;
esac
`, logDir)
	if err := os.WriteFile(cipdPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	return func() map[string]int {
		t.Helper()
		entries, err := os.ReadDir(logDir)
		if err != nil {
			t.Fatal(err)
		}
		counts := make(map[string]int, len(entries))
		for _, e := range entries {
			b, err := os.ReadFile(filepath.Join(logDir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			counts[string(b)]++
		}
		return counts
	}
}

// IsolateGitEnv isolates the test environment from system-wide and global Git
// configurations, preventing Git from reading global or system-wide Git
// configurations (such as globally registered 'git-secrets' hooks on corporate
// gLinux workstations). This avoids process fork storms and disk I/O contention
// under high test concurrency that would dramatically slow down tests, while
// allowing local repository hooks to function normally.
//
// It should be called inside the TestMain(m *testing.M) function of any Jiri
// package test suite that initializes mock Git repositories, makes commits, or
// runs external git commands to prevent local workstation settings (like
// security hooks) from affecting or slowing down test execution.
func IsolateGitEnv() {
	// Bypasses system-wide config files (e.g., /etc/gitconfig) in Git versions
	// >= 1.7.12 to prevent system-level hooks from being loaded.
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	// Bypasses the user's global configuration (e.g., ~/.gitconfig) in Git
	// versions >= 2.32.0 to ensure tests are unaffected by local user settings.
	os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	// Bypasses system-wide configuration in Git versions >= 2.32.0, acting as
	// defense-in-depth alongside GIT_CONFIG_NOSYSTEM.
	os.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	// Provide a default author and committer identity so test repositories do
	// not need to spawn separate `git config` subprocesses per repository.
	os.Setenv("GIT_AUTHOR_NAME", "John Doe")
	os.Setenv("GIT_AUTHOR_EMAIL", "john.doe@example.com")
	os.Setenv("GIT_COMMITTER_NAME", "John Doe")
	os.Setenv("GIT_COMMITTER_EMAIL", "john.doe@example.com")
	// Prevent jiri.NewContext from mutating the process-global PATH via
	// os.Setenv("PATH", ...) when tests run in parallel.
	os.Setenv("JIRI_PRESERVE_PATH", "true")
	// Reuse a shared CIPD instance cache across tests to avoid re-downloading
	// the same test packages on every cipd ensure invocation.
	if os.Getenv("CIPD_CACHE_DIR") == "" {
		cipdCacheDir := filepath.Join(os.TempDir(), fmt.Sprintf("jiri-test-cipd-cache-%d", os.Getuid()))
		if err := os.MkdirAll(cipdCacheDir, 0o700); err == nil {
			os.Setenv("CIPD_CACHE_DIR", cipdCacheDir)
		}
	}
}
