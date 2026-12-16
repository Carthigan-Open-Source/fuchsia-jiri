// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build linux

package project

import "syscall"

func sysSetxattr(path, attr string, data []byte, flags int) error {
	return syscall.Setxattr(path, attr, data, flags)
}
