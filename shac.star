# Copyright 2026 The Fuchsia Authors. All rights reserved.
# Use of this source code is governed by a BSD-style
# license that can be found in the LICENSE file.

"""Shac checks for Jiri."""

# Files whose changes can affect the results of Go analyzers.
_GO_ANALYZER_INPUTS = ["**/*.go", "go.mod", "go.sum", "shac.star"]

def _gofmt(ctx):
    """Runs gofmt on affected Go files."""
    go_files = list(ctx.scm.affected_files(glob = "**/*.go"))
    if not go_files:
        return

    base_cmd = ["gofmt", "-s"]
    unformatted = ctx.os.exec(base_cmd + ["-l"] + go_files).wait().stdout.splitlines()
    procs = [(f, ctx.os.exec(base_cmd + [f])) for f in unformatted]
    for f, proc in procs:
        ctx.emit.finding(
            level = "error",
            filepath = f,
            replacements = [proc.wait().stdout],
        )

gofmt = shac.check(_gofmt, formatter = True)

def _go_env(allow_network = False):
    """Returns environment variables to use when running Go tooling."""
    return {
        "CGO_ENABLED": "0",
        "GOFLAGS": "-buildvcs=false",
        # The default gopackagesdriver is broken within an nsjail.
        "GOPACKAGESDRIVER": "off",
        # Fail fast with a clear error instead of a DNS failure inside the
        # sandbox if a module is missing from the module cache.
        "GOPROXY": "" if allow_network else "off",
        # Force Go to use the current toolchain version rather than lazily
        # downloading the toolchain version specified in go.mod if it differs
        # from what's currently installed.
        "GOTOOLCHAIN": "local",
        "GOWORK": "off",
    }

def _parse_posn(ctx, posn):
    """Parses a "file:line[:col]" position into (relpath, line, col)."""
    match = ctx.re.match(r"^%s/(.+?):(\d+)(?::(\d+))?$" % ctx.scm.root, posn)
    if not match:
        return None
    col = int(match.groups[3]) if match.groups[3] else None
    return match.groups[1], int(match.groups[2]), col

def _emit_analyzer_finding(ctx, subcommand, finding):
    start = _parse_posn(ctx, finding["posn"])
    if not start:
        fail("unrecognized position %r in `go %s` output" % (finding["posn"], subcommand))
    filepath, line, col = start

    end_kwargs = {}
    end = _parse_posn(ctx, finding.get("end", ""))

    # Analyzers that don't set an end position report end == posn, which isn't
    # a useful span to highlight.
    if end and col and end[2] and end[0] == filepath and (end[1], end[2]) > (line, col):
        end_kwargs = {"end_line": end[1], "end_col": end[2]}

    ctx.emit.finding(
        level = "error",
        filepath = filepath,
        line = line,
        col = col,
        message = finding["message"],
        **end_kwargs
    )

def _add_fix(ctx, fix, fixes_by_file):
    """Records the edits of a suggested fix, grouped by file."""
    edits_by_file = {}
    for edit in fix["edits"]:
        prefix = ctx.scm.root + "/"
        if not edit["filename"].startswith(prefix):
            fail("unrecognized file %r in `go fix` output" % edit["filename"])
        filepath = edit["filename"][len(prefix):]
        edits_by_file.setdefault(filepath, []).append(edit)
    for filepath, edits in edits_by_file.items():
        fixes_by_file.setdefault(filepath, []).append(edits)

def _edits_conflict(a, b):
    if a["start"] == a["end"] and b["start"] == b["end"] and a["start"] == b["start"]:
        # Two different insertions at the same offset have no well-defined
        # order.
        return True
    return a["start"] < b["end"] and b["start"] < a["end"]

def _apply_fixes(content, fixes):
    """Applies fixes to content, skipping any that conflict with earlier fixes.

    Like `go fix`, each fix is applied either entirely or not at all. Edits that
    are identical across fixes, such as two fixes adding the same import, are
    only applied once.
    """
    accepted = []
    for edits in fixes:
        new_edits = []
        conflict = False
        for edit in edits:
            if edit in accepted or edit in new_edits:
                continue
            for other in accepted:
                if _edits_conflict(edit, other):
                    conflict = True
                    break
            if conflict:
                break
            new_edits.append(edit)
        if not conflict:
            accepted.extend(new_edits)

    # Apply the edits in a single forward pass so that multiple insertions at
    # the same offset keep their original order.
    chunks = []
    pos = 0
    for edit in sorted(accepted, key = lambda e: (e["start"], e["end"])):
        if edit["start"] < pos or edit["end"] > len(content):
            fail("invalid edit %r from `go fix`" % edit)
        chunks.append(content[pos:edit["start"]])
        chunks.append(edit["new"])
        pos = edit["end"]
    chunks.append(content[pos:])
    return "".join(chunks)

def _emit_fixed_files(ctx, fixes_by_file):
    """Emits a whole-file replacement for each file with fixes.

    The diagnostics themselves are emitted separately without replacements:
    a single fix can make several edits far apart in a file (e.g. adding an
    import and rewriting a loop), which can't be expressed as a replacement
    for the diagnostic's span.
    """
    procs = {}
    originals = {}
    for filepath, fixes in sorted(fixes_by_file.items()):
        originals[filepath] = str(ctx.io.read_file(filepath))

        # `go fix` reformats files after applying edits, since edits often
        # leave formatting issues like extra blank lines.
        procs[filepath] = ctx.os.exec(
            ["gofmt", "-s"],
            stdin = _apply_fixes(originals[filepath], fixes),
            raise_on_failure = False,
        )
    for filepath, proc in procs.items():
        res = proc.wait()
        if res.retcode:
            fail("applying `go fix` suggestions to %s produced invalid Go:\n%s" % (filepath, res.stderr))
        if res.stdout != originals[filepath]:
            ctx.emit.finding(
                level = "error",
                filepath = filepath,
                message = "`go fix` has suggested fixes for this file. Run `shac fix` to apply them.",
                replacements = [res.stdout],
            )

def _run_go_analyzer(ctx, subcommand, apply_fixes = False):
    """Runs `go <subcommand> -json` and emits its diagnostics as findings.

    If apply_fixes is set, also emits a whole-file replacement for each file
    with suggested fixes, so that `shac fix` can apply them.
    """
    if not ctx.scm.affected_files(glob = _GO_ANALYZER_INPUTS):
        return

    # The analyzers run without network access, so make sure all dependencies
    # are in the module cache first. This is a no-op if they're already cached.
    ctx.os.exec(
        ["go", "mod", "download"],
        env = _go_env(allow_network = True),
        allow_network = True,
    ).wait()

    # `go vet -json` and `go fix -json` print one JSON object per package to
    # stdout: either `{}` on a single line, or a multi-line indented object
    # whose closing `}` is at column 0. They exit 0 even if there are findings.
    stdout = ctx.os.exec(
        ["go", subcommand, "-json", "./..."],
        env = _go_env(),
    ).wait().stdout

    # Maps each file path to a list of fixes, each a list of edits to the file.
    fixes_by_file = {} if apply_fixes else None
    pending = []
    for line in stdout.splitlines():
        if not pending and line in ("", "{}"):
            continue
        pending.append(line)
        if line.startswith(("\t", " ")) or not line.endswith("}"):
            continue
        pkg_output = json.decode("\n".join(pending))
        pending = []
        for pkg_findings in pkg_output.values():
            for analyzer, findings in pkg_findings.items():
                # Analyzers that fail on a package report {"error": "..."}
                # instead of a list of findings.
                if type(findings) == "dict":
                    fail("`go %s` analyzer %s failed: %s" % (subcommand, analyzer, findings.get("error")))
                for finding in findings:
                    _emit_analyzer_finding(ctx, subcommand, finding)
                    if fixes_by_file != None and finding.get("suggested_fixes"):
                        _add_fix(ctx, finding["suggested_fixes"][0], fixes_by_file)
    if pending:
        fail("unterminated JSON in `go %s` output:\n%s" % (subcommand, "\n".join(pending)))

    if fixes_by_file:
        _emit_fixed_files(ctx, fixes_by_file)

def govet(ctx):
    """Runs `go vet`."""
    _run_go_analyzer(ctx, "vet")

def gofix(ctx):
    """Runs `go fix` analyzers. Run `shac fix` to apply the fixes."""
    _run_go_analyzer(ctx, "fix", apply_fixes = True)

shac.register_check(gofmt)
shac.register_check(govet)
shac.register_check(gofix)
