# Specification: Snapshot Backend & Workspace Isolation

- **Date:** 2026-12-15
- **Status:** Approved (updated: v1 isolated `git worktree` from `cartd` private bare store, no container daemon)
- **Target File:** `docs/cart/2026-12-15-snapshot-backend-spec.md`
- **Scope:** How `cartd` stores immutable Snapshots, provisions isolated per-attempt `git worktree` workspaces from its private bare Git store, enforces formal `allow_write` boundaries, executes deterministic `join` and `merge` operations, and exports per-step branches to the user's repository.
- **Origin:** Migrated from historical `docs/superpowers/specs/2026-12-15-snapshot-backend-design.md` (original date and body prose preserved).
- **Related ADRs:** `2026-12-18-git-snapshot-backend` (see `docs/adr/` via `cart adr list` for current architecture and planned changes).

---

## Intent & Why

`cart` represents project state between Execution Graph Nodes as a chain/DAG of immutable **Snapshots** (Invariant 4) while keeping untrusted Executors away from the user's live working tree, real `.git` history, and `origin` remotes (Invariant 5).

Creating worktrees directly inside the user's own `.git` repository exposes full project history and `origin` remotes to the Executor (risking accidental `git push`, `git checkout main`, or branch pollution from failed retries). Instead, `cartd` maintains a **private internal bare Git store** and provisions **detached per-attempt `git worktree` checkouts** on orphan 1-commit `base` Snapshots. This gives instant native filesystem speed, zero external runtime daemons, clean separation from the user's `.git`, and first-class per-step exported branches.

---

## Goals, Non-Goals & Anti-Goals

### Goals
- Store every canonical immutable Snapshot as a content-addressed Git tree/commit inside `cartd`'s private bare Git repository (`Snapshot ID = Git tree SHA`).
- Provision each Node attempt an isolated, detached **`git worktree`** checked out at a single **orphan `base` commit** (zero parent history, zero `origin` remotes, zero user branches).
- Capture the resulting workspace tree on the host after the Executor exits (ignoring any `.git` manipulation by the Executor), enforce formal write boundaries (`allow_write`) and symlink-escape checks (`git diff-tree base..candidate`), and run the external Oracle in a **separate clean worktree** of the candidate Snapshot.
- Support deterministic zero-LLM `join` (applying statically disjoint tree deltas over a common ancestor) and `merge` (providing read-only candidate diffs alongside `base`).
- Export a separate local Git branch in the user's repository **for every accepted step** (`cart/<run-id>/<node-id>`), so intermediate states are inspectable in standard Git tools and the final result is simply the branch of the final step—without ever mutating the user's active branch or working tree.

### Non-Goals
- Hard OS/container-level filesystem or network confinement in v1 (deferred behind the pluggable `Runner` interface).
- Physically hiding files outside `inputs` from the attempt workspace in v1 (the full Snapshot tree without user Git history is checked out so host compilers/typecheckers work; `inputs` guides prompt context and `allow_write` is strictly enforced on exit).
- Modifying the user's currently checked-out branch or uncommitted host working tree.

### Anti-Goals
- **No worktrees created directly on the user's real `.git`:** Failed retries and Executor scratch state never touch or pollute the user's repository.
- **No `origin` remotes inside `cartd`'s private bare store:** An Executor inside an attempt worktree can never accidentally push to upstream remotes.
- **No reliance on vendor CLIs to commit or manage branches:** Unmodified vendor CLIs edit files on disk; `cartd` captures the resulting workspace tree deterministically on exit.

---

## Constraints

- Must uphold [AGENTS.md](../../AGENTS.md) Invariants 2, 3, 4, and 5 (immutable Snapshots, content-addressed keys for Effect caching, formal boundary enforcement before Oracle, clean rollback).
- Must work cleanly inside pure Go `cartd` (`CGO_ENABLED=0`) on Linux and macOS using only standard `git` with zero root privileges or external daemons.

---

## Approaches Considered

### Approach 1: `cartd` Private Bare Git Store + Detached Per-Attempt `git worktree` *(Selected)*
`cartd` maintains a private internal bare Git store (separate from the user's `.git`, with no `origin` remotes and `core.hooksPath=/dev/null`). For each Node attempt, `cartd` creates an orphan 1-commit `base` Snapshot and runs `git --git-dir=<bare> worktree add --detach <attempt-dir> <base-commit>`. After the unmodified vendor CLI exits, `cartd` captures the resulting tree directly from `<attempt-dir>` into the bare store, validates `git diff-tree base..candidate` against `allow_write` and symlink escapes, runs the Oracle in a fresh read-only/clean worktree of `candidate`, and exports passing steps to `cart/<run-id>/<node-id>` in the user's repo.

- **Trade-offs:** A `git worktree` contains a `.git` pointer file back to `cartd`'s private bare store (acceptable in v1 local-subprocess mode since no user history or `origin` lives there; stronger isolation can replace the workspace transport behind `Runner` later).
- **Why selected:** Instant checkout, zero container daemon overhead, native host toolchain/cache compatibility, zero pollution of the user's `.git`, and natural per-step Git branch export.

### Approach 2: `git worktree` Directly on the User's Real Repository *(Rejected)*
Create attempt worktrees directly inside the user's own `.git`.

- **Trade-offs:** Slightly less plumbing, but exposes full commit history, user branches, and `origin` remotes to untrusted Executors, and litters the user's `.git` with failed retry branches/objects.

### Approach 3: `git archive` Unpack + Fresh 1-Commit `git init` per Attempt *(Alternative)*
Extract `base` via `git archive` and initialize a completely disconnected 1-commit `.git` per attempt directory.

- **Trade-offs:** Eliminates even the `.git` pointer back to `cartd`'s bare store, at the cost of slower full tree unpacking on large repositories. Easy to offer later as an optional stricter workspace mode behind the same `Workspace` interface.

---

## Design Decisions

### 1. Two-Layer Git Model *(User Decision)*
- **Private Internal Bare Store (`cartd`):** Stores all orphan attempt bases, throwaway attempt candidates, and accepted Snapshot commits (`core.hooksPath=/dev/null`, zero upstream remotes) without polluting the user's `.git`.
- **Per-Step Exported Branches in User's Repo *(User Decision)*:** Whenever a Node, `join`, or `merge` passes formal checks and its external Oracle, `cartd` exports the accepted commit to a dedicated branch in the user's repository (e.g., `cart/<run-id>/<node-id>`).
  - The accepted commit's Git parent(s) link directly to its input Snapshot commit(s) (single parent for `node`, multi-parent commit for `join`/`merge`), so the Git history mirrors the Execution Graph DAG.
  - The final result of a Run is simply the branch of the final step (`cart/<run-id>/<final-node-id>`).
  - Failed attempts are **never** exported to the user's repository.
  - The user's currently checked-out branch and working tree are **never** touched.

### 2. Per-Attempt Worktree Lifecycle
1. **Orphan `base` Commit:** `cartd` creates a single **orphan** commit (zero parent commits) containing the exact tree of the Node's input Snapshot (full project tree respecting `.gitignore` / `.cartignore`, excluding `.git`).
2. **Executor Worktree:** `cartd` provisions a detached worktree (`git worktree add --detach <attempt-workspace> <base-commit>`), spawns the unmodified vendor CLI with `cwd = <attempt-workspace>`, and removes the worktree once captured.
3. **Deterministic Capture:** After the Executor exits, `cartd` snapshots `<attempt-workspace>` (ignoring any `.git` files/config modified inside the workspace, using `-c core.hooksPath=/dev/null -c core.fsmonitor=false` and a clean temporary index) into a candidate Git tree inside its private bare store.
4. **Separate Oracle Worktree:** Before accepting the candidate, `cartd` checks out the verified candidate tree into a **separate fresh detached worktree** to execute the Plan-declared external Oracle independently of the Executor's workspace.

### 3. Host-Side Formal Boundary Verification *(Invariant 5)*
Before invoking the external Oracle, `cartd` inspects `git diff-tree --no-renames -r <base-tree> <candidate-tree>`:
- Every created, modified, or deleted path MUST match the Node's declared `allow_write` globs.
- Any symlink whose target resolves outside the workspace (e.g., absolute path or `..` escape) is rejected immediately.
- Any violation fails the attempt cleanly (discarding the candidate worktree and counting against the Node's bounded `retries` with a compressed boundary-violation summary).

### 4. Deterministic `join` & Semantic `merge` on Git Trees
- **`join(S_A, S_B, ...)`:** `cartd` computes the non-overlapping tree deltas `diff(LCA, S_i)` (guaranteed disjoint by static `eval` check in [Plan DSL design](./2026-12-15-plan-dsl-spec.md) and verified by formal boundary checks), composes the combined Git tree deterministically via Git index/tree plumbing without touching any working tree, records a multi-parent accepted commit, and exports its step branch.
- **`merge(base, candidates=[S_A, S_B, ...])`:** `cartd` provisions the orphan `base` worktree plus read-only candidate diffs/views in a sibling read-only directory referenced in the merge prompt, runs the merge Executor, verifies `allow_write` and Oracle on the captured `candidate`, and records a multi-parent accepted commit linking the merged branches.

### 5. Initial Root Snapshot Capture *(Proposed Default)*
When a Run starts from a local repository, `cartd` captures `root` from the repository's current `HEAD` by default (with an explicit CLI flag if the user wants to include uncommitted working-tree edits) as an immutable tree in `cartd`'s private bare store.

---

## Left to the Builder

- Exact Go Git plumbing integration (`os/exec` wrapping host `git` binary with `-c core.hooksPath=/dev/null` while preserving `CGO_ENABLED=0`).
- Cleanup and garbage-collection policy (`git worktree prune`, `cart clean <run-id>` removing exported `cart/<run-id>/*` branches and private bare store refs).
- Exact `.cartignore` rules for excluding untracked secrets/artifacts (`.env`, `.git`, build outputs) when capturing `root` and attempt candidates.
- Exact layout of read-only candidate diff files exposed to `merge` nodes.
