# cart

**C**ART **A**utomates **R**eckless **T**ransformers.

`cart` is a deterministic execution harness that takes control flow away from language models. It runs coding agents as managed, untrusted steps inside an approved task graph rather than letting them steer the whole session.

Most coding agents blend exploration, planning, editing, and self-grading into one open-ended loop. `cart` replaces that loop with explicit boundaries, clean snapshots, and independent verification packaged in self-contained Go binaries.

---

## How It Works

- **Plan first, freeze before running:** Turn work into an explicit, reviewable task graph (or a single-task run) that freezes once you approve it.
- **Isolated by default:** Autonomous steps run inside hardened local containers (`podman` or `docker`) with zero access to host agent config or your live workspace; human-supervised interactive sessions and explicit small local runs can stay on the host.
- **Immutable Git snapshots:** Each step runs against a clean snapshot and exports its own local branch, so your checked-out branch and working tree are never modified in place.
- **External verification:** Boundary checks verify that only allowed files changed, then an independent external check ("oracle") must pass before the run advances.
- **Human checkpoints:** Review gates, bounded retries, recovery shells, and safe branch integration keep you in control whenever a step pauses or fails.

---

## Quickstart

### Prerequisites

- Go toolchain (see [`cartd/go.mod`](cartd/go.mod))
- `git`
- `podman` (recommended, rootless) or `docker` for default isolated runs (not required for the daemon, TUI, interactive sessions, or explicit host runs)
- Any local vendor coding CLI you want to run (for example `claude`, `agy`, or the built-in `mock` harness for testing)

### 1. Build

```bash
cd cartd
CGO_ENABLED=0 go build -o ../bin/cartd ./cmd/cartd
CGO_ENABLED=0 go build -o ../bin/cart ./cmd/cart
```

`cart` automatically starts `cartd` locally when needed, so you do not have to run the daemon manually.

### 2. Build the sandbox image

```bash
# Podman (recommended, rootless)
podman build -t cart-sandbox:local -f sandbox/Containerfile sandbox/

# Or with Docker:
# docker build -t cart-sandbox:local -f sandbox/Containerfile sandbox/
```

See [`sandbox/README.md`](sandbox/README.md) for optional Go/Node build arguments, layering vendor CLIs (`claude`, `agy`, etc.), and `~/.config/cart/config.json` settings.

### 3. Check setup & sign in

```bash
./bin/cart doctor
./bin/cart ack <harness>
./bin/cart login <harness>
```

`cart` enforces Zero Auth Ownership: `cart login` runs your vendor CLI's native sign-in flow inside an isolated profile and never reads or stores vendor tokens.

### 4. Launch the TUI

```bash
./bin/cart tui
```

The TUI drives specs, planning, ADRs, runs, review gates, logs and diffs, and safe branch integration from one screen. Run `./bin/cart --help` to list all headless CLI commands, including single-task `cart run` and multi-step `plan.star` workflows.

---

## Status & Roadmap

| Milestone | Status | Summary |
| --- | --- | --- |
| **Milestone 1** | Implemented | Core daemon, Starlark plans, Git snapshots, event log/cache, and headless CLI. |
| **Milestone 2** | Implemented | Interactive terminal UI (`cart tui`), spec/plan/ADR interactive workflows, and safe branch apply. |
| **Milestone 3** | Implemented | Two-mode execution (fail-closed OCI container isolation by default + explicit host mode), containerized oracles, isolated harness logins, and single-task `cart run`. |
| **Milestone 4** | Planned | Skills and MCP provisioning for isolated agents. |
| **Post-Prototype** | Deferred | Native Rust GPU GUI (`cart-gui`). |

---

## Learn More

- [`sandbox/README.md`](sandbox/README.md) — Sandbox image customization, layering vendor CLIs, and `~/.config/cart/config.json`.
- [`docs/adr/`](docs/adr/) — Architecture Decision Records (list via `./bin/cart adr list` or `A:ADRs` in `cart tui`).
- [`AGENTS.md`](AGENTS.md) — AI agent briefing, repository layout, runtime architecture summary, and Starlark DSL/CLI reference.
- [`LICENSE`](LICENSE) — License terms.
