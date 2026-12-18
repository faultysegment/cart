---
title: Milestone 3: Isolate Managed Agents from the Host Agent
status: approved
date: 2026-12-18
approved_at: 2026-12-18T18:15:55Z
---

# Milestone 3: Isolate Managed Agents from the Host Agent

## Context

Milestones 1 and 2 established repository and verification isolation for untrusted
Executors: each attempt runs in a detached `git worktree` provisioned from `cartd`'s
private bare store (`2026-12-18-git-snapshot-backend`), executes as an ephemeral local
subprocess behind a pluggable `Runner` (`2026-12-18-untrusted-executors-and-runners`),
and is gated by host-side write-boundary checks and external Oracles
(`2026-12-18-boundary-checks-and-external-oracles`).

Because `cart` invokes unmodified local vendor CLIs on the developer's machine, managed
agents run on the same host where the user operates interactive host coding agents with
their own ambient state, personal customizations, skills, and tool integrations. An
earlier roadmap note in `docs/superpowers/specs/2026-12-16-dogfooding-tui-design.md`
scheduled Skills and MCP management directly after Milestone 2 as Milestone 3.

If a `cart`-managed agent remains coupled to the host agent environment, it can
implicitly inherit ambient host-agent behavior and capabilities instead of running
strictly with what `cart` supplies. That leakage undermines deterministic context and
capability ownership (`2026-12-18-deterministic-harness-owns-control-flow`) and prevents
Milestone 4 from provisioning skills and MCP servers deterministically. At the same
time, isolation must preserve `cart`'s Zero Auth Ownership rule
(`2026-12-18-untrusted-executors-and-runners`) and self-contained local binary model
(`2026-12-18-self-contained-pure-go-stack`), avoiding vendor OAuth extraction and
mandatory external container daemons.

## Decision

- **Isolate all `cart`-managed agents from the host agent environment:** All
  `cart`-managed agents MUST be isolated from the host agent environment so they do not
  inherit ambient host-agent state or customizations.
- **Explicit capability boundary only:** Managed agents MUST receive only context and
  capabilities explicitly provisioned by `cart`, rather than picking up implicit
  extensions, rules, tools, or behavior from the host agent.
- **Preserve native local CLI authentication (Zero Auth Ownership):** Host-agent
  isolation MUST preserve native local CLI authentication for unmodified
  subscription-backed vendor CLIs. `cart` stays strictly out of vendor authentication
  and never implements OAuth, parses, or extracts vendor tokens.
- **Milestone 3 precedes Milestone 4:** Agent isolation from the host agent is scheduled
  as **Milestone 3**, superseding the earlier roadmap note in
  `docs/superpowers/specs/2026-12-16-dogfooding-tui-design.md`. Milestone 3 MUST be
  established as the prerequisite boundary before Milestone 4's deterministic Skills and
  MCP provisioning and management (`2026-12-18-skills-and-mcp-provisioning`).
- **Standing invariant:** This requirement stands under Invariant 5 (`Default Distrust &
  Objective External Oracles`) in `AGENTS.md` and operates within `cart`'s
  self-contained local developer tool architecture without requiring external container
  daemons or auxiliary background services.

## Consequences

### Positive

- Creates the prerequisite isolation boundary so Milestone 4
  (`2026-12-18-skills-and-mcp-provisioning`) can provision and manage skills and MCP
  servers explicitly and deterministically for isolated agents.
- Reduces hidden nondeterminism and behavioral drift caused by ambient host-agent state
  or personal customizations leaking into `cart`-managed runs.
- Preserves EULA-safe Zero Auth Ownership by constraining isolation to keep unmodified
  local vendor CLIs using the developer's native authentication.

### Trade-offs and Constraints

- Moves Skills and MCP provisioning from Milestone 3 to Milestone 4 so the isolation
  foundation is built first.
- Requires the future Milestone 3 design specification to separate ambient host-agent
  state and customizations cleanly from native local CLI authentication across supported
  harnesses.
- Constrains future isolation mechanisms to work within `cart`'s local runtime and
  pluggable `Runner` boundary without introducing mandatory external daemons.

## Alternatives Considered

- **Implement Skills and MCP provisioning directly as Milestone 3 without host-agent
  isolation (superseded roadmap order):** The historical Milestone 2 specification
  (`docs/superpowers/specs/2026-12-16-dogfooding-tui-design.md`) originally placed
  Skills and MCP management immediately after Milestone 2. Rejected because provisioning
  skills and MCP servers to agents that still inherit ambient host-agent state and
  capabilities cannot yield a deterministic, `cart`-controlled capability set; isolation
  is a prerequisite.
- **Scope isolation only to non-interactive graph-node Executors:** Narrowing isolation
  to one-shot node runs would leave other `cart`-managed agent sessions coupled to
  ambient host-agent state and customizations. Rejected in favor of a uniform invariant
  covering all `cart`-managed agents.
- **Isolate agents by taking over vendor authentication or requiring container daemons:**
  Handling vendor credentials inside `cart` or mandating a container runtime could
  separate host state more bluntly, but was rejected because it violates Zero Auth
  Ownership (`2026-12-18-untrusted-executors-and-runners`) and `cart`'s self-contained
  local binary invariant (`2026-12-18-self-contained-pure-go-stack`).

## Deferred

This planned ADR records only the architectural invariant, scope, authentication
constraint, and milestone ordering already decided in the roadmap and standing
invariants. All design and implementation details are explicitly deferred:

- **Exact isolation surfaces and mechanisms:** Which host-agent state, configuration,
  customization, and runtime surfaces are separated—and the concrete mechanisms used to
  enforce isolation—are explicitly deferred to the future **Milestone 3 design
  specification**.
- **Per-harness authentication separation:** How each supported unmodified vendor CLI
  preserves native local CLI authentication while blocking ambient host-agent state and
  customizations is deferred to the Milestone 3 design specification.
- **OS-level or sandbox `Runner` backends:** Whether Milestone 3 introduces stronger
  OS-level isolation behind `Runner` or starts with lighter local mechanisms is deferred
  to the Milestone 3 design specification.
- **Verification and runtime diagnostics:** Concrete readiness checks, diagnostics, and
  objective oracle criteria for proving host-agent isolation are deferred to the
  Milestone 3 design specification.
- **Skills and MCP provisioning:** Detailed design of capability schemas, registries,
  Starlark DSL extensions, and management surfaces building on this isolation boundary
  is deferred to the future **Milestone 4 design specification**
  (`2026-12-18-skills-and-mcp-provisioning`).

## References

- `docs/cart/2026-12-17-milestone-roadmap-update.md` — active post-Milestone 2 roadmap record establishing Milestone 3 host-agent isolation ahead of Milestone 4 Skills and MCP
- `docs/cart/2026-12-17-milestone-roadmap-update-spec.md` — specification for the roadmap update and high-level host-agent isolation invariant
- `AGENTS.md` — standing project invariants, including Invariant 5 host-agent isolation and Zero Auth Ownership
- `docs/superpowers/specs/2026-12-16-dogfooding-tui-design.md` — immutable historical specification containing the superseded earlier Milestone 3 roadmap note
- `docs/superpowers/specs/2026-12-14-executor-harnesses-design.md` — executor harness boundary, Zero Auth Ownership, and pluggable `Runner` architecture
