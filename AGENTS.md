# Project: Jiri

Jiri is a multi-repository checkout, manifest, worktree, and CIPD package
synchronization tool for Fuchsia.

## Repository Architecture & Testing

### 1. Context & Checkout State (`context.Context`)

- **Checkout plumbing**: Subcommands initialize execution state via
  `jiri.NewContext` (or `jiri.NewContextWithoutRoot` for commands like `init`
  and `selfupdate` that do not require an existing `.jiri_root`).
- **`jiri.CheckoutFromContext(ctx)`**: Checkout state (`*jiri.Checkout`,
  including root path, `.jiri_root/config` settings, worktree metadata, and
  package cache paths) is attached via `jiri.WithCheckout` and retrieved with
  `jiri.CheckoutFromContext(ctx)`.
- **Streams, logging & environment**: Retrieve the logger via
  `log.FromContext(ctx)`, standard streams via `jiri.Stdout(ctx)` /
  `jiri.Stderr(ctx)`, and subprocess environment variables via
  `jiri.EnvVars(ctx)` rather than reading `os.Stdout` or `os.Environ()`
  directly.

### 2. Package Layout

- **Root package (`go.fuchsia.dev/jiri`)**: `Checkout`, `Config`, `.jiri_root`
  discovery, and `context.Context` helpers (`checkout.go`, `context.go`).
- **`cmd/jiri/subcommands/`**: CLI subcommand flags and entry points
  (`cmdline.CommandRunner`).
- **`project/`**: Manifest parsing, project/hook/package operations,
  `UpdateUniverse`, worktree syncing, and the shared CIPD package cache (see
  `docs/package_cache.md`).
- **`gitutil/` & `gerrit/`**: `git` subprocess wrappers and Gerrit REST/push
  clients.
- **`cipd/`**: CIPD binary bootstrapping, platform resolution, and `cipd`
  subprocess wrappers.
- **`cmdline/`**: Command-line flag/subcommand runner and `cmdline.Env`.

### 3. Unit Tests vs. Integration Tests (`go test ./...`)

- **Package unit tests** (`project/`, `cipd/`, `cmd/jiri/subcommands/`): Test
  fast, isolated logic (manifest/config parsing, single-repo helpers, or
  internal state transitions). Use `xtest.NewContext(t)` (`jiritest/xtest`)
  when a unit test requires a lightweight `*jiri.Checkout` in a temporary
  directory with a cached `cipd` binary.
- **Black-box CLI integration tests** (`integrationtests/`): Test end-to-end
  multi-repo and subcommand workflows by driving `jiri` CLI commands via
  `jiriInit` in a single workspace root and asserting on CLI stdout/stderr and
  on-disk state (including functional git checks like `git rev-parse HEAD` in
  moved or synced worktrees). Mark all integration tests with `t.Parallel()`.

---

## Static Analysis (`shac`)

Run `scripts/shac check` before uploading. It enforces `gofmt -s`, `go vet`,
and the `go fix` modernizers (range-over-int, `slices.Contains`, `maps.Copy`,
`strings.SplitSeq`, `wg.Go`, etc.), so don't fix those by hand:

- `scripts/shac fmt` applies `gofmt` fixes.
- `scripts/shac fix` applies `go fix` fixes.

`scripts/shac` installs pinned versions of shac and Go, matching presubmit. The
checks are defined in `shac.star`. If you change them, run `scripts/shac test`.

## Go Style, Concurrency & Testing Guidelines

### 1. Modern Go Idioms & Standard Library (Go 1.22+)

- **`slices` & `maps` over manual loops**: Prefer `slices.Clone`,
  `slices.SortFunc` (with `cmp.Compare`), `slices.Equal`, and
  `slices.Sorted(maps.Keys(m))` over manual copy/compare loops or legacy
  `sort.Strings`.
- **Path cleaning & slash discipline**: Never wrap `filepath.Join(...)` in
  `filepath.Clean(...)` (`filepath.Join` already cleans its output). Use
  `filepath.Join` for OS filesystem paths and `path.Join` (always forward
  slashes) for config, URL, or manifest directives.
- **Predicate naming & vacuous truth**: Functions named `All*` (e.g.,
  `AllInstancesExist(s)`) must respect vacuous truth (`true` on empty slice). If
  empty slices should return `false`, name the function `HasAll*` or check
  `len(s) > 0` at the call site.
- **Idiomatic Go doc comments**: Start doc comments with the symbol name in a
  single concise sentence explaining *why* or caller invariants (e.g., lock
  requirements). Never write Javadoc-style `Parameters:` / `Returns:` lists that
  restate the signature.

### 2. Determinism, Concurrency & Contexts

- **Never depend on map iteration order**: Always sort map keys
  (`slices.Sorted(maps.Keys(m))` or `slices.SortFunc`) before generating files,
  logs, or performing order-sensitive directory operations.
- **Parent vs. child `context.Context` cancellation**: When a worker pool
  cancels an internal child context on first worker error (`-exit-on-error`),
  check `parentCtx.Err()`—not `childCtx.Err()`—for external signal cancellation
  so real worker errors are collected and returned rather than masked as
  `context.Canceled`.
- **Detach `sync.Once` initialization with `context.WithoutCancel`**: Never pass
  a test-scoped or request-scoped cancelable `ctx` (such as bare `t.Context()`)
  directly into a process-global `sync.Once.Do`, or one canceled caller will
  permanently poison shared state. Use `context.WithoutCancel(ctx)` (or
  `context.WithoutCancel(t.Context())`).

### 3. Refactoring, Error Handling & Build Hygiene

- **Delete transitive dead code**: When removing a command, flag, or feature,
  also delete internal helper functions, unused struct fields, single-caller
  wrapper types, unused parameters, and stale OS checks/comments that have no
  remaining callers.
- **No untested defensive branches**: Do not leave speculative fallback or
  idempotence branches that current callers cannot reach. If `if false && cond`
  passes all tests, either delete the branch or add a unit test exercising it.
- **Push shared invariants into a single helper**: If two code paths enforce the
  same invariant or comment why an assumption holds, extract one helper with a
  signature that enforces the invariant in one place.
- **Subprocess exit codes & logging**: Comment non-obvious magic exit codes
  (e.g., CIPD exit code `5`). When exit code `0` means "out of date / work
  needed", guard error logs with `if err != nil` so debug logs never print
  `failed: <nil>`.
- **Sync help text, comments, and commit messages**: When changing a flag
  default or repurposing a function during review, update the flag description
  string, doc comments, and commit message to match actual behavior.

### 4. Go Testing Conventions

- **Always call `t.Helper()`**: Put `t.Helper()` as the first line of every test
  helper function and local test closure that calls `t.Fatal` / `t.Error`
  (including closures that capture `t` from the enclosing scope).
- **Table-driven subtests with named struct fields**: Consolidate repetitive
  `t.Run` blocks or thin `TestFoo*` wrapper functions into a single table-driven
  test (`for _, tc := range testCases`). Use a case struct with named fields
  instead of multiple positional `bool` arguments to prevent swapped-argument
  bugs.
- **Version-keyed persistent test caches**: When caching downloaded binaries or
  expensive test fixtures in `os.TempDir()` across `go test` runs, include the
  pinned version or digest in the filename so rolling the version never executes
  a stale binary.
