# Specification: Milestone Roadmap Update (M3 Host-Agent Isolation, M4 Skills & MCP) and Documentation Refresh

## 1. Goal & Motivation

Update `cart`'s project documentation to reflect the revised post-Milestone 2 roadmap and recent Milestone 2 workflow additions:

1. **Insert Milestone 3 — Agent isolation from the host agent** ahead of Skills and MCP management, keeping its scope intentionally high-level until the dedicated Milestone 3 design specification is written.
2. **Shift Skills and MCP to Milestone 4** (provisioning and managing skills and MCP servers for isolated agents, building on Milestone 3).
3. **Record standing conventions and invariants in `AGENTS.md`**:
   - `cart` creates specifications, design docs, and roadmap updates under `docs/cart/`.
   - Historical specs (e.g., under `docs/superpowers/specs/` and prior docs under `docs/cart/`) are immutable and must never be edited in place; updates and superseding decisions are recorded in new documents under `docs/cart/`.
   - Add a high-level host-agent isolation invariant under Invariant 5 (`Default Distrust & Objective External Oracles`) scoped to all `cart`-managed agents while preserving Zero Auth Ownership (native local CLI authentication).
4. **Create a new superseding roadmap record** at `docs/cart/2026-12-17-milestone-roadmap-update.md` so the roadmap shift is documented cleanly under `docs/cart/` without modifying immutable historical specs.
5. **Refresh `README.md`** so its roadmap table, Milestone 2 description, `cart tui` / headless CLI documentation, workflow-scoped PTY summary, and repository layout accurately reflect both the new M3/M4 roadmap and recently implemented Milestone 2 capabilities (`cart analyze`, `cart plan`, `cart tui --spec`, `s:Spec`, and `docs/cart/`).

---

## 2. Scope

### In Scope (Repository-Root-Relative Paths)

1. **`docs/cart/2026-12-17-milestone-roadmap-update.md`** *(new file)*:
   - Concise English Markdown document recording the updated milestone roadmap:
     - **Milestone 1 (Implemented):** `cartd` daemon, root `proto/` gRPC contract, Starlark Plan DSL, Git worktree snapshots, embedded NATS JetStream event store/queues/cache, and headless `cart` CLI.
     - **Milestone 2 (Implemented):** Pure-Go dogfooding TUI (`cart tui`), interactive requirements analysis (`cart analyze` / `s:Spec` saving unique specs under `docs/cart/`), spec-aware interactive planning (`cart plan` / `p`), preserved intervention worktree reuse, `cart blob`, and safe local branch integration via `cart apply`.
     - **Milestone 3 (Planned next):** Agent isolation from the host agent (high-level scope; exact isolation surfaces and mechanisms are deferred to the future Milestone 3 design specification).
     - **Milestone 4 (Planned):** Skills and MCP provisioning and management for isolated agents (builds on Milestone 3's host-agent isolation).
     - **Post-Prototype (Deferred):** Minimalist native Rust GPU GUI (`cart-gui` with GPUI + `libghostty-vt`).
   - Explicitly states that it supersedes the earlier roadmap note (`Milestone 3: Skills & MCP management`) in the immutable historical specification `docs/superpowers/specs/2026-12-16-dogfooding-tui-design.md`.
   - Explains briefly *why* Milestone 3 precedes Milestone 4: agents must first be isolated from the host agent environment before `cart` can deterministically provide skills and MCP servers to them.

2. **`AGENTS.md`** *(edited in place)*:
   - **Under `## Repository & Working Conventions`:**
     - Add/update the document convention bullet(s) to state:
       - `cart` creates specifications, design documents, and roadmap updates under `docs/cart/` (e.g., `docs/cart/YYYY-MM-DD-<slug>-spec.md`).
       - Historical specifications (including `docs/superpowers/specs/` and prior documents under `docs/cart/`) are immutable and MUST NOT be edited in place; record changes or superseding decisions by creating a new document under `docs/cart/`.
   - **Under `## Non-Negotiable Architectural Invariants` → `### 5. Default Distrust & Objective External Oracles`:**
     - Add a concise, high-level bullet scoped to all `cart`-managed agents:
       - Isolate `cart`-managed agents from the host agent environment (while preserving native local CLI authentication / Zero Auth Ownership) so managed agents do not inherit ambient host-agent state or customizations and only receive capabilities explicitly provisioned by `cart` (exact isolation mechanisms to be defined in Milestone 3).
   - Preserve all existing sections, invariants (1–5), core vocabulary, open architectural questions, and concise style.

3. **`README.md`** *(edited in place)*:
   - **`## Status & Roadmap` table:**
     - **Milestone 1** (`Implemented`): unchanged.
     - **Milestone 2** (`Implemented`): refresh scope to include interactive requirements analysis (`cart analyze` / `s:Spec` generating unique specs under `docs/cart/`) and spec-aware planning (`cart plan` / `p`) alongside existing M2 features (`cart tui`, preserved intervention worktree reuse, `cart blob`, `cart apply`).
     - **Milestone 3** (`Planned next`): Agent isolation from the host agent.
     - **Milestone 4** (`Planned`): Skills and MCP provisioning and management for isolated agents.
     - **Post-Prototype** (`Deferred`): unchanged.
   - **`### 2. Fast Path: Interactive TUI (\`cart tui\`)`:**
     - Update command synopsis to `./bin/cart tui [--repo <dir>] [--plan <path>] [--spec <path>]`.
     - Document `--spec <path>`: optional explicit default specification file path for Analyze actions (defaults to auto-generated unique paths under `docs/cart/YYYY-MM-DD-<slug>-spec.md`).
     - Update the intro sentence for interactive PTY tasks to include interactive requirements analysis alongside planning, vendor CLI login, and paused-node shell intervention.
     - Add a row at the top of the TUI workflow table for **Interactive analysis** (`s`): launch a full-screen "grill-with-doc" analysis session (`agy`, `claude`, `mock`, or `$SHELL`) producing a unique Markdown spec under `docs/cart/` (or `--spec`), then review/edit the spec and proceed directly to planning (`p`).
     - Update the **Interactive planning** (`p`) row to note optional approved spec input (automatically carrying forward the active session's spec) alongside `cart`'s Plan DSL prompt.
     - Update the `Remote mode (CART_REMOTE)` callout to include `s` alongside `p`, `e`, local diff, and `m` as local-filesystem actions cleanly disabled with a notice.
   - **`### 3. Headless CLI Workflow` & `### CLI Subcommands` table:**
     - Add a brief step/example in Headless CLI Workflow showing `cart analyze` and `cart plan` (grounded in real CLI flags from `cartd/cmd/cart/main.go`).
     - Update the `### CLI Subcommands` reference table:
       - Update `cart tui` signature to `cart tui [--repo <dir>] [--plan <path>] [--spec <path>]`.
       - Add `cart analyze [--harness <name>] [--spec <path>] [--repo <dir>] [goal...]` — launch an interactive requirements/design analysis session saving a Markdown specification (auto-generated under `docs/cart/` by default).
       - Add `cart plan [--harness <name>] [--plan <path>] [--spec <path>] [--repo <dir>] [goal...]` — launch an interactive LLM planning session to draft `plan.star`, optionally grounded in an approved `--spec`.
   - **`## Architecture` → `### Key Subsystems` (`Workflow-Scoped PTYs & Shared Protocol`):**
     - Update the workflow-scoped PTY list to include interactive requirements analysis alongside interactive planning, native vendor login, and paused-node intervention shells (matching `PTY_KIND_ANALYSIS` in `proto/cart/v1/cart.proto`).
   - **`## Repository Layout`:**
     - Add `docs/cart/` (`cart`-generated specifications and roadmap updates) alongside `docs/superpowers/` (historical architectural design specifications and prototype implementation plans).

### Non-Goals & Anti-Goals

- **Do NOT modify any historical spec or plan under `docs/superpowers/`** (specifically `docs/superpowers/specs/2026-12-16-dogfooding-tui-design.md`, `docs/superpowers/plans/2026-12-16-prototype-milestone1-cartd-cli.md`, and `docs/superpowers/plans/2026-12-16-dogfooding-tui-milestone2.md` MUST remain untouched).
- **Do NOT modify any Go source code, Protobuf schema, tests, or `plan.star`.**
- **Do NOT prematurely specify Milestone 3's implementation details or exact isolation mechanisms** (e.g., specific config paths, env scrubbing mechanics, or OS/container sandboxing primitives) — keep Milestone 3 high-level pending its dedicated design specification.
- **Do NOT prematurely design Milestone 4's Skills/MCP schema, registry, or Starlark DSL extensions.**
- **Do NOT modify `AGENTS.md`'s existing 5-invariant structure, Core Vocabulary, or Open Architectural Questions** beyond the explicitly scoped additions above.

---

## 3. Affected Files & Boundaries

When executing this work in `cart`, the allowed write scope (`allow_write`) MUST be strictly restricted to:

- `README.md`
- `AGENTS.md`
- `docs/cart/2026-12-17-milestone-roadmap-update.md`

### Read-Only Reference Inputs

- `README.md`
- `AGENTS.md`
- `docs/superpowers/specs/2026-12-16-dogfooding-tui-design.md` (read-only reference for the superseded roadmap note)
- `cartd/cmd/cart/main.go` (read-only verification of exact `cart tui`, `cart analyze`, and `cart plan` flags)
- `cartd/internal/tui/model.go` and `cartd/internal/tui/view.go` (read-only verification of exact `s:Spec` / `p:Plan` TUI behavior and remote-mode guards)
- `proto/cart/v1/cart.proto` (read-only verification of `PTYKind` enum values)

---

## 4. Constraints & Edge Cases

- **English-only repository (`AGENTS.md`):** All written/edited documentation MUST be in English.
- **Immutability check:** `docs/superpowers/` MUST have zero diff.
- **Markdown validity:** All Markdown tables in `README.md` and `docs/cart/2026-12-17-milestone-roadmap-update.md` MUST maintain consistent column counts, valid pipe delimiters, and valid code fences.
- **Relative links:** Any relative Markdown link added to `docs/cart/2026-12-17-milestone-roadmap-update.md` (for example, pointing to `../superpowers/specs/2026-12-16-dogfooding-tui-design.md`, `../../README.md`, or `../../AGENTS.md`) MUST resolve to an existing file from `docs/cart/`.
- **CLI flag accuracy:** Every flag documented in `README.md` for `cart tui`, `cart analyze`, and `cart plan` MUST exactly match `cartd/cmd/cart/main.go` (`--repo`, `--plan`, `--spec`, `--harness`, positional `[goal...]`).
- **Consistency across updated docs:** `README.md`, `AGENTS.md`, and `docs/cart/2026-12-17-milestone-roadmap-update.md` MUST agree on:
  - Milestone 3 = Agent isolation from the host agent (`Planned next`).
  - Milestone 4 = Skills and MCP provisioning/management (`Planned`).
  - Post-Prototype = `cart-gui` (`Deferred`).
  - `docs/cart/` = canonical directory for `cart`-generated specs and updates; historical specs are immutable.

---

## 5. Objective Verification / Oracle Criteria

An external Oracle running from the repository root MUST verify all of the following conditions deterministically:

1. **File existence & non-emptiness:**
   - `test -s README.md`
   - `test -s AGENTS.md`
   - `test -s docs/cart/2026-12-17-milestone-roadmap-update.md`
2. **Historical specs untouched (enforced by `allow_write` + verified explicitly):**
   - `docs/superpowers/specs/2026-12-16-dogfooding-tui-design.md` is unmodified (no edits anywhere under `docs/superpowers/`).
3. **`README.md` roadmap & M2 documentation checks:**
   - `## Status & Roadmap` table contains:
     - a `**Milestone 3**` row with `Planned next` and `isolation` / `host agent` (and does NOT contain `Skills` or `MCP` on the Milestone 3 row),
     - a `**Milestone 4**` row with `Planned` and `Skills` and `MCP`,
     - an updated `**Milestone 2**` row mentioning `cart analyze` (or interactive analysis) and `docs/cart/`,
     - intact `**Milestone 1**` and `**Post-Prototype**` rows.
   - `README.md` documents:
     - `cart tui [--repo <dir>] [--plan <path>] [--spec <path>]`
     - `cart analyze [--harness <name>] [--spec <path>] [--repo <dir>] [goal...]`
     - `cart plan [--harness <name>] [--plan <path>] [--spec <path>] [--repo <dir>] [goal...]`
     - TUI `s` keybinding for interactive analysis,
     - `docs/cart/` in `## Repository Layout`,
     - interactive analysis in the workflow-scoped PTYs bullet under `## Architecture`.
4. **`AGENTS.md` invariant & convention checks:**
   - Contains `docs/cart/` and the immutability rule for historical specs (never edit old specs in place; create new documents under `docs/cart/`) under `## Repository & Working Conventions`.
   - Contains the high-level host-agent isolation bullet under `### 5. Default Distrust & Objective External Oracles` (referencing isolation from the host agent environment while preserving native local CLI authentication).
   - Preserves all 5 numbered invariant headings (`### 1.` through `### 5.`) and `## Open Architectural Questions`.
5. **`docs/cart/2026-12-17-milestone-roadmap-update.md` checks:**
   - Contains Milestone 1, Milestone 2, Milestone 3 (host-agent isolation, `Planned next`), Milestone 4 (Skills & MCP, `Planned`), and Post-Prototype (`Deferred`).
   - Explicitly references superseding the roadmap section of `docs/superpowers/specs/2026-12-16-dogfooding-tui-design.md`.
6. **Relative link integrity:**
   - A small POSIX/Python/Go check confirms every relative Markdown file link in `README.md`, `AGENTS.md`, and `docs/cart/2026-12-17-milestone-roadmap-update.md` resolves to an existing file or directory in the repository.
