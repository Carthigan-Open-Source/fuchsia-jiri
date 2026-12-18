# Copyright 2026 The Fuchsia Authors. All rights reserved.
# Use of this source code is governed by a BSD-style
# license that can be found in the LICENSE file.

"""Shac checks for Jiri."""

load("@checks-go", "gofix", "gofmt", "govet")

def register_checks():
    shac.register_check(gofmt)
    shac.register_check(govet.with_args(allow_network = True))
    shac.register_check(gofix.with_args(allow_network = True))

register_checks()
