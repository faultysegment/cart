# Snapshot Backend & Workspace Isolation Design

**Date:** 2026-12-15  
**Status:** Approved  
**Scope:** How `cartd` stores immutable Snapshots, delivers isolated workspaces to Docker containers via scoped Git Smart HTTP, enforces formal `allow_write` boundaries, executes deterministic `join` and `merge` operations, and exports per-step branches to the user's repository.

---

## Intent & Why

`cart` represents project state between Execution Graph Nodes as a chain/DAG of immutable **Snapshots** (Invariant 4) while treating every Executor container as untrusted with **zero access to project history or host credentials** (Invariant 5).

Mounting the user's real `.git` directory or a `git worktree` directly into untrusted Docker containers violates Invariant 5 (exposes full history, remotes, and config) and opens a host RCE vector via `.git/hooks`. Conversely, host bind-mounts of materialized scratch directories suffer from Linux UID/GID permission mismatches, root/privilege requirements for OverlayFS, and slow filesystem I/O on macOS Docker Desktop or remote Docker daemons.

A **host-owned internal Git bare store in `cartd`** paired with a **scoped, per-attempt Git Smart HTTP endpoint** gives us Git's content-addressed deduplication, native Linux container filesystem speed, zero host mount/UID friction, and strict per-attempt history and write isolation.

---

## Goals, Non-Goals & Anti-Goals

### Goals
- Store every canonical immutable Snapshot as a content-addressed Git tree/commit inside `cartd`'s private bare Git repository (`Snapshot ID = Git tree SHA`).
- Deliver each Node attempt a **history-free** isolated `/workspace` inside its Docker container via a per-attempt, token-scoped Git Smart HTTP endpoint (`fetch` one orphan `base` commit, `push` only to one throwaway `candidate` branch).
- Enforce formal write boundaries (`allow_write`) and symlink-escape checks deterministically on the host (`git diff-tree base..candidate`) before any external Oracle runs.
- Support deterministic zero-LLM `join` (applying statically disjoint tree deltas over a common ancestor) and `merge` (mounting/exposing read-only candidate diffs alongside `base`).
- Export a separate local Git branch in the user's repository **for every accepted step** (`cart/<run-id>/<node-id>`), so intermediate states are inspectable in standard Git tools and the final result is simply the branch of the final step—without ever mutating the user's active branch or working tree.

### Non-Goals
- Optimizing heavy untracked dependency/build caches (`node_modules`, `target/`, Go module cache) across containers in v1 (deferred to a dedicated build-cache / Oracle-environment spec).
- Physically hiding files outside `inputs` from the container filesystem in v1 (the full Snapshot tree without Git history is present so compilers/typecheckers work; `inputs` guides prompt context and `allow_write` is strictly enforced on exit).
- Modifying the user's currently checked-out branch or uncommitted host working tree.

### Anti-Goals
- **No host `.git` or `git worktree` mounts into containers:** Containers never touch the user's `.git` directory or project history.
- **No unguarded container-to-host push:** Containers can never push to arbitrary refs, overwrite accepted Snapshot branches, or trigger Git hooks on the host.
- **No reliance on vendor CLIs to commit/push themselves:** Unmodified vendor CLIs edit files on disk; a deterministic container entrypoint wrapper handles clone-before and commit/push-after.

---

## Constraints

- Must uphold [AGENTS.md](../../../AGENTS.md) Invariants 2, 3, 4, and 5 (immutable Snapshots, content-addressed keys for Effect caching, zero history leakage, formal boundary enforcement before Oracle).
- Must work cleanly inside Go `cartd` (`CGO_ENABLED=0`) across local Linux Docker, macOS Docker Desktop, and remote Docker daemons without requiring host root privileges (`CAP_SYS_ADMIN` / OverlayFS).

---

## Approaches Considered

### Approach 1: Host Private Bare Git Store + Scoped Per-Attempt Git Smart HTTP Remote *(Selected)*
`cartd` maintains a private internal bare Git store and exposes a per-attempt, token-authenticated Git Smart HTTP endpoint on the internal Docker bridge network. Each container clones a single orphan `base` commit into its native container filesystem, runs the unmodified vendor CLI, and pushes uncommitted + committed changes to a throwaway per-attempt `candidate` branch. `cartd` validates `diff-tree base..candidate` on the host before running the Oracle and advancing accepted step branches.

- **Trade-offs:** Slightly slower startup on very large repos than host OverlayFS reflinks (due to clone/pack), and requires strict hardening of the internal Git HTTP endpoint and entrypoint capture wrapper.
- **Why selected:** Eliminates Linux UID/GID bind-mount permission bugs, needs zero host root/OverlayFS capabilities, delivers native Linux FS performance inside containers on macOS Docker Desktop and remote Docker hosts, and makes every accepted Snapshot a first-class Git branch naturally.

### Approach 2: Host Private Bare Git Store + CoW/OverlayFS Scratch Bind-Mount *(Rejected)*
Materialize Snapshots into host scratch directories via CoW reflink / OverlayFS and bind-mount into containers.

- **Trade-offs:** Fastest raw start on local Linux with btrfs/OverlayFS and zero container-to-host HTTP endpoint, but introduces Linux UID/GID ownership pain, requires host OverlayFS privileges or fallback copies, suffers bind-mount I/O overhead on macOS Docker Desktop, and breaks with remote Docker daemons.

### Approach 3: Host Private Bare Git Store + Docker Archive Stream (`CopyToContainer` / `CopyFromContainer`) *(Deferred Fallback)*
Push/pull workspace tar archives over the Docker API before start and after stop.

- **Trade-offs:** Zero container-to-host HTTP endpoint and works with remote Docker, but full tar extraction/re-archiving per attempt is heavier and less idiomatic for Git-native step branching than scoped Smart HTTP.

---

## Design Decisions

### 1. Two-Layer Git Model *(User Decision + Security Hardening)*
- **Private Internal Bare Store (`cartd`):** Stores all run history, orphan attempt bases, throwaway attempt candidates, and accepted Snapshot commits without polluting the user's `.git` with failed retries or scratch objects.
- **Per-Step Exported Branches in User's Repo *(User Decision)*:** Whenever a Node, `join`, or `merge` passes formal checks and its external Oracle, `cartd` exports the accepted commit to a dedicated branch in the user's repository (e.g., `cart/<run-id>/<node-id>`).
  - The accepted commit's Git parent(s) link directly to its input Snapshot commit(s) (single parent for `node`, multi-parent commit for `join`/`merge`), so the Git history mirrors the Execution Graph DAG.
  - The final result of a Run is simply the branch of the final step (`cart/<run-id>/<final-node-id>`).
  - Failed attempts are **never** exported to the user's repository.
  - The user's currently checked-out branch and working tree are **never** touched.

### 2. Container Workspace Delivery & Hardening *(User Decision + Security Controls)*
For each Node attempt (`<attempt-id>`):
1. **Orphan `base` Commit (History Isolation):** `cartd` creates a single **orphan** commit (zero parent commits, zero prior history) containing the exact tree of the Node's input Snapshot (full project tree respecting `.gitignore` / `.cartignore`, excluding `.git`), published under `refs/cart/attempts/<attempt-id>/base`.
2. **Scoped Git Smart HTTP Endpoint:** Served by `cartd` on the internal Docker bridge network with a single-use random bearer token:
   - Authorizes **read-only fetch** of `refs/cart/attempts/<attempt-id>/base` only (`uploadpack.allowAnySHA1InWant=false`, no other refs visible).
   - Authorizes **push** to `refs/cart/attempts/<attempt-id>/candidate` only.
   - Enforces `core.hooksPath=/dev/null` and `receive.fsckObjects=true` on the bare store, plus a configurable hard HTTP push payload limit (preventing runaway `target/` or `node_modules/` uploads).
   - Token is revoked immediately when the container stops.
3. **Deterministic Container Entrypoint Wrapper:**
   - Clones `base` (`--depth 1`) into `/workspace`.
   - Runs the unmodified vendor CLI (e.g., `claude -p`, `codex exec`, `copilot -p`, `agy -p`, `kiro-cli chat --no-interactive`, `agent -p`) under the provider-domain egress allowlist.
   - After the vendor CLI exits, deterministically captures the resulting `/workspace` state (re-initializing `.git` if the Executor deleted it) using `-c core.hooksPath=/dev/null -c core.fsmonitor=false` so Executor-planted Git hooks/config cannot hijack capture, commits any uncommitted/untracked files, and pushes to `refs/cart/attempts/<attempt-id>/candidate`.
4. **Oracle Containers:** Receive `git clone --depth 1` of the candidate tree in an isolated container with **no push permission** and **no external network** (unless explicitly declared for a non-hermetic check, pending Open Question #4).

### 3. Host-Side Formal Boundary Verification *(Invariant 5)*
Before invoking the external Oracle, `cartd` inspects `git diff-tree --no-renames -r <base-tree> <candidate-tree>` on the host:
- Every created, modified, or deleted path MUST match the Node's declared `allow_write` globs.
- Any symlink whose target resolves outside `/workspace` (e.g., absolute path or `..` escape) is rejected immediately.
- Any violation fails the attempt cleanly (discarding the candidate and counting against the Node's bounded `retries` with a compressed boundary-violation summary).

### 4. Deterministic `join` & Semantic `merge` on Git Trees
- **`join(S_A, S_B, ...)`:** On the host, `cartd` computes the non-overlapping tree deltas `diff(LCA, S_i)` (guaranteed disjoint by static `eval` check in [Plan DSL design](./2026-12-15-plan-dsl-design.md) and verified by formal boundary checks), composes the combined Git tree deterministically in memory/index without touching any working tree, records a multi-parent accepted commit, and exports its step branch.
- **`merge(base, candidates=[S_A, S_B, ...])`:** `cartd` delivers the orphan `base` commit into `/workspace` plus read-only candidate diffs/trees (e.g., mounted or fetched into a read-only `/cart/candidates/<id>/` directory outside `/workspace`), runs the merge Executor, verifies `allow_write` and Oracle on the pushed `candidate`, and records a multi-parent accepted commit linking the merged branches.

### 5. Initial Root Snapshot Capture *(Proposed Default)*
When a Run starts from a local repository, `cartd` captures `root` from the repository's current state (either `HEAD` or current working tree including tracked/untracked non-ignored files—configurable via CLI flag, defaulting to `HEAD` or clean-tree check so accidental dirty host files are explicit) as an immutable tree in `cartd`'s internal bare store.

---

## Left to the Builder

- Exact Go Git plumbing integration (`os/exec` wrapping host `git` binary vs pure-Go `go-git`, noting host `git` plumbing is typically faster and fully compatible with Smart HTTP `git-http-backend` while preserving `CGO_ENABLED=0`).
- Exact push payload size cap default (e.g., 50–100 MB, configurable per project/plan) and garbage-collection schedule for discarded `attempts/*` refs and completed `cart/<run-id>/*` branches (`cart clean`).
- Exact `.cartignore` rules for excluding untracked secrets/artifacts (`.env`, `.git`, build outputs) when capturing `root` and container candidates.
- Exact mechanism for passing read-only candidate diffs into `merge` containers (scoped read-only archive/mount vs read-only Git refs).
