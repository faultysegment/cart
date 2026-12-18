---
title: Git Snapshot Backend with Isolated Per-Attempt Worktrees
status: implemented
date: 2026-12-18
approved_at: 2026-12-18T18:15:55Z
implemented_at: 2026-12-18T18:15:55Z
---

# Git Snapshot Backend with Isolated Per-Attempt Worktrees

## Context

`cart` represents project state between Execution Graph nodes as an immutable DAG of Snapshots (`2026-12-18-starlark-plan-frozen-graph`) while treating every Executor as an untrusted black-box transformer (`2026-12-18-untrusted-executors-and-runners`). Supporting parallel tracks, clean rollback of failed attempts, deterministic effect caching and prefix replay (`2026-12-18-embedded-nats-runlog-and-cache`), and independent verification (`2026-12-18-boundary-checks-and-external-oracles`) requires isolating every attempt from the user's live working tree, `.git` history, local branches, and upstream remotes.

At the same time, `cart` is a self-contained pure-Go (`CGO_ENABLED=0`) local developer tool whose only external prerequisites are standard `git` and the user's unmodified vendor CLIs (`2026-12-18-self-contained-pure-go-stack`). Vendor CLIs expect a normal host filesystem workspace where compilers, typecheckers, and build caches work natively without container daemons, root privileges, or relying on the vendor CLI to commit or manage Git branches.

## Decision

Project state is stored as a chain and DAG of immutable Git tree Snapshots inside `cartd`'s private bare Git store, paired with history-free orphan bases, detached per-attempt worktrees, per-step exported branches, deterministic Git tree plumbing for `join`, and explicit non-destructive local integration via `cart apply`.

### Private Bare Store and Root Capture

- `cartd` maintains one private bare Git repository per target repository under its state directory, matching the user repository's Git object format (`sha1` or `sha256`).
- The private bare store has no upstream remotes and permanently disables Git hooks (`core.hooksPath=/dev/null`). All host `git` plumbing invocations run with hooks disabled, `core.fsmonitor=false`, and `GIT_TERMINAL_PROMPT=0`.
- Every canonical Snapshot is identified by its content-addressed Git tree SHA.
- Starting a run captures the user repository's `HEAD` into the private bare store by default. When explicitly opted in (`include_dirty`), `cartd` captures uncommitted working-tree changes on top of `HEAD` while honoring `.gitignore` and trusted `.cartignore` rules.
- Pre-flight input inspection reads `HEAD` and working-tree status strictly read-only, writing zero objects, refs, or index changes to either the user repository or the private bare store.

### History-Free Orphan Bases and Per-Attempt Worktrees

- Before each Executor attempt (and before a paused-node human intervention session), `cartd` constructs a single history-free orphan commit (zero parent commits) for the input Snapshot tree—filtered to strip disallowed ADR paths when ADR visibility rules apply (`2026-12-18-adr-lifecycle-and-enforcement`).
- `cartd` provisions an isolated detached worktree (`git worktree add --detach`) under its state directory from that orphan commit.
- Executors operate solely on files inside this detached worktree and never have access to the user's working tree, `.git` commit history, local branches, or `origin` remotes.

### Deterministic Capture and Separate Oracle Worktrees

- On Executor exit, `cartd` captures the workspace directly into a candidate Git tree inside the private bare store using an isolated temporary `GIT_INDEX_FILE` seeded from the base tree.
- Capture preserves already-tracked `.gitignore`'d files, reads `.cartignore` strictly from the trusted base tree (never from untrusted Executor edits or symlinks), and ignores any `.git` directory or hook modifications inside the attempt workspace.
- When ADR filtering is active, capture probes hidden ADR paths for collisions (rejecting attempts that write to hidden paths) and restores non-colliding hidden entries byte-for-byte from the base tree.
- Host-side `allow_write`, symlink-escape, and ADR trust boundary checks run purely on the base and candidate Git trees (`2026-12-18-boundary-checks-and-external-oracles`, `2026-12-18-adr-lifecycle-and-enforcement`).
- The Plan-declared external Oracle runs in a separate fresh detached worktree checked out from an orphan commit of the candidate tree.
- Both attempt and Oracle worktrees are forcefully removed and pruned after use. Failed or rejected candidates are discarded cleanly and never exported to the user repository.

### Per-Step Exported Branches

- Every accepted step (`node`, `join`, `merge`, `gate`, replayed step, or completed human intervention) is recorded as a commit in the private bare store whose parent commit(s) link directly to its input Snapshot commit(s)—single parent for linear steps and gates, multi-parent commits for `join` and `merge`—so Git history mirrors the Execution Graph DAG.
- Each accepted commit is pinned under an internal bare-store ref (`refs/cart/runs/<run-id>/nodes/<node-id>`) and exported via local `git fetch` into the user repository as `cart/<run-id>/<node-id>` without modifying `HEAD` or the working tree.
- The final deliverable of a completed run is the exported branch of its target node.
- `cart clean <run-id>` removes all exported `cart/<run-id>/*` branches from the user repository and deletes the matching internal refs from the private bare store.

### Deterministic Join and Candidate-Diff Merge

- `join` combines non-overlapping branch deltas over their lowest common ancestor (`LCA`) tree purely through Git index and tree plumbing (`read-tree`, `diff-tree`, `update-index`, `write-tree`) with no working tree and no model call. Any overlapping path modification across branches fails deterministically with a conflict error.
- `merge` provisions an orphan `base` worktree alongside read-only (`0444`) unified diff files (`<candidate-id>.diff`) in a sibling directory, runs the merge Executor, enforces boundary checks and the external Oracle on the captured candidate tree, and records a multi-parent accepted commit linking the merged branches.

### Non-Destructive Local Integration

- Integrating a completed run's final exported branch into a real local branch is an explicit human step via `cart apply` (CLI or TUI).
- By default, the target branch must not exist; `cart apply` creates it pointing at the exported branch without modifying `HEAD` or the working tree.
- Advancing an already-existing branch requires explicit `--ff-only` opt-in and permits only up-to-date or strict fast-forward updates (via `git merge --ff-only` if the target branch is currently checked out, or ancestor verification plus atomic `git update-ref` otherwise). Non-fast-forward or divergent merges are never performed automatically.

## Consequences

- **Repository safety and clean rollback:** Untrusted Executors cannot touch the user's active branch, uncommitted working tree, commit history, or upstream remotes; failed retries leave zero trace in the user repository.
- **Native inspection with standard Git tools:** Exported `cart/<run-id>/<node-id>` branches preserve exact DAG parentage so humans can diff, inspect, or review every accepted step with standard `git` commands before applying anything.
- **Fast, daemon-free execution:** Native `git` plumbing and worktrees deliver fast checkouts, captures, diffs, and zero-LLM `join` operations while keeping `cartd` pure Go (`CGO_ENABLED=0`) and compatible with host compilers and caches.
- **Residual `.git` pointer and local filesystem scope:** Each detached worktree contains a `.git` file pointing back to `cartd`'s private bare store, and v1 local-subprocess Executors share the host filesystem outside the worktree. Because the private bare store holds no user history or upstream remotes, this trade-off is accepted for the v1 runner; stricter OS/sandbox isolation sits behind the pluggable `Runner` boundary (`2026-12-18-untrusted-executors-and-runners`).
- **Ongoing ref and object cleanup:** Exported per-step branches and private bare-store objects accumulate across runs until cleaned with `cart clean <run-id>` and standard Git garbage collection.

## Alternatives Considered

- **Shared live workspace edited in place:** Rejected. Mutating the user's working tree directly prevents parallel branches, makes rollback fragile, entangles failed attempts with uncommitted human changes, and violates immutable Snapshot boundaries.
- **`git worktree` directly on the user's real `.git` repository:** Rejected. Although it requires slightly less plumbing, worktrees attached directly to the user's `.git` expose full commit history, user branches, and `origin` remotes to untrusted Executors (risking `git push` or ref tampering) and pollute the user's repository with failed retries.
- **`git archive` unpack plus fresh one-commit `git init` per attempt:** Rejected for v1. Extracting an archive into a disconnected one-commit repository removes even the `.git` pointer back to `cartd`'s private bare store, but adds full-tree unpacking cost on every attempt for large repositories when the private bare store already excludes user history and upstream remotes.
- **Container or copy-on-write filesystem snapshots:** Rejected. Requiring a container daemon, root privileges, or OS-specific filesystem features contradicts the self-contained pure-Go local tool constraint (`2026-12-18-self-contained-pure-go-stack`) and disrupts native host toolchain caches.

## References

- `docs/superpowers/specs/2026-12-15-snapshot-backend-design.md` — original snapshot backend and workspace isolation design specification
- `cartd/internal/snapshot/store.go` — private bare store initialization, root capture, orphan bases, detached worktrees, filtered capture, branch export, cleanup, and read-only pre-flight inspection
- `cartd/internal/snapshot/join.go` — deterministic Git index/tree plumbing for `join` and read-only candidate diff generation for `merge`
- `cartd/internal/snapshot/apply.go` — non-destructive local branch creation and strict `--ff-only` fast-forward integration
- `cartd/internal/snapshot/boundary.go` — host-side `allow_write`, symlink-escape, and ADR boundary verification on Git trees
- `cartd/internal/engine/orchestrator.go` — orchestrator wiring for root capture, per-attempt and Oracle worktrees, `join`/`merge`, branch export, and run cleanup
- `cartd/cmd/cart/main.go` — CLI `cart apply` and `cart clean` entry points
- `proto/cart/v1/cart.proto` — gRPC `include_dirty`, `final_branch`, `exported_branch`, and `CleanRun` snapshot contract fields
