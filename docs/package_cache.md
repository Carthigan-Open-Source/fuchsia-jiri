# Jiri Package Cache

## 1. Overview & Architecture

Jiri manages prebuilt packages (such as toolchains, compilers, and SDKs)
distributed via Chrome Infrastructure Package Deployer (CIPD).

In multi-worktree development environments or when packages update frequently,
installing standalone copies of packages directly into each workspace duplicates
tens of gigabytes of identical binaries across worktrees and incurs repeated
network downloads and disk space exhaustion.

To solve this, Jiri provides an **instance-based, content-addressable package
cache** shared across the main checkout and all active worktrees.

```text
┌─────────────────────────────────────────────────────────────────────────────┐
│                   PackageCache (.jiri_root/packages/)                       │
│                                                                             │
│  instances/                                                                 │
│  ├── <A5DE1AnhsOBwACTgzeukZ-l2FbYuA9Q8tQNrHaFQblYC>/  ─── [Hardlink] ──┐    │
│  │   ├── bin/gn                                                        │    │
│  │   └── ...                                                           ▼    │
│  │                                                                Workspace │
│  ├── <bdupDu8hA7pXmKNwzF8WTbt1rgDro7L5srqIBXBigisC>/  ─── [Hardlink] ─► Destination
│  │   └── bin/clang                                                     ▲    │
│  │                                                                     │    │
│  └── <SPHCOQ38Z7qb62orRA-gTUIZdEVnEdsb_qx5iKCUVZQC>/  ─── [Hardlink] ──┘    │
│      └── ...                                                                │
└─────────────────────────────────────────────────────────────────────────────┘
```

### Core Concepts & Terminology

*   **`PackageCache`**: The central cache manager for the repository-level package
    cache located at `[root]/.jiri_root/packages`. Manages the global cache lock
    (`.cache.lock`), CIPD ensure synchronization, and cache directory layout.
    Worktrees share the main checkout's cache, and `jiri worktree sync` makes
    each worktree's `.jiri_root/packages` a symlink to it.

*   **`PackageCacheInstance`**: An immutable, content-addressed CIPD package
    instance stored in the cache at `[root]/.jiri_root/packages/instances/<instance_id>`,
    keyed directly by its canonical **CIPD Instance ID**. Once downloaded, its
    contents are pristine and never modified.

*   **`WorkspaceDestination`**: A destination directory within a specific checkout
    or worktree where binaries and tools reside (for example,
    `<workspaceRoot>/prebuilt/third_party/gn/linux-amd64`). Encapsulates the
    ordered list of package instances to project into that directory.

*   **`CacheStamp` (`.jiri_cache_hash`)**: An atomic verification stamp file placed
    at `<destDir>/.jiri_cache_hash` that records structured JSON metadata
    describing the target path and package instances currently linked into the
    destination directory. Enables sub-millisecond fast-path verification.

*   **`CIPDEnsureFile`**: In-memory and on-disk representation of the CIPD ensure
    specification, mapping every required package instance to `@Subdir instances/<instance_id>`.

*   **`WorktreePackageIndex`**: The aggregated package registry that discovers all
    active worktrees, computes the unique union of `PackageCacheInstance` objects,
    and maps `WorkspaceDestination` targets per workspace.

*   **Workspace Hardlink Forest**: The projection of one or more cached package
    instances (`PackageCacheInstance`) into a `WorkspaceDestination` via recursive
    hard links.

---

## 2. The Two-Stage Lifecycle of `jiri fetch-packages`

Every package fetch operation in Jiri (`jiri fetch-packages` or `jiri update`)
executes through a single, unified two-stage pipeline:

```text
┌─────────────────────────────────────────────────────────────────────────────┐
│             Stage 1: Native CIPD Cache Synchronization & Pruning            │
├─────────────────────────────────────────────────────────────────────────────┤
│ • Non-blocking lock on .jiri_root/packages/.cache.lock acquired at entry    │
│ • Resets cache and purges legacy state if pre-v2 or legacy checkout detected│
│ • Accumulates all instances across main tree and active worktrees           │
│ • Master ensure file executed via `cipd ensure` with $ParanoidMode          │
│ • Self-healing: validates, repairs, and downloads missing instances         │
│ • Natively deletes unreferenced instances from instances/<instance_id>      │
└──────────────────────────────────────┬──────────────────────────────────────┘
                                       │
                                       ▼
┌─────────────────────────────────────────────────────────────────────────────┐
│             Stage 2: Workspace Hardlink Forest Construction                 │
├─────────────────────────────────────────────────────────────────────────────┤
│ • Evaluates each WorkspaceDestination declared in checkout manifest         │
│ • FAST-PATH: If destination CacheStamp (.jiri_cache_hash) matches, <1ms    │
│ • SLOW-PATH: Reconstructs clean hardlink forest from PackageCacheInstance   │
│ • Resolves file collisions in manifest order, matching CIPD semantics       │
│ • Writes atomic completion stamp (.jiri_cache_hash) as structured JSON      │
│ • Held under .cache.lock; released upon completion of Stage 2 via defer     │
└─────────────────────────────────────────────────────────────────────────────┘
```

### Stage 1: Native CIPD Cache Synchronization & Pruning

Implemented in [`project/cache.go`](file:///usr/local/google/home/awolter/src/jiri/project/cache.go) and [`project/package_cache.go`](file:///usr/local/google/home/awolter/src/jiri/project/package_cache.go).
Stage 1 establishes the ground truth of the cache repository:

*   **Lock Lifecycle & Concurrency**:
    *   **Acquisition**: Before Stage 1 begins, Jiri acquires an exclusive non-blocking
        file lock on `.jiri_root/packages/.cache.lock`. If another worktree or concurrent
        Jiri process is currently synchronizing or linking packages, Jiri fails fast
        immediately with an actionable message prompting the user to wait and retry.
    *   **Scope**: The lock is held continuously across the entire package cache pipeline:
        legacy state cleanup, Stage 1 (master ensure generation, CIPD execution,
        and pruning), and Stage 2 (workspace hardlink forest construction and stamping).
    *   **Release**: The lock is released via `defer unlock()` at the completion of Stage 2.
        This provides complete end-to-end atomicity, eliminating any possible races between
        concurrent package operations or background pruning.

*   **Clean Legacy Checkout Recovery**: Before synchronizing, Jiri checks whether
    the checkout contains any legacy state—such as a standalone `<root>/.cipd`
    directory, a legacy symlink destination, an invalid or outdated
    `.jiri_cache_hash` stamp, legacy entries in `.jiri_root/packages/`
    (like `<hex64>` group cache directories), or a missing/outdated
    `.jiri_cache_format_version`. If any legacy state is detected, Jiri removes
    `<root>/.cipd` and any legacy destination symlinks, invalidates workspace
    destination stamps, resets the entire package cache, writes the current
    format version (`2`), and re-initializes cleanly from CIPD.

*   **Multi-Worktree Collection**: Jiri inspects the active manifests of the
    main checkout and all registered worktrees, filtering out inaccessible
    `internal="true"` packages via `Packages.FilterACL` (with CIPD ACL check
    results cached per command invocation so each package path is checked at
    most once) and accumulating the complete set of required package instances
    into a single master ensure file (`instance_master.ensure`). Any unpinned
    tags or floating versions are resolved via `cipd.ResolveEnsureFile`. Broken
    or inaccessible worktrees are tolerated with a warning.

*   **CIPD Native Pruning**: Jiri invokes `cipd ensure` targeting
    `[root]/.jiri_root/packages`. CIPD verifies all declared instances under
    `instances/<instance_id>`. Crucially, CIPD natively unlinks and deletes any
    instance directories under `instances/` that are no longer referenced by the
    master ensure file, completely eliminating the need for bespoke garbage
    collection.

### Stage 2: Workspace Hardlink Forest Construction

Implemented in [`project/workspace_destination.go`](file:///usr/local/google/home/awolter/src/jiri/project/workspace_destination.go).

Stage 2 projects the synchronized instance store into each `WorkspaceDestination`
inside the active checkout:

*   **Fast-Path Verification ($O(1)$)**: If `CacheStamp` (`<destDir>/.jiri_cache_hash`)
    exists and its contents match the expected destination via `MatchesDestination`,
    Jiri immediately returns with 0 I/O. File modification times (`mtime`) are
    preserved, preventing spurious rebuilds in Ninja and Bazel.

*   **Clean Forest Reconstruction**: If the verification stamp is missing, legacy
    (plain-text or older format version), or mismatched (e.g. following a version roll),
    Jiri removes the destination directory and reconstructs a clean directory
    structure by recursively hardlinking from the required `PackageCacheInstance`
    directories (`instances/<instance_id>`).

*   **Manifest-Order Collision Resolution**: When multiple packages share the
    same destination path (for example, common SDK headers and platform-specific
    binaries), instances are linked sequentially in manifest order. If two
    packages provide the same file path, the later package in manifest order
    replaces the file link, faithfully reproducing CIPD's native multi-package
    semantics.

*   **Atomic Completion Marker (`.jiri_cache_hash`)**: Written as the final step
    after all links and symlinks are created, `.jiri_cache_hash` records
    structured JSON metadata describing the installed instances:
    ```json
    {
      "format_version": 2,
      "target_path": "prebuilt/third_party/gn/linux-amd64",
      "instances": [
        {
          "package": "gn/gn/linux-amd64",
          "version": "git_revision:b4f59045...",
          "instance_id": "GvbSt6gklhdVYRp9r7bot-rllr0smxfv9rAElX3K798C"
        }
      ]
    }
    ```

---

## 3. Why Use CIPD Instance IDs as the Canonical Key?

Rather than synthesizing an ad-hoc hash (such as `sha256(name:version)`), the
package cache keys each instance directory directly by its **CIPD Instance
ID** (for example, `GvbSt6gklhdVYRp9r7bot-rllr0smxfv9rAElX3K798C`):

1.  **Canonical Content Addressability**:
    The Instance ID is CIPD's SHA-256 digest of the package archive payload. It
    represents the canonical ground truth of the files contained within the
    package.

2.  **Deduplication Across Tags and References**:
    Different git tags or floating refs (for example, `git_revision:abc1234` and
    `latest`) that point to the exact same build artifact resolve to the
    **identical Instance ID**. Worktrees referencing different tags pointing to
    the same build share a single instance directory automatically.

3.  **Hermetic Lockfile Alignment**:
    In Fuchsia, all packages are pinned in `jiri.lock`, which records the
    `instance_id` for each package. The master ensure file is fully pinned and
    reproducible:

    ```text
    @Subdir instances/GvbSt6gklhdVYRp9r7bot-rllr0smxfv9rAElX3K798C
    gn/gn/linux-amd64 GvbSt6gklhdVYRp9r7bot-rllr0smxfv9rAElX3K798C
    ```

---

## 4. State Machine & Invariants

During package synchronization, Jiri evaluates each workspace destination
against an exhaustive state matrix:

<!-- mdformat off(reason: state matrix table) -->
| State | Cache (`instances/<id>`) | Workspace Directory | Scenario | Expected Behavior | Network Download? |
|---|---|---|---|---|---|
| **S1** | Missing | Missing | Fresh checkout | Download instance to cache; hardlink to workspace; write stamp | **Yes** (initial fetch) |
| **S2** | Valid | Valid Hardlink | Steady-state / no-op | Stamp matches: fast-path return nil (<1ms) | **No** (fast path) |
| **S3** | Valid | Missing | New worktree or deleted workspace | Reconstruct hardlinks from cache; write stamp | **No** (instant link) |
| **S4** | Valid | Stale Hardlink | Roll to pre-cached version | Replace workspace with hardlinks to target cache; update stamp | **No** (instant link) |
| **S5** | Any | Legacy Symlink | Clean re-init of legacy symlink checkout | Reset cache and remove symlink; download clean instance to cache; hardlink to workspace; write stamp | **Yes** (clean re-init) |
| **S6** | Missing | Stale Hardlink | Version roll | Clean workspace; download new instance to cache; hardlink to workspace | **Yes** (mandatory) |
| **S7** | Missing | Legacy Standalone | Clean re-init of standalone checkout | Reset cache and purge legacy `.cipd` and destination; download clean instance to cache; hardlink to workspace; write stamp | **Yes** (clean re-init) |
| **S8** | Missing | Stale Standalone | Clean re-init across a roll | Discard stale standalone; download new version clean to cache; hardlink | **Yes** (mandatory) |
| **S9** | Missing | Dirty Standalone | Dirty / untracked files in workspace | Discard dirty directory; clean download into cache; hardlink to workspace | **Yes** (clean download) |
| **S10** | Invalid | Any | Corrupted cache (non-dir or file) | Purge corrupt entry; re-download to cache; reconstruct hardlinks | **Yes** |
| **S18** | Valid | Multiple Worktrees | Multi-worktree roll & GC | Instances used by any worktree are preserved by CIPD; obsolete prebuilts cleaned | **Yes** (for new version) |
<!-- mdformat on -->

---

## 5. Garbage Collection & Obsolete Prebuilts

With the package cache, garbage collection is completely streamlined:

1.  **Retirement of Bespoke Cache GC**:
    Jiri's legacy custom garbage collector (`PackageGC`), which walked all
    worktrees, matched directory timestamps, and evaluated mtime cutoff
    heuristics, has been **completely removed**. Cache pruning is handled
    natively and authoritatively by CIPD during Stage 1 synchronization based
    on the master ensure file.

2.  **Obsolete Prebuilt Directory Cleanup**:
    When packages roll or are removed from the manifest, obsolete prebuilt
    directories or dangling symlinks left behind in destination directories are
    cleaned up by `garbageCollectObsoletePrebuilt` at the end of every package
    fetch, and by `cleanObsoletePrebuiltsForWorkspace` during
    `jiri worktree prune`. Removals are logged at debug level.

---

## 6. Verification & Test Suite

The package cache implementation is verified by unit and integration test
suites:

*   **`//project/package_cache_test.go`** and **`//integrationtests/package_cache_test.go`**:
    Test suites executing the state machine scenarios, verifying inode
    relationships (`stat.Ino`), fast-path stamp verification, concurrency
    locking, multi-worktree rolls, and native CIPD pruning.

*   **`//cmd/jiri/subcommands/update_test.go`**:
    Verifies `jiri update -gc` cleans obsolete cached prebuilt directories.
