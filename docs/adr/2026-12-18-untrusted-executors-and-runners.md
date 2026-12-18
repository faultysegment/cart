---
title: Untrusted Executors behind a Pluggable Runner
status: implemented
date: 2026-12-18
approved_at: 2026-12-18T18:15:55Z
implemented_at: 2026-12-18T18:15:55Z
---

# Untrusted Executors behind a Pluggable Runner

## Context

`cart` separates deterministic orchestration from probabilistic code generation (`2026-12-18-deterministic-harness-owns-control-flow`). Rather than re-implementing a coding agent loop over raw model APIs, `cart` delegates individual Execution Graph nodes to external LLM coding harnesses installed locally under the developer's own subscriptions, while remaining a self-contained local tool with no container daemon prerequisite (`2026-12-18-self-contained-pure-go-stack`).

Integrating unmodified first-party vendor CLIs introduces three competing forces:

- **Vendor EULA and authentication boundaries:** Vendors strictly prohibit OAuth token extraction, credential proxying, binary patching, and multi-user subscription sharing, while terms vary across providers and evolve independently of `cart`.
- **Untrusted execution and isolation:** An Executor must not mutate the user's repository in place, read daemon secrets, inherit hidden conversation history across steps, or corrupt rotating on-disk OAuth stores when parallel nodes run.
- **Evolution of sandboxing:** The v1 prototype needs zero-setup local process execution that works with native host toolchains, while allowing stronger OS or container confinement to be plugged in later without rewriting orchestration, the Plan DSL, or the Snapshot backend.

## Decision

`cart` treats every Executor as an untrusted black-box transformer behind a minimal process-execution interface and a thin vendor CLI adapter registry.

### Pluggable `Runner` with Local One-Shot Subprocesses in v1

- All Executor and Oracle subprocesses execute through the `Runner` interface (`ProcessRequest` to `ProcessResult`), decoupling orchestration from the underlying execution mechanism.
- The v1 implementation, `LocalSubprocessRunner`, spawns each attempt as an ephemeral, non-interactive local OS subprocess inside its isolated per-attempt worktree (`2026-12-18-git-snapshot-backend`).
- Every child process runs in its own process group so timeouts and cancellations terminate the entire child tree cleanly, with combined stdout and stderr captured for archiving.
- Subprocesses receive a scrubbed environment (`BuildScrubbedEnv`) limited to a safe baseline of developer/runtime variables, explicitly allowlisted keys, and non-interactive Git prompts, preventing daemon secrets such as `CART_BEARER_TOKEN` from leaking into untrusted processes.

### Vendor CLI Harness Registry and Per-Harness Concurrency

- Vendor-specific CLI invocation is isolated behind a `HarnessAdapter` interface stored in a named `Registry`, covering readiness probes, login commands, interactive planning commands, and one-shot node execution commands.
- The default registry ships three adapters: unmodified `agy` (Google Antigravity CLI), unmodified `claude` (Anthropic Claude Code CLI), and a built-in deterministic `mock` harness (backed by a configured executable or shell hook) for automated tests and local smoke runs.
- Persistent per-harness configuration supports custom binary paths, environment variable allowlists, and `max_concurrency` limits.
- `cartd` enforces `max_concurrency` through per-harness JetStream work-queue consumers (`2026-12-18-embedded-nats-runlog-and-cache`), allowing parallel-safe harnesses to execute concurrently while keeping harnesses with rotating local credential caches serialized.

### Zero Vendor-Auth Ownership and Explicit Risk Acknowledgment

- `cart` never implements vendor OAuth flows, never parses, extracts, proxies, or refreshes vendor credentials, and never modifies vendor binaries.
- Auth-adjacent operations are limited to readiness probes via the `Doctor` RPC (checking binary availability and native version output) and interactive login handoff via a workflow-scoped PTY (`2026-12-18-interactive-pty-workflows-and-tui`) that launches the vendor's native login command and steps aside.
- `cart` does not track or enforce vendor EULAs in code. Instead, every external harness requires explicit user legal-risk acknowledgment (`AckHarnessRisk` / `cart ack`), validated fail-fast before a run captures snapshots or mutates state. Only the built-in `mock` test harness is pre-acknowledged.

### Clean-Slate Managed Context and Untrusted Exit Contract

- Each node attempt starts from a fresh process and a fresh detached worktree with hidden ADRs excluded (`2026-12-18-adr-lifecycle-and-enforcement`), never from an accumulated chat history or persistent agent session.
- The orchestrator assembles a deterministic prompt containing only the node identity and attempt number, the narrow goal, binding `implemented` ADRs and explicitly selected `approved` ADRs, explicit focus `inputs`, strictly enforced `allow_write` boundaries, read-only candidate diff paths for `merge` nodes, and—on retries or human intervention—a fixed-budget compressed failure summary and optional human hint.
- Full raw Executor output is archived in the content-addressed blob store rather than replayed verbatim into retry prompts.
- An Executor never grades its own work. If output contains a `CART_BLOCKED:` line, the orchestrator immediately pauses the node for human review without burning remaining retries (`2026-12-18-human-gates-and-intervention`). Otherwise, `cartd` captures the candidate Snapshot and enforces host-side boundary checks and external Oracles before accepting any transition (`2026-12-18-boundary-checks-and-external-oracles`).

## Consequences

### Benefits

- **Swappable Executors:** Different nodes in the same Plan can target different harnesses (including `mock` in tests) without coupling orchestration, Snapshot capture, or verification to a single provider.
- **Stateless Snapshot alignment:** Ephemeral one-shot processes eliminate cross-node context drift and fit immutable Snapshots and deterministic prefix replay cleanly.
- **EULA-neutral posture:** Invoking unmodified local binaries under native CLI authentication avoids fragile credential management and leaves legal compliance explicitly with the user.
- **Upgradeable isolation:** Stricter OS or container sandboxes can implement `Runner` post-prototype without changing Plan evaluation, adapters, or the Snapshot store.

### Costs and Constraints

- **No kernel-level confinement in v1:** Local subprocesses rely on detached worktrees, scrubbed environments, host-side boundary enforcement, and clean-worktree Oracles rather than OS filesystem or network sandboxing.
- **Ambient host-agent surface:** Unmodified local vendor CLIs can still observe ambient host-agent files or customizations outside the scrubbed environment until dedicated host-agent isolation is implemented (`2026-12-18-host-agent-isolation`).
- **Coarser mid-step visibility:** One-shot CLI invocation captures combined output rather than structured bidirectional tool-call events, and upstream vendor CLI flag changes require adapter updates.
- **Explicit user onboarding:** Developers must install, natively authenticate, and explicitly acknowledge each vendor harness before running Plans that reference it.

## Alternatives Considered

- **ACP-first transport with one-shot CLI fallback:** Using Agent Client Protocol (JSON-RPC over stdio) for ACP-native CLIs and falling back to one-shot invocation for others was deferred. Because `cart` never steers an Executor mid-step and only verifies the resulting candidate Snapshot, maintaining two transports up front added complexity without changing the contract.
- **Long-lived vendor daemons or sidecars:** Dispatching nodes over RPC to persistent per-vendor runtimes was rejected because persistent runtime state undermines clean-slate node execution and complicates per-attempt worktree isolation.
- **Built-in agent loop over direct LLM APIs:** Re-implementing a custom tool-calling coding agent inside `cartd` against raw model HTTP APIs was rejected because it duplicates mature vendor harnesses, forces separate pay-as-you-go API billing instead of reusing local developer subscriptions, and drifts toward an in-house agent runtime.
- **Mandatory container sandboxing in v1:** Running every attempt inside Docker or Podman was rejected because requiring an external container daemon violates the self-contained local tool design (`2026-12-18-self-contained-pure-go-stack`) and complicates native host toolchain and local credential access.
- **In-cart OAuth management or runtime EULA gating:** Extracting or refreshing vendor tokens inside `cartd` was rejected as a violation of vendor terms of service, and encoding vendor EULA rules in code was rejected because policies change out of band.

## References

- `docs/superpowers/specs/2026-12-14-executor-harnesses-design.md` — historical executor harness and EULA boundary design specification
- `cartd/internal/runner/runner.go` — `Runner` interface, `LocalSubprocessRunner`, and subprocess environment scrubbing
- `cartd/internal/runner/harness.go` — `HarnessAdapter` interface, default registry (`agy`, `claude`, `mock`), readiness probes, and `CART_BLOCKED:` detection
- `cartd/internal/runner/summary.go` — fixed-budget failure summary formatters for bounded retries
- `cartd/internal/config/config.go` — per-harness configuration (`max_concurrency`, binary override, env allowlist, and legal-risk acknowledgment)
- `cartd/internal/engine/orchestrator.go` — per-harness work consumers, clean-slate prompt assembly, and attempt lifecycle
- `cartd/internal/rpc/server.go` — `Doctor`, `AckHarnessRisk`, and vendor-login PTY handoff handlers
- `proto/cart/v1/cart.proto` — `CartService` harness readiness, risk acknowledgment, and PTY login RPC definitions
