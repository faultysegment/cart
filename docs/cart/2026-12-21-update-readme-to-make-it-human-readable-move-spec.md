# Specification: Human-Readable README, Compact AI Guide in AGENTS.md, and Amending Documentation ADR

- **Date:** 2026-12-21
- **Status:** Approved
- **Target File:** `docs/cart/2026-12-21-update-readme-to-make-it-human-readable-move-spec.md`
- **Related ADRs:** `2026-12-18-documentation-conventions`, `2026-12-18-consolidate-historical-specs-in-docs-cart`, `2026-12-18-adr-lifecycle-and-enforcement`, `2026-12-19-agent-isolated-run`

---

## 1. Goal & Motivation

`README.md` has grown to 461 lines (~35 KB) and blends two incompatible audiences into a single dense document:

1. **First-time human readers** looking to understand what `cart` is, why it exists, and how to build and start using it.
2. **Coding agents and contributors** looking for repository layout, internal daemon/runner subsystem architecture, Starlark Plan DSL signatures, and CLI command surfaces.

Meanwhile, `AGENTS.md` (70 lines) still carries three pre-Milestone-3 statements (`local isolated subprocesses in v1`, blanket zero-container-daemon phrasing, and `(exact isolation mechanisms to be defined in Milestone 3)`) that lag behind the implemented Milestone 3 architecture (`2026-12-19-agent-isolated-run`), and lacks a concise repository/build/DSL/CLI navigation map.

This change separates the two audiences cleanly across the two living root documents and records the amended documentation convention in a new `proposed` ADR:

- Rewrite `README.md` into a concise, plain-English human landing page (~80–95 lines, hard cap ≤ 120 lines) focused on `cart`'s pitch, how it works conceptually, minimal setup to launch `cart tui`, a compact roadmap, and pointers to deeper docs.
- Expand `AGENTS.md` into a compact, Milestone-3-accurate AI agent briefing and repository guide (~135–170 lines, hard cap ≤ 200 lines) that preserves all standing invariants while absorbing condensed codebase navigation, build/verification commands, runtime architecture summary, and Starlark DSL/CLI surface from `README.md`.
- Draft a new `proposed` ADR at `docs/adr/2026-12-21-readme-human-landing-and-agents-guide.md` formally amending `2026-12-18-documentation-conventions` (which is `implemented` and immutable).

---

## 2. Decisions & Approaches

### 2.1 Requirements & Design Decisions (Agreed During Analysis)

| Decision Area | Selected | Alternatives Rejected & Why |
| --- | --- | --- |
| **File split strategy** | Strict two-file living-doc split (`README.md` ↔ `AGENTS.md`) plus one new `proposed` ADR under `docs/adr/`; no new reference files under `docs/`. | Creating separate `docs/` CLI/DSL reference files adds extra mutable docs to maintain; dropping all moved technical context without moving a compact summary to `AGENTS.md` leaves agents without a quick Markdown map of the repo/DSL/CLI. |
| **`README.md` depth & tone** | Minimal human-readable landing page (~80–95 lines; hard cap ≤ 120 lines) in plain English without internal Go/proto/JetStream jargon. | Keeping a 150–220 line workflow guide or 260–320 line user manual preserves dense tables and slows down first-time human readers. |
| **`README.md` quickstart examples** | `cart tui`-first quickstart (Prerequisites → Build → Sandbox image one-liner + link to `sandbox/README.md` → `cart doctor` / `cart ack` / `cart login` → `./bin/cart tui`), with a one-line pointer to `./bin/cart --help` for headless CLI usage. | Embedding a 25-line `plan.star` snippet or multi-flag `cart run` walkthrough duplicates `--help` and `AGENTS.md` and pushes `README.md` past the minimal landing-page budget. |
| **`AGENTS.md` scope & length** | Compact AI navigation guide (~135–170 lines; hard cap ≤ 200 lines): keep all existing invariants/conventions (updated for Milestone 3), add condensed Repository Layout, Build & Verification Commands, Runtime Architecture Summary, and Starlark Plan DSL & CLI Surface; drop duplicated `sandbox/README.md` blocks and volatile per-flag/hotkey matrices. | A full verbatim dump (~250–320 lines) bloats every agent session context and rots whenever CLI flags or TUI keys change; an ultra-minimal move of only the file tree omits high-signal DSL/CLI orientation. |
| **ADR governance (`docs/adr/`)** | Draft a new `proposed` ADR (`docs/adr/2026-12-21-readme-human-landing-and-agents-guide.md`) amending `2026-12-18-documentation-conventions` so the new document roles are formally recorded for human approval (`cart adr approve` / `implement`). | Leaving `docs/adr/` untouched leaves `2026-12-18-documentation-conventions` describing `README.md` as the CLI/TUI reference and `AGENTS.md` as invariant-only. Editing `2026-12-18-documentation-conventions.md` in place is forbidden by immutability and host-side `VerifyADRBoundaries`. |

---

## 3. Scope

### 3.1 In Scope

1. **`README.md`:** Rewrite in plain, human-friendly English as a minimal landing page (~80–95 lines, ≤ 120 lines).
2. **`AGENTS.md`:** Update standing conventions and invariants to match implemented Milestone 3 (`2026-12-19-agent-isolated-run`), update `Document discipline` and `Documentation Map`, and add compact AI-oriented sections moved/condensed from `README.md` (~135–170 lines, ≤ 200 lines).
3. **`docs/adr/2026-12-21-readme-human-landing-and-agents-guide.md`:** Create a new valid `proposed` ADR amending `2026-12-18-documentation-conventions` to document the minimal human `README.md` and compact AI-guide `AGENTS.md` split.

### 3.2 Non-Goals & Constraints

- **No code, schema, or sandbox changes:** Do NOT modify any files under `cartd/`, `proto/`, or `sandbox/` (including `sandbox/README.md`, which remains the canonical home for `Containerfile` build args, vendor CLI layering, and `~/.config/cart/config.json`).
- **No new files under `docs/` except the single `proposed` ADR:** Do NOT create `docs/adr/README.md` (forbidden by repository convention) or additional Markdown reference docs under `docs/`.
- **Strict immutability of existing ADRs and prior specs:** Do NOT modify or delete any existing file under `docs/adr/` (including `2026-12-18-documentation-conventions.md`) or any existing file under `docs/cart/`.
- **Human-only ADR lifecycle:** The new ADR MUST be created with `status: proposed` and MUST NOT include `approved_at` or `implemented_at` timestamps. Human promotion via `cart adr approve` and `cart adr implement` occurs after run completion and branch integration.
- **English-only prose:** All three files MUST be written strictly in English.
- **No `docs/superpowers/` regressions:** Neither `README.md` nor `AGENTS.md` may reintroduce `docs/superpowers/` references (`2026-12-18-consolidate-historical-specs-in-docs-cart`).
- **No broken relative links:** Every relative Markdown link in `README.md` and `AGENTS.md` MUST resolve to an existing file or directory in the repository.

---

## 4. Detailed File Specifications

### 4.1 `README.md` (Target: ~80–95 lines, hard max: 120 lines)

**Audience & Style Rules:**
- Written for a human developer encountering `cart` for the first time.
- Short paragraphs, plain English, scannable lists, zero walls of text.
- **Forbidden internal jargon in prose:** Do NOT name internal Go structs/packages (`ContainerRunner`, `LocalSubprocessRunner`, `cartd/internal/*`), Protobuf enum names (`PTY_KIND_*`, `cart.v1.CartService`), Git plumbing flags (`core.hooksPath=/dev/null`), NATS JetStream cache-key formulas, Starlark builtin signatures, full CLI flag matrices, TUI hotkey tables, ASCII architecture diagrams, or the duplicated `~/.config/cart/config.json` JSON block. (Using `CGO_ENABLED=0` strictly inside the 2-line build command block is permitted because it is the exact static build invocation.)

**Required Sections & Content:**

1. **Title & Plain-English Pitch**
   - `# cart`
   - `**C**ART **A**utomates **R**eckless **T**ransformers.`
   - 2 short paragraphs explaining:
     - What `cart` does: a deterministic execution harness that takes control flow away from language models and runs coding agents as managed, untrusted steps inside an approved graph.
     - Why it exists: instead of an open-ended, self-steering agent loop that mixes planning, editing, and self-grading in one stream, `cart` puts explicit boundaries, clean snapshots, and independent verification around every step in self-contained Go binaries.

2. **`## How It Works`**
   - 5 concise, plain-English bullets covering:
     1. **Plan first, freeze before running:** Turn work into an explicit, reviewable task graph (or a single-task run) that freezes once approved.
     2. **Isolated by default:** Autonomous steps run inside hardened local containers (`podman` or `docker`) with zero access to host agent config or your live workspace; human-supervised interactive sessions and explicit small local runs can stay on the host.
     3. **Immutable Git snapshots:** Each step runs against a clean snapshot and exports its own local branch—your checked-out branch and working tree are never modified in place.
     4. **External verification:** Boundary checks verify only allowed files changed, then an independent external check ("oracle") must pass before the run advances.
     5. **Human checkpoints:** Review gates, bounded retries, recovery shells, and safe branch integration keep you in control whenever a step pauses or fails.

3. **`## Quickstart`**
   - **Prerequisites** (compact 4-bullet list):
     - Go toolchain (see [`cartd/go.mod`](cartd/go.mod))
     - `git`
     - `podman` (recommended, rootless) or `docker` for default isolated runs (not required for the daemon, TUI, interactive sessions, or explicit host runs)
     - Any local vendor coding CLI you want to run (for example `claude`, `agy`, or the built-in `mock` harness for testing)
   - **1. Build**
     - Static pure-Go build snippet (`cd cartd`, `CGO_ENABLED=0 go build -o ../bin/cartd ./cmd/cartd`, `CGO_ENABLED=0 go build -o ../bin/cart ./cmd/cart`).
     - 1-sentence note that `cart` automatically starts `cartd` locally when needed.
   - **2. Build the sandbox image**
     - Short `podman build -t cart-sandbox:local -f sandbox/Containerfile sandbox/` (with `docker build` comment or alternative).
     - Link directly to [`sandbox/README.md`](sandbox/README.md) for optional Go/Node build args, layering vendor CLIs (`claude`, `agy`, etc.), and `~/.config/cart/config.json` settings.
   - **3. Check setup & sign in**
     - 3-line snippet: `./bin/cart doctor`, `./bin/cart ack <harness>`, `./bin/cart login <harness>`.
     - 1-sentence note explaining Zero Auth Ownership (runs your vendor CLI's native login inside an isolated profile; `cart` never reads or stores vendor tokens).
   - **4. Launch the TUI**
     - Single command: `./bin/cart tui`.
     - 1–2 sentences explaining that the TUI drives specs, planning, ADRs, runs, gates, logs/diffs, and branch integration from one screen—and that `./bin/cart --help` lists all headless CLI commands (including single-task `cart run` and multi-step `plan.star` workflows).

4. **`## Status & Roadmap`**
   - Compact 5-row Markdown table (or 5 concise bullets) in plain language:
     - **Milestone 1** — Implemented: Core daemon, Starlark plans, Git snapshots, event log/cache, and headless CLI.
     - **Milestone 2** — Implemented: Interactive terminal UI (`cart tui`), spec/plan/ADR interactive workflows, and safe branch apply.
     - **Milestone 3** — Implemented: Two-mode execution (fail-closed OCI container isolation by default + explicit host mode), containerized oracles, isolated harness logins, and single-task `cart run`.
     - **Milestone 4** — Planned: Skills and MCP provisioning for isolated agents.
     - **Post-Prototype** — Deferred: Native Rust GPU GUI (`cart-gui`).

5. **`## Learn More`**
   - Compact 4-bullet link list:
     - [`sandbox/README.md`](sandbox/README.md) — Sandbox image customization, layering vendor CLIs, and `~/.config/cart/config.json`.
     - `docs/adr/` — Architecture Decision Records (list via `./bin/cart adr list` or `A:ADRs` in `cart tui`).
     - [`AGENTS.md`](AGENTS.md) — AI agent briefing, repository layout, runtime architecture summary, and Starlark DSL/CLI reference.
     - [`LICENSE`](LICENSE) — License terms.

---

### 4.2 `AGENTS.md` (Target: ~135–170 lines, hard max: 200 lines)

**Audience & Style Rules:**
- Written for coding agents (and human contributors reading agent instructions) working on the `cart` repository.
- High signal-to-noise ratio: concise, structured, invariant-driven, zero fluff, zero duplicated `sandbox/README.md` JSON/Dockerfile examples, and zero volatile per-flag tables or TUI keybinding tables.
- Preserve every existing architectural invariant, core vocabulary term, standing working convention, and open architectural question—updating only the stale pre-Milestone-3 statements and documentation-role wording.

**Required Sections & Content:**

1. **`## Project Identity & Core Thesis`**
   - Keep intact (core thesis and explicit prohibition against open-ended self-steering loops).

2. **`## Repository & Working Conventions`**
   - **English-only repository:** Keep intact.
   - **Decided tech stack (Milestone 3 sync):** Update to reflect implemented Milestone 3 (`2026-12-19-agent-isolated-run`):
     - Pure Go (`CGO_ENABLED=0`) `cartd`, headless `cart` CLI, and `cart tui` (Bubble Tea / Bubbles / Lip Gloss) using `go.starlark.net` and embedded NATS JetStream; deferred native Rust GPU GUI (`cart-gui`, GPUI + `libghostty-vt`).
     - Transport-agnostic Protobuf/gRPC (`proto/cart/v1/cart.proto`; Unix socket `0600` by default, opt-in TCP+TLS+bearer token).
     - Pure Starlark Plan DSL (`plan.star`) + canonical single-task synthesis inside `cartd`.
     - Two-layer Git snapshot backend (SHA-1 & SHA-256) with private bare store (`core.hooksPath=/dev/null`, no `origin` remotes), `.git`-free materialized `/workspace` directories for `isolated` mode, detached per-attempt worktrees for `unisolated` mode, and per-step exported `cart/<run-id>/<node-id>` branches.
     - Pluggable `Runner` interface with two explicit modes: fail-closed `isolated` OCI container execution (`ContainerRunner` via `podman`/`docker`, default for autonomous runs) and explicit `unisolated` host execution (`LocalSubprocessRunner` / host PTYs).
     - Retain `"Do NOT scaffold code or introduce dependencies without explicit agreement."`
   - **Self-contained binaries (Milestone 3 sync):** Refine per `2026-12-19-agent-isolated-run`—bundle runtime infrastructure inside `cart`/`cartd` with zero external databases, message brokers, or auxiliary daemons for core daemon operation, `cart tui`, tests, and `unisolated` mode; external host prerequisites are `git`, user's unmodified vendor CLIs, and a local OCI CLI (`podman` or `docker`) strictly when running `isolated` mode.
   - **Document discipline (updated role):** State that `AGENTS.md` is the concise, invariant-driven AI briefing and repository/DSL/CLI navigation guide (kept compact—no full architecture walkthroughs, duplicated `sandbox/README.md` config blocks, or exhaustive flag/hotkey tables), while `README.md` stays a minimal human-readable landing page and `docs/adr/` remains the authoritative architecture record.
   - **Specification & roadmap documents (`docs/cart/`):** Keep immutability rule intact.
   - **Architecture Decision Records (`docs/adr/`):** Keep immutability and human-only `cart adr approve|implement` lifecycle rule intact.

3. **`## Documentation Map`**
   - `README.md` — Minimal human-readable project overview, quickstart (`cart tui`), and roadmap.
   - `sandbox/README.md` — Default `Containerfile` build args, layering vendor CLIs, and `~/.config/cart/config.json` reference.
   - `docs/adr/` — Authoritative current architecture (`implemented`) and planned changes (`approved`); list with `cart adr list [--status ...]` or TUI `A:ADRs` (intentionally no `docs/adr/README.md`).
   - `docs/cart/` — Immutable feature specifications, historical design specs, and roadmap records.

4. **`## Core Vocabulary`**
   - Keep all 7 terms (`Harness`, `Plan`, `Execution Graph / Node`, `Snapshot`, `Effect`, `Executor`, `Oracle`) intact.

5. **`## Non-Negotiable Architectural Invariants`**
   - Keep Invariants 1–4 intact.
   - Update **Invariant 5 (`Default Distrust & Objective External Oracles`)** to remove the stale `(exact isolation mechanisms to be defined in Milestone 3)` wording and reflect implemented Milestone 3 rules:
     - Autonomous `node`/`merge` runs (and single-task `cart run`) default **fail-closed** to `mode="isolated"` inside hardened non-root OCI containers (`--read-only`, `--cap-drop=ALL`, `--security-opt=no-new-privileges`, pinned image digest, `.git`-free `/workspace`, zero ambient host-agent state), never silently downgrading to the host; `mode="unisolated"` is an explicit host opt-in (and default for interactive PTYs).
     - Zero Auth Ownership preserved via dedicated per-harness `<state_dir>/profiles/<harness>/` mounted as `/home/cart` (never host `$HOME`) authenticated natively via `cart login [--isolated|--unisolated]`.
     - Host-side boundary verification (`allow_write`, `.git` tampering neutralization, symlink-escape, ADR trust boundaries) runs before the Plan-declared external Oracle executes in a separate clean checkout (fresh `--network=none` container of the same pinned image digest for `isolated` nodes, unless explicitly opted in with `cmd(..., network=True)`).
     - Bounded retries with compressed failure summary; pause for human action when retries are exhausted or on `CART_BLOCKED:`.

6. **`## Build & Verification`** (NEW, compact)
   - Static pure-Go builds (`cd cartd && CGO_ENABLED=0 go build -o ../bin/cartd ./cmd/cartd && CGO_ENABLED=0 go build -o ../bin/cart ./cmd/cart`).
   - Test & ADR validation commands (`cd cartd && go test ./...`, `./bin/cart adr validate`).
   - One-line summary of remote daemon configuration (`cartd --remote-listen ... --tls-cert ... --tls-key ... --bearer-token ...`; client env `CART_REMOTE`, `CART_TLS_CA`, `CART_BEARER_TOKEN`).

7. **`## Repository Layout`** (MOVED from `README.md`, compact tree)
   - Concise tree covering `AGENTS.md`, `README.md`, `LICENSE`, `proto/` (`buf.yaml`, `buf.gen.yaml`, `cart/v1/cart.proto`), `sandbox/` (`Containerfile`, `README.md`), `cartd/` (`go.mod`, `cmd/{cart,cartd}`, `gen/proto/go`, `internal/{adr,config,engine,plan,ptymgr,rpc,runner,snapshot,store,tui}`, `e2e_test.go`, `oci_integration_test.go`), `docs/adr/`, and `docs/cart/`.

8. **`## Runtime Architecture Summary`** (MOVED & condensed from `README.md`, 5–6 tight bullets)
   - **Daemon & Protocol (`cartd` + gRPC):** Background pure-Go daemon surviving client disconnects; single `cart.v1.CartService` contract over Unix socket (`0600`) or opt-in TCP+TLS+bearer token shared by CLI, TUI, and deferred GUI.
   - **Plan Compiler & Single-Task Synthesizer:** Embedded `go.starlark.net` evaluates `plan(root)` (no `while`, recursion, I/O, or randomness); single-task `cart run` flags synthesize a canonical single-node `plan.star`; enforces limits, unique IDs, mode/image rules, reachability, and static write-scope disjointness across `join`.
   - **Embedded Event Store & Blobs:** In-process NATS JetStream (file-backed, no external port) for append-only run log, concurrency queues, image-digest-bound hermetic oracle cache, and prefix-replay index; large outputs stored as content-addressed `blobs/<sha256>`.
   - **Git Snapshots & Workspaces:** Auto-detects SHA-1/SHA-256 repos; private bare store (`core.hooksPath=/dev/null`, no remotes); `isolated` materializes `.git`-free `/workspace` via `git archive` (restoring hidden ADRs on capture); `unisolated` uses detached worktrees; accepted steps export `cart/<run-id>/<node-id>` branches.
   - **Two-Mode Runners & Isolated Profiles:** `ContainerRunner` (`podman`/`docker`, hardened non-root, pinned `sha256` digest, `--network=none` oracle containers) vs. `LocalSubprocessRunner` (refuses `isolated`); image precedence: per-node `image` > `sandbox.repo_images` > `sandbox.default_image` > `cart-sandbox:local`; per-harness `<state_dir>/profiles/<harness>/`.
   - **Workflow-Scoped PTYs:** Closed workflow set (`analyze`, `adr propose`, `plan`, `login`, paused-node `intervene`) with raw replay ring buffer and preserved intervention worktree reuse on failed verification.

9. **`## Starlark Plan DSL & CLI Surface`** (MOVED & condensed from `README.md`)
   - **Plan DSL builtins (compact list):**
     - `node(id, base, goal, inputs=[], allow_write=[], adrs=[], executor=..., oracle=..., retries=0, mode="isolated", image="")`
     - `join(snapA, snapB, ..., id=...)` — requires statically disjoint cumulative `allow_write` globs from LCA.
     - `merge(id, base, candidates=[...], goal, inputs=[], allow_write=[], adrs=[], executor=..., oracle=..., retries=0, mode="isolated", image="")`
     - `gate(id, base, prompt, inspect=[])`
     - Oracles: `cmd("...", network=False)` (non-hermetic by default), `hermetic(oracle, env_vars=[], toolchain=[])` (rejects `network=True`, binds pinned image digest when isolated), `all_of(o1, o2, ...)`.
     - **ADR scoping:** `implemented` auto-included; `approved` hidden unless listed in `adrs=[...]` (canonical ID or `docs/adr/<id>.md`); `proposed` always hidden and rejected if referenced.
   - **CLI command groups (compact grouped summary, pointing to `cart --help` for full flags):**
     - **TUI & interactive:** `cart tui`, `cart analyze`, `cart plan`, `cart attach`
     - **ADRs:** `cart adr list|show|propose|approve|implement|validate`
     - **Plan & run:** `cart eval <plan.star>`, `cart run [--approve] <plan.star>` or single-task `cart run --goal ... --executor ... --oracle ... [--allow-write ...] [--mode isolated|unisolated] [--approve]`
     - **Inspect:** `cart status [run-id]`, `cart logs [--follow|--jsonl] <run-id>`, `cart blob <sha256>`
     - **Sandbox & harnesses:** `cart doctor`, `cart ack <harness>`, `cart login [--isolated|--unisolated] <harness>`
     - **Gates, recovery & git:** `cart approve`, `cart retry`, `cart intervene`, `cart complete`, `cart reject`, `cart apply [--ff-only]`, `cart clean`

10. **`## Open Architectural Questions`**
    - Keep both unresolved architectural questions (`Step granularity` and `Project overview for the planner`) intact.

---

### 4.3 `docs/adr/2026-12-21-readme-human-landing-and-agents-guide.md` (New `proposed` ADR)

**Strict Structural Requirements (enforced by `cartd/internal/adr/parse.go` and `VerifyADRBoundaries`):**
- File path: `docs/adr/2026-12-21-readme-human-landing-and-agents-guide.md` (regular file, LF line endings).
- Byte 0 frontmatter block:
  ```yaml
  ---
  title: Minimal Human-Readable README and Compact AI Navigation Guide in AGENTS.md
  status: proposed
  date: 2026-12-21
  ---
  ```
- MUST NOT include `approved_at` or `implemented_at` frontmatter keys.
- MUST NOT set `status` to `approved` or `implemented` (rejected by host-side `VerifyADRBoundaries`).
- Body MUST follow established repository ADR conventions (matching `2026-12-18-consolidate-historical-specs-in-docs-cart.md` and `2026-12-18-documentation-conventions.md`), containing:
  - `# Minimal Human-Readable README and Compact AI Navigation Guide in AGENTS.md`
  - `## Context` — Explains why `README.md` grew into a dense dual-audience manual (~460 lines) mixing human onboarding with internal Go subsystem details, repo trees, and exhaustive CLI/DSL tables, and why amending `2026-12-18-documentation-conventions` via a new ADR is required since promoted ADRs are immutable.
  - `## Decision` — Explicitly amends the `README.md` / `AGENTS.md` document-role paragraph of `2026-12-18-documentation-conventions`:
    - `README.md` serves strictly as a minimal, plain-English human landing page (pitch, conceptual how-it-works, `cart tui`-first quickstart with a pointer to `cart --help` and `sandbox/README.md`, compact roadmap, and doc links), keeping internal implementation jargon and exhaustive reference tables out of `README.md`.
    - `AGENTS.md` serves as a compact AI briefing and repository navigation guide—retaining invariants, working conventions, vocabulary, and open questions while adding condensed build/test commands, repository layout, runtime architecture summary, and Starlark DSL/CLI surface—without duplicating `sandbox/README.md` config blocks, volatile per-flag/hotkey matrices, or full ADR rationale.
    - `sandbox/README.md` remains the canonical home for OCI sandbox image customization and `~/.config/cart/config.json`; `docs/adr/` remains the sole authoritative architecture record; `docs/cart/` remains the immutable specification archive; `docs/adr/README.md` remains omitted.
  - `## Consequences` — Positive outcomes (faster human onboarding, clearer agent orientation, zero new reference doc proliferation, lower drift from dropping volatile flag tables) and trade-offs (modest growth in `AGENTS.md` context footprint capped by keeping moved sections concise; humans seeking full CLI flags use `cart --help` or `AGENTS.md`).
  - `## Alternatives Considered` — Documenting rejected alternatives: (1) keeping a 460-line all-in-one `README.md`, (2) introducing separate `docs/` CLI/DSL reference files, (3) transferring full verbatim CLI/TUI/subsystem reference tables into `AGENTS.md`, and (4) editing `2026-12-18-documentation-conventions.md` in place.
  - `## References` — Citations to `docs/adr/2026-12-18-documentation-conventions.md`, `docs/adr/2026-12-18-consolidate-historical-specs-in-docs-cart.md`, `docs/adr/2026-12-19-agent-isolated-run.md`, `docs/cart/2026-12-21-update-readme-to-make-it-human-readable-move-spec.md`, `README.md`, `AGENTS.md`, and `sandbox/README.md`.

---

## 5. Edge Cases & Execution Notes

1. **ADR visibility during multi-node `plan.star` runs:** Per `2026-12-18-adr-lifecycle-and-enforcement`, a `proposed` ADR written by an upstream node is hidden from downstream `node`/`merge` worktrees in the same run, while preserved in the final candidate snapshot and visible to external Oracles and human `gate` nodes. Planning should therefore either author the `proposed` ADR in a parallel branch (`join`) or a final node (or a single node touching all three files) before any human review `gate`.
2. **Existing `cartd` tests:** No Go unit or E2E test reads the repository's root `README.md` or `AGENTS.md` content (existing `README.md` references in `cartd/` tests operate on synthetic temp repos), and `cartd/internal/adr` tests remain unaffected, while `cart adr validate` inspects the real `docs/adr/` directory.
3. **Line-ending normalization:** `docs/adr/2026-12-21-readme-human-landing-and-agents-guide.md` MUST use LF (`\n`) line endings with no UTF-8 BOM before byte-0 `---`.
4. **Relative Markdown link validity:** Verify every `[text](target)` relative link in `README.md` and `AGENTS.md` (excluding `http://`, `https://`, and `#anchor` links) points to an existing file or directory in the repository.
5. **Post-run human ADR promotion:** After `cart apply`, the human operator reviews and promotes the new ADR with:
   ```bash
   ./bin/cart adr approve [--commit] 2026-12-21-readme-human-landing-and-agents-guide
   ./bin/cart adr implement [--commit] 2026-12-21-readme-human-landing-and-agents-guide
   ```

---

## 6. Objective Verification / Oracle Criteria

All of the following objective checks MUST pass on the candidate snapshot before the run advances:

1. **File boundary & immutability:**
   - Only `README.md`, `AGENTS.md`, and `docs/adr/2026-12-21-readme-human-landing-and-agents-guide.md` are modified or added (enforced by `allow_write` and host-side `VerifyADRBoundaries`).
   - Zero existing files under `docs/adr/` or `docs/cart/` are modified or deleted, and `docs/adr/README.md` does not exist.
2. **`README.md` line budget, structure, and jargon hygiene:**
   - Line count: `wc -l < README.md` is at least 50 and at most 120 lines.
   - Required sections/pointers present: `# cart`, `## How It Works`, `## Quickstart`, `## Status & Roadmap`, `## Learn More`, `./bin/cart tui`, `./bin/cart --help`, `sandbox/README.md`, and `AGENTS.md`.
   - Forbidden internal jargon / moved sections absent from `README.md`: no `ContainerRunner`, `LocalSubprocessRunner`, `PTY_KIND_`, `cart.v1.CartService`, `core.hooksPath`, `cartd/internal/`, `## Repository Layout`, `## Reference`, `### Starlark Plan DSL`, `### CLI Subcommands`, or `docs/superpowers/`.
3. **`AGENTS.md` line budget, Milestone-3 accuracy, and moved sections:**
   - Line count: `wc -l < AGENTS.md` is at least 110 and at most 200 lines.
   - Required sections preserved/added: `## Project Identity & Core Thesis`, `## Repository & Working Conventions`, `## Documentation Map`, `## Core Vocabulary`, `## Non-Negotiable Architectural Invariants`, `## Build & Verification`, `## Repository Layout`, `## Runtime Architecture Summary`, `## Starlark Plan DSL & CLI Surface`, and `## Open Architectural Questions`.
   - Stale pre-Milestone-3 strings removed: no `local isolated subprocesses in v1`, no `exact isolation mechanisms to be defined in Milestone 3`, and no `docs/superpowers/`.
   - Milestone-3 accuracy present: documents `isolated` / `unisolated` two-mode execution, `ContainerRunner` / `podman` / `docker`, `sandbox/README.md`, and `cartd/internal/`.
4. **Relative Markdown link verification:**
   - Every relative Markdown link target in `README.md` and `AGENTS.md` exists on disk in the checked-out snapshot.
5. **ADR structural validation (`docs/adr/`):**
   - `docs/adr/2026-12-21-readme-human-landing-and-agents-guide.md` exists, starts at byte 0 with `---\n`, has `status: proposed` and `date: 2026-12-21`, has no `approved_at:` or `implemented_at:` lines, contains `## Context`, `## Decision`, `## Consequences`, `## Alternatives Considered`, and `## References`, and references `2026-12-18-documentation-conventions`.
   - When validated with `cartd`'s ADR validator (e.g., `cd cartd && go run ./cmd/cart adr validate --repo ..` or `./bin/cart adr validate --repo .`), exits `0` with zero errors across the entire `docs/adr/` directory.
   - Existing Go ADR and documentation-adjacent tests continue to pass (`cd cartd && go test ./internal/adr/...`).
