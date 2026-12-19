# Specification: Executor Harnesses & EULA Boundary

- **Date:** 2026-12-14
- **Status:** Approved (updated: v1 local subprocess runner, no container daemon)
- **Target File:** `docs/cart/2026-12-14-executor-harnesses-spec.md`
- **Scope:** How `cart` integrates with subscription-backed, unmodified first-party LLM vendor coding harnesses locally without relying on direct pay-as-you-go LLM API keys.
- **Origin:** Migrated from historical `docs/superpowers/specs/2026-12-14-executor-harnesses-design.md` (original date and body prose preserved).
- **Related ADRs:** `2026-12-18-untrusted-executors-and-runners` (see `docs/adr/` via `cart adr list` for current architecture and planned changes).

---

## Intent & Why

`cart` is a **local deterministic orchestrator** that delegates individual Execution Graph Nodes to external LLM vendor coding harnesses (such as GitHub Copilot CLI, Google Antigravity, Amazon Kiro CLI, OpenAI Codex CLI, Cursor CLI, and Anthropic Claude Code) rather than re-implementing an agent loop over raw LLM APIs.

Running unmodified vendor CLIs under the developer's own local subscriptions avoids separate per-token API billing, while introducing two practical constraints:

1. **Vendor EULA / ToS boundaries:** Vendors aggressively ban OAuth token extraction, third-party credential proxying, binary modification, and multi-user subscription sharing, while treating unmodified local CLI execution differently across plans and providers.
2. **Auth concurrency & workspace isolation:** Running parallel Nodes against a rotating on-disk OAuth credential store can invalidate sessions, and untrusted Executors must operate in isolated per-attempt workspaces rather than mutating the user's real repository in place.

This design establishes a neutral, EULA-safe Executor boundary behind a pluggable `Runner` interface that fits `cart`'s Snapshot model and leaves legal compliance responsibility explicitly with the user.

---

## Goals, Non-Goals & Anti-Goals

### Goals
- Support unmodified, first-party vendor coding CLIs as swappable Executors behind `cart`'s `Snapshot_in -> Snapshot_candidate` contract.
- Keep `cart` strictly out of authentication: check harness readiness and optionally launch the vendor's native login flow, nothing more.
- Run every Node attempt as an isolated local one-shot subprocess inside its own per-attempt `git worktree` (behind a pluggable `Runner` interface so stronger OS/sandbox isolation can be added later without changing the Executor contract).
- Support configurable per-harness parallelism (`max_concurrency`) so rotating OAuth stores are not corrupted by parallel Nodes.
- Require explicit user acknowledgment of legal/ToS risks per harness rather than policing vendor EULAs in code.

### Non-Goals
- Tracking, interpreting, or enforcing changing vendor EULAs inside `cart`.
- Implementing OAuth login flows, token parsers, or token refreshers.
- Hard OS/container-level filesystem or network sandboxing in v1 (v1 uses isolated per-attempt workspaces, scrubbed env, and strict host-side `allow_write` + external Oracle verification; stronger isolation can plug behind `Runner` later).
- Supporting hosted multi-tenant SaaS execution or shared CI runner pools on personal subscriptions.

### Anti-Goals
- **No OAuth extraction or proxying:** Never strip, parse, or replay a vendor's OAuth token outside its unmodified binary.
- **No binary modification:** Vendor binaries run untouched.
- **No direct mutation of the user's active repository:** Executors always run in isolated per-attempt workspaces detached from the user's working tree and `origin` remotes.

---

## Constraints

- **Deployment model:** Local orchestrator running on a developer's own machine using that developer's own installed binaries and subscriptions.
- **Architectural invariants:** Must uphold [AGENTS.md](../../AGENTS.md) Invariants 1–5 (deterministic control flow, immutable Snapshots, clean-slate Nodes, formal boundaries, and external Oracles).

---

## Approaches Considered

### Approach 1: Uniform Ephemeral One-Shot CLI Subprocess per Attempt *(Selected)*
Each Node attempt spawns the unmodified vendor CLI as a one-shot non-interactive subprocess (`copilot -p`, `agy -p`, `kiro-cli chat --no-interactive`, `codex exec`, `agent -p`, `claude -p`) inside an isolated per-attempt workspace, using the user's native local CLI authentication, captures structured stdout/JSON logs, and tears down the process before `cartd` captures and verifies the candidate Snapshot. Execution goes through a pluggable `Runner` interface.

- **Trade-offs:** Less granular mid-step interaction than a bidirectional RPC protocol, and v1 relies on workspace isolation + post-hoc verification rather than hard OS/container confinement.
- **Why selected:** Matches `cart`'s stateless `Snapshot_in -> Snapshot_candidate` invariant exactly (zero cross-Node state), requires zero container tooling or image maintenance, uses native host toolchains/caches effortlessly, keeps per-vendor adapters thin, and stays inside the safest EULA posture across all target harnesses (including Claude Code without triggering `claude-agent-acp` subscription restrictions).

### Approach 2: ACP-First + One-Shot CLI Fallback *(Deferred)*
Speak native Agent Client Protocol (JSON-RPC over `stdio`) to ACP-native harnesses (`agy`, `copilot`, `kiro`) and fall back to one-shot CLI for the rest.

- **Trade-offs:** Richer streaming events and mid-step cancellation where ACP is native, at the cost of maintaining two Executor transports up front.
- **Why not selected for v1:** `cart` does not steer an Executor mid-step—it only bounds inputs and verifies the resulting Snapshot. ACP can be added later behind the same Executor contract without architectural churn.

### Approach 3: Long-Lived Vendor Daemon / Sidecar Processes *(Rejected)*
Keep a persistent runtime per vendor (e.g., `copilot-cli` TCP server or `codex app-server`) and dispatch Nodes over RPC.

- **Trade-offs:** Naturally serializes OAuth token refresh inside a single runtime.
- **Why rejected:** Persistent runtime state works against Invariant 4 (clean-slate Nodes and isolated Snapshots) and complicates per-Node workspace isolation.

---

## Design Decisions

### 1. Zero Auth Ownership *(User Decision)*
`cart` never authenticates users, never implements OAuth, and never parses or refreshes vendor tokens. Its only auth-adjacent operations are:
- **Readiness check:** Invoke each vendor CLI's native status/version check to determine whether the harness is installed and ready.
- **Login handoff:** On user request, spawn the unmodified vendor CLI's native interactive login command (e.g., `claude login`, `codex login`, `agy login`, `kiro-cli login`, `copilot login`, `agent login`) via a workflow-scoped PTY and step aside.

### 2. Explicit User Legal-Risk Acknowledgment *(User Decision)*
`cart` does not track or enforce vendor EULAs. Before a harness can execute Nodes, the user must explicitly confirm that they assume legal and ToS compliance responsibility for using that harness with `cart`. Any EULA notes in `cart` documentation are informational only, not runtime policy gates.

### 3. Per-Harness Concurrency *(User Decision)*
Parallel execution is controlled **per harness** via a configurable `max_concurrency` setting.
- *Builder default call (overridable by user):* Default `max_concurrency = 1` for harnesses whose credential stores perform on-disk `refresh_token` rotation (such as Codex CLI's `auth.json` or SQLite auth vaults), preventing concurrent processes from invalidating sibling sessions. Harnesses backed by non-rotating subscription tokens (`GITHUB_TOKEN`, `KIRO_API_KEY`, `CLAUDE_CODE_OAUTH_TOKEN`, `CURSOR_API_KEY`) can safely run with `max_concurrency > 1` when enabled by the user.

### 4. Local Subprocess Execution & Pluggable `Runner` Boundary *(User Decision)*
- In v1, Executors run directly as local OS subprocesses inside isolated per-attempt `git worktree` directories with a clean working directory (`cwd`) and explicit process cancellation/timeout handling.
- All process spawning is abstracted behind a `Runner` interface in `cartd` so stricter OS-level or container sandboxing can be plugged in post-v1 without altering the Plan DSL, Snapshot store, or Executor adapters.

### 5. Initial Adapter Roster & Informational EULA Reference (2026 Snapshot)
Because `cart` is EULA-neutral and adapter-driven, users may enable any CLI fitting the one-shot contract (including `Gemini CLI` with an API key or at their own risk). The initial target roster and known 2026 subscription-mode characteristics are recorded below for reference:

| Harness | One-Shot Invocation | Native Local Subscription Auth | Token Rotation / Parallelism | 2026 EULA Posture (Informational) |
| --- | --- | --- | --- | --- |
| **GitHub Copilot CLI** | `copilot -p` | Native CLI login / `GITHUB_TOKEN` | Non-rotating token; parallel-safe | Explicitly supports headless/programmatic orchestration under Copilot Pro/Pro+/Business/Enterprise. |
| **Google Antigravity (`agy`)** | `agy -p` | Native `agy login` cache (`~/.antigravity` / `~/.gemini`) | OAuth cache; conservative default `1` | 2026 ToS update explicitly permits wrapping unmodified `agy` via ACP or `agy -p` (raw OAuth proxying strictly banned). |
| **Amazon Kiro CLI** | `kiro-cli chat --no-interactive` | Native `kiro-cli login` or subscription `KIRO_API_KEY` | Parallel-safe with `KIRO_API_KEY`; serialize SQLite vault | Permitted for personal per-user Pro/Pro+/Max subscriptions; no shared CI farms on one seat. |
| **OpenAI Codex CLI** | `codex exec` | Native `codex login` (`~/.codex/auth.json`) | **Rotates `refresh_token`**; default `max_concurrency = 1` | Local personal use under ChatGPT Plus/Pro/Business tolerated; API key recommended for unattended CI/servers. |
| **Cursor CLI** | `agent -p` | Native CLI login / `CURSOR_API_KEY` | Non-rotating key; parallel-safe | Permitted for personal/internal automation within subscription pool; no resale or multi-tenancy. |
| **Anthropic Claude Code** | `claude -p` | Native `claude login` / `CLAUDE_CODE_OAUTH_TOKEN` | Long-lived token; parallel-safe | **Strictest vendor:** personal local use of unmodified `claude` is within personal-use boundaries, but April 2026 policy restricts third-party orchestrators on Pro/Max; do not use `claude-agent-acp` on consumer OAuth. |
| **Google Gemini CLI** *(optional / user risk)* | `gemini -p` | API key (`GEMINI_API_KEY`) recommended | — | Consumer OAuth carries high automated-ban risk under third-party orchestrators; use `agy` for Google subscriptions or an API key. |

---

## Left to the Builder

- Configuration file format and storage location for per-harness settings (`max_concurrency`, custom CLI paths, env scrubbing allowlists) and recorded user risk acknowledgments.
- Exact per-vendor CLI flags and JSON stream output parsers (must be verified against current upstream CLI releases at implementation time).
- Exact `Runner` Go interface contract so future stronger sandboxing backends drop in cleanly.
- Optional future ACP transport adapter behind the same Executor interface if mid-step observability becomes necessary.
