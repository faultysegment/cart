# Specification: Two-Mode Agent Execution and OCI Container Isolated Runs (Milestone 3)

- **Date:** 2026-12-21
- **Status:** Draft
- **Target File:** `docs/cart/2026-12-21-two-mode-agent-execution-and-oci-isolated-runs-spec.md`
- **Related ADRs:** `2026-12-19-agent-isolated-run` (Approved — primary design mandate), `2026-12-18-untrusted-executors-and-runners` (Implemented), `2026-12-18-boundary-checks-and-external-oracles` (Implemented), `2026-12-18-git-snapshot-backend` (Implemented), `2026-12-18-starlark-plan-frozen-graph` (Implemented), `2026-12-18-deterministic-harness-owns-control-flow` (Implemented), `2026-12-18-embedded-nats-runlog-and-cache` (Implemented), `2026-12-18-daemon-client-grpc-protocol` (Implemented), `2026-12-18-interactive-pty-workflows-and-tui` (Implemented), `2026-12-18-adr-lifecycle-and-enforcement` (Implemented), `2026-12-18-human-gates-and-intervention` (Implemented), `2026-12-18-self-contained-pure-go-stack` (Implemented), `2026-12-18-documentation-conventions` (Implemented)

---

## 1. Goal, Motivation & ADR Alignment

Milestones 1 and 2 delivered `cart`'s deterministic pure-Go daemon (`cartd`), headless CLI (`cart`), and interactive dogfooding TUI (`cart tui`) with detached per-attempt Git worktrees (`cartd/internal/snapshot/store.go`), scrubbed subprocess environments (`cartd/internal/runner/runner.go`), host-side `allow_write`/symlink/ADR boundary checks (`cartd/internal/snapshot/boundary.go`), external Oracles (`cartd/internal/runner/oracle.go`), and workflow-scoped interactive PTYs (`cartd/internal/ptymgr/manager.go`). However, all autonomous Executor and Oracle subprocesses still execute directly on the host OS via `LocalSubprocessRunner`, sharing the host filesystem, host binaries, and ambient host agent configuration (personal plugins, skills, MCP servers, dotfiles, and credentials).

Approved ADR `docs/adr/2026-12-19-agent-isolated-run.md` establishes Milestone 3's architectural mandate to eliminate ambient host-agent leakage while preserving low-friction interactive workflows and cross-platform parity across Linux, macOS, and Windows:

1. **Two explicit execution modes (`isolated` and `unisolated`):** `isolated` mode runs autonomous agents inside a hardened OCI container (`podman` or `docker`) with an image-defined tool universe and zero ambient host-agent state, and is the fail-closed default for all autonomous `node` and `merge` steps. `unisolated` mode runs directly on the host via `LocalSubprocessRunner` or host `ptymgr.Manager` with zero container prerequisite, remaining the default for human-supervised interactive PTY workflows (`analyze`, `plan`, `adr propose`) and an explicit, visibly declared opt-in for small trusted execution steps.
2. **Unified single-task and multi-node execution pipeline:** Users can launch a single-task autonomous run directly via `cart run` flags without hand-writing a multi-step `plan.star`; `cartd` deterministically synthesizes a canonical single-node `plan.star` and executes it through the exact same `EvalPlan` -> `GraphIR` -> `PreflightPlan` -> `Reduce` -> JetStream -> Snapshot -> Oracle -> `cart apply` pipeline.
3. **Self-contained container workspaces & `cartd`-owned commits:** `isolated` nodes never mount a `.git` file pointing back to `cartd`'s private bare store. `cartd` materializes a self-contained, history-free directory from the filtered base Snapshot, mounts only that directory at `/workspace`, captures it back into the private bare store on the host (ignoring any `.git` tampering), runs host-side boundary checks, and exports `cart/<run-id>/<node-id>`.
4. **Containerized external Oracles (`--network=none` by default):** For `isolated` nodes, external Oracles run in fresh separate containers of the exact same resolved immutable image digest against a clean checkout of the complete candidate Snapshot, with networking disabled by default and the image digest bound into `CART_EFFECT_CACHE` keys.
5. **Zero Auth Ownership preserved:** Each harness receives a dedicated `cart`-owned profile directory (`<state_dir>/profiles/<harness>/`) mounted as isolated `$HOME` inside containers, authenticated via interactive `cart login` running the unmodified vendor CLI natively inside the container without inspecting, copying, parsing, or proxying tokens.
6. **Pure-Go binary discipline preserved:** `cartd` and `cart` remain static `CGO_ENABLED=0` Go binaries (`cartd/go.mod`, Go 1.27) requiring zero external daemons for core daemon operation, `cart tui`, unit tests, and `unisolated` mode; an OCI CLI (`podman` or `docker`) is invoked only via `os/exec` when `isolated` mode is used.

This specification settles every deferred item listed in `docs/adr/2026-12-19-agent-isolated-run.md` and defines concrete schemas, Go types, file layouts, CLI/TUI flows, failure semantics, implementation phases, and objective verification criteria grounded in the existing `cartd/` and `proto/` codebase.

---

## 2. Decisions & Trade-Offs (Settling Deferred ADR Items)

The table below records the locked-in design decisions that resolve every deferred item from `docs/adr/2026-12-19-agent-isolated-run.md`.

| Decision Area | Locked-In Design | Rationale & Trade-Offs |
| --- | --- | --- |
| **Per-node execution mode in `plan.star`** | Declared per node on `node(...)` and `merge(...)` via `mode="isolated"` (default) or `mode="unisolated"` (explicit opt-in), plus optional `image="..."` (valid only when `mode="isolated"`). Stored in `NodeIR`, serialized in `GraphIR`, included in `GraphIR.Digest` and `CART_REPLAY_INDEX`. `join(...)` and `gate(...)` remain host-only deterministic/human steps. CLI flags on `cart run <plan.star>` never override or downgrade plan-declared modes. | Keeps execution mode auditable in the reviewed, frozen graph digest and allows mixed-mode graphs (e.g., an isolated codegen node followed by an explicitly opted-in host step if needed) without silent CLI downgrades. Trade-off: changing a plan's mode requires editing `plan.star` and re-evaluating. |
| **Unified `cart run` (no `cart exec`)** | `cart run` accepts EITHER `<plan.star>` OR single-task flags (`--goal`, `--input`, `--allow-write`, `--executor`, `--oracle`, `--oracle-network`, `--adr`, `--retries`, `--mode`, `--image`, plus `--approve`, `--revalidate`, `--include-dirty`, `--repo`). Single-task flags are mutually exclusive with `<plan.star>`. `cartd` synthesizes a canonical single-node `plan.star` via a new `SynthesizePlan` RPC and evaluates/freezes/executes it through the existing pipeline. | Eliminates subcommand proliferation and guarantees zero architectural split-brain between single-task and multi-node runs. Trade-off: `cart run` flag validation must strictly enforce mutual exclusivity and return clear usage errors. |
| **Fail-closed enforcement** | If a graph contains any `isolated` node and the OCI runtime or resolved image is unavailable, `PreflightPlan` reports blocking `sandbox_errors` and `StartRun` fails fast (`codes.FailedPrecondition`) before `CaptureRoot` or `EventPlanFrozen`. Never silently downgrades `isolated` to `unisolated`. | Guarantees an autonomous run never executes unconfined on the host by accident when Podman/Docker is stopped or an image is missing. Trade-off: developers must either start their OCI runtime and build the image, or explicitly opt into `mode="unisolated"`. |
| **OCI runtime discovery & `Doctor`** | Auto-detect `podman` first, then `docker`, with explicit `config.json` override (`sandbox.runtime`: `"auto"`, `"podman"`, `"docker"`), preferring rootless execution. Extend `DoctorResponse`, `cart doctor`, and TUI `ModalDoctor` with `SandboxStatus` (runtime, binary, version, rootless, default image readiness/digest) and per-harness host vs. isolated readiness + profile status. | Prioritizes rootless daemonless `podman` while supporting ubiquitous `docker` setups out of the box. Explicit override avoids ambiguous detection when both are installed. |
| **Default sandbox image & UID/GID mapping** | Ship minimal glibc-based `sandbox/Containerfile` (new) tagged locally as `cart-sandbox:local`, overridable via `config.json` (`sandbox.default_image`, `sandbox.repo_images`) and per-node `image="..."`. Non-root container user (`cart`, UID/GID `1000:1000`) with cross-platform UID/GID handling: Linux rootless Podman uses `--userns=keep-id`; Linux rootful Docker/Podman uses `--user <hostUID>:<hostGID>`; macOS/Windows VM runtimes use the image's non-root user over VM bind mounts. | Prevents root-owned file pollution on host bind mounts and ensures uniform non-root execution across OSes without rebuilding images per developer UID. Trade-off: Linux rootless Docker subordinate UID remapping requires explicit Doctor warning and cleanup fallback (documented in Section 6). |
| **Self-contained container workspace & capture** | Materialize a history-free, `.git`-free `/workspace` directory on the host via `git archive` + pure-Go tar extraction from the filtered base tree (`Store.MaterializeTree` (new)). Bind-mount `/workspace` (and read-only `/candidates` for `merge`). On exit, strip/ignore any container-created `.git` entries, capture via existing `CaptureFilteredWorkspace`, enforce host-side `VerifyBoundaries` + `VerifyADRBoundaries`, then export `cart/<run-id>/<node-id>`. | Eliminates any bare-store `.git` pointer inside containers and avoids `git worktree` lock contention. Trade-off: full-tree tar extraction per isolated attempt has slightly higher setup cost than `git worktree` on very large repos, which remains negligible relative to LLM execution time. |
| **Containerized external Oracles & image-bound cache** | Run Oracles for `isolated` nodes in a fresh separate container of the run's pinned immutable image digest against a freshly materialized complete candidate Snapshot (hidden ADRs restored), with `--network=none` by default and NO harness profile mount. Opt into Oracle networking via `cmd("...", network=True)` (statically rejected inside `hermetic(...)`). Include `mode`, container `platform`, and immutable `image_digest` in `CART_EFFECT_CACHE` keys, executing `toolchain` probes inside the Oracle container. | Prevents untrusted Executor-generated tests/build scripts from running on the host or reading vendor credentials, guarantees Executor/Oracle toolchain parity, and prevents stale hermetic cache hits after image rebuilds. |
| **Interactive container login (`cart login`) & Zero Auth Ownership** | Mount `<state_dir>/profiles/<harness>/` (`0700`) as `/home/cart` inside Executor and isolated login containers, isolated from host `$HOME`. `cart login [--isolated\|--unisolated] <harness>` defaults to `--isolated`, launching the unmodified vendor CLI interactively via `ptymgr.Manager` inside a container with localhost callback port handling (Linux `--network=host` for login-only or explicit `--port` `-p 127.0.0.1:<p>:<p>` forwarding; device-code fallback). | Preserves EULA-safe Zero Auth Ownership, isolates vendor auth from host `~/.config`/`~/.claude`/`~/.gemini`, and establishes a clean per-harness profile root for Milestone 4 skills/MCP provisioning. |
| **Executor outbound egress controls** | Executor containers retain standard outbound network access in Milestone 3 so unmodified vendor CLIs can reach provider APIs. Optional egress allowlisting or HTTP/CONNECT proxy filtering is explicitly deferred beyond Milestone 3. | Avoids brittle domain allowlists that break across provider CDN/API endpoints while delivering full filesystem, process, capability, and host-agent isolation in Milestone 3. |

---

## 3. Two-Mode Execution Model, Starlark DSL, GraphIR & Protobuf Contracts

### 3.1 Two-Mode Execution Semantics

`cart` defines two explicit execution modes across all workflows:

| Workflow / Node Type | Default Mode | Allowed Override | Runner / PTY Backend |
| --- | --- | --- | --- |
| `node(...)` in `plan.star` | `isolated` | `mode="unisolated"` in `plan.star` | `isolated`: `ContainerRunner` (new); `unisolated`: `LocalSubprocessRunner` |
| `merge(...)` in `plan.star` | `isolated` | `mode="unisolated"` in `plan.star` | `isolated`: `ContainerRunner` (new); `unisolated`: `LocalSubprocessRunner` |
| Single-task `cart run --goal ...` | `isolated` | `--mode unisolated` (synthesized into `plan.star`) | Identical to `node(...)` via synthesized `plan.star` |
| `join(...)` in `plan.star` | host deterministic | None (no `mode`/`image` args) | Host `snapshot.Store.JoinTrees` |
| `gate(...)` in `plan.star` | host human | None (no `mode`/`image` args) | Host `EventHumanActed` / `CmdAcceptGate` |
| External Oracle on `isolated` node/merge | `isolated` (`--network=none`) | `cmd("...", network=True)` for network only | Fresh `ContainerRunner` (same pinned image digest, no profile mount) |
| External Oracle on `unisolated` node/merge | `unisolated` (host) | None | `LocalSubprocessRunner` in separate detached worktree |
| `cart login <harness>` (`PTY_KIND_VENDOR_LOGIN`) | `isolated` | `--unisolated` (CLI) / host login key (TUI) | `isolated`: `ptymgr.Manager` running `<runtime> run --rm -it`; `unisolated`: host `ptymgr.Manager` |
| `cart analyze`, `cart plan`, `cart adr propose` | `unisolated` (host) | Remains host-only in Milestone 3 | Host `ptymgr.Manager` |
| `cart intervene` (`PTY_KIND_PAUSED_NODE_SHELL`) | `unisolated` (host shell) | Completion (`cart complete`) verifies using node's declared mode (containerized Oracle if node is `isolated`) | Host `ptymgr.Manager` + node-mode Oracle on `CompletePausedNodeByHand` |

### 3.2 Starlark Plan DSL Extensions (`cartd/internal/plan/eval.go`)

Existing builtins in `cartd/internal/plan/eval.go` are extended with backwards-compatible optional keyword arguments:

```python
node(
    id,
    base,
    goal,
    inputs = [],
    allow_write = [],
    adrs = [],
    executor = "...",
    oracle = ...,
    retries = 0,
    mode = "isolated",     # (new) optional: "isolated" (default) or "unisolated"
    image = "",            # (new) optional: OCI image ref; valid only when mode == "isolated"
)

merge(
    id,
    base,
    candidates = [...],
    goal = "...",
    inputs = [],
    allow_write = [],
    adrs = [],
    executor = "...",
    oracle = ...,
    retries = 0,
    mode = "isolated",     # (new) optional: "isolated" (default) or "unisolated"
    image = "",            # (new) optional: OCI image ref; valid only when mode == "isolated"
)

cmd(
    command,
    network = False,       # (new) optional: explicit network opt-in for isolated Oracle containers
)
```

Static validation rules enforced inside `plan.Eval` (`cartd/internal/plan/eval.go`):

1. **`mode` normalization and validation:**
   - `builtinNode` and `builtinMerge` append `"mode?", &modeStr, "image?", &image` at the end of `starlark.UnpackArgs` to preserve positional backwards compatibility with existing plans.
   - Omitting `mode` or passing `mode=""` on `node(...)` or `merge(...)` normalizes to `ModeIsolated` (`"isolated"`).
   - Valid values are strictly `"isolated"` and `"unisolated"`. Any other string fails `plan.Eval` with `<node|merge> %q: invalid mode %q (expected "isolated" or "unisolated")` (using `"node"` for `builtinNode` and `"merge"` for `builtinMerge`, matching existing error prefixes in `eval.go`).
   - `join(...)` and `gate(...)` do NOT accept `mode` or `image`; passing them fails Starlark argument unpacking immediately.
2. **`image` validation:**
   - Passing non-empty `image` when `mode == "unisolated"` fails `plan.Eval` with `<node|merge> %q: image %q cannot be set when mode="unisolated"`.
   - When non-empty on an `isolated` node, `validateImageRef(image)` (new) trims nothing (leading/trailing whitespace is rejected), rejects empty/control characters, whitespace, shell metacharacters (`;`, `|`, `&`, `$`, `` ` ``, `'`, `"`), NUL bytes, leading `-` (prevents CLI option injection into `podman`/`docker`), and enforces standard OCI reference structure (`[registry/][namespace/]name[:tag][@sha256:<64-hex>]`).
3. **`cmd(..., network=True)` and `hermetic(...)` interaction:**
   - `builtinCmd` unpacks `"command", &command, "network?", &network` (default `false`).
   - `markHermetic` (updated to return `(OracleSpec, error)` and called by `builtinHermetic`) returns an error if the wrapped `OracleSpec` or any descendant child in `all_of(...)` has `Network == true`: `hermetic() cannot wrap a network-enabled cmd(..., network=True) oracle`.
   - `builtinAllOf` preserves `Network` per child `OracleSpec` (each child command runs with its own `Network` setting).
4. **Planner prompt update (`cartd/internal/plan/planner_prompt.go`):**
   - Update `BuildPlannerPromptWithSpecAndADRs` so the DSL reference documents optional `mode="isolated"` (default) / `mode="unisolated"`, optional `image="..."`, and `cmd("...", network=True)`.

### 3.3 `GraphIR`, `NodeIR`, `OracleSpec`, Digest, Preview & Replay Key

Changes to `cartd/internal/plan/ir.go`:

```go
// ExecutionMode classifies where a node/merge Executor and its Oracle run. (new)
type ExecutionMode string

const (
	ModeIsolated   ExecutionMode = "isolated"
	ModeUnisolated ExecutionMode = "unisolated"
)
```

- `OracleSpec` (`cartd/internal/plan/ir.go`): add `Network bool` (`json:"network,omitempty"`).
- `NodeIR` (`cartd/internal/plan/ir.go`): add:
  - `Mode ExecutionMode` (`json:"mode,omitempty"`) — always set to `ModeIsolated` or `ModeUnisolated` on `KindNode` and `KindMerge`; empty on `KindJoin` and `KindGate`.
  - `Image string` (`json:"image,omitempty"`) — raw configured override from `plan.star` (empty means resolve via Section 6.3 precedence: `sandbox.repo_images[<abs_repo_dir>]` > `sandbox.default_image` > `"cart-sandbox:local"`).
- **`GraphIR.ComputeDigest()` (`cartd/internal/plan/ir.go`):** Because `ComputeDigest()` marshals `canonicalGraph` containing ordered `[]NodeIR` (including `Mode`, `Image`, and `Oracle.Network`), the frozen SHA-256 `GraphIR.Digest` automatically commits to every node's execution mode, custom image reference, and Oracle network flag.
- **`GraphIR.Preview()` (`cartd/internal/plan/ir.go`):**
  - Renders `mode=<isolated|unisolated>` on every `[node]` and `[merge]` line, plus `image=<ref>` when `n.Image != ""`:
    - Example isolated node: `  [node]  build (after: root) mode=isolated executor=claude retries=1 allow_write=[cartd/**]`
    - Example custom image: `  [node]  build (after: root) mode=isolated image=my-go:1.27 executor=claude retries=1 allow_write=[cartd/**]`
    - Example unisolated node: `  [node]  quick (after: root) mode=unisolated [HOST] executor=claude retries=0 allow_write=[README.md]`
  - Appending `[HOST]` to `mode=unisolated` lines makes host-execution opt-ins unmistakable during human review in `cart eval`, `cart run`, and TUI `ModalPlanReview`.
- **Prefix replay key (`replayKey` in `cartd/internal/engine/orchestrator.go`):**
  - Extend `keyData` inside `replayKey(rs, baseTree, nodeIR)` with:
    - `Mode plan.ExecutionMode` (`json:"mode,omitempty"`)
    - `ImageDigest string` (`json:"image_digest,omitempty"`) — populated from `rs.ResolvedImageFor(nodeIR)` (new helper) when `nodeIR.Mode == plan.ModeIsolated`, empty when `ModeUnisolated`.
  - Consequently, switching a node between `unisolated` and `isolated`, changing `image="..."`, or rebuilding the sandbox image (changing its `sha256` digest) deterministically invalidates stale prefix-replay entries without affecting unchanged nodes.

### 3.4 Protobuf / gRPC Contract Extensions (`proto/cart/v1/cart.proto`)

All additions are strictly backwards-compatible additive Protobuf changes preserving every existing field number in `proto/cart/v1/cart.proto`.

#### Verified Existing Highest Field Numbers & New Assignments

| Message / Service | Existing Max Field # | New Additions (Field Numbers) |
| --- | --- | --- |
| `service CartService` | 17 RPCs | `rpc SynthesizePlan(SynthesizePlanRequest) returns (SynthesizePlanResponse);` (new) |
| `enum ExecutionMode` (new) | — | `EXECUTION_MODE_UNSPECIFIED = 0;`, `EXECUTION_MODE_ISOLATED = 1;`, `EXECUTION_MODE_UNISOLATED = 2;` |
| `message OracleSpec` | `6` (`children`) | `bool network = 7;` |
| `message NodeSpec` | `14` (`adrs`) | `ExecutionMode mode = 15;`, `string image = 16;` |
| `message NodeState` | `10` (`executor`) | `ExecutionMode mode = 11;`, `string image = 12;`, `string resolved_image_digest = 13;` |
| `message HarnessStatus` | `7` (`detail`) | `bool isolated_installed = 8;`, `bool isolated_ready = 9;`, `string isolated_detail = 10;`, `string profile_dir = 11;`, `bool profile_initialized = 12;` |
| `message DoctorResponse` | `1` (`harnesses`) | `SandboxStatus sandbox = 2;` |
| `message StartPTYRequest` | `12` (`adr_path`) | `ExecutionMode mode = 13;`, `string image = 14;`, `repeated uint32 forward_ports = 15;` |
| `message PreflightPlanResponse` | `3` (`dirty_inputs`) | `repeated SandboxIssue sandbox_errors = 4;`, `repeated SandboxIssue sandbox_warnings = 5;` |

#### Exact New Protobuf Definitions (`proto/cart/v1/cart.proto`)

```protobuf
enum ExecutionMode {
  EXECUTION_MODE_UNSPECIFIED = 0;
  EXECUTION_MODE_ISOLATED = 1;
  EXECUTION_MODE_UNISOLATED = 2;
}

enum SandboxIssueKind {
  SANDBOX_ISSUE_KIND_UNSPECIFIED = 0;
  SANDBOX_ISSUE_KIND_RUNTIME_UNAVAILABLE = 1;
  SANDBOX_ISSUE_KIND_IMAGE_MISSING = 2;
  SANDBOX_ISSUE_KIND_IMAGE_INVALID = 3;
  SANDBOX_ISSUE_KIND_HARNESS_MISSING_IN_IMAGE = 4;
  SANDBOX_ISSUE_KIND_HARNESS_UNACKED = 5;
  SANDBOX_ISSUE_KIND_PROFILE_UNINITIALIZED = 6;
  SANDBOX_ISSUE_KIND_ROOTLESS_DOCKER_UID_WARNING = 7;
}

message SandboxStatus {
  string runtime = 1;               // "podman", "docker", or ""
  string binary = 2;                // Resolved host path to runtime binary
  string version = 3;               // Runtime version string
  bool available = 4;               // True when runtime CLI responds cleanly to `info`
  bool rootless = 5;                // True when running rootless
  string default_image = 6;         // Configured default sandbox image reference
  bool default_image_ready = 7;     // True when default_image resolves locally
  string default_image_digest = 8;  // Resolved immutable sha256:... digest when ready
  string detail = 9;                // Human-readable summary or remediation message
  string platform = 10;             // Container image os/arch (e.g. "linux/amd64") when ready
}

message SandboxIssue {
  string node_id = 1;               // Empty for graph-wide issues (e.g. missing runtime)
  SandboxIssueKind kind = 2;
  string image = 3;                 // Relevant image ref, if any
  string harness = 4;               // Relevant harness name, if any
  string detail = 5;                // Actionable remediation message
}

message SingleTaskSpec {
  string goal = 1;
  repeated string inputs = 2;
  repeated string allow_write = 3;
  string executor = 4;
  repeated string oracles = 5;
  repeated string adrs = 6;
  int32 retries = 7;
  ExecutionMode mode = 8;           // UNSPECIFIED defaults to ISOLATED
  string image = 9;                 // Optional; valid only when mode is ISOLATED
  bool oracle_network = 10;         // Optional; sets network=True on synthesized cmd(...) oracles
}

message SynthesizePlanRequest {
  SingleTaskSpec task = 1;
}

message SynthesizePlanResponse {
  string filename = 1;              // Canonical "synthesized-task.star"
  bytes source = 2;                 // Deterministic canonical Starlark source
  GraphIR graph = 3;                // Evaluated frozen-ready GraphIR
  string preview = 4;               // Human-readable GraphIR.Preview()
}
```

### 3.5 Durable Run Event & State Extensions (`cartd/internal/engine/types.go`, `reducer.go`)

- `Event` (`cartd/internal/engine/types.go`):
  - `SandboxRuntime string` (`json:"sandbox_runtime,omitempty"`) — set on `EventPlanFrozen` when the graph contains any `isolated` node.
  - `DefaultImage string` (`json:"default_image,omitempty"`) — set on `EventPlanFrozen` when the graph contains any `isolated` node, recording the effective default image reference (`sandbox.repo_images[<abs_repo_dir>]` > `sandbox.default_image` > `"cart-sandbox:local"`) resolved at `StartRun` time so pure `Reduce` and crash recovery never need to re-read mutable `config.json`.
  - `ResolvedImages map[string]string` (`json:"resolved_images,omitempty"`) — set on `EventPlanFrozen`, mapping each distinct effective image reference (including `DefaultImage` and any per-node `nodeIR.Image`) to its resolved immutable OCI digest (`"sha256:..."`).
  - `ResolvedPlatforms map[string]string` (`json:"resolved_platforms,omitempty"`) — set on `EventPlanFrozen`, mapping each resolved image digest to its OCI `os/arch` (e.g., `"linux/amd64"`).
  - `Mode plan.ExecutionMode` (`json:"mode,omitempty"`) and `ImageDigest string` (`json:"image_digest,omitempty"`) — set on `EventAttemptStarted` for full per-attempt auditability in `cart logs --jsonl`.
- `RunState` (`cartd/internal/engine/types.go`):
  - `SandboxRuntime string` (`json:"sandbox_runtime,omitempty"`)
  - `DefaultImage string` (`json:"default_image,omitempty"`)
  - `ResolvedImages map[string]string` (`json:"resolved_images,omitempty"`)
  - `ResolvedPlatforms map[string]string` (`json:"resolved_platforms,omitempty"`)
  - Pure helper `RunState.ResolvedImageFor(n plan.NodeIR) (effectiveRef, digest, platform string)`: returns empty strings unless `n.Mode == plan.ModeIsolated`; otherwise selects `effectiveRef = n.Image` (falling back to `rs.DefaultImage`), `digest = rs.ResolvedImages[effectiveRef]`, and `platform = rs.ResolvedPlatforms[digest]`.
- `NodeRuntimeState` (`cartd/internal/engine/types.go`):
  - `Mode plan.ExecutionMode` (`json:"mode,omitempty"`)
  - `Image string` (`json:"image,omitempty"`) — effective resolved image reference for `isolated` nodes (`nodeIR.Image` or `rs.DefaultImage`); empty for `unisolated`, `join`, and `gate` nodes.
  - `ResolvedImageDigest string` (`json:"resolved_image_digest,omitempty"`)
- `Reduce` (`cartd/internal/engine/reducer.go`):
  - Remains 100% pure (zero I/O, zero clocks, zero config reads). On `EventPlanFrozen`, copies `ev.SandboxRuntime`, `ev.DefaultImage`, `ev.ResolvedImages`, and `ev.ResolvedPlatforms` onto `RunState` and populates `NodeRuntimeState.Mode`, `Image`, and `ResolvedImageDigest` via `ResolvedImageFor`. `cloneRunState` deep-copies `ResolvedImages` and `ResolvedPlatforms` maps to preserve immutability.

---

## 4. Unified cart run & Single-Task Agentic Run Synthesis

### 4.1 CLI Syntax & Mutual Exclusivity (`cartd/cmd/cart/main.go`)

`cart` does NOT add a separate `cart exec` subcommand. `cart run` supports two mutually exclusive invocation forms:

```text
# Form 1: Multi-node or authored Starlark plan file
cart run [--approve] [--revalidate] [--include-dirty] [--repo <dir>] <plan.star>

# Form 2: Single-task autonomous agentic run (synthesized inside cartd)
cart run --goal <text> --executor <harness> --oracle <cmd> [--oracle <cmd>...]
         [--oracle-network] [--input <glob>...] [--allow-write <glob>...] [--adr <id>...]
         [--retries <n>] [--mode <isolated|unisolated>] [--image <ref>]
         [--approve] [--revalidate] [--include-dirty] [--repo <dir>]
```

Flag definitions and validation rules in `runCmdRun` (`cartd/cmd/cart/main.go`):

| Flag | Type | Scope | Semantics |
| --- | --- | --- | --- |
| `--approve` | `bool` | Shared | Freeze the evaluated/synthesized plan and start execution immediately (default `false`: preview + preflight only). |
| `--revalidate` | `bool` | Shared | Bypass `CART_REPLAY_INDEX` and `CART_EFFECT_CACHE`. |
| `--include-dirty` | `bool` | Shared | Capture uncommitted working-tree changes in `root` Snapshot (default `HEAD`). |
| `--repo <dir>` | `string` | Shared | Target repository directory (default: current directory). |
| `--goal <text>` | `string` | Single-task | Required non-empty task objective. |
| `--executor <name>` | `string` | Single-task | Required harness name (`agy`, `claude`, `mock`, or configured custom harness). |
| `--oracle <cmd>` | repeatable `stringSliceFlag` | Single-task | Required (at least one). Multiple `--oracle` flags synthesize `all_of(cmd(...), ...)`. |
| `--oracle-network` | `bool` | Single-task | Optional explicit network opt-in (`network = True`) on synthesized `cmd(...)` oracles (default `false`; valid only when `--mode=isolated`). |
| `--input <glob>` | repeatable `stringSliceFlag` | Single-task | Optional focus input file/glob patterns. |
| `--allow-write <glob>` | repeatable `stringSliceFlag` | Single-task | Optional repository-relative write boundaries. Omitting `--allow-write` synthesizes `allow_write = []` (read-only task; zero writes permitted). |
| `--adr <id>` | repeatable `stringSliceFlag` | Single-task | Optional `approved` ADR IDs or `docs/adr/<id>.md` paths. |
| `--retries <n>` | `int` | Single-task | Optional bounded retry budget (default `0`, must be `>= 0`). |
| `--mode <mode>` | `string` | Single-task | Optional `"isolated"` (default) or `"unisolated"`. |
| `--image <ref>` | `string` | Single-task | Optional OCI image ref override (valid only when `--mode=isolated`). |

Strict mutual-exclusivity rules enforced in `runCmdRun`:

1. Track whether any single-task flag was explicitly passed via `fs.Visit(...)`.
2. If `fs.NArg() > 0` AND any single-task flag was passed -> exit code `2` with:
   `error: <plan.star> cannot be combined with single-task flags (--goal, --input, --allow-write, --executor, --oracle, --oracle-network, --adr, --retries, --mode, --image); edit plan.star to change node modes or images`.
3. If `fs.NArg() > 1` -> exit code `2` (at most one `<plan.star>` positional argument).
4. If `fs.NArg() == 0` AND no single-task flag was passed -> exit code `2` with usage for both forms.
5. In single-task mode, missing `--goal`, missing `--executor`, or zero `--oracle` flags fail fast with exit code `2` naming the missing required flag(s).

### 4.2 Server-Side Canonical Synthesis (`cartd/internal/plan/synthesize.go` (new))

Single-task synthesis lives inside `cartd` (`cartd/internal/plan/synthesize.go` (new)), exposed via `CartService.SynthesizePlan` (`cartd/internal/rpc/server.go`), so CLI, TUI, and future clients produce identical canonical Starlark and digests.

```go
// SingleTaskSpec describes a single-node autonomous run synthesized into plan.star. (new)
type SingleTaskSpec struct {
	Goal          string
	Inputs        []string
	AllowWrite    []string
	Executor      string
	Oracles       []string
	ADRs          []string
	Retries       int
	Mode          ExecutionMode // empty defaults to ModeIsolated
	Image         string
	OracleNetwork bool
}

// SynthesizeSingleTask deterministically renders a canonical single-node Starlark plan. (new)
func SynthesizeSingleTask(spec SingleTaskSpec) (filename string, source []byte, err error)
```

Canonical synthesis rules:

1. **Deterministic normalization before emission:**
   - `Goal`: trimmed; must be non-empty.
   - `Executor`: trimmed; must be non-empty.
   - `Oracles`: trimmed; at least one non-empty command required.
   - `Retries`: must be `>= 0`.
   - `Mode`: empty normalizes to `ModeIsolated`; must be `ModeIsolated` or `ModeUnisolated`.
   - `Image`: validated via `validateImageRef`; rejected if `Mode == ModeUnisolated`.
   - `OracleNetwork`: rejected if `OracleNetwork == true` when `Mode == ModeUnisolated`.
   - `Inputs` and `AllowWrite`: normalized via `NormalizePattern`, deduplicated, preserving deterministic lexicographical order (sorted) so flag permutation produces the same `GraphIR.Digest` and replay key.
   - `ADRs`: normalized via `adr.NormalizeRef`, deduplicated, and sorted.
   - Node ID: fixed canonical `"task"` (valid Git ref segment; exports `cart/<run-id>/task`).
   - Filename: fixed canonical `"synthesized-task.star"`.
2. **Canonical Starlark output format:**
   ```python
   def plan(root):
       return node(
           id = "task",
           base = root,
           goal = "Fix parser edge case in cartd/internal/plan/glob.go",
           inputs = ["cartd/internal/plan/glob.go", "cartd/internal/plan/glob_test.go"],
           allow_write = ["cartd/internal/plan/glob.go", "cartd/internal/plan/glob_test.go"],
           adrs = [],
           executor = "claude",
           oracle = cmd("cd cartd && go test ./internal/plan/..."),
           retries = 1,
           mode = "isolated",
       )
   ```
   - Single oracle emits `oracle = cmd("...")` (or `cmd("...", network = True)` if `OracleNetwork` is true). Multiple oracles emit `oracle = all_of(cmd("..."), ...)` (preserving order, setting `network = True` on each child if `OracleNetwork` is true).
   - `image = "..."` is emitted only when `spec.Image != ""`.
   - All strings are escaped with a Starlark-safe double-quoted string encoder (`strconv.Quote` with safe Unicode handling verified by round-tripping through `plan.Eval`).
3. **End-to-end execution flow in `cart run` (single-task mode):**
   1. Client calls `SynthesizePlan(SingleTaskSpec)` -> receives `filename`, `source`, `graph`, `preview`.
   2. Client prints `preview` to stdout (identically to `<plan.star>` mode).
   3. Client calls `PreflightPlan(repo_dir, filename, source, include_dirty)` -> displays `dirty_inputs` / `sandbox_warnings`, fails non-zero on any `missing_inputs` or `sandbox_errors`.
   4. If `--approve` is false, prints `"Plan evaluated. Re-run with --approve to freeze and execute."` and exits `0`.
   5. If `--approve` is true, client calls `ApproveAndStartRun(repo_dir, filename, source, expected_digest=graph.digest, include_dirty, revalidate)` -> `cartd` re-evaluates `source`, verifies `expected_digest`, runs `StartRun` fail-closed checks, captures root, appends `EventPlanFrozen`, and dispatches `task`.

---

## 5. OCI ContainerRunner, Runtime Discovery & Doctor Diagnostics

### 5.1 OCI Runtime Abstraction & Discovery (`cartd/internal/runner/oci.go` (new))

`cartd` drives the local OCI CLI (`podman` or `docker`) strictly via standard `os/exec` subprocesses—adding **zero** `cgo` bindings, Docker SDK dependencies, or third-party container daemon libraries.

```go
// OCIRuntimeInfo describes a discovered local OCI container runtime. (new)
type OCIRuntimeInfo struct {
	Kind      string // "podman" or "docker"
	Binary    string // Absolute path to CLI binary
	Version   string // Parsed runtime version
	Available bool
	Rootless  bool
	Detail    string
}

// ImageInfo holds immutable metadata inspected from a local OCI image. (new)
type ImageInfo struct {
	Ref      string // Requested image reference (e.g. "cart-sandbox:local")
	Digest   string // Immutable sha256:... image ID or repo digest
	Platform string // "<os>/<arch>", e.g. "linux/amd64"
	User     string // Configured image USER (to verify non-root)
}

// HarnessProbeSpec identifies one harness binary to probe inside a sandbox image. (new)
type HarnessProbeSpec struct {
	Name            string // Harness name ("agy", "claude", "mock", or custom)
	ContainerBinary string // Binary name/path inside container (empty/"mock" for mock probes "sh")
}

// OCIClient abstracts OCI CLI probing, image inspection, container execution, and cleanup
// so unit and e2e tests can inject fake runtimes without requiring a live container daemon. (new)
type OCIClient interface {
	DetectRuntime(ctx context.Context, preference string) OCIRuntimeInfo
	InspectImage(ctx context.Context, rt OCIRuntimeInfo, ref string, pullPolicy string) (*ImageInfo, error)
	ProbeHarnessesInImage(ctx context.Context, rt OCIRuntimeInfo, img *ImageInfo, specs []HarnessProbeSpec) map[string]ReadinessStatus
	BuildRunArgs(rt OCIRuntimeInfo, req ProcessRequest) ([]string, error)
	ForceRemove(ctx context.Context, rt OCIRuntimeInfo, containerName string) error
}
```

#### Runtime Auto-Detection Precedence (`DetectRuntime`)

1. Determine requested runtime preference: `CART_SANDBOX_RUNTIME` environment variable (if set) > `config.json` `sandbox.runtime` > `"auto"`.
2. Valid preference values: `""` / `"auto"`, `"podman"`, `"docker"`. Any other value returns `Available: false` with an explicit configuration error.
3. Candidate probe order:
   - `"auto"`: `["podman", "docker"]` (Podman first, then Docker).
   - `"podman"`: `["podman"]` only (fail closed; never fall back to Docker).
   - `"docker"`: `["docker"]` only (fail closed; never fall back to Podman).
4. Per-candidate probe (bounded by 5-second timeout):
   - Resolve binary via `exec.LookPath(name)`.
   - Run `<bin> info --format json` (and fallback `<bin> version --format '{{.Client.Version}}'` if version is omitted from `info`).
   - Parse minimal JSON fields:
     - **Podman:** `host.security.rootless` (bool), `version.Version` (string), `host.remoteSocket.exists` (for Podman Machine on macOS/Windows).
     - **Docker:** `ServerVersion` (string), `SecurityOptions` (`[]string` checked for `name=rootless` or `rootless`), `OperatingSystem` / `OSType` (detect Docker Desktop VM vs native Linux daemon).
   - If `<bin> info` exits non-zero (e.g., Docker daemon stopped or Podman Machine not started), record the condensed stderr diagnostic and—only under `"auto"`—try the next candidate.
   - If all candidates fail, return `OCIRuntimeInfo{Available: false, Detail: <combined actionable reason>}`.

### 5.2 Pluggable `ContainerRunner` behind `Runner` (`cartd/internal/runner/container.go` (new))

Extend `ProcessRequest` in `cartd/internal/runner/runner.go` with an optional `*SandboxSpec`:

```go
// SandboxMount describes one host-to-container bind mount. (new)
type SandboxMount struct {
	HostPath      string
	ContainerPath string
	ReadOnly      bool
}

// SandboxSpec configures isolated OCI container execution for a ProcessRequest. (new)
type SandboxSpec struct {
	Image          string            // Pinned immutable digest (or ref)
	WorkDir        string            // Default "/workspace"
	Mounts         []SandboxMount    // /workspace (rw), optional /candidates (ro), optional /home/cart (rw for Executor)
	EphemeralHome  bool              // True for Oracle containers: mounts empty --tmpfs /home/cart:rw,nosuid,nodev,size=128m
	NetworkMode    string            // "none" (Oracles/probes) or "default" (Executors)
	MemoryLimit    string            // e.g. "4g"
	CPULimit       string            // e.g. "2"
	PIDsLimit      int               // e.g. 512
	TmpfsSize      string            // e.g. "512m"
	SELinuxRelabel string            // "auto", "none", "shared", or "private"
	ContainerName  string            // Unique deterministic name for guaranteed cleanup
	Labels         map[string]string // cart.managed=true, cart.run_id, cart.node_id, cart.attempt, cart.role
}
```

- **Fail-closed guard on `LocalSubprocessRunner` (`cartd/internal/runner/runner.go`):**
  - If `LocalSubprocessRunner.Run` is ever invoked with `req.Sandbox != nil`, it MUST immediately return an error (`"refusing to run isolated SandboxSpec on LocalSubprocessRunner"`).
- **`ContainerRunner` (`cartd/internal/runner/container.go` (new)):**
  - Implements the existing `Runner` interface (`Run(ctx context.Context, req ProcessRequest) (*ProcessResult, error)`).
  - Fails closed if `req.Sandbox == nil` or `req.Sandbox.Image == ""` or runtime is unavailable.
  - Builds `<runtime> run` arguments with all hardened defaults:
    - `--rm`
    - `--name <req.Sandbox.ContainerName>` (e.g., `cart-exec-<runShort>-<nodeSanitized>-<att>-<rand4>` or `cart-oracle-...`)
    - `--read-only` (immutable root filesystem)
    - `--cap-drop=ALL`
    - `--security-opt=no-new-privileges`
    - `--pids-limit=<PIDsLimit>` (default `512`)
    - `--memory=<MemoryLimit>` (default `4g`)
    - `--cpus=<CPULimit>` (default `2`)
    - `--tmpfs /tmp:rw,nosuid,nodev,size=<TmpfsSize>` (default `512m`; intentionally omits `noexec` so Go/Rust/Node test binaries compiled into `$TMPDIR`/`/tmp` execute cleanly)
    - `--tmpfs /run:rw,nosuid,nodev,noexec,size=64m`
    - When `req.Sandbox.EphemeralHome` is true (Oracle containers): `--tmpfs /home/cart:rw,nosuid,nodev,size=128m` (ensuring tools writing to `$HOME` succeed with zero harness profile mount)
    - User/UID/GID flags per Section 6.2 (never UID 0 inside container)
    - Network flag: `--network=none` when `NetworkMode == "none"`; omitted (runtime default outbound bridge) when `NetworkMode == "default"` (Executor outbound egress allowlisting/proxying is explicitly deferred beyond Milestone 3)
    - `--workdir <WorkDir>` (default `/workspace`)
    - Explicit `--mount type=bind,src=<host>,dst=<ctr>[,readonly]` (never `-v` colon-splitting bugs with Windows/special paths; SELinux relabeling suffix handled explicitly on Linux when configured)
    - Explicit `-e KEY=VAL` strictly for container-safe environment variables (`HOME=/home/cart`, `XDG_CONFIG_HOME=/home/cart/.config`, `XDG_DATA_HOME=/home/cart/.local/share`, `XDG_STATE_HOME=/home/cart/.local/state`, `XDG_CACHE_HOME=/tmp/.cart-cache` for Oracles or `/home/cart/.cache` for Executors, `TMPDIR=/tmp`, `GIT_TERMINAL_PROMPT=0`, plus explicitly allowlisted `env_vars` — NEVER passing host `PATH`, host `HOME`, host `XDG_*`, `CART_BEARER_TOKEN`, or `CART_SOCKET`)
    - Labels: `--label cart.managed=true --label cart.role=<role> --label cart.run_id=<runID> --label cart.node_id=<nodeID>`
    - `--init` (tiny PID 1 reaper inside container so orphan child processes spawned by agents or test suites are reaped cleanly)
    - `--entrypoint=""` followed directly by `<image>` and `req.Command...` as argv elements (never via host `sh -c`), guaranteeing `req.Command[0]` executes directly without interference from arbitrary image `ENTRYPOINT` directives.
  - **Cancellation, timeout & orphan container cleanup:**
    - Starts `<runtime> run ...` in its own process group (`Setpgid: true`), streaming combined stdout/stderr to `req.OnOutput`.
    - On `runCtx.Done()` (timeout or daemon shutdown), executes a bounded 5-second detached cleanup `ForceRemove(bgCtx, rt, containerName)` (`<runtime> rm -f <containerName>`) in addition to killing the local CLI process group—guaranteeing no zombie container keeps running inside Podman/Docker after a timeout.
    - On `cartd` startup (`RecoverRuns`), optionally sweeps stale `cart.managed=true` containers whose run is no longer active.

### 5.3 Extended `Doctor` Diagnostics & Subsystem Wiring (`cartd/internal/rpc/server.go`, `cartd/internal/engine/preflight.go`, `cartd/cmd/cart/main.go`, `cartd/internal/tui/`)

Subsystem wiring across `cartd/cmd/cartd/main.go`, `cartd/internal/rpc/server.go`, and `cartd/internal/engine/orchestrator.go`:
- `rpc.Deps` adds `OCIClient runner.OCIClient` (defaulting to `runner.NewCLIOciClient()` when wired in `cartd/cmd/cartd/main.go`).
- `engine.Orchestrator` retains its host `LocalSubprocessRunner` (for `unisolated` mode) and gains a pluggable isolated backend (`ociClient runner.OCIClient` and `containerRunner runner.Runner`, configurable via `SetContainerBackend(oci, cr)` so existing tests constructing `NewOrchestrator(cfg, st, r, reg)` remain backwards-compatible and can inject fake OCI test doubles cleanly).
- `engine.PreflightResult` (`cartd/internal/engine/preflight.go`) adds `SandboxErrors []SandboxIssue` and `SandboxWarnings []SandboxIssue` (alongside domain `SandboxIssue` and `SandboxIssueKind` types matching `proto/cart/v1/cart.proto`).

`Server.Doctor` (`cartd/internal/rpc/server.go`) performs both host and isolated readiness checks:

1. **Runtime & global default image check:**
   - Calls `ociClient.DetectRuntime(ctx, cfg.Sandbox.Runtime)`.
   - If available, inspects `cfg.Sandbox.EffectiveDefaultImage()` with `pullPolicy="never"` (Doctor is strictly read-only and never pulls images; per-repo `sandbox.repo_images` overrides are validated per repository during `PreflightPlan` and `StartRun`).
   - Populates `DoctorResponse.Sandbox` (`SandboxStatus`).
2. **Per-harness host readiness (existing):**
   - Calls `adapter.CheckReady(ctx, hcfg.Binary)` -> sets `Installed`, `Ready`, `Detail`.
3. **Per-harness isolated readiness (new):**
   - Resolves `profileDir := filepath.Join(cfg.StateDir, "profiles", hcfg.Name)` and checks `profileInitialized` (directory exists and contains at least one entry).
   - If `SandboxStatus.Available && SandboxStatus.DefaultImageReady`:
     - Runs a **single batched probe container** (`--rm --network=none --read-only --cap-drop=ALL --entrypoint=""`) against `default_image_digest` that checks `command -v <containerBin>` and `<containerBin> --version` for every configured non-mock harness in one 10-second invocation, avoiding N sequential container startups.
     - For `mock`, checks `command -v sh` inside the image (unless `HarnessConfig.ContainerBinary` is set to an explicit non-`"mock"` binary path, in which case that binary is checked), setting `isolated_installed=true, isolated_ready=true, isolated_detail="built-in deterministic test harness (container sh)"`.
   - If runtime or default image is unavailable, sets `isolated_installed=false`, `isolated_ready=false`, and `isolated_detail="sandbox unavailable: <reason>"`.
4. **`PreflightPlan` sandbox checks (`cartd/internal/engine/preflight.go`):**
   - `Orchestrator.PreflightPlan` inspects whether `graph` contains any `KindNode`/`KindMerge` with `Mode == plan.ModeIsolated`.
   - When **zero** `isolated` nodes exist: skips all OCI checks (zero runtime prerequisite for `unisolated` plans).
   - When **one or more** `isolated` nodes exist:
     - Verifies OCI runtime availability (`SANDBOX_ISSUE_KIND_RUNTIME_UNAVAILABLE` -> blocking `sandbox_errors`).
     - Resolves each distinct effective image (`nodeIR.Image` or repo/global default image) and validates non-root image user (`SANDBOX_ISSUE_KIND_IMAGE_MISSING` / `SANDBOX_ISSUE_KIND_IMAGE_INVALID` -> blocking `sandbox_errors`).
     - Verifies each referenced harness is risk-acked (`SANDBOX_ISSUE_KIND_HARNESS_UNACKED` -> blocking `sandbox_errors`) and present in its target image (`sh` for built-in `mock`, `<containerBin>` for external harnesses; `SANDBOX_ISSUE_KIND_HARNESS_MISSING_IN_IMAGE` -> blocking `sandbox_errors`).
     - Emits non-blocking `sandbox_warnings` if `<state_dir>/profiles/<harness>/` is uninitialized (`SANDBOX_ISSUE_KIND_PROFILE_UNINITIALIZED`: `"run 'cart login <harness>' to authenticate inside the sandbox profile"`) or if Linux rootless Docker UID remapping is detected (`SANDBOX_ISSUE_KIND_ROOTLESS_DOCKER_UID_WARNING`).
   - `Orchestrator.StartRun` continues to enforce `RequireAcked` and adapter registration for ALL `node`/`merge` steps (both `isolated` and `unisolated`), enforces all blocking `sandbox_errors` fail-closed **before** `CaptureRoot`, **before** writing `EventPlanFrozen`, and **before** enqueueing any work, and pins `SandboxRuntime`, `DefaultImage`, `ResolvedImages`, and `ResolvedPlatforms` into `EventPlanFrozen`.

---

## 6. Default Sandbox Image, UID/GID Mapping & Custom Image Resolution

### 6.1 Default Repository `Containerfile` (`sandbox/Containerfile` (new))

The repository ships a minimal, self-contained, auditable `sandbox/Containerfile` (new) alongside `sandbox/README.md` (new) documenting local build and customization commands:

- **Base image:** `debian:bookworm-slim` (glibc-based Linux base compatible with Go, Node.js, Python, Rust, and unmodified Linux vendor CLIs).
- **Minimal baseline tools:** `ca-certificates`, `git`, `curl`, `bash`, `coreutils`, `findutils`, `grep`, `sed`, `diffutils`, `patch`, `ripgrep`, `jq`, `tar`, `gzip`, `xz-utils`.
- **Optional build arguments (`ARG`):**
  - `INSTALL_GO_VERSION=""` (optional Go toolchain layer for dogfooding `cart` itself)
  - `INSTALL_NODE_MAJOR="22"` (optional Node.js LTS runtime for npm-distributed vendor CLIs)
  - Vendor CLIs are installed explicitly by the user via build args or a downstream custom `Containerfile` (`FROM cart-sandbox:local`) so `cart` never bundles proprietary vendor binaries or bypasses vendor licensing.
- **Non-root user setup:**
  - Creates group `cart` (`GID=1000`) and user `cart` (`UID=1000`, `HOME=/home/cart`, shell `/bin/bash`).
  - Creates `/workspace` and `/home/cart` owned by `1000:1000` with `0755` permissions (and `/home/cart/.config`, `/home/cart/.local/share`, `/home/cart/.local/state`, `/home/cart/.cache`).
  - Sets `WORKDIR /workspace`, `USER 1000:1000`, `ENV HOME=/home/cart`, and clears `ENTRYPOINT []` so `ContainerRunner` commands execute directly.
- **Default local tag & publishing policy:** `cart-sandbox:local` (built locally via `podman build -t cart-sandbox:local -f sandbox/Containerfile sandbox/` or `docker build -t cart-sandbox:local -f sandbox/Containerfile sandbox/`). Milestone 3 adopts a local-build-first policy with zero external OCI registry prerequisite; publishing prebuilt multi-arch images to a remote registry is optional and deferred post-Milestone 3.

### 6.2 Cross-Platform UID/GID & Bind-Mount Ownership Matrix

Every isolated container MUST run as a non-root user inside the container while ensuring files written to bind-mounted `/workspace` and `/home/cart` remain readable and removable by the host `cartd` process:

| Host OS & OCI Runtime | User / Namespace Flags Passed by `ContainerRunner` | Host Mount Ownership Behavior | Notes & Edge Cases |
| --- | --- | --- | --- |
| **Linux + rootless Podman** (recommended) | `--userns=keep-id:uid=1000,gid=1000` + `--user 1000:1000` (Podman >= 4.3); fallback `--userns=keep-id` + `--user <hostUID>:<hostGID>` (older Podman) | Container runs as non-root (`1000:1000` on Podman >= 4.3, or `<hostUID>:<hostGID>` on older Podman) mapped directly to the invoking host user; files created in `/workspace` and `<state_dir>/profiles/<harness>` are owned by the invoking host user. | Always pass `-e HOME=/home/cart` explicitly so `<hostUID>` fallback on older Podman never relies on an `/etc/passwd` lookup. |
| **Linux + rootful Podman or rootful Docker** | `--user <hostUID>:<hostGID>` (when `hostUID != 0`; if `cartd` itself is somehow UID 0, force `--user 1000:1000`) | Container runs strictly non-root as `<hostUID>:<hostGID>`; host bind-mount files are owned directly by `<hostUID>:<hostGID>`. | Always pass `-e HOME=/home/cart` explicitly; standard Go, git, Node, `claude`, and `agy` honor `$HOME` without requiring an `/etc/passwd` entry for `<hostUID>`. |
| **Linux + rootless Docker** | `--user 1000:1000` (non-root inside container) | Rootless Docker maps container UID 0 -> host UID and container UID 1000 -> subordinate UID (e.g., `100999`), which host `cartd` cannot directly `chmod`/`rm` without userns help. | `Doctor` and `PreflightPlan` emit `SANDBOX_ISSUE_KIND_ROOTLESS_DOCKER_UID_WARNING` recommending rootless Podman (`--userns=keep-id`) or Docker Engine. `cartd` ensures `attemptRoot/workspace` is created with `0777` (inside a `0700` parent `attemptRoot`) so container UID 1000 can write, and falls back to an ephemeral `--rm` cleanup container if host `os.RemoveAll` hits `EACCES`. |
| **macOS (Podman Machine, Docker Desktop, OrbStack, Colima)** | `--user 1000:1000` (image's non-root `cart` user) | The Linux VM's virtiofs/gRPC-FUSE mount bridge maps container writes transparently to the host macOS user. | Never pass host macOS UID `501` with `--userns=keep-id` across VM bridges unless required; image user `1000:1000` works uniformly across all macOS VM runtimes. |
| **Windows (Docker Desktop / Podman Machine via WSL2)** | `--user 1000:1000` (image's non-root `cart` user) | WSL2 / 9p / virtiofs translates bind mounts transparently to the Windows user. | Convert host bind-mount paths using the runtime's expected path format (`filepath.ToSlash` / WSL path translation when needed). |

**SELinux handling on Linux (`sandbox.selinux_relabel`):**
- Default `"auto"`: checks `/sys/fs/selinux/enforce` (`"1"`). When SELinux is enforcing on Linux, appends `,relabel=private` (Podman) or `:Z` equivalent mount option for per-attempt `/workspace` and `,relabel=shared` for shared read-only `/candidates` and per-harness profile mounts. When SELinux is disabled or non-Linux, adds no relabeling option. Can be forced to `"none"`, `"shared"`, or `"private"` in `config.json`.

### 6.3 Custom Image Resolution & Digest Pinning

Image reference resolution for an `isolated` node follows a strict, deterministic hierarchy:

1. **Per-node `image="..."` in `plan.star`** (highest precedence; visibly audited during `cart eval`/`cart run` and committed into `GraphIR.Digest`).
2. **Per-repository override in user host `config.json`** (`sandbox.repo_images[<abs_repo_dir>]`, managed solely by the human in `~/.config/cart/config.json`—never read from untrusted repo files automatically).
3. **Global default in user host `config.json`** (`sandbox.default_image`).
4. **Built-in default:** `"cart-sandbox:local"`.

Pull policy (`sandbox.pull_policy` in `config.json`):
- Default: `"never"` — `InspectImage` inspects local images only (`<runtime> image inspect <ref>`), failing closed with clear build/pull instructions if absent.
- Opt-in: `"missing"` — if local inspect fails, runs `<runtime> pull <ref>` (bounded by 5-minute timeout), then inspects the pulled image to obtain its immutable `sha256:...` digest. Clients calling `PreflightPlan` / `ApproveAndStartRun` should use a matching context timeout when `pull_policy="missing"` is configured (or `cart` uses a 5-minute RPC timeout for `run` operations).
- Rejected: `"always"` is intentionally unsupported in Milestone 3 to prevent surprise mid-workflow image mutations.

**Run-wide digest pinning & non-root image validation:**
- During `StartRun` (and `PreflightPlan`), `cartd` inspects every distinct resolved image reference across all `isolated` nodes, rejects any image whose configured `Config.User` is empty or root (`""`, `"0"`, `"root"`, or prefixes `"0:"` / `"root:"`) with `SANDBOX_ISSUE_KIND_IMAGE_INVALID` (in addition to `ContainerRunner` always passing an explicit non-root `--user` flag at launch), and records `DefaultImage`, `ResolvedImages[ref] = "sha256:<digest>"`, and `ResolvedPlatforms[digest] = "<os>/<arch>"` in `EventPlanFrozen`.
- Every subsequent Executor attempt, retry, Oracle execution, manual completion (`cart complete`), and crash-recovered dispatch in that run executes strictly against that pinned immutable digest.

---

## 7. Self-Contained Container Workspace & Host-Side Capture/Commit Boundary

### 7.1 Materializing History-Free, `.git`-Free Workspaces (`cartd/internal/snapshot/store.go`)

For `unisolated` nodes, `cartd` continues to use `CreateOrphanBase` + `ProvisionWorktree` (detached `git worktree` with `.git` file pointing to the private bare store).

For `isolated` nodes, `cartd` MUST NOT mount a detached worktree or expose any `.git` pointer. Add two methods to `snapshot.Store` (`cartd/internal/snapshot/store.go`):

```go
// MaterializeTree exports treeSHA from cartd's private bare store into a fresh,
// self-contained, history-free directory at targetDir with zero .git metadata,
// zero bare-store references, and zero remotes. (new)
func (s *Store) MaterializeTree(ctx context.Context, targetDir string, treeSHA string) error

// RemoveMaterializedWorkspace removes a materialized workspace directory cleanly. (new)
func (s *Store) RemoveMaterializedWorkspace(targetDir string) error
```

Exact implementation of `MaterializeTree(ctx, targetDir, treeSHA)`:

1. Create `targetDir` with `0700` permissions (ensuring it is empty / newly created inside `attemptRoot`).
2. Run `git -c core.hooksPath=/dev/null -c core.fsmonitor=false --git-dir <bareDir> archive --format=tar <treeSHA>` with stdout piped directly into Go's standard `archive/tar.NewReader` (pure Go, zero external `tar` binary dependency).
3. For each tar header:
   - Clean path with `path.Clean`; reject any absolute path, `..` traversal segment, or NUL byte.
   - Skip `pax_global_header` (`tar.TypeXGlobalHeader`) and any entry whose top-level or nested path component is `.git` (defense-in-depth).
   - Extract:
     - `tar.TypeDir`: `os.MkdirAll(dst, 0o755)`
     - `tar.TypeReg`: create parent dirs, write file contents with normalized mode (`0o755` if executable bit `0o111` set, else `0o644`)
     - `tar.TypeSymlink`: validate link target does not start with `/` or escape `targetDir` before `os.Symlink(hdr.Linkname, dst)` (matching `boundary.go` symlink rules)
     - Reject device nodes, FIFOs, and hardlinks outside `targetDir`.
4. Verify post-extraction that `filepath.Join(targetDir, ".git")` does not exist.

### 7.2 Merge Candidate Diffs & Container Path Hygiene

For `KindMerge` nodes in `isolated` mode (`cartd/internal/engine/orchestrator.go`):

- Host `cartd` calls existing `snapStore.WriteMergeCandidateDiffs(ctx, attemptRoot+"/candidates", baseTree, cands)` producing read-only `0444` `<candidate-id>.diff` files.
- `ContainerRunner` bind-mounts `attemptRoot/candidates` read-only at `/candidates` (`ReadOnly: true`).
- `buildManagedPrompt` receives `"/candidates"` (container path) rather than the host `attemptRoot/candidates` path, and `adapter.BuildExecCommand` receives `"/workspace"` as `workDir`—preventing host filesystem layout leakage into managed prompts.

### 7.3 Host-Side Capture, `.git` Tampering Immunity & Boundary Enforcement

When the Executor container exits, `cartd` performs all capture, verification, and Git commit operations strictly on the host:

1. **Blocked-marker detection:** Inspect captured container output bytes with existing `runner.DetectBlockedReason(outBytes)` (pauses `paused_blocked` without burning retries).
2. **`.git` tampering neutralization before capture:**
   - Before invoking `snapStore.CaptureFilteredWorkspace(ctx, wtDir, baseTree, hiddenPaths)`, `cartd` walks `wtDir` on the host (using `os.Lstat`, never following symlinks) and removes any `.git` file or directory planted by the untrusted Executor at the root or any nested subdirectory.
   - This prevents an Executor that runs `git init` inside `/workspace` or `sub/.git` from planting a nested Git repository (`160000` gitlink entry) or confusing `git add -A`.
   - As defense-in-depth, `VerifyBoundaries` (`cartd/internal/snapshot/boundary.go`) ALSO explicitly rejects any newly added or converted `160000` (gitlink/submodule) tree entry (`ch.NewMode == "160000" && ch.Status != "D" && ch.OldMode != "160000"`).
3. **Filtered capture & hidden-ADR protection:**
   - Existing `snapStore.CaptureFilteredWorkspace(ctx, wtDir, baseTree, hiddenPaths)` probes hidden ADR paths for collisions (`probeHiddenPathCollision`), seeds the temporary `GIT_INDEX_FILE` from `baseTree` with `hiddenPaths` removed, reads `.cartignore` strictly from the trusted `baseTree` blob (never from the untrusted container workspace), stages changes with `--git-dir <bareDir> --work-tree <wtDir> add -A -- .`, restores non-colliding hidden ADRs byte-for-byte from `baseTree`, and runs `write-tree`.
4. **Formal host-side boundary checks (before any Oracle):**
   - Existing `snapStore.VerifyBoundaries(ctx, baseTree, candTree, nodeIR.AllowWrite)` verifies `allow_write` globs and resolves all changed/chained symlinks purely against `candTree` (rejecting absolute targets, backslashes, `..` escapes, and loops > 40 hops).
   - Existing `snapStore.VerifyADRBoundaries(ctx, baseTree, candTree, rep.Changed)` enforces structural validity and immutability of `approved`/`implemented` ADRs.
5. **Accept & export on Oracle pass:**
   - Only after the containerized external Oracle passes (Section 8), host `cartd` calls existing `snapStore.RecordAcceptedStep(...)`, committing to the private bare store with exact DAG parentage and exporting `cart/<run-id>/<node-id>` into the user's repository without modifying `HEAD` or the user's working tree.
   - Failed or rejected candidates are discarded by deleting `attemptRoot` on the host.

---

## 8. Containerized External Oracles & Image-Bound Hermetic Caching

### 8.1 Fresh `--network=none` Oracle Container Execution

For every `isolated` `node` or `merge` (both automated attempts in `executeNodeCommand` and human hand-completions in `CompletePausedNodeByHand`):

1. After host-side `VerifyBoundaries` and `VerifyADRBoundaries` pass, `cartd` materializes a **fresh, separate** self-contained checkout of the **complete** `candTree` (including restored hidden ADRs) into `oracleDir := filepath.Join(cfg.StateDir, "oracle", ...)` using `snapStore.MaterializeTree(ctx, oracleDir, candTree)`.
2. `OracleExecutor` (`cartd/internal/runner/oracle.go`) executes each leaf `plan.OracleCmd` in a **fresh separate OCI container** via `ContainerRunner`:
   - **Image:** Exact same pinned immutable `ImageDigest` used for the node's Executor (resolved from `RunState.ResolvedImages`).
   - **Network:** `--network=none` by default; standard container networking ONLY when `spec.Network == true` (`cmd("...", network=True)`).
   - **Mounts:** ONLY `oracleDir -> /workspace` (`rw`, because test suites and build tools may write temporary artifacts under `/workspace`; the host discards `oracleDir` immediately after evaluation and never captures it back). **NEVER mount `<state_dir>/profiles/<harness>/`** so untrusted Executor-generated code/tests running inside the Oracle container have zero access to vendor CLI credentials or profile state.
   - **Hardening:** `--read-only`, `--cap-drop=ALL`, `--security-opt=no-new-privileges`, `--init`, non-root UID/GID mapping (Section 6.2), `--pids-limit`, `--memory`, `--cpus`, ephemeral `--tmpfs /tmp` (with `XDG_CACHE_HOME=/tmp/.cart-cache`, `GOCACHE=/tmp/go-build`, `TMPDIR=/tmp`), and an empty ephemeral `--tmpfs /home/cart:rw,nosuid,nodev,size=128m` (`SandboxSpec.EphemeralHome = true`) with `HOME=/home/cart` so tools writing to `$HOME` succeed without hitting read-only rootfs errors or accessing any host/harness profile.
   - **Command:** `[]string{"sh", "-c", spec.Command}` with working directory `/workspace` and timeout `o.timeout` (5 minutes default, configurable via `sandbox.oracle_timeout_sec`).
3. For `plan.OracleAllOf`, child Oracles evaluate sequentially in declared order with fail-fast semantics against the single clean `oracleDir` materialized for that `Evaluate` call (matching Milestone 1/2 semantics), while launching each leaf `OracleCmd` in its own fresh OCI container honoring that child's `spec.Network` setting.
4. After `OracleExecutor.Evaluate` returns, `defer snapStore.RemoveMaterializedWorkspace(oracleDir)` removes the temporary Oracle checkout unconditionally.

### 8.2 Image-Bound Hermetic Effect Cache (`cartd/internal/runner/oracle.go`)

Extend `OracleExecutor.Evaluate` with an `OracleExecContext` parameter (preserving a convenience wrapper for existing host tests):

```go
// OracleExecContext binds execution mode and resolved OCI image metadata for Oracle evaluation. (new)
type OracleExecContext struct {
	Mode        plan.ExecutionMode // ModeIsolated or ModeUnisolated
	Runner      Runner             // ContainerRunner (isolated) or LocalSubprocessRunner (unisolated)
	ImageDigest string             // Pinned immutable sha256:... digest when ModeIsolated
	Platform    string             // Container image os/arch (e.g. "linux/amd64") when ModeIsolated; runtime.GOOS/GOARCH when ModeUnisolated
	SandboxCfg  config.SandboxConfig
	RunID       string
	NodeID      string
}
```

Updated `computeEffectKey` key structure in `cartd/internal/runner/oracle.go`:

```go
type keyInput struct {
	Mode            plan.ExecutionMode `json:"mode"`
	ImageDigest     string             `json:"image_digest,omitempty"`
	Command         string             `json:"command"`
	SnapshotTreeSHA string             `json:"snapshot_tree_sha"`
	Platform        string             `json:"platform"`
	Env             map[string]string  `json:"env,omitempty"`
	Toolchain       map[string]string  `json:"toolchain,omitempty"`
}
```

Rules for `hermetic(...)` in `isolated` mode:

1. **Non-hermetic default unchanged:** Bare `cmd(...)` Oracles NEVER read from or write to `CART_EFFECT_CACHE`.
2. **Network opt-in forbidden in `hermetic(...)`:** Enforced statically in `plan.Eval` (Section 3.2) and defensively checked in `evalCmd` (`if spec.Hermetic && spec.Network { return error }`).
3. **Container-side toolchain probes:** When `execCtx.Mode == plan.ModeIsolated` and `len(spec.Toolchain) > 0`, `computeEffectKey` executes each declared toolchain probe command sequentially (sorted by probe string, 10-second timeout per probe) inside a `--network=none` container of `execCtx.ImageDigest` via `execCtx.Runner` rather than on the host OS, preserving exact per-probe error attribution (`toolchain probe %q: %w`) and hashing each probe's trimmed stdout.
4. **Declared `env_vars`:** Values for sorted `spec.EnvVars` are read from the scrubbed allowlist passed into the Oracle container (`-e KEY=VAL`) and hashed into `ki.Env`.
5. **Deterministic invalidation:** Updating the sandbox image changes `ImageDigest` (and container `Toolchain` outputs), immediately invalidating prior `CART_EFFECT_CACHE` entries without manual cache clearing. `--revalidate` continues to bypass cache lookups.

---

## 9. Interactive Container Login Plumbing & Zero Auth Ownership

### 9.1 Dedicated Per-Harness Profile Directory Layout

`cartd` maintains isolated, `cart`-owned profile directories completely separate from the developer's host `$HOME`:

```text
<state_dir>/
├── blobs/                 # (existing) content-addressed stdout/stderr blobs
├── jetstream/             # (existing) embedded NATS JetStream persistence
├── repos/                 # (existing) private bare Git stores
├── attempts/              # (existing) per-attempt workspaces (worktrees or materialized dirs)
├── oracle/                # (existing) temporary Oracle checkouts
├── interventions/         # (existing) paused-node human worktrees
└── profiles/              # (new) 0700 — isolated per-harness container $HOME roots
    ├── agy/               # (new) 0700 — mounted at /home/cart for isolated agy runs & login
    ├── claude/            # (new) 0700 — mounted at /home/cart for isolated claude runs & login
    └── <custom>/          # (new) 0700 — mounted at /home/cart for custom harnesses
```

Properties:
- Created lazily by `cartd` with `0700` permissions on the host before launching an isolated login or Executor container.
- Inside `isolated` containers, mounted read-write at `/home/cart` with:
  - `HOME=/home/cart`
  - `XDG_CONFIG_HOME=/home/cart/.config`
  - `XDG_DATA_HOME=/home/cart/.local/share`
  - `XDG_STATE_HOME=/home/cart/.local/state`
  - `XDG_CACHE_HOME=/home/cart/.cache`
- **Zero host `$HOME` mounting:** Host `~/.claude`, `~/.gemini`, `~/.config`, `~/.ssh`, `~/.gitconfig`, and `~/.netrc` are NEVER mounted or copied into `<state_dir>/profiles/<harness>/`.
- **Per-harness concurrency safety:** Existing JetStream work-queue consumers (`work.executor.<harness>` with `MaxAckPending = max_concurrency`) serialize harnesses with rotating credential stores (e.g., `agy` default `max_concurrency: 1`) across concurrent isolated containers sharing `<state_dir>/profiles/<harness>/`.
- **Milestone 4 provisioning hook:** Because `/home/cart` starts clean with zero ambient host plugins, skills, or MCP servers, Milestone 4 (`2026-12-18-skills-and-mcp-provisioning`) can deterministically mount read-only or ephemeral task-declared skills and MCP configurations into specific subpaths under `/home/cart/` per attempt without touching host agent state.

### 9.2 `cart login` Flow & Localhost Callback Port Forwarding

CLI syntax (`cartd/cmd/cart/main.go`):

```text
cart login [--isolated | --unisolated] [--image <ref>] [--port <port>...] <harness>
```

- `--isolated` (default when neither `--isolated` nor `--unisolated` is passed): runs native vendor login interactively inside the sandbox container against `<state_dir>/profiles/<harness>/`.
- `--unisolated`: runs native vendor login directly on the host via `ptymgr.Manager` (preserving Milestone 1/2 host login behavior for `analyze`, `plan`, `adr propose`, and `mode="unisolated"` steps).
- `--isolated` and `--unisolated` are mutually exclusive (exit code `2` if both set).
- `--image <ref>` and `--port <port>` are valid only in `--isolated` mode (exit code `2` if combined with `--unisolated`).
- If `--isolated` is active and the OCI runtime or image is unavailable, `StartPTY(PTY_KIND_VENDOR_LOGIN)` fails closed (`codes.FailedPrecondition`) and never downgrades to host login.

Server-side PTY container launch in `Server.StartPTY` (`cartd/internal/rpc/server.go`):

- **Fail-closed guard on non-login PTY kinds:** `PTY_KIND_ANALYSIS`, `PTY_KIND_PLANNING`, `PTY_KIND_ADR_PROPOSE`, and `PTY_KIND_PAUSED_NODE_SHELL` remain host-only (`unisolated`) in Milestone 3. If a request for any of those kinds sets `mode == EXECUTION_MODE_ISOLATED`, non-empty `image`, or non-empty `forward_ports`, `Server.StartPTY` MUST reject it immediately with `codes.InvalidArgument` (never silently ignoring an explicit isolation request).
- **Vendor login flow (`case PTY_KIND_VENDOR_LOGIN`):**

1. Inspect `req.GetMode()`:
   - `EXECUTION_MODE_UNISOLATED`: existing host `ptymgr.StartSession` path unchanged (rejects non-empty `image` or `forward_ports` with `codes.InvalidArgument`).
   - `EXECUTION_MODE_UNSPECIFIED` or `EXECUTION_MODE_ISOLATED`: resolve OCI runtime and image (`req.GetImage()` or default image; fail closed with `codes.FailedPrecondition` if unavailable), ensure `<state_dir>/profiles/<harness>/` exists (`0700`), resolve `containerBin` from `HarnessConfig.ContainerBinary` (fallback `harness`), and build login command via `adapter.LoginCommand(containerBin)`.
2. Construct the interactive container command launched under `ptymgr.Manager.StartSession`:
   - `<runtime> run --rm -it --name cart-login-<sessionShort>`
   - `--read-only --cap-drop=ALL --security-opt=no-new-privileges --init`
   - Non-root UID/GID mapping per Section 6.2
   - `--tmpfs /tmp:rw,nosuid,nodev,size=256m`
   - `--mount type=bind,src=<state_dir>/profiles/<harness>,dst=/home/cart` (ONLY the harness profile directory — NO repository `/workspace` mount and NO host `$HOME` mount)
   - `--workdir /home/cart`
   - `-e TERM=xterm-256color -e HOME=/home/cart -e XDG_CONFIG_HOME=/home/cart/.config ...`
   - **Localhost OAuth callback port handling (login containers ONLY, never Executor or Oracle containers):**
     - **If `--port <p>` (`req.ForwardPorts`) is explicitly provided:** Use standard bridged networking with `-p 127.0.0.1:<p>:<p>` for each validated port (`1024 <= p <= 65535`).
     - **If `req.ForwardPorts` is empty on native Linux:** Pass `--network=host` on the login container so vendor CLIs that bind a random ephemeral callback port on `127.0.0.1:0` (such as `claude auth login` or `agy`) are directly reachable by the user's host desktop browser while retaining full filesystem, rootfs, capability, and `$HOME` isolation.
     - **If `req.ForwardPorts` is empty on macOS / Windows (VM-backed runtimes):** Publish any fixed callback ports declared by `adapter.DefaultLoginPorts()` (new optional metadata on `HarnessAdapter`, empty by default) on `127.0.0.1:<p>:<p>`, and print a concise pre-attach note in the CLI explaining that if the vendor CLI uses a random localhost callback port inside a macOS/Windows VM, the user should select the CLI's device-code / copy-paste auth flow or pass `--port <p>`.
   - `--entrypoint="" <pinnedDigest> <loginCmd...>`
3. **PTY lifecycle & container cleanup (`cartd/internal/ptymgr/manager.go`):**
   - Extend `ptymgr.StartPTYRequest` with an optional `OnExit func()` cleanup hook stored on `session` and wrapped in `sync.Once` so it executes exactly once when either `session.pump()` observes process exit or `ptymgr.Manager.CloseAll()` runs on daemon shutdown.
   - `Server.StartPTY` registers `OnExit` to invoke `ociClient.ForceRemove(bgCtx, rt, containerName)` with a 5-second timeout, guaranteeing login containers never linger.
4. **Zero Auth Ownership invariant:**
   - `cartd` never reads, parses, copies, caches, refreshes, or proxies any file written by the vendor CLI inside `<state_dir>/profiles/<harness>/`, and never intercepts HTTP traffic on forwarded callback ports.

### 9.3 Harness Adapter Container Considerations (`cartd/internal/runner/harness.go`)

Extend `HarnessAdapter` (or add a clean companion method with backwards-compatible wrappers) to handle container-mode specifics cleanly:

- **`HarnessConfig.ContainerBinary` (`cartd/internal/config/config.go`):** Optional binary name/path inside the container image (defaults to `Name`, e.g., `"agy"`, `"claude"`, `"mock"`). Never falls back to a host absolute path like `/Users/alice/.local/bin/claude`.
- **`BuildExecCommandForMode(bin string, prompt string, workDir string, mode plan.ExecutionMode) []string` (new method or mode-aware `BuildExecCommand`):**
  - `agyAdapter`:
    - `unisolated`: `[bin, "-p", prompt, "--sandbox", "--dangerously-skip-permissions"]` (unchanged).
    - `isolated`: `[bin, "-p", prompt, "--dangerously-skip-permissions"]` (omits nested `--sandbox` because `cart`'s OCI container with `--cap-drop=ALL` and `--security-opt=no-new-privileges` already provides kernel confinement and blocks nested user-namespace creation).
  - `claudeAdapter`:
    - `unisolated` and `isolated`: `[bin, "-p", prompt, "--permission-mode", "acceptEdits", "--output-format", "stream-json"]` (unchanged; runs against isolated `/workspace` and `/home/cart`).
  - `MockAdapter`:
    - `isolated`: if `bin != "" && bin != "mock"`, invokes `[bin, prompt, "/workspace"]` inside the container; otherwise, when `CART_MOCK_CMD` is set in the daemon env (for automated e2e tests), passes `CART_MOCK_CMD` into the container and runs `["sh", "-c", script, "cart-mock", prompt, "/workspace"]` (or `["sh", "-c", "true"]` when unset), enabling full containerized e2e tests with zero external LLM credentials.

---

## 10. Configuration, CLI & TUI Changes

### 10.1 Persistent Configuration (`cartd/internal/config/config.go`)

Add `SandboxConfig` to `Config` (`~/.config/cart/config.json`) and `ContainerBinary` to `HarnessConfig`:

```go
// SandboxConfig configures OCI container isolation for isolated execution mode. (new)
type SandboxConfig struct {
	Runtime        string            `json:"runtime,omitempty"`         // "auto" (default), "podman", or "docker"
	DefaultImage   string            `json:"default_image,omitempty"`   // Default: "cart-sandbox:local"
	RepoImages     map[string]string `json:"repo_images,omitempty"`     // Optional abs_repo_dir -> image ref
	PullPolicy     string            `json:"pull_policy,omitempty"`     // "never" (default) or "missing"
	MemoryLimit    string            `json:"memory_limit,omitempty"`    // Default: "4g"
	CPULimit       string            `json:"cpu_limit,omitempty"`       // Default: "2"
	PIDsLimit      int               `json:"pids_limit,omitempty"`      // Default: 512
	TmpfsSize      string            `json:"tmpfs_size,omitempty"`      // Default: "512m"
	SELinuxRelabel string            `json:"selinux_relabel,omitempty"` // "auto" (default), "none", "shared", "private"
	ExecTimeoutSec int               `json:"exec_timeout_sec,omitempty"`   // Default: 900 (15m)
	OracleTimeoutSec int             `json:"oracle_timeout_sec,omitempty"` // Default: 300 (5m)
}
```

Example `config.json`:

```json
{
  "socket_path": "/run/user/1000/cart/cartd.sock",
  "state_dir": "/home/alice/.local/state/cart",
  "sandbox": {
    "runtime": "auto",
    "default_image": "cart-sandbox:local",
    "pull_policy": "never",
    "memory_limit": "4g",
    "cpu_limit": "2",
    "pids_limit": 512,
    "tmpfs_size": "512m",
    "selinux_relabel": "auto",
    "exec_timeout_sec": 900,
    "oracle_timeout_sec": 300
  },
  "harnesses": {
    "agy": {
      "name": "agy",
      "binary": "agy",
      "container_binary": "agy",
      "max_concurrency": 1,
      "risk_acked": false
    },
    "claude": {
      "name": "claude",
      "binary": "claude",
      "container_binary": "claude",
      "max_concurrency": 2,
      "risk_acked": false
    },
    "mock": {
      "name": "mock",
      "binary": "mock",
      "container_binary": "mock",
      "max_concurrency": 4,
      "risk_acked": true,
      "risk_acked_at": "builtin-test-harness"
    }
  }
}
```

`config.Load` populates missing `Sandbox` fields from `DefaultSandboxConfig()` (new) and fills empty `HarnessConfig.ContainerBinary` values with `h.Name` (because unmarshaling an existing Milestone 1/2 `config.json` map entry overwrites the default `HarnessConfig` entry), so existing `config.json` files upgrade seamlessly without manual edits. Add thread-safe `Config.SandboxSnapshot() SandboxConfig` (new) alongside `HarnessSnapshot`.

### 10.2 CLI Changes (`cartd/cmd/cart/main.go`)

| Subcommand | Change Summary |
| --- | --- |
| `cart run` | Unified `<plan.star>` OR single-task flags (`--goal`, `--input`, `--allow-write`, `--executor`, `--oracle`, `--oracle-network`, `--adr`, `--retries`, `--mode`, `--image`), mutually exclusive; prints `sandbox_warnings` and fails non-zero on `sandbox_errors` from `PreflightPlan`; uses an extended RPC timeout when `pull_policy="missing"` may pull images. |
| `cart doctor` | Prints a `Sandbox:` header block (runtime, binary, version, rootless, default image, ready status, short digest, platform, detail) followed by a table showing both `HOST` and `ISOLATED` readiness, `PROFILE` (`initialized`/`empty`), `RISK_ACKED`, `MAX_CONC`, and details. |
| `cart login` | Adds `[--isolated\|--unisolated]` (default `--isolated`), `[--image <ref>]`, and repeatable `[--port <port>]` passed in `StartPTYRequest`. |
| `cart status <run-id>` | Displays each node's execution mode (`isolated` or `unisolated[HOST]`) alongside status, attempt, retries, and exported branch. |
| `cart eval <plan.star>` | Unchanged CLI flags; automatically renders `mode=` and `image=` in `GraphIR.Preview()`. |
| `cart analyze`, `cart plan`, `cart adr`, `cart approve`, `cart retry`, `cart intervene`, `cart complete`, `cart reject`, `cart attach`, `cart apply`, `cart clean`, `cart logs`, `cart blob`, `cart ack` | Unchanged CLI flags; `cart complete` transparently runs the containerized Oracle when completing a paused `isolated` node. |

### 10.3 TUI Changes (`cartd/internal/tui/types.go`, `commands.go`, `model.go`, `view.go`)

1. **Header bar (`renderHeader` in `view.go`):**
   - Prepend a compact plain-text sandbox badge to the `badges` slice alongside existing harness badges (e.g., `oci:podman(rootless)`, `oci:docker`, or `oci:off`), rendered uniformly inside `styleHeader` without breaking the header background fill.
2. **Nodes pane (`renderNodesPane` in `view.go`):**
   - Display mode badge per `node`/`merge` row: `[ISO]` (normal) or `[HOST]` (`styleStatusWarn`) so unisolated host nodes stand out immediately.
   - In the selected node's inline detail line, show resolved image digest when available and no error/gate prompt takes precedence.
3. **Plan Review modal (`ModalPlanReview` in `view.go` & `model.go`):**
   - `renderPlanPreflightBlock` renders blocking `sandbox_errors` (using `styleStatusErr`, disabling `Enter: Approve & Run` identically to `missing_inputs`) and non-blocking `sandbox_warnings` (using `styleStatusWarn`).
   - `GraphIR.Preview()` automatically displays `mode=` and `image=` per node.
4. **Doctor modal (`ModalDoctor` in `view.go`, `types.go`, `commands.go`, `model.go`):**
   - Extend `doctorLoadedMsg` (`types.go`) with `sandbox *cartv1.SandboxStatus`, and raise `doctorCmd`'s RPC timeout (`commands.go`) to `30s` so runtime + batched container probes never time out prematurely under the 15-second default `rpcTimeout`.
   - Render a compact **Sandbox** section at the top of `ModalDoctor` showing runtime, rootless status, default image, readiness, and short digest (using `styleStatusOK` / `styleStatusWarn` / `styleStatusErr`).
   - Render each harness row with both host (`host=ok/off`) and isolated (`iso=ok/off`, `prof=yes/no`) indicators.
   - Keybindings in `ModalDoctor`:
     - `l`: Login PTY (isolated container — default)
     - `L`: Login PTY (host / unisolated)
     - `k`: Ack legal risk (unchanged)
     - `r`: Refresh (unchanged)
5. **Single-Task Quick Run modal (`ModalQuickRun` (new) in `types.go`, `model.go`, `view.go`):**
   - Accessible via `n` (`ModalRunPlan`) toggling between *"Run `plan.star`"* and *"Single-Task Run"* (avoiding crowding the 14-item main screen footer in `renderFooter`).
   - Collects `goal`, `inputs` (comma-separated), `allow_write` (comma-separated), `executor` (`←/→`), `oracle`, `oracle_network` toggle (disabled when `mode == unisolated`), `mode` (`< isolated | unisolated >`), optional `image`, and optional `approved` ADRs via existing `renderADRPickerField`.
   - Submitting calls `SynthesizePlan` -> opens the existing `ModalPlanReview` with the synthesized `source`, `GraphIR` preview, and `PreflightPlan` checks before human `Enter: Approve & Run`.

---

## 11. Security, Failure Modes & Edge Cases

### 11.1 Security Boundaries & Threat Mitigations

| Threat Vector | Mitigation in Milestone 3 |
| --- | --- |
| **Silent downgrade from `isolated` to `unisolated`** | Blocked at three layers: (1) CLI forbids `--mode` when `<plan.star>` is supplied; (2) `PreflightPlan` + `StartRun` fail closed before `CaptureRoot`/`EventPlanFrozen`; (3) `LocalSubprocessRunner.Run` errors immediately if `req.Sandbox != nil`. |
| **Ambient host-agent / dotfile / credential leakage** | Container never mounts host `$HOME`, `/usr/bin`, `~/.ssh`, `~/.gitconfig`, `~/.claude`, `~/.gemini`, or `CART_SOCKET`. Only `/workspace`, optional read-only `/candidates`, and (for Executors only) `<state_dir>/profiles/<harness>` are mounted. |
| **Container privilege escalation or root-owned host artifacts** | `--cap-drop=ALL`, `--security-opt=no-new-privileges`, `--read-only`, non-root user enforced (image UID 0 rejected at inspect time), `--pids-limit`, `--memory`, `--cpus`. |
| **Executor-generated code stealing vendor credentials during Oracle verification** | Oracle containers NEVER mount `<state_dir>/profiles/<harness>/` and execute with `--network=none` by default in a fresh container against a freshly materialized candidate checkout. |
| **Bare-store exposure or `.git` tampering inside container** | `MaterializeTree` uses `git archive` + pure-Go tar extraction (zero `.git` file/dir, zero bare-store pointer, zero remotes). On exit, `cartd` strips any `.git` files/directories created inside `/workspace` before `CaptureFilteredWorkspace` and rejects unexpected `160000` gitlinks in `VerifyBoundaries`. |
| **Symlink escape or hidden-ADR write inside container** | Container sees only filtered tree (hidden ADRs stripped). Host-side `CaptureFilteredWorkspace` probes hidden-ADR collisions with `os.Lstat`, and `VerifyBoundaries` + `VerifyADRBoundaries` run purely on bare-store Git trees before any Oracle runs. |
| **CLI argument / flag injection via `image="..."`** | `validateImageRef` rejects whitespace, control characters, shell metacharacters, and leading `-`; `ContainerRunner` passes args via `exec.Command` argv slice (never `sh -c`) and passes `--entrypoint=""`. |
| **Mutable tag drift mid-run or across crash recovery** | `StartRun` resolves every image reference to an immutable `sha256:...` digest and persists `ResolvedImages` in `EventPlanFrozen`. Retries, Oracles, and `RecoverRuns` always execute the exact pinned digest. |
| **Poisoning `CART_EFFECT_CACHE` via network Oracles or image updates** | `hermetic(...)` statically rejects `cmd(..., network=True)`. Cache key includes `mode`, container `platform`, pinned `image_digest`, and container-executed `toolchain` probe outputs. |
| **Executor outbound network egress (scope boundary)** | Executor containers retain standard outbound egress in Milestone 3 so unmodified vendor CLIs can reach provider APIs while filesystem, host `$HOME`, capabilities, and rootfs remain locked down; optional egress allowlisting or HTTP/CONNECT proxy filtering is explicitly deferred post-Milestone 3. |

### 11.2 Failure Modes & Operational Edge Cases

1. **OCI runtime missing or daemon stopped:**
   - `isolated` plans fail fast in `PreflightPlan` / `StartRun` with actionable error naming the detected/configured runtime and remediation steps.
   - `unisolated` plans, `cart eval`, `cart adr`, `cart analyze`, `cart plan`, `cart status`, `cart logs`, `cart apply`, and `cart tui` startup continue working with zero errors.
2. **Image missing locally (`pull_policy="never"`):**
   - Fails fast in `PreflightPlan` / `StartRun` with exact build command (`podman build -t cart-sandbox:local -f sandbox/Containerfile sandbox/` or `docker build ...`) or pull hint.
3. **Executor or Oracle timeout / client disconnect / `cartd` shutdown:**
   - `ContainerRunner` kills the local CLI process group AND runs `ForceRemove` (`<runtime> rm -f <containerName>`) with a detached 5-second context so no orphaned container survives.
   - For Executor timeout, the attempt fails cleanly and follows the bounded `retries` budget (`EventBoundaryChecked{Passed: false}` -> retry or `paused_failed`).
4. **OOM kill inside container (exit code `137`):**
   - Detected via exit code `137` (or container inspect `OOMKilled`), surfaced clearly in the compressed failure summary (`"container terminated (exit 137; possible OOM — increase sandbox.memory_limit)"`) so retries or humans see the exact cause.
5. **Daemon crash mid-isolated-attempt (`RecoverRuns`):**
   - `RecoverRuns` replays `CART_EVENTS`, restores `RunState.ResolvedImages`, cleans up any stale `cart.managed=true` container matching the interrupted `(run_id, node_id, attempt)` label, and re-enqueues the attempt onto `CART_WORK` using the pinned image digest.
6. **Remote daemon mode (`CART_REMOTE`):**
   - `Doctor`, `PreflightPlan`, `SynthesizePlan`, `ApproveAndStartRun`, and `cart login` all run on the `cartd` host over gRPC.
   - Remote isolated `cart login`: localhost callback forwarding binds on the daemon host's loopback, so remote users should use the vendor CLI's device-code / copy-paste auth flow (or SSH port forwarding to the daemon host).
7. **Empty or read-only `--allow-write` in single-task `cart run`:**
   - Omitting `--allow-write` synthesizes `allow_write = []`, allowing read-only analysis/check runs while guaranteeing host-side `VerifyBoundaries` rejects any accidental file modification.
8. **Paused `isolated` node manual intervention (`cart intervene` -> `cart complete`):**
   - `cart intervene` opens a host PTY shell inside the preserved worktree (`PreparePausedNodeWorktree`) so the human can edit with their preferred host editor/tools.
   - `cart complete` captures the edits, runs host-side `VerifyBoundaries` + `VerifyADRBoundaries`, and executes the node's Oracle in a fresh `--network=none` container using `RunState.ResolvedImages` so manual repairs meet the exact same containerized verification bar as automated attempts.

---

## 12. Milestone 3 Implementation Phasing (Vertical Slices)

Each phase is a self-contained, testable vertical slice that preserves `CGO_ENABLED=0` static compilation and keeps all existing Milestone 1/2 tests green. Because omitting `mode` in `plan.star` defaults to `mode="isolated"` once Phase 1/4 lands, existing Milestone 1/2 host-only test plans in `cartd/internal/engine/orchestrator_test.go`, `cartd/internal/rpc/rpc_test.go`, and `cartd/e2e_test.go` either opt into `mode="unisolated"` explicitly or wire a fake `OCIClient`/`ContainerRunner` test double so the default `go test ./...` suite remains 100% containerless.

| Phase | Scope & Concrete Deliverables | Primary Files (Existing vs. New) |
| --- | --- | --- |
| **Phase 1: DSL, `GraphIR`, Protobuf & Config Foundations** | Add `ExecutionMode`, `NodeIR.Mode`, `NodeIR.Image`, `OracleSpec.Network`; Starlark validation (`mode`, `image`, `cmd(..., network=True)`, rejecting `hermetic` + `network=True`); `GraphIR.Preview()` `[HOST]` tags; `config.SandboxConfig` & `HarnessConfig.ContainerBinary`; update `proto/cart/v1/cart.proto` and regenerate `cartd/gen/proto/go/`; update `BuildPlannerPromptWithSpecAndADRs`. | `proto/cart/v1/cart.proto`, `cartd/gen/proto/go/cart/v1/*.pb.go`, `cartd/internal/config/config.go`, `cartd/internal/plan/ir.go`, `cartd/internal/plan/eval.go`, `cartd/internal/plan/planner_prompt.go`, `cartd/internal/engine/types.go`, `cartd/internal/engine/reducer.go`, `cartd/internal/rpc/server.go` |
| **Phase 2: Unified `cart run` & Single-Task Synthesis** | Implement pure deterministic `SynthesizeSingleTask` and `SynthesizePlan` RPC; extend `cart run` with single-task flags (including `--oracle-network`) and strict mutual exclusivity with `<plan.star>`. | `cartd/internal/plan/synthesize.go` (new), `cartd/internal/plan/synthesize_test.go` (new), `cartd/internal/rpc/server.go`, `cartd/cmd/cart/main.go`, `cartd/cmd/cart/main_test.go` |
| **Phase 3: OCI Discovery, `ContainerRunner`, Default `Containerfile` & `Doctor`** | Ship `sandbox/Containerfile` (new) and `sandbox/README.md` (new); implement `OCIClient` (`podman` -> `docker`, rootless probe, image inspect + non-root check, batched harness probe, UID/GID + SELinux arg builder) and `ContainerRunner` behind `Runner`; add fail-closed guard on `LocalSubprocessRunner`; extend `Server.Doctor`, `cart doctor`, and `PreflightPlan` sandbox checks. | `sandbox/Containerfile` (new), `sandbox/README.md` (new), `cartd/internal/runner/oci.go` (new), `cartd/internal/runner/container.go` (new), `cartd/internal/runner/oci_test.go` (new), `cartd/internal/runner/container_test.go` (new), `cartd/internal/runner/runner.go`, `cartd/internal/runner/harness.go`, `cartd/internal/engine/preflight.go`, `cartd/internal/engine/orchestrator_test.go`, `cartd/internal/rpc/server.go`, `cartd/internal/rpc/rpc_test.go`, `cartd/cmd/cart/main.go` |
| **Phase 4: Self-Contained Workspace Materialization, Capture & Containerized Oracles** | Implement `Store.MaterializeTree` (pure-Go `git archive` tar extraction) and `.git` tampering neutralization + `160000` gitlink check in `VerifyBoundaries`; wire `Orchestrator` two-mode dispatch, `StartRun` fail-closed digest pinning, `replayKey` image-digest binding, containerized `--network=none` Oracles, and image-bound `OracleExecutor` hermetic caching + container toolchain probes. | `cartd/internal/snapshot/store.go`, `cartd/internal/snapshot/boundary.go`, `cartd/internal/snapshot/store_test.go`, `cartd/internal/runner/oracle.go`, `cartd/internal/runner/runner_test.go`, `cartd/internal/engine/orchestrator.go`, `cartd/internal/engine/orchestrator_test.go`, `cartd/cmd/cartd/main.go`, `cartd/e2e_test.go` |
| **Phase 5: Interactive Container Login (`cart login`) & TUI Mode Integration** | Implement `<state_dir>/profiles/<harness>/` provisioning, `StartPTY(PTY_KIND_VENDOR_LOGIN)` container mode with localhost callback port handling and `ptymgr` `OnExit` container cleanup (plus fail-closed rejection of `ISOLATED` on non-login PTY kinds), `cart login [--isolated\|--unisolated]` CLI flags, TUI header/nodes badges, `ModalDoctor` sandbox & dual-mode login, `ModalPlanReview` sandbox preflight errors, and `ModalQuickRun` (new) inside `cart tui`. | `cartd/internal/ptymgr/manager.go`, `cartd/internal/rpc/server.go`, `cartd/internal/rpc/rpc_test.go`, `cartd/cmd/cart/main.go`, `cartd/internal/tui/types.go`, `cartd/internal/tui/commands.go`, `cartd/internal/tui/model.go`, `cartd/internal/tui/view.go`, `cartd/internal/tui/model_test.go`, `README.md` |

---

## 13. Objective Verification & Oracle Criteria

Every Milestone 3 implementation phase MUST satisfy these objective, automated verification criteria before acceptance (and before transitioning ADR `2026-12-19-agent-isolated-run` to `implemented`):

### 13.1 Build & Schema Integrity

1. **Static pure-Go compilation (zero `cgo`):**
   - `cd cartd && CGO_ENABLED=0 go build ./cmd/cartd && CGO_ENABLED=0 go build ./cmd/cart` exits `0`.
2. **Protobuf consistency:**
   - `cd proto && buf lint` (when `buf` is installed) and generated Go stubs under `cartd/gen/proto/go/cart/v1/` compile cleanly with `go vet ./...`.
3. **Full pure-Go test suite (no container daemon required):**
   - `cd cartd && CGO_ENABLED=0 go test -race ./...` exits `0` using deterministic fake `OCIClient` / `Runner` test doubles so CI and containerless hosts run 100% of unit and orchestration tests reliably.

### 13.2 Mandatory Unit & Fake-OCI Orchestration Test Matrix

1. **Starlark DSL & `GraphIR` tests (`cartd/internal/plan/eval_test.go`):**
   - `node(...)` and `merge(...)` default to `mode="isolated"` when omitted; explicit `mode="unisolated"` sets `ModeUnisolated`.
   - Invalid `mode` values fail `plan.Eval`.
   - `image="..."` with `mode="unisolated"` fails `plan.Eval`; invalid image refs (leading `-`, spaces, shell chars) fail `plan.Eval`.
   - `join(...)` and `gate(...)` reject `mode` and `image`.
   - `cmd("...", network=True)` parses cleanly; `hermetic(cmd("...", network=True))` and `hermetic(all_of(cmd("a"), cmd("b", network=True)))` fail `plan.Eval`.
   - Changing `mode`, `image`, or `network` changes `GraphIR.Digest`.
2. **Single-task synthesis & unified `cart run` tests (`cartd/internal/plan/synthesize_test.go` (new), `cartd/cmd/cart/main_test.go`):**
   - `SynthesizeSingleTask` produces byte-identical Starlark source across repeated calls and permutation of `--input`/`--allow-write`/`--adr`, emits `cmd(...)` for 1 oracle and `all_of(...)` for multiple oracles, sets `network = True` when `--oracle-network` is enabled (and rejects `--oracle-network` / `--image` with `--mode unisolated`), and round-trips cleanly through `plan.Eval`.
   - `cart run` rejects mixing `<plan.star>` with any single-task flag (exit code `2`) and rejects missing required single-task flags.
   - Single-task `cart run --approve` executes end-to-end through `SynthesizePlan` -> `PreflightPlan` -> `ApproveAndStartRun` -> exported `cart/<run-id>/task` branch.
3. **Fail-closed & runtime discovery tests (`cartd/internal/runner/oci_test.go` (new), `cartd/internal/runner/container_test.go` (new), `cartd/internal/engine/orchestrator_test.go`, `cartd/e2e_test.go`):**
   - `DetectRuntime` prefers `podman` over `docker` under `"auto"`, honors explicit `sandbox.runtime`, and fails closed when unavailable.
   - Graph with any `isolated` node fails fast in `PreflightPlan` (`sandbox_errors`) and `StartRun` (`codes.FailedPrecondition`) when runtime or image is missing or image user is root, writing zero `CART_EVENTS` and capturing zero snapshots.
   - Graph with only `unisolated` nodes succeeds even when `OCIClient` reports no runtime available.
   - `LocalSubprocessRunner.Run` returns an error when passed non-nil `ProcessRequest.Sandbox`.
   - `ContainerRunner` verifies all required hardening flags (`--rm`, `--read-only`, `--cap-drop=ALL`, `--security-opt=no-new-privileges`, `--pids-limit`, `--memory`, `--cpus`, `--init`, non-root `--user`, `--entrypoint=""`), verifies Oracle containers pass `--network=none`, mount ephemeral `--tmpfs /home/cart`, and omit the harness profile mount, and invokes `ForceRemove` on context cancellation/timeout.
4. **Workspace materialization & `.git` tampering tests (`cartd/internal/snapshot/store_test.go`):**
   - `MaterializeTree` exports exact files, permissions, and safe relative symlinks with zero `.git` file/directory and zero hidden ADR files.
   - Planting `.git` or `sub/.git` inside `/workspace` during an attempt is neutralized prior to capture and never corrupts the bare store or sneaks `160000` gitlinks past `VerifyBoundaries`.
   - Hidden-ADR collision, `allow_write` violation, symlink escape, and ADR immutability checks all reject violating isolated attempts before any Oracle runs.
5. **Image-bound hermetic cache & prefix replay tests (`cartd/internal/runner/runner_test.go`, `cartd/e2e_test.go`):**
   - Changing `ImageDigest` invalidates both `CART_EFFECT_CACHE` (hermetic Oracles) and `CART_REPLAY_INDEX` (prefix replay).
   - `toolchain` probes for `isolated` hermetic Oracles execute via the Oracle `ContainerRunner` with `--network=none`, never on the host.
6. **Container login & TUI tests (`cartd/internal/rpc/rpc_test.go`, `cartd/internal/tui/model_test.go`):**
   - `StartPTY(PTY_KIND_VENDOR_LOGIN)` defaults to `isolated`, mounts only `<state_dir>/profiles/<harness>` at `/home/cart`, fails closed if runtime/image is missing, cleans up container on exit, and honors explicit `--unisolated`; non-login PTY kinds reject `EXECUTION_MODE_ISOLATED`, `image`, and `forward_ports` with `codes.InvalidArgument`.
   - TUI renders `oci:` header badge, `[ISO]`/`[HOST]` node badges, `ModalDoctor` sandbox status + `l`/`L` login keys, `ModalPlanReview` blocking `sandbox_errors`, and `ModalQuickRun` synthesis flow cleanly across narrow (`80x24`) and wide (`140x40`) viewports.

### 13.3 Live OCI Integration Smoke Test (Opt-In Build Tag `//go:build oci_integration`)

When a live `podman` or `docker` runtime is available locally (executed via `cd cartd && CGO_ENABLED=0 go test -tags=oci_integration -v ./...`):

1. Builds `sandbox/Containerfile` as `cart-sandbox:local`.
2. Runs `cart doctor` and asserts `sandbox.available == true`, `sandbox.default_image_ready == true`, and valid `sha256:` digest.
3. Runs a single-task isolated `mock` run (`cart run --goal ... --executor mock --oracle "test -f out.txt" --allow-write out.txt --approve`) verifying:
   - Inside the container, `id -u` is non-root, `ls -la /workspace/.git` does not exist, host `$HOME` is absent, and `touch /etc/evil` fails (`EROFS` read-only rootfs).
   - Inside the Oracle container, `test ! -d /home/cart/.config` (no host/harness profile mounted) and outbound network connection fails under `--network=none`.
   - Host `cartd` captures `out.txt`, passes boundary checks and containerized Oracle, exports `cart/<run-id>/task`, and `cart apply` creates the target local branch cleanly.
4. Runs a failing isolated attempt attempting to write outside `allow_write` and confirms host-side rejection without running the Oracle and without exporting a branch.
