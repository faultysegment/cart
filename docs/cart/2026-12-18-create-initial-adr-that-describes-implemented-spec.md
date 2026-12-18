# Specification: Initial ADR Set Describing the Implemented Architecture and Planned Changes

- **Date:** 2026-12-18
- **Status:** Approved
- **Target File:** `docs/cart/2026-12-18-create-initial-adr-that-describes-implemented-spec.md`

---

## 1. Goal & Motivation

Make `docs/adr/` the **single place** that describes both the **current state** of `cart` and its **planned changes**:

- **Current state** = ADRs with status `implemented`. These are automatically visible in every Executor worktree and listed in every managed prompt (`analyze`, `plan`, `adr propose`, `node`, `merge`), so they become binding architecture context for every future task.
- **Planned changes** = ADRs with status `approved`. These are visible only to tasks that explicitly select them.

Today, the architecture is spread across nine immutable historical specs (`docs/superpowers/specs/`), four `docs/cart/` documents, `AGENTS.md`, `README.md`, and the code. No `docs/adr/` directory exists yet; this work creates the first ADR set (15 ADRs) using the ADR support already implemented in `cartd` (see `docs/cart/2026-12-17-let-add-adr-support-adr-has-3-statuses-proposed-spec.md`).

---

## 2. Decisions & Approaches (agreed during analysis)

| Decision Area | Selected | Alternatives Rejected & Why |
| --- | --- | --- |
| **ADR granularity** | **One ADR per decision** (15 small ADRs). | One large overview ADR: every future change would hit one huge file that all executors read. Overview + focused ADRs: duplicate facts drift apart. |
| **Mutability** | **ADRs are immutable; every architectural change is a new ADR.** Only the `status` frontmatter (and the managed `approved_at` / `implemented_at` timestamps) changes through the human-owned lifecycle. | Editing ADRs in place loses the decision history. |
| **Supersession** | **Out of scope.** No `supersedes` convention, no `superseded` status, no deletions. The user will decide the mechanism when the first decision is actually superseded. | Defining it now is speculative. |
| **Planned changes** | **Included in this initial set** (3 ADRs: Milestone 3, Milestone 4, post-prototype GUI), recording only what is already decided. | Current-state-only: `docs/adr/` would not be the single place until later. |
| **Index** | **No `docs/adr/README.md`.** The index is `cart adr list [--status ...]` and the TUI `A:ADRs` modal. One-line pointers in root `README.md` and `AGENTS.md`. | A README listing planned ADRs leaks hidden `proposed` / unselected `approved` titles into every Executor worktree (README.md is never hidden). An implemented-only README covers half the picture and silently goes stale. |
| **ADR body** | **Short, decision-focused**: Context / Decision / Consequences / Alternatives Considered / References (+ Deferred for planned ADRs), ~80–150 lines. | Detailed self-contained ADRs rot quickly because they are immutable. Minimal ADRs lose the "why" (rejected alternatives). |
| **Source of truth** | **Code wins.** Current-state ADRs describe only behavior present in `cartd/` and `proto/` at run time; spec-only designs are excluded. References paths are mechanically checked; factual accuracy is reviewed by the human at the plan `gate`. | Spec-driven: would mark unbuilt designs as `implemented`. An extra LLM fact-checking node: not an objective oracle; not used in this run. |
| **Status promotion** | Executors write `proposed` only. After gate approval and `cart apply`, the human runs the local, **untracked** helper `cartd/bin/actualize-initial-adrs.sh` (already created; never committed) and commits `docs/adr/` manually. | `--commit` per transition: 27 noisy commits. Hand-editing status lines at the gate: skips timestamps, error-prone. |
| **`AGENTS.md`** | Stays a concise briefing (basic idea + rules) and gains a **Documentation Map** pointing to detailed docs. Existing invariants are **not** removed in this run. | Slimming invariants out now removes rules from host-agent context and widens scope. |

---

## 3. Scope

### 3.1 In Scope

1. Create exactly **15 ADR files** under `docs/adr/` at the **Git repository root** (Section 4).
2. Add a **Documentation Map** section and an ADR convention bullet to root `AGENTS.md` (Section 6.1).
3. Add a one-line pointer to `docs/adr/` in root `README.md` (Section 6.2).

### 3.2 Non-Goals & Anti-Goals

- **No code, proto, test, or `go.mod`/`go.sum` changes.** Nothing under `cartd/` or `proto/` is modified.
- **No `docs/adr/README.md`**, and no other file under `docs/adr/` besides the 15 ADRs.
- **No ADR supersession mechanism** (no `supersedes:` key, no new status, no deletion policy).
- **No status transitions inside the plan.** Executors MUST write `status: proposed`; promotion is a human post-run step (Section 7).
- **No edits to immutable historical documents** under `docs/superpowers/` or existing `docs/cart/` files (including `docs/cart/2026-12-17-milestone-roadmap-update.md`, which stays as-is; the planned ADRs become the forward-looking record).
- **No ADRs for unresolved questions.** The two "Open Architectural Questions" in `AGENTS.md` (step granularity, project overview for the planner) are not decisions and get no ADR.
- **No invented design.** Planned ADRs MUST NOT specify mechanisms that the roadmap/tech-stack docs leave open.
- **No removal or rewrite of existing `AGENTS.md` invariant sections**, and no restructuring of `README.md` beyond the pointer.
- **The status helper script is never committed** and is not produced by the plan.
- **No LLM fact-checking node** in this run.

---

## 4. The Initial ADR Set

All IDs are fixed in advance so ADRs can cross-reference each other without reading each other (see Section 8, edge case "hidden proposed ADRs").

- **Filenames:** `docs/adr/<id>.md`.
- **Date:** every ID starts with `2026-12-18-` and every `date:` frontmatter value is `2026-12-18`, **regardless of the actual run date** (the status helper script hard-codes these IDs).
- **Titles:** the titles below are normative (used verbatim in the `title:` frontmatter and the `# <title>` heading).

### 4.1 Current-State ADRs (final status `implemented`)

| # | ID | Title | Decision to record (summary) | Primary sources (non-exhaustive; verify against code) |
| --- | --- | --- | --- | --- |
| 1 | `2026-12-18-deterministic-harness-owns-control-flow` | Deterministic Harness Owns Control Flow | Deterministic code owns task shape, ordering, input assembly, boundaries, state transitions, and acceptance; an Executor is an untrusted transformer filling a slot in an approved graph and never steers the route; no open-ended self-steering agent loop. | `AGENTS.md`, `README.md`, `cartd/internal/engine/orchestrator.go`, `cartd/internal/engine/reducer.go` |
| 2 | `2026-12-18-self-contained-pure-go-stack` | Self-Contained Pure-Go Stack | `cartd` + `cart` (including TUI) are pure Go with `CGO_ENABLED=0`, embedding Starlark and NATS JetStream; only `git` and the user's unmodified vendor CLIs are host prerequisites; no external DBs/brokers/container daemons. | `docs/superpowers/specs/2026-12-15-tech-stack-design.md`, `cartd/go.mod` |
| 3 | `2026-12-18-daemon-client-grpc-protocol` | Daemon/Client Split over a Protobuf/gRPC Control Protocol | Long-lived `cartd` daemon + thin `cart` client; versioned Protobuf/gRPC `CartService`; local Unix socket by default with client auto-start of `cartd`; opt-in remote TCP listener requiring TLS + bearer token (`CART_REMOTE`, `--remote-listen`). | `docs/superpowers/specs/2026-12-15-daemon-client-architecture-design.md`, `proto/cart/v1/cart.proto`, `cartd/internal/rpc/server.go`, `cartd/internal/rpc/client.go`, `cartd/internal/rpc/auth.go`, `cartd/cmd/cartd/main.go`, `cartd/internal/config/config.go` |
| 4 | `2026-12-18-starlark-plan-frozen-graph` | Pure Starlark Plan Compiled to a Frozen Execution Graph | `plan(root)` in restricted pure Starlark (no I/O, randomness, `while`, recursion) with `node`, `join`, `merge`, `gate`; evaluation yields a content-hashed, inspectable `GraphIR` that a human reviews and that is frozen once approved. | `docs/superpowers/specs/2026-12-15-plan-dsl-design.md`, `cartd/internal/plan/eval.go`, `cartd/internal/plan/ir.go`, `cartd/internal/plan/glob.go` |
| 5 | `2026-12-18-git-snapshot-backend` | Git Snapshot Backend with Isolated Per-Attempt Worktrees | Project state is a chain of immutable Git tree Snapshots in `cartd`'s private bare store; history-free orphan bases; detached per-attempt worktrees with no access to the user's `.git`/remotes; per-step exported branches; `join`; non-destructive local integration via `cart apply`. | `docs/superpowers/specs/2026-12-15-snapshot-backend-design.md`, `cartd/internal/snapshot/store.go`, `cartd/internal/snapshot/join.go`, `cartd/internal/snapshot/apply.go` |
| 6 | `2026-12-18-embedded-nats-runlog-and-cache` | Embedded NATS JetStream Run Log, Queues, and Effect Cache | Append-only run log of state transitions; queues; content-addressed effect cache and blob store; prefix replay of unchanged upstream nodes from the log instead of new model calls. | `docs/superpowers/specs/2026-12-15-runlog-cache-queue-design.md`, `cartd/internal/store/nats.go`, `cartd/internal/store/blobs.go`, `cartd/internal/engine/reducer.go` |
| 7 | `2026-12-18-untrusted-executors-and-runners` | Untrusted Executors behind a Pluggable Runner | Pluggable `Runner` (local isolated one-shot subprocesses in v1); vendor CLI harness registry (`agy`, `claude`, deterministic `mock`); zero vendor-auth ownership; each node starts from clean managed context (invariants, step goal, explicit inputs) rather than accumulated history. | `docs/superpowers/specs/2026-12-14-executor-harnesses-design.md`, `cartd/internal/runner/runner.go`, `cartd/internal/runner/harness.go`, `cartd/internal/runner/summary.go` |
| 8 | `2026-12-18-boundary-checks-and-external-oracles` | Host-Side Boundary Checks and External Oracles | Executors never grade their own work: host-side `allow_write` and symlink-escape checks, then the Plan-declared Oracle in a separate clean checkout of the candidate Snapshot; only a passing Oracle advances the graph; plain `cmd(...)` is non-hermetic, `hermetic(...)` opts into caching; bounded retries with compressed failure summaries. | `docs/superpowers/specs/2026-12-16-oracle-hermeticity-and-prototype-scope-design.md`, `cartd/internal/snapshot/boundary.go`, `cartd/internal/runner/oracle.go` |
| 9 | `2026-12-18-human-gates-and-intervention` | Human Gates, Pausing, and Non-Mutating Recovery | Planned `gate` nodes; pause on exhausted retries or `CART_BLOCKED:`; human actions approve / retry with hint / intervene + complete by hand (still gated by boundaries and Oracle) / reject and re-run with prefix replay; pre-flight validation of focus `inputs` before a run starts. | `docs/superpowers/specs/2026-12-15-human-intervention-and-gates-design.md`, `docs/cart/2026-12-17-error-rror-required-focus-input-docs-cart-2026-spec.md`, `cartd/internal/engine/preflight.go`, `cartd/internal/engine/orchestrator.go` |
| 10 | `2026-12-18-interactive-pty-workflows-and-tui` | Interactive PTY Workflows and the Dogfooding TUI | Workflow-scoped PTYs for `analyze` (specs under `docs/cart/YYYY-MM-DD-<slug>-spec.md`), `plan`, `adr propose`, vendor login, and paused-node intervention; Bubble Tea / Lip Gloss `cart tui` that suspends itself and hands the real terminal to PTY sessions. | `docs/superpowers/specs/2026-12-16-dogfooding-tui-design.md`, `cartd/internal/ptymgr/manager.go`, `cartd/internal/rpc/pty_client.go`, `cartd/internal/plan/planner_prompt.go`, `cartd/internal/plan/spec_path.go`, `cartd/internal/tui/model.go` |
| 11 | `2026-12-18-adr-lifecycle-and-enforcement` | ADR Lifecycle and Deterministic Enforcement | `docs/adr/YYYY-MM-DD-<slug>.md` with `---` frontmatter; statuses `proposed → approved → implemented`, all transitions human-only; `implemented` auto-included, `approved` only when selected (`adrs=[...]`, `--adr`), `proposed` never; hard worktree filtering with transparent restoration on capture; host-side ADR trust checks. **ADRs are immutable: every architectural change is a new ADR.** | `docs/cart/2026-12-17-let-add-adr-support-adr-has-3-statuses-proposed-spec.md`, `cartd/internal/adr/access.go`, `cartd/internal/adr/parse.go`, `cartd/internal/adr/transition.go`, `cartd/internal/snapshot/boundary.go` |
| 12 | `2026-12-18-documentation-conventions` | Documentation Conventions | English-only repository artifacts; specs/design docs/roadmap records created under `docs/cart/` (`YYYY-MM-DD-<slug>-spec.md`); historical specs (`docs/superpowers/specs/`, prior `docs/cart/`) are immutable and changes are recorded in new documents; ADRs are immutable; `docs/adr/` is the single place for current architecture (`implemented`) and planned changes (`approved`), indexed via `cart adr list` / TUI `A:ADRs` (no `docs/adr/README.md`, to avoid leaking hidden ADRs); `AGENTS.md` is a concise briefing pointing to detailed docs. | `AGENTS.md`, `docs/cart/2026-12-18-create-initial-adr-that-describes-implemented-spec.md` |

### 4.2 Planned ADRs (final status `approved`)

| # | ID | Title | Decision to record | Primary sources |
| --- | --- | --- | --- | --- |
| 13 | `2026-12-18-host-agent-isolation` | Milestone 3: Isolate Managed Agents from the Host Agent | All `cart`-managed agents will be isolated from the host agent environment (no inherited ambient host-agent state or customizations; only capabilities explicitly provisioned by `cart`) while preserving native local CLI authentication. Must precede Milestone 4. | `docs/cart/2026-12-17-milestone-roadmap-update.md`, `AGENTS.md` |
| 14 | `2026-12-18-skills-and-mcp-provisioning` | Milestone 4: Skills and MCP Provisioning for Isolated Agents | `cart` will deterministically provision and manage skills and MCP servers for isolated agents; depends on `2026-12-18-host-agent-isolation`. | `docs/cart/2026-12-17-milestone-roadmap-update.md` |
| 15 | `2026-12-18-native-gpu-gui` | Post-Prototype Native GPU GUI (`cart-gui`) | Deferred minimalist native desktop client in Rust with GPUI + `libghostty-vt`, consuming the same language-neutral daemon protocol, keeping `cartd` cgo-free. | `docs/superpowers/specs/2026-12-15-tech-stack-design.md`, `docs/cart/2026-12-17-milestone-roadmap-update.md` |

Planned ADRs record **only** what those sources already decide (purpose, ordering/dependency, and—for #15—the chosen tech stack and v1 minimal scope). Everything else goes into their `## Deferred` section (e.g., for #13: exact isolation surfaces and mechanisms; for #14: provisioning model and management surfaces; for #15: delivery timing and feature set beyond the minimal v1 scope).

---

## 5. ADR File Format Contract

Every ADR MUST satisfy the parser/validator in `cartd/internal/adr` **and** the stricter conventions below.

### 5.1 Frontmatter

Exactly these three keys, in this order, starting at byte 0, LF line endings:

```markdown
---
title: <Title from Section 4, verbatim>
status: proposed
date: 2026-12-18
---
```

- No other keys (no `id`, `supersedes`, `author`, `approved_at`, `implemented_at`).
- `status` MUST be `proposed` when written by the plan.

### 5.2 Body

Sections in this exact order, as level-2 headings:

1. `# <Title>` (level-1, identical to `title:`)
2. `## Context` — the problem/forces that led to the decision.
3. `## Decision` — normative rules stated as facts ("Executors run in detached worktrees from `cartd`'s private bare store and never see the user's `.git`"), not implementation walkthroughs.
4. `## Consequences` — benefits, costs, and constraints the decision imposes on future work.
5. `## Alternatives Considered` — rejected options and why (sourced from historical specs where available).
6. `## Deferred` — **planned ADRs (#13–#15) only; MUST NOT appear in current-state ADRs (#1–#12).** Lists what is explicitly not yet decided.
7. `## References` — Markdown bullet list; every bullet starts with a backticked repo-root-relative path, e.g. ``- `cartd/internal/snapshot/store.go` — private bare store and worktree provisioning``.

Content rules:

- **Length:** soft target 80–150 lines; hard bounds enforced by the Oracle: 40–200 lines (whole file).
- **English only.**
- **Code wins** for current-state ADRs: describe only behavior that exists in `cartd/` and `proto/`. If a historical spec describes something not implemented, omit it (or, if the roadmap already schedules it, leave it to #13–#15). Do not mark unbuilt behavior as implemented.
- **Rule-level, stable detail:** avoid volatile details (exact RPC field lists, event type enumerations, line numbers, flag defaults) unless they are part of the decision itself.
- **Cross-references** to other ADRs use canonical IDs from Section 4 in backticks (e.g., `` `2026-12-18-git-snapshot-backend` ``). A referenced ADR need not be readable by the writing Executor.
- **References paths** MUST be repo-root-relative paths that exist in the run's snapshot (files or directories). ADR-to-ADR references go in body text, not in `## References` (other ADRs are hidden from the Executor and may not yet exist in its snapshot).
- No mention of hidden/planned ADR content in current-state ADRs beyond ID cross-references where genuinely needed.

---

## 6. Pointer Edits

### 6.1 `AGENTS.md`

- Add a new section `## Documentation Map` (placed after `## Repository & Working Conventions`) listing, at minimum:
  - `README.md` — user-facing overview, quickstart, CLI/TUI reference.
  - `docs/adr/` — single source of truth for current architecture (`implemented` ADRs) and planned changes (`approved` ADRs); list with `cart adr list [--status ...]` or TUI `A:ADRs`.
  - `docs/cart/` — feature specifications, design documents, and roadmap records.
  - `docs/superpowers/` — immutable historical specs and plans.
- Add one bullet under `## Repository & Working Conventions`: ADRs live in `docs/adr/`, are immutable (every architectural change is a new ADR), and change status only through the human-owned `cart adr approve|implement` lifecycle.
- Keep all other sections byte-for-byte unchanged (Project Identity, Core Vocabulary, Non-Negotiable Architectural Invariants, Open Architectural Questions).

### 6.2 `README.md`

- Add one short sentence/line (in the `## Architecture` section or the `## Status & Roadmap` section) stating that architecture decisions—current state and planned changes—live in `docs/adr/` and can be listed with `cart adr list`.
- No other `README.md` changes.

---

## 7. Post-Run Human Procedure

1. **Gate review** (plan's final `gate`): read all 15 ADRs for factual accuracy against the code. Corrections happen **here**, while ADRs are still `proposed` (gate edits may modify `docs/adr/` freely as long as it stays structurally valid). After promotion, ADRs are immutable.
2. **Integrate:** `cart apply` the run's final branch into the user's repository.
3. **Promote statuses:** run the untracked helper (already created at `cartd/bin/actualize-initial-adrs.sh`; `cartd/bin/` is gitignored):
   ```bash
   DRY_RUN=1 cartd/bin/actualize-initial-adrs.sh /home/blackcat/src/cart   # preview
   cartd/bin/actualize-initial-adrs.sh /home/blackcat/src/cart
   ```
   It validates `docs/adr/`, checks all 15 IDs exist, approves all 15, marks #1–#12 implemented, skips already-reached states (idempotent), never uses `--commit`, and verifies 12 `implemented` + 3 `approved`. `CART` overrides the `cart` binary path.
4. **Commit** `docs/adr/` manually (e.g., `adr: approve and implement initial ADR set`).

---

## 8. Constraints & Edge Cases

- **Repository root vs. launch directory:** `cartd` snapshots capture the whole Git repository (`git fetch <repo> HEAD`), so ADRs MUST live at the repository root `docs/adr/`. `cart adr ...` commands resolve `docs/adr/` relative to `--repo` (default: current directory); when launched from `cartd/`, pass `--repo <repo-root>` explicitly (the helper script does this).
- **Spec location precondition:** this spec MUST be committed at the repository root path `docs/cart/2026-12-18-create-initial-adr-that-describes-implemented-spec.md` before `cart run` (ADR #12 references it, and the Oracle checks References paths exist). If it was saved under `cartd/docs/cart/` because the analysis session ran from `cartd/`, move it to the root path first.
- **Hidden proposed ADRs between nodes:** during the run every new ADR is `proposed`, so downstream nodes cannot see ADRs written by upstream nodes (they are filtered out of worktrees but preserved in snapshots). Nodes MUST NOT depend on reading sibling ADRs; they rely on the fixed IDs and titles in Section 4. An Executor creating a file at a hidden ADR path fails the boundary check, so each ADR path must be written by exactly one node.
- **Executor trust boundaries:** `VerifyADRBoundaries` already rejects malformed ADRs, nested files, symlinks, non-`proposed` statuses, and edits to existing `approved`/`implemented` ADRs. Each node's `allow_write` SHOULD be narrowed to exactly the ADR file(s) it owns (and `AGENTS.md` / `README.md` only for the pointer node).
- **Fixed date:** IDs and `date:` use `2026-12-18` even if the run happens later.
- **Immutability after promotion:** once approved/implemented, an ADR is never edited; a factual error discovered later is fixed by a new ADR (mechanism deferred, see Section 2).
- **No-change files:** `docs/superpowers/**`, existing `docs/cart/**`, `cartd/**`, `proto/**` remain unchanged.

---

## 9. What Is Left to the Builder (Planner)

- Node decomposition and parallelism (e.g., one node per ADR or small groups; a separate node for pointer edits), Executor choice, retries, and the exact Oracle shell commands—subject to Section 10.
- Exact prose of each ADR within the Section 5 contract and Section 4 scope.
- Exact wording/placement of the `README.md` pointer line within the allowed sections.

---

## 10. Objective Verification / Oracle Criteria

### 10.1 Enforced by the Harness (no Oracle needed)

- `allow_write` and symlink boundary checks.
- `VerifyADRBoundaries`: structural validity of `docs/adr/` (filename pattern, frontmatter, required keys, valid statuses, non-empty body, no nested files/symlinks) and `proposed`-only authoring.

### 10.2 Per-ADR Oracle (each node writing ADR `<id>`)

For `f=docs/adr/<id>.md`:

1. `test -f "$f"`.
2. Lines 1–5 are exactly `---`, `title: <Title>`, `status: proposed`, `date: 2026-12-18`, `---`.
3. Exactly one line `# <Title>`.
4. Level-2 headings appear in this order and no others: `## Context`, `## Decision`, `## Consequences`, `## Alternatives Considered`, [`## Deferred` — present iff the ADR is #13–#15], `## References`.
5. `wc -l < "$f"` is between 40 and 200 inclusive.
6. `## References` contains at least one bullet, and every bullet in `## References` starts with a backticked path that exists (`test -e`) relative to the repository root.
7. No CR characters (`! grep -q $'\r' "$f"`).

### 10.3 Final Oracle (on the joined/merged candidate before the `gate`)

1. `ls docs/adr/` lists exactly the 15 files `<id>.md` from Section 4 and nothing else (in particular no `README.md`).
2. Every ADR passes the per-ADR checks in 10.2.
3. `grep -c '^status: proposed$' docs/adr/*.md` totals 15; no file contains `status: approved` or `status: implemented`.
4. `AGENTS.md` contains `## Documentation Map` and the strings `docs/adr/`, `docs/cart/`, `docs/superpowers/`, and `cart adr list`.
5. `README.md` contains `docs/adr/` and `cart adr list`.
6. No other files changed: enforced by the Harness via each node's narrowed `allow_write` (no `cartd/`, `proto/`, `docs/superpowers/`, or existing `docs/cart/` files in any `allow_write`).
7. `AGENTS.md` still contains all four required existing sections (`## Project Identity & Core Thesis`, `## Core Vocabulary`, `## Non-Negotiable Architectural Invariants`, and `## Open Architectural Questions`), verified intact at the gate via `git diff AGENTS.md`.

### 10.4 Human Acceptance (gate + post-run)

1. Gate: human confirms factual accuracy of all 15 ADRs against the code.
2. Post-run: `cartd/bin/actualize-initial-adrs.sh` exits `0`, and `cart adr list --repo <repo-root> --status implemented` shows exactly #1–#12 while `--status approved` shows exactly #13–#15; `cart adr validate --repo <repo-root>` exits `0`.
3. `git status` shows `cartd/bin/actualize-initial-adrs.sh` is not tracked.
