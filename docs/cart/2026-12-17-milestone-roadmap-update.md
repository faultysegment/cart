# Milestone Roadmap Update (Post-Milestone 2)

**Date:** 2026-12-17
**Status:** Active
**Supersedes:** Earlier roadmap note (`Milestone 3: Skills & MCP management`) in [`docs/superpowers/specs/2026-12-16-dogfooding-tui-design.md`](../superpowers/specs/2026-12-16-dogfooding-tui-design.md)

---

## 1. Purpose & Supersession

This document records the revised post-Milestone 2 roadmap for `cart`.

It supersedes the earlier roadmap note (`Milestone 3: Skills & MCP management`) in the immutable historical specification [`docs/superpowers/specs/2026-12-16-dogfooding-tui-design.md`](../superpowers/specs/2026-12-16-dogfooding-tui-design.md). That historical spec is left unmodified; this record updates the milestone sequence by introducing **Agent isolation from the host agent** as Milestone 3 and moving **Skills and MCP provisioning and management** to Milestone 4.

For standing architectural invariants and current project documentation, see [`AGENTS.md`](../../AGENTS.md) and [`README.md`](../../README.md).

---

## 2. Revised Milestone Roadmap

| Milestone | Status | Scope |
| --- | --- | --- |
| **Milestone 1** | Implemented | `cartd` daemon, root `proto/` gRPC contract, Starlark Plan DSL, Git worktree snapshots, embedded NATS JetStream event store/queues/cache, and headless `cart` CLI. |
| **Milestone 2** | Implemented | Pure-Go dogfooding TUI (`cart tui`), interactive requirements analysis (`cart analyze` / `s:Spec` saving unique specs under `docs/cart/`), spec-aware interactive planning (`cart plan` / `p`), preserved intervention worktree reuse, `cart blob`, and safe local branch integration via `cart apply`. |
| **Milestone 3** | Planned next | Agent isolation from the host agent (intentionally high-level; exact isolation surfaces and mechanisms are deferred to the future Milestone 3 design specification). |
| **Milestone 4** | Planned | Skills and MCP provisioning and management for isolated agents (builds on Milestone 3's host-agent isolation). |
| **Post-Prototype** | Deferred | Minimalist native Rust GPU GUI (`cart-gui` with GPUI + `libghostty-vt`). |

---

## 3. Why Milestone 3 Precedes Milestone 4

Agents must first be isolated from the host agent environment before `cart` can deterministically provide skills and MCP servers to them.

If an executor remains coupled to the host agent environment, it can implicitly inherit ambient host-agent behavior and capabilities instead of running strictly with what `cart` supplies. Establishing host-agent isolation in Milestone 3 creates the prerequisite boundary so that Milestone 4 can provision and manage skills and MCP servers explicitly and deterministically for isolated agents.

---

## 4. Deferred Design Scope

This roadmap record sets milestone order only:

- **Milestone 3** exact isolation surfaces and mechanisms are deferred to the future Milestone 3 design specification.
- **Milestone 4** detailed design for skills and MCP provisioning and management is deferred to a future Milestone 4 design specification building on Milestone 3.
