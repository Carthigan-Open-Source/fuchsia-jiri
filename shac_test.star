# Copyright 2026 The Fuchsia Authors. All rights reserved.
# Use of this source code is governed by a BSD-style
# license that can be found in the LICENSE file.

"""Smoke tests for Jiri's shac.star configuration."""

load("//shac.star", "register_checks")

def test_no_go_files():
    # No exec mocks, so this fails if any registered check runs commands when
    # no Go files are affected.
    res = testing.run(
        register_checks,
        files = {"README.md": "# Jiri\n"},
    )
    asserts.eq(res.findings, ())

def test_checks_registered():
    # Verifies gofmt, govet (with allow_network = True), and gofix (with
    # allow_network = True) are all registered and wired as expected.
    res = testing.run(
        register_checks,
        files = {"main.go": "package main\nfunc main() {   }\n"},
        exec_mocks = [
            testing.exec_mock(cmd = ["go", "mod", "download"]),
            testing.exec_mock(cmd = ["go", "vet", "-json", "./..."], stdout = "{}\n"),
            testing.exec_mock(cmd = ["go", "mod", "download"]),
            testing.exec_mock(cmd = ["go", "fix", "-json", "./..."], stdout = "{}\n"),
            testing.exec_mock(cmd = ["go", "fix", "-diff", "./..."], stdout = ""),
        ],
    )
    want_formatted = "package main\n\nfunc main() {}\n"
    asserts.eq(
        res.findings,
        (
            testing.finding(
                filepath = "main.go",
                level = "error",
                message = "File not formatted. Run `shac fmt` to fix.",
                replacements = (want_formatted,),
            ),
        ),
    )
    asserts.eq(res.files["main.go"], want_formatted)
