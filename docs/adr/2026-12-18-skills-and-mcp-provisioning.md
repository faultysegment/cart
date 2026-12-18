---
title: Milestone 4: Skills and MCP Provisioning for Isolated Agents
status: approved
date: 2026-12-18
approved_at: 2026-12-18T18:15:55Z
---

# Milestone 4: Skills and MCP Provisioning for Isolated Agents

## Context

`cart` removes the manager role from language models by keeping control flow, context
assembly, boundaries, and acceptance criteria inside deterministic harness code
(`2026-12-18-deterministic-harness-owns-control-flow`). Every managed agent runs as an
untrusted black-box transformer that starts from a clean slate with managed context rather
than inheriting unbounded host state (`2026-12-18-untrusted-executors-and-runners`).

Providing managed agents with reusable skills and Model Context Protocol (MCP) servers is
a planned capability so teams can supply targeted instructions and tools without giving up
deterministic orchestration. However, those capabilities are deterministic only if `cart`—not
the host environment—controls what an agent receives.

In the immutable historical Milestone 2 specification
(`docs/superpowers/specs/2026-12-16-dogfooding-tui-design.md`), skills and MCP management
was explicitly excluded from Milestone 2 (`2026-12-18-interactive-pty-workflows-and-tui`)
and listed as the next milestone (`Milestone 3: Skills & MCP management`).

Re-evaluating the post-Milestone 2 roadmap exposed a prerequisite ordering dependency. If a
managed agent remains coupled to the host agent environment, it can implicitly inherit
ambient host-agent behavior, customizations, skills, and MCP configurations instead of
running strictly with what `cart` supplies. Provisioning skills and MCP servers on top of an
unisolated host environment cannot guarantee deterministic capability delivery.

To resolve that sequence without modifying historical specifications,
`docs/cart/2026-12-17-milestone-roadmap-update.md` superseded the earlier roadmap note by
inserting host-agent isolation as Milestone 3 (`2026-12-18-host-agent-isolation`) and moving
skills and MCP provisioning and management to Milestone 4.

## Decision

`cart` will deterministically provision and manage skills and MCP servers for isolated
`cart`-managed agents as **Milestone 4**.

- **Strict dependency on host-agent isolation:** Milestone 4 builds directly on
  `2026-12-18-host-agent-isolation` (Milestone 3). Host-agent isolation MUST precede skills
  and MCP provisioning so capability delivery operates against an established isolation
  boundary rather than alongside ambient host-agent state.

- **Explicit, deterministic capability provisioning:** Managed agents MUST receive only the
  skills and MCP servers explicitly provisioned by `cart`. Implicit inheritance of ambient
  host-agent customizations, skills, or MCP configurations is disallowed.

- **Scope limited to what is decided:** This planned ADR records only the milestone
  objective (deterministic provisioning and management of skills and MCP servers for isolated
  agents), the requirement that provisioned capabilities replace ambient host inheritance,
  and the ordering dependency on `2026-12-18-host-agent-isolation`. Concrete provisioning
  models and management surfaces are intentionally left undecided until the dedicated
  Milestone 4 design specification.

## Consequences

- **Reliable deterministic capability boundary:** Establishing Milestone 3 first ensures
  that skills and MCP servers supplied by `cart` in Milestone 4 are the sole source of those
  capabilities inside a managed agent, rather than competing with or leaking host-agent
  defaults.

- **Alignment with core invariants:** Extending harness ownership to skills and MCP
  provisioning keeps managed agents aligned with deterministic control flow
  (`2026-12-18-deterministic-harness-owns-control-flow`), clean per-node context
  (`2026-12-18-untrusted-executors-and-runners`), and default distrust (`AGENTS.md`).

- **Sequenced milestone delivery:** Skills and MCP provisioning waits until Milestone 3
  (`2026-12-18-host-agent-isolation`) is specified and implemented.

- **Constraints on the Milestone 4 specification:** The future Milestone 4 design MUST
  preserve host-agent isolation, Zero Auth Ownership for unmodified vendor CLIs
  (`2026-12-18-host-agent-isolation`), and `cart`'s self-contained pure-Go runtime model
  without external daemons (`2026-12-18-self-contained-pure-go-stack`).

- **No premature lock-in:** Earlier milestones and intermediate plans avoid ad-hoc skills or
  MCP wiring that would need rework once Milestone 3 finalizes exact isolation surfaces.

## Alternatives Considered

- **Deliver skills and MCP management before host-agent isolation (original Milestone 3
  order):** Previously noted in
  `docs/superpowers/specs/2026-12-16-dogfooding-tui-design.md`. Rejected in
  `docs/cart/2026-12-17-milestone-roadmap-update.md` because provisioning skills and MCP
  servers into agents still coupled to the host environment cannot produce deterministic,
  reproducible capability sets.

- **Bundle skills and MCP configuration into Milestone 2 (`cart tui`):** Rejected as an
  explicit non-goal in `docs/superpowers/specs/2026-12-16-dogfooding-tui-design.md` so
  Milestone 2 stayed focused on the end-to-end pure-Go dogfooding TUI loop.

- **Rely permanently on ambient host-agent skills and MCP configurations:** Rejected because
  implicit inheritance from the host agent violates `cart`'s standing invariants of managed
  context, default distrust, and deterministic isolation (`2026-12-18-host-agent-isolation`).

- **Pre-specify skills/MCP schemas, registries, or Plan DSL extensions in this ADR:**
  Rejected in `docs/cart/2026-12-17-milestone-roadmap-update-spec.md` and
  `docs/cart/2026-12-18-create-initial-adr-that-describes-implemented-spec.md` because
  Milestone 4's concrete mechanisms depend on Milestone 3's not-yet-specified isolation
  surfaces; defining them upfront would invent unapproved design.

## Deferred

The provisioning model and management surfaces for Milestone 4 are explicitly deferred to
the future Milestone 4 design specification, which will build directly on the Milestone 3
design specification (`2026-12-18-host-agent-isolation`). Specifically deferred areas
include:

- **Provisioning model:** How skills and MCP servers are declared, discovered, versioned,
  validated, scoped (across repositories, plans, individual nodes, or interactive workflow
  PTYs), and injected or exposed into isolated agent environments across supported vendor
  harnesses.

- **Management surfaces:** Any CLI subcommands, `cart tui` views or keybindings,
  Protobuf/gRPC protocol extensions (`2026-12-18-daemon-client-grpc-protocol`), local storage
  or configuration layouts, and Starlark Plan DSL extensions
  (`2026-12-18-starlark-plan-frozen-graph`) used to configure, inspect, or manage skills and
  MCP servers.

- **Execution, trust, and caching semantics:** How provisioned MCP servers interact with
  `cart`'s pluggable `Runner` boundary (`2026-12-18-untrusted-executors-and-runners`),
  external effect recording and hermetic caching
  (`2026-12-18-embedded-nats-runlog-and-cache`,
  `2026-12-18-boundary-checks-and-external-oracles`), and Zero Auth Ownership.

- **Delivery phasing and acceptance criteria:** Exact rollout steps, vendor harness
  coverage, and verification criteria after Milestone 3 is complete.

## References

- `docs/cart/2026-12-17-milestone-roadmap-update.md` — active post-Milestone 2 roadmap record establishing Milestone 3 (host-agent isolation) ahead of Milestone 4 (skills and MCP provisioning and management for isolated agents).
- `docs/cart/2026-12-17-milestone-roadmap-update-spec.md` — specification for the roadmap update explicitly deferring Milestone 4 schemas, registries, and Starlark DSL extensions.
- `docs/cart/2026-12-18-create-initial-adr-that-describes-implemented-spec.md` — initial ADR set specification defining the planned ADR scope and format contract.
- `docs/superpowers/specs/2026-12-16-dogfooding-tui-design.md` — immutable historical Milestone 2 specification containing the superseded earlier roadmap note (`Milestone 3: Skills & MCP management`).
- `AGENTS.md` — standing architectural invariants, including default distrust and host-agent isolation requiring managed agents to receive only explicitly `cart`-provisioned capabilities.
- `README.md` — project status and roadmap table summarizing Milestones 1–4 and Post-Prototype scope.
