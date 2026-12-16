# Copyright 2026 The Fuchsia Authors. All rights reserved.
# Use of this source code is governed by a BSD-style
# license that can be found in the LICENSE file.

"""Tests for Jiri shac checks."""

load("//shac.star", "gofix", "gofmt", "govet")

_GO_MOD_DOWNLOAD_MOCK = testing.exec_mock(cmd = ["go", "mod", "download"])

def _analyzer_output(analyzer, findings):
    """Formats findings like `go vet -json` / `go fix -json` stdout."""
    return "\n".join([
        "{}",
        json.indent(json.encode({"go.fuchsia.dev/jiri/pkg": {analyzer: findings}})),
        "{}",
        "",
    ])

def _run_analyzer(check, subcommand, stdout):
    return testing.run(
        check,
        files = {"main.go": "package main\n"},
        exec_mocks = [
            _GO_MOD_DOWNLOAD_MOCK,
            testing.exec_mock(
                cmd = ["go", subcommand, "-json", "./..."],
                stdout = stdout,
            ),
        ],
    )

def test_gofmt_no_go_files():
    res = testing.run(
        gofmt,
        files = {"README.md": "# Jiri\n"},
    )
    asserts.eq(res.findings, ())

def test_gofmt_pass():
    formatted = "package main\n\nfunc main() {}\n"
    res = testing.run(
        gofmt,
        files = {"main.go": formatted},
    )
    asserts.eq(res.findings, ())
    asserts.eq(res.files["main.go"], formatted)

def test_gofmt_fail():
    res = testing.run(
        gofmt,
        files = {"main.go": "package main\nfunc main() {   }\n"},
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

def test_govet_no_go_files():
    # No exec mocks, so this fails if the check runs any commands.
    res = testing.run(
        govet,
        files = {"README.md": "# Jiri\n"},
    )
    asserts.eq(res.findings, ())

def test_govet_pass():
    res = _run_analyzer(govet, "vet", "{}\n{}\n")
    asserts.eq(res.findings, ())

def test_govet_fail_without_end():
    res = _run_analyzer(govet, "vet", _analyzer_output("copylocks", [
        {
            "posn": testing.root + "/main.go:30:12",
            "end": testing.root + "/main.go:30:12",
            "message": "call of foo copies lock value: sync.Mutex",
        },
    ]))
    asserts.eq(
        res.findings,
        (
            testing.finding(
                filepath = "main.go",
                line = 30,
                col = 12,
                level = "error",
                message = "call of foo copies lock value: sync.Mutex",
            ),
        ),
    )

def test_govet_fail_without_column():
    res = _run_analyzer(govet, "vet", _analyzer_output("buildtag", [
        {
            "posn": testing.root + "/main.go:3",
            "end": testing.root + "/main.go:3",
            "message": "misplaced +build comment",
        },
    ]))
    asserts.eq(
        res.findings,
        (
            testing.finding(
                filepath = "main.go",
                line = 3,
                level = "error",
                message = "misplaced +build comment",
            ),
        ),
    )

def test_govet_unrecognized_position():
    asserts.fails(
        lambda: _run_analyzer(govet, "vet", _analyzer_output("copylocks", [
            {"posn": "-", "end": "-", "message": "oops"},
        ])),
        "unrecognized position",
    )

def test_govet_analyzer_error():
    asserts.fails(
        lambda: _run_analyzer(govet, "vet", _analyzer_output("copylocks", {"error": "boom"})),
        "analyzer copylocks failed: boom",
    )

def test_govet_unterminated_output():
    asserts.fails(
        lambda: _run_analyzer(govet, "vet", "{\n\t\"go.fuchsia.dev/jiri/pkg\": {\n"),
        "unterminated JSON",
    )

def test_gofix_pass():
    res = _run_analyzer(gofix, "fix", "{}\n")
    asserts.eq(res.findings, ())

def test_gofix_fail():
    res = _run_analyzer(gofix, "fix", _analyzer_output("rangeint", [
        {
            "posn": testing.root + "/main.go:10:6",
            "end": testing.root + "/main.go:10:24",
            "message": "for loop can be modernized using range over int",
        },
    ]))
    asserts.eq(
        res.findings,
        (
            testing.finding(
                filepath = "main.go",
                line = 10,
                col = 6,
                end_line = 10,
                end_col = 24,
                level = "error",
                message = "for loop can be modernized using range over int",
            ),
        ),
    )

_LOOP_FILE = """package main

import "fmt"

func main() {
	for i := 0; i < 3; i++ {
		fmt.Println(i)
	}
	for j := 0; j < 3; j++ {
		fmt.Println(j)
	}
}
"""

def _edit(content, old, new, occurrence = 0):
    """Returns a `go fix -json` edit replacing an occurrence of old with new."""
    start = -1
    for _ in range(occurrence + 1):
        start = content.index(old, start + 1)
    return {
        "filename": testing.root + "/main.go",
        "start": start,
        "end": start + len(old),
        "new": new,
    }

def _fix_finding(line, edits):
    return {
        "posn": testing.root + "/main.go:%d:6" % line,
        "end": testing.root + "/main.go:%d:24" % line,
        "message": "for loop can be modernized using range over int",
        "suggested_fixes": [{"message": "Replace for loop with range", "edits": edits}],
    }

def _run_gofix_with_fixes(content, findings):
    return testing.run(
        gofix,
        files = {"main.go": content},
        exec_mocks = [
            _GO_MOD_DOWNLOAD_MOCK,
            testing.exec_mock(
                cmd = ["go", "fix", "-json", "./..."],
                stdout = _analyzer_output("rangeint", findings),
            ),
        ],
    )

def _diagnostic(line):
    return testing.finding(
        filepath = "main.go",
        line = line,
        col = 6,
        end_line = line,
        end_col = 24,
        level = "error",
        message = "for loop can be modernized using range over int",
    )

def _fixed_file_finding(replacement):
    return testing.finding(
        filepath = "main.go",
        level = "error",
        message = "`go fix` has suggested fixes for this file. Run `shac fix` to apply them.",
        replacements = (replacement,),
    )

def test_gofix_replacements():
    res = _run_gofix_with_fixes(_LOOP_FILE, [
        # The extra spaces check that the result is formatted with gofmt.
        _fix_finding(6, [_edit(_LOOP_FILE, "i := 0; i < 3; i++", "i :=   range 3")]),
        _fix_finding(9, [_edit(_LOOP_FILE, "j := 0; j < 3; j++", "j := range 3")]),
    ])
    want = _LOOP_FILE.replace("i := 0; i < 3; i++", "i := range 3").replace("j := 0; j < 3; j++", "j := range 3")
    asserts.eq(res.findings, (_diagnostic(6), _diagnostic(9), _fixed_file_finding(want)))
    asserts.eq(res.files["main.go"], want)

def test_gofix_replacements_multiple_edits_per_fix():
    # Like real `go fix` fixes that add an import far away from the code they
    # rewrite. Both fixes add the same import, which must only be added once.
    content = 'package main\n\nimport (\n\t"fmt"\n)\n\nfunc main() {\n\tfor i := 0; i < 3; i++ {\n\t\tfmt.Println(i)\n\t}\n}\n'
    add_import = _edit(content, '"fmt"\n', '"fmt"\n\t"slices"\n')
    res = _run_gofix_with_fixes(content, [
        _fix_finding(8, [add_import, _edit(content, "i := 0; i < 3; i++", "i := range 3")]),
        _fix_finding(8, [add_import, _edit(content, "fmt.Println(i)", "fmt.Println(slices.Max([]int{i}))")]),
    ])
    asserts.eq(
        res.files["main.go"],
        'package main\n\nimport (\n\t"fmt"\n\t"slices"\n)\n\nfunc main() {\n\tfor i := range 3 {\n\t\tfmt.Println(slices.Max([]int{i}))\n\t}\n}\n',
    )

def test_gofix_replacements_skip_conflicting_fix():
    res = _run_gofix_with_fixes(_LOOP_FILE, [
        _fix_finding(6, [_edit(_LOOP_FILE, "i := 0; i < 3; i++", "i := range 3")]),
        # Overlaps with the first fix, so it's skipped.
        _fix_finding(6, [_edit(_LOOP_FILE, "i < 3", "i < 4")]),
    ])
    asserts.eq(res.files["main.go"], _LOOP_FILE.replace("i := 0; i < 3; i++", "i := range 3"))

def test_gofix_replacements_invalid_result():
    asserts.fails(
        lambda: _run_gofix_with_fixes(_LOOP_FILE, [
            _fix_finding(6, [_edit(_LOOP_FILE, "i := 0; i < 3; i++", "i := range {")]),
        ]),
        "produced invalid Go",
    )
