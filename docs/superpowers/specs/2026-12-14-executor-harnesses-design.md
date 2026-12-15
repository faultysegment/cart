# Executor Harnesses & EULA Boundary Design

**Date:** 2026-12-14  
**Status:** Approved  
**Scope:** How `cart` integrates with subscription-backed, unmodified first-party LLM vendor coding harnesses inside Docker containers without relying on direct pay-as-you-go LLM API keys.

---

## Intent & Why

`cart` is a **local deterministic orchestrator** that delegates individual Execution Graph Nodes to external LLM vendor coding harnesses (such as GitHub Copilot CLI, Google Antigravity, Amazon Kiro CLI, OpenAI Codex CLI, Cursor CLI, and Anthropic Claude Code) rather than re-implementing an agent loop over raw LLM APIs.

Running unmodified vendor CLIs under the developer's own local subscriptions avoids separate per-token API billing, but introduces two constraints:

1. **Vendor EULA / ToS boundaries:** Vendors aggressively ban OAuth token extraction, third-party credential proxying, binary modification, and multi-user subscription sharing, while treating unmodified local CLI execution differently across plans and providers.
2. **Sandbox security:** Passing subscription auth material into an untrusted container creates an exfiltration risk and, for rotating OAuth tokens, concurrency hazards across parallel Nodes.

This design establishes a neutral, EULA-safe Executor boundary that fits `cart`'s Snapshot model and leaves legal compliance responsibility explicitly with the user.

---

## Goals, Non-Goals & Anti-Goals

### Goals
- Support unmodified, first-party vendor coding CLIs as swappable Executors behind `cart`'s `Snapshot_in -> Snapshot_candidate` contract.
- Keep `cart` strictly out of authentication: check harness readiness and optionally launch the vendor's native login flow, nothing more.
- Isolate every Node execution inside an ephemeral Docker container with RAM-only (`tmpfs`) or runtime-env credential delivery and strict provider-domain network egress filtering.
- Support configurable per-harness parallelism (`max_concurrency`) so rotating OAuth stores are not corrupted by parallel Nodes.
- Require explicit user acknowledgment of legal/ToS risks per harness rather than policing vendor EULAs in code.

### Non-Goals
- Tracking, interpreting, or enforcing changing vendor EULAs inside `cart`.
- Implementing OAuth login flows, token parsers, or token refreshers.
- Supporting hosted multi-tenant SaaS execution or shared CI runner pools on personal subscriptions.
- Selecting `cart`'s implementation language, Plan DSL, or Snapshot backend (all remain undecided).

### Anti-Goals
- **No OAuth extraction or proxying:** Never strip, parse, or replay a vendor's OAuth token outside its unmodified binary.
- **No credentials in Docker image layers:** Never `COPY` auth configs into an image layer (leaks into the local image store, breaks image cache reproducibility, and breaks refresh-token rotation permanently).
- **No `:rw` host auth mounts into untrusted containers:** An untrusted Executor must not be able to tamper with host credential directories or corrupt host sessions.
- **No binary modification:** Vendor binaries run untouched.

---

## Constraints

- **Deployment model:** Local orchestrator running on a developer's own machine using that developer's own installed binaries and subscriptions.
- **Architectural invariants:** Must uphold [AGENTS.md](../../../AGENTS.md) Invariants 1–5 (deterministic control flow, immutable Snapshots, clean-slate Nodes, default distrust, and external Oracles).

---

## Approaches Considered

### Approach 1: Uniform Ephemeral One-Shot CLI in Docker *(Selected)*
Each Node attempt spawns a fresh Docker container containing the input Snapshot slice and the unmodified vendor CLI, injects ephemeral auth material (`tmpfs` or runtime env), enforces a strict provider-domain egress allowlist, executes a single non-interactive command (e.g., `copilot -p`, `agy -p`, `kiro-cli chat --no-interactive`, `codex exec`, `agent -p`, `claude -p`), captures structured output/logs, and destroys the container before `cart` inspects the candidate Snapshot.

- **Trade-offs:** Less granular mid-step interaction than a bidirectional RPC protocol.
- **Why selected:** Matches `cart`'s stateless `Snapshot_in -> Snapshot_candidate` invariant exactly (zero cross-Node state), requires only a thin per-vendor adapter, and stays inside the safest EULA posture across all target harnesses (including Claude Code without triggering `claude-agent-acp` subscription restrictions).

### Approach 2: ACP-First + One-Shot CLI Fallback *(Deferred)*
Speak native Agent Client Protocol (JSON-RPC over `stdio`) to ACP-native harnesses (`agy`, `copilot`, `kiro`) and fall back to one-shot CLI for the rest.

- **Trade-offs:** Richer streaming events and mid-step cancellation where ACP is native, at the cost of maintaining two Executor transports up front.
- **Why not selected for v1:** `cart` does not steer an Executor mid-step—it only bounds inputs and verifies the resulting Snapshot. ACP can be added later as an optional transport behind the same Executor contract without architectural churn.

### Approach 3: Long-Lived Vendor Daemon / Sidecar Containers *(Rejected)*
Keep a persistent container per vendor (e.g., `copilot-cli` TCP server or `codex app-server`) and dispatch Nodes over RPC.

- **Trade-offs:** Naturally serializes OAuth token refresh inside a single runtime.
- **Why rejected:** Persistent runtime state works against Invariant 4 (clean-slate Nodes and isolated Snapshots) and complicates per-Node filesystem isolation.

---

## Design Decisions

### 1. Zero Auth Ownership *(User Decision)*
`cart` never authenticates users, never implements OAuth, and never parses or refreshes vendor tokens. Its only auth-adjacent operations are:
- **Readiness check:** Invoke each vendor CLI's native status/version check to determine whether the harness is installed and ready.
- **Login handoff:** On user request, spawn the unmodified vendor CLI's native interactive login command (e.g., `claude login`, `codex login`, `agy login`, `kiro-cli login`, `copilot login`, `agent login`) and step aside.

### 2. Explicit User Legal-Risk Acknowledgment *(User Decision)*
`cart` does not track or enforce vendor EULAs. Before a harness can execute Nodes, the user must explicitly confirm that they assume legal and ToS compliance responsibility for using that harness with `cart`. Any EULA notes in `cart` documentation are informational only, not runtime policy gates.

### 3. Per-Harness Concurrency *(User Decision)*
Parallel execution is controlled **per harness** via a configurable `max_concurrency` setting.
- *Builder default call (overridable by user):* Default `max_concurrency = 1` for harnesses whose credential stores perform on-disk `refresh_token` rotation (such as Codex CLI's `auth.json`), preventing concurrent containers from invalidating sibling sessions. Harnesses backed by non-rotating subscription tokens (`GITHUB_TOKEN`, `KIRO_API_KEY`, `CLAUDE_CODE_OAUTH_TOKEN`, `CURSOR_API_KEY`) can safely run with `max_concurrency > 1` when enabled by the user.

### 4. Ephemeral Auth Delivery & Network Isolation *(User Decision + Proposed Boundary)*
- **Never bake auth into image layers** and **never bind-mount host credential directories `:rw`** into untrusted Executor containers.
- Deliver credentials at container start via either:
  - Runtime environment variable (for static/long-lived subscription tokens), or
  - An ephemeral, RAM-only `tmpfs` copy of the vendor's auth config created for that container's lifetime and discarded on container exit.
- **Mandatory egress allowlist:** Because auth material exists inside the Executor container, Docker networking MUST restrict outbound traffic strictly to the active vendor's required endpoints so a compromised or misbehaving Executor cannot exfiltrate credentials elsewhere.

### 5. Initial Adapter Roster & Informational EULA Reference (2026 Snapshot)
Because `cart` is EULA-neutral and adapter-driven, users may enable any CLI fitting the one-shot contract (including `Gemini CLI` with an API key or at their own risk). The initial target roster and known 2026 subscription-mode characteristics are recorded below for reference:

| Harness | One-Shot Invocation | Subscription Auth in Docker | Token Rotation / Parallelism | 2026 EULA Posture (Informational) |
| --- | --- | --- | --- | --- |
| **GitHub Copilot CLI** | `copilot -p` | `GITHUB_TOKEN` (env) or `~/.copilot` (`tmpfs`) | Non-rotating token; parallel-safe | Explicitly supports headless containers & programmatic orchestration under Copilot Pro/Pro+/Business/Enterprise. |
| **Google Antigravity (`agy`)** | `agy -p` | `~/.antigravity` / `~/.gemini` (`tmpfs`) | OAuth cache; conservative default `1` | 2026 ToS update explicitly permits wrapping unmodified `agy` via ACP or `agy -p` (raw OAuth proxying strictly banned). |
| **Amazon Kiro CLI** | `kiro-cli chat --no-interactive` | `KIRO_API_KEY` (subscription-issued, env) or `data.sqlite3` (`tmpfs`) | Parallel-safe with `KIRO_API_KEY`; serialize `data.sqlite3` | Permitted for personal per-user Pro/Pro+/Max subscriptions; no shared CI farms on one seat. |
| **OpenAI Codex CLI** | `codex exec` | `~/.codex/auth.json` (`tmpfs`) | **Rotates `refresh_token`**; default `max_concurrency = 1` | Local personal use under ChatGPT Plus/Pro/Business tolerated; API key recommended for unattended CI/servers. |
| **Cursor CLI** | `agent -p` | `CURSOR_API_KEY` (subscription pool, env) | Non-rotating key; parallel-safe | Permitted for personal/internal automation within subscription pool; no resale or multi-tenancy. |
| **Anthropic Claude Code** | `claude -p` | `CLAUDE_CODE_OAUTH_TOKEN` (`claude setup-token`, env) | Long-lived setup token; parallel-safe | **Strictest vendor:** personal local devcontainer use of unmodified `claude` is within personal-use boundaries, but April 2026 policy restricts third-party orchestrators on Pro/Max; do not use `claude-agent-acp` on consumer OAuth. |
| **Google Gemini CLI** *(optional / user risk)* | `gemini -p` | API key (`GEMINI_API_KEY`) recommended | — | Consumer OAuth carries high automated-ban risk under third-party orchestrators; use `agy` for Google subscriptions or an API key. |

---

## Left to the Builder

- Configuration file format and storage location for per-harness settings (`max_concurrency`, custom CLI paths, domain allowlists) and recorded user risk acknowledgments.
- Concrete Docker egress-filtering mechanism (e.g., internal Docker network + allowlisting HTTP/CONNECT proxy or firewall rules) and base container image strategy.
- Exact per-vendor CLI flags and JSON stream output parsers (must be verified against current upstream CLI releases at implementation time).
- Optional future ACP transport adapter behind the same Executor interface if mid-step observability becomes necessary.
