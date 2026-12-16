# Cart Prototype Milestone 1 (`cartd` + Headless CLI) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build the end-to-end Go prototype of `cartd` and the headless `cart` CLI—capable of evaluating a Starlark Plan, executing parallel & merged Nodes via local isolated `git worktree` subprocesses (`mock`, `agy`, `claude`), enforcing formal `allow_write` boundaries and external Oracles, persisting Event-Sourced runs and caches in Embedded NATS JetStream, exporting per-step Git branches, supporting human `gate`/pause PTY workflows, and serving a transport-agnostic gRPC control plane ready for Milestone 2's Rust `cart-gui`.

**Architecture:** System-wide Protobuf/gRPC contracts live at the repository root in `proto/` (owned by neither app). The Go module in `cartd/` follows idiomatic Go structure (`cmd/cartd`, `cmd/cart`, `internal/...`, `gen/...`) with a strict functional boundary: a pure `engine.Reduce` state machine consumes events from Embedded NATS JetStream (`InProcessServer`) and emits commands executed by the Git Snapshot store, pluggable local subprocess `Runner`, and workflow-scoped PTY manager. Milestone 2 (`cart-gui/` in Rust GPUI + `libghostty-vt`) will be planned separately against the exact `proto/` contract built here.

**Tech Stack:** Go (`CGO_ENABLED=0`, Go 1.23+), `go.starlark.net`, `github.com/nats-io/nats-server/v2/server` + `nats.go`, `google.golang.org/grpc` + Protobuf (`buf`), `github.com/creack/pty`, standard `git` CLI plumbing.

**Spec:**
- [AGENTS.md](../../../AGENTS.md)
- [Executor Harnesses & EULA](../specs/2026-12-14-executor-harnesses-design.md)
- [Plan DSL](../specs/2026-12-15-plan-dsl-design.md)
- [Daemon & Client Architecture](../specs/2026-12-15-daemon-client-architecture-design.md)
- [Tech Stack](../specs/2026-12-15-tech-stack-design.md)
- [Snapshot Backend](../specs/2026-12-15-snapshot-backend-design.md)
- [Human Intervention & Gates](../specs/2026-12-15-human-intervention-and-gates-design.md)
- [Run Log, Effect Cache & Queue](../specs/2026-12-15-runlog-cache-queue-design.md)
- [Oracle Hermeticity & Prototype Scope](../specs/2026-12-16-oracle-hermeticity-and-prototype-scope-design.md)

## Global Constraints

- **English-only repository:** All code, comments, specs, tests, and commit messages MUST be in English.
- **Pure Go static binary:** `cartd` and `cart` MUST compile and pass tests with `CGO_ENABLED=0`.
- **Self-contained binaries:** Zero external daemons, brokers, databases, or containers required; only host `git` and unmodified user-installed vendor CLIs (`agy`, `claude`).
- **Linux-first prototype:** Targets Linux (`0600` Unix domain socket default + opt-in TCP with TLS and static bearer token).
- **Zero OAuth ownership:** `cart` NEVER implements OAuth, parses, or refreshes vendor tokens; only checks readiness (`doctor`) and hands off native interactive login via PTY.
- **Starlark safety:** `while` and recursion disabled (`AllowWhile: false`, `AllowRecursion: false`), deterministic step cap (`SetMaxExecutionSteps`), and max expanded node count enforced.
- **Git safety:** All internal `git` invocations pass `-c core.hooksPath=/dev/null -c core.fsmonitor=false`; `cartd`'s private bare store has zero remotes; user's active branch and working tree are NEVER mutated.
- **Safe-by-default Oracles:** Bare `cmd(...)` is non-hermetic (never cached in `CART_EFFECT_CACHE`); caching is strictly opt-in via `hermetic(cmd(...), env_vars=[...], toolchain=[...])`.
- **Repository layout:** `proto/` at repository root; Go application in `cartd/`; Rust GUI application reserved for `cart-gui/` (Milestone 2).

## Review Focus

1. **Symlink escape & `.git` tampering by an untrusted Executor:** An Executor creates a symlink pointing outside the worktree (e.g., `/etc/passwd` or `../../secret`), plants `.git/hooks/pre-commit`, or deletes `.git` inside its attempt worktree — capture MUST ignore `.git`, never execute hooks, and reject escaping symlinks as boundary violations before Oracle runs. *(Pinned in Task 3.)*
2. **Conservative glob overlap & path traversal in `join(...)`:** Overlapping wildcards (`pkg/**/*.go` vs `pkg/auth/**`) or unnormalized paths (`../outside`, `/abs/path`) in `allow_write` MUST fail statically at Starlark `eval` time rather than causing runtime join conflicts. *(Pinned in Task 2.)*
3. **Non-hermetic Oracle cache poisoning & prefix-replay revalidation:** Bare `cmd(...)` MUST NEVER hit or populate `CART_EFFECT_CACHE`; `hermetic(...)` MUST miss cache when `snapshot_tree_sha` or declared `env_vars` change; `--revalidate` MUST re-run non-hermetic checks instead of replaying cached acceptance. *(Pinned in Tasks 5 & 6.)*
4. **Crash recovery & non-repeatable action deduplication:** Restarting `cartd` with an incomplete `AttemptStarted` in `CART_EVENTS` MUST reconcile cleanly without duplicating `(run_id, node_id, attempt_id)` dispatches or double-accepting completed Nodes. *(Pinned in Tasks 4 & 6.)*
5. **Unacknowledged harness blocking & per-harness concurrency cap:** Starting a Run that references an unacknowledged harness (`agy`/`claude`) MUST fail fast before spawning any process; a harness with `max_concurrency = 1` MUST serialize two ready parallel Nodes assigned to it while a second harness runs concurrently. *(Pinned in Tasks 1 & 6.)*

---

## Repository File Map (Milestone 1)

```text
proto/
├── buf.yaml
├── buf.gen.yaml
└── cart/v1/cart.proto
cartd/
├── go.mod
├── gen/proto/go/cart/v1/          # generated from root proto/
├── cmd/
│   ├── cartd/main.go
│   └── cart/main.go
└── internal/
    ├── config/config.go           # config load/save, harness registry, legal-risk acks
    ├── plan/
    │   ├── ir.go                  # canonical GraphIR, Node/Join/Merge/Gate/Oracle types, digest
    │   ├── glob.go                # path normalization + conservative glob disjointness
    │   └── eval.go                # go.starlark.net evaluator + static validator
    ├── snapshot/
    │   ├── store.go               # private bare Git store, root capture, worktrees, capture, export, clean
    │   ├── boundary.go            # git diff-tree allow_write + symlink escape verification
    │   └── join.go                # deterministic host-side Git tree join + merge diff preparation
    ├── store/
    │   ├── nats.go                # embedded NATS JetStream (DontListen/InProcessServer), streams, KV
    │   └── blobs.go               # atomic content-addressed blobs/<sha256>
    ├── runner/
    │   ├── runner.go              # pluggable Runner interface + LocalSubprocessRunner
    │   ├── harness.go             # HarnessAdapter interface + mock, agy, claude adapters
    │   ├── oracle.go              # Oracle execution, hermetic env_fingerprint, bounded failure summary
    │   └── summary.go             # deterministic fixed-budget failure summary formatter
    ├── engine/
    │   ├── types.go               # RunState, Event, Command types
    │   ├── reducer.go             # 100% pure Reduce(RunState, Event) -> (RunState, []Command)
    │   └── orchestrator.go        # JetStream workers, concurrency control, retries, gates, replay, recovery
    ├── ptymgr/
    │   └── manager.go             # workflow-scoped PTY manager + raw replay ring-buffer
    └── rpc/
        ├── auth.go                # TLS + static bearer token interceptor
        ├── server.go              # transport-agnostic gRPC server (Unix 0600 + opt-in TLS/TCP)
        └── client.go              # Go gRPC client + local daemon auto-start helper
```

---

### Task 1: Root `proto/` Contract, Go Module Scaffold & Config (`internal/config`)

**Files:**
- Create: `proto/buf.yaml`
- Create: `proto/buf.gen.yaml`
- Create: `proto/cart/v1/cart.proto`
- Create: `cartd/go.mod`
- Create: `cartd/gen/proto/go/cart/v1/*.pb.go` (generated)
- Create: `cartd/internal/config/config.go`
- Test: `cartd/internal/config/config_test.go`

**Interfaces:**
- Consumes: none
- Produces:
  - Protobuf service `cart.v1.CartService` with RPCs: `EvalPlan`, `ApproveAndStartRun`, `GetRun`, `ListRuns`, `SubscribeRunEvents` (server stream), `GetBlob`, `Doctor`, `AckHarnessRisk`, `HumanAction`, `AttachPTY` (bidirectional stream), `CleanRun`.
  - `config.Config`, `config.HarnessConfig{Name, Binary, MaxConcurrency, RiskAcked, RiskAckedAt, EnvAllowlist}`, `config.RemoteConfig{ListenAddr, TLSCertFile, TLSKeyFile, BearerToken}`.
  - `config.Load(path string) (*Config, error)`, `config.Save(path string, cfg *Config) error`, `(*Config).AckRisk(harness string, now time.Time) error`, `(*Config).RequireAcked(harness string) error`, `(*Config).ConcurrencyFor(harness string) int`.

- [ ] **Step 1: Define root `proto/` contract and codegen config**

Create `proto/buf.yaml` (v2 module for `cart/v1`), `proto/buf.gen.yaml` (generating Go protobuf + gRPC stubs into `../cartd/gen/proto/go` with `paths=source_relative`), and `proto/cart/v1/cart.proto` defining `CartService` and messages for `GraphIR`, `NodeSpec`, `RunSummary`, `RunEvent`, `HarnessStatus`, `HumanActionRequest` (`APPROVE_GATE`, `RETRY_WITH_HINT`, `START_PTY_INTERVENTION`, `COMPLETE_PTY_INTERVENTION`, `REJECT_TO_REPLAN`), and `PTYFrame` (`stdin`, `stdout`, `resize`, `exit`).

- [ ] **Step 2: Initialize `cartd/go.mod` and generate Go stubs**

Initialize `cartd/go.mod` (`module github.com/blackcat/cart/cartd` or local module path `cart/cartd`, Go 1.23+), generate stubs from `proto/` (via `buf generate` or `protoc --go_out=... --go-grpc_out=...`), and verify `CGO_ENABLED=0 go build ./gen/...` succeeds.

- [ ] **Step 3: Write failing unit tests in `cartd/internal/config/config_test.go`**

```go
func TestDefaultHarnessesAndRiskAckGate(t *testing.T) {
	cfg := Default()
	// Built-in defaults: agy (max_concurrency=1), claude (max_concurrency=2), mock (test-only)
	if cfg.ConcurrencyFor("agy") != 1 {
		t.Fatalf("expected agy default concurrency 1, got %d", cfg.ConcurrencyFor("agy"))
	}
	if err := cfg.RequireAcked("agy"); err == nil {
		t.Fatal("expected unacknowledged harness agy to fail RequireAcked")
	}
	if err := cfg.RequireAcked("claude"); err == nil {
		t.Fatal("expected unacknowledged harness claude to fail RequireAcked")
	}
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	if err := cfg.AckRisk("agy", now); err != nil {
		t.Fatalf("AckRisk failed: %v", err)
	}
	if err := cfg.RequireAcked("agy"); err != nil {
		t.Fatalf("expected acked harness agy to pass, got %v", err)
	}
	if err := cfg.RequireAcked("claude"); err == nil {
		t.Fatal("acking agy must not implicitly ack claude")
	}
}

func TestSaveLoadRoundTripAndAtomicWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	cfg := Default()
	_ = cfg.AckRisk("claude", time.Unix(1700000000, 0).UTC())
	cfg.Harnesses["agy"].MaxConcurrency = 3
	if err := Save(path, cfg); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if loaded.ConcurrencyFor("agy") != 3 || loaded.RequireAcked("claude") != nil {
		t.Fatalf("round-trip mismatch: %+v", loaded)
	}
}
```

- [ ] **Step 4: Run test to verify it fails**

Run: `cd cartd && CGO_ENABLED=0 go test ./internal/config -v`
Expected: FAIL (package/symbols undefined).

- [ ] **Step 5: Implement `cartd/internal/config/config.go`**

Implement `Default()`, `Load(path string) (*Config, error)`, `Save(path string, cfg *Config) error` (atomic temp-file + `0600` permissions + rename), `AckRisk`, `RequireAcked`, and `ConcurrencyFor`. Default config registers `agy` (`binary: "agy"`, `max_concurrency: 1`, `risk_acked: false`), `claude` (`binary: "claude"`, `max_concurrency: 2`, `risk_acked: false`), and `mock` (`max_concurrency: 4`, `risk_acked: true` for tests/dev only). Include `SocketPath` defaulting to `$XDG_RUNTIME_DIR/cart/cartd.sock` (fallback `~/.local/state/cart/cartd.sock`) and `StateDir` defaulting to `~/.local/state/cart`.

- [ ] **Step 6: Run tests and verify pass**

Run: `cd cartd && CGO_ENABLED=0 go test ./internal/config -v`
Expected: PASS.

- [ ] **Step 7: Commit**

```bash
git add proto/ cartd/
git commit -m "feat: scaffold root proto contract, cartd module, and harness config"
```

---

### Task 2: Starlark Plan DSL Evaluator & Static Graph Validator (`cartd/internal/plan`)

**Files:**
- Create: `cartd/internal/plan/ir.go`
- Create: `cartd/internal/plan/glob.go`
- Create: `cartd/internal/plan/eval.go`
- Test: `cartd/internal/plan/glob_test.go`
- Test: `cartd/internal/plan/eval_test.go`

**Interfaces:**
- Consumes: `go.starlark.net/starlark`
- Produces:
  - `plan.GraphIR{Digest string, RootID string, TargetID string, Nodes map[string]NodeIR, Order []string}` (deterministic topological `Order`, canonical SHA-256 `Digest`).
  - `plan.NodeKind` (`KindNode`, `KindJoin`, `KindMerge`, `KindGate`).
  - `plan.NodeIR{ID, Kind, BaseID, ParentIDs, CandidateIDs, Goal, Prompt, Inputs, Inspect, AllowWrite, Executor, Oracle, Retries}`.
  - `plan.OracleSpec{Kind, Command, Hermetic, EnvVars, Toolchain, Children}` (`KindCmd`, `KindAllOf`).
  - `plan.EvalOptions{MaxSteps uint64, MaxNodes int}`.
  - `plan.Eval(filename string, src []byte, opts EvalOptions) (*GraphIR, error)`.
  - `plan.NormalizePattern(p string) (string, error)`, `plan.PatternsMayOverlap(a, b string) bool`, `plan.MatchAny(patterns []string, relPath string) bool`.

- [ ] **Step 1: Write failing tests in `cartd/internal/plan/glob_test.go`**

```go
func TestNormalizePatternRejectsEscapes(t *testing.T) {
	bad := []string{"", "/etc/passwd", "../secret.txt", "pkg/../../outside", "./../x"}
	for _, p := range bad {
		if _, err := NormalizePattern(p); err == nil {
			t.Fatalf("expected error for pattern %q", p)
		}
	}
}

func TestPatternsMayOverlapConservative(t *testing.T) {
	if PatternsMayOverlap("pkg/auth/**", "pkg/billing/**") {
		t.Fatal("disjoint directory prefixes must not overlap")
	}
	if !PatternsMayOverlap("pkg/**/*.go", "pkg/auth/**") {
		t.Fatal("overlapping wildcard and subtree must be conservatively flagged")
	}
	if !PatternsMayOverlap("pkg/auth/token.go", "pkg/auth/**") {
		t.Fatal("file inside subtree must overlap")
	}
	if PatternsMayOverlap("cmd/a.go", "cmd/b.go") {
		t.Fatal("distinct literal files must not overlap")
	}
}
```

- [ ] **Step 2: Write failing tests in `cartd/internal/plan/eval_test.go`**

Cover all Plan DSL requirements and Review Focus #2:
- `TestEvalParallelJoinMergeGateAndHermetic`: evaluates a `.star` Plan with a reusable `def` template, two parallel `node(...)` calls with disjoint `allow_write`, `join(a, b)`, `gate(...)`, competing nodes + `merge(...)`, `cmd(...)` (must produce `Hermetic: false`), and `hermetic(cmd(...), env_vars=["CGO_ENABLED"], toolchain=["go version"])` (must produce `Hermetic: true`). Asserts identical `Digest` across two evaluations.
- `TestEvalRejectsOverlappingJoin`: two parallel branches with `allow_write=["pkg/**/*.go"]` and `allow_write=["pkg/auth/**"]` passed to `join` → fails with actionable error mentioning overlap.
- `TestEvalRejectsDeadUnreachableNode`: creates a `node(...)` not reachable from returned target Snapshot → fails validation.
- `TestEvalRejectsDuplicateIDsAndMissingContracts`: duplicate `id`, negative `retries`, empty `goal` or `prompt`, missing `oracle` on `node`/`merge` → all fail.
- `TestEvalDisablesWhileRecursionAndEnforcesFuel`: `while` syntax rejected, recursive `def` rejected, huge `for` loop stopped by `MaxSteps` / `MaxNodes`.

- [ ] **Step 3: Run tests to verify they fail**

Run: `cd cartd && CGO_ENABLED=0 go test ./internal/plan -v`
Expected: FAIL (package/symbols undefined).

- [ ] **Step 4: Implement `ir.go`, `glob.go`, and `eval.go`**

- In `ir.go`: define canonical JSON marshaling (sorted keys/slices) and `ComputeDigest() string` (`sha256` hex).
- In `glob.go`: implement `NormalizePattern` (rejects empty, absolute, `..` segments), `MatchAny` (supporting `*`, `?`, and `**` segment globs), and conservative sound `PatternsMayOverlap(a, b string) bool` (segment-by-segment prefix/wildcard compatibility check: returns `false` ONLY when two normalized patterns are provably disjoint).
- In `eval.go`: configure `syntax.FileOptions{While: false, Recursion: false}`, `thread.SetMaxExecutionSteps(opts.MaxSteps)`, predeclared pure builtins (`node`, `join`, `merge`, `gate`, `cmd`, `hermetic`, `all_of`), invoke `plan(root)`, track all allocated snapshots to reject unreachable nodes, compute lowest common ancestor for every `join(...)` and verify cumulative `allow_write` across sibling branches are pairwise disjoint via `PatternsMayOverlap`, and produce topologically sorted `GraphIR`.

- [ ] **Step 5: Run tests and verify pass**

Run: `cd cartd && CGO_ENABLED=0 go test ./internal/plan -v`
Expected: PASS.

- [ ] **Step 6: Commit**

```bash
git add cartd/internal/plan/
git commit -m "feat(plan): add Starlark Plan DSL evaluator and static graph validator"
```

---

### Task 3: Git Snapshot Backend, Detached Worktrees & Formal Boundary Checker (`cartd/internal/snapshot`)

**Files:**
- Create: `cartd/internal/snapshot/store.go`
- Create: `cartd/internal/snapshot/boundary.go`
- Create: `cartd/internal/snapshot/join.go`
- Test: `cartd/internal/snapshot/store_test.go`

**Interfaces:**
- Consumes: `cartd/internal/plan.MatchAny`
- Produces:
  - `snapshot.Store` opened via `snapshot.Open(bareDir string, userRepoDir string) (*Store, error)`.
  - `(*Store).CaptureRoot(ctx context.Context, includeDirty bool) (commitSHA, treeSHA string, err error)`.
  - `(*Store).CreateOrphanBase(ctx context.Context, treeSHA string) (orphanCommitSHA string, err error)`.
  - `(*Store).ProvisionWorktree(ctx context.Context, attemptDir string, commitSHA string) error` and `(*Store).RemoveWorktree(ctx context.Context, attemptDir string) error`.
  - `(*Store).CaptureWorkspace(ctx context.Context, attemptDir string) (candidateTreeSHA string, err error)`.
  - `(*Store).VerifyBoundaries(ctx context.Context, baseTreeSHA, candidateTreeSHA string, allowWrite []string) (*BoundaryReport, error)` (`BoundaryReport{Passed bool, Changed []Change, Violations []string}`).
  - `(*Store).JoinTrees(ctx context.Context, lcaTreeSHA string, branchTreeSHAs []string) (joinedTreeSHA string, err error)`.
  - `(*Store).RecordAcceptedStep(ctx context.Context, runID, nodeID string, parentCommitSHAs []string, treeSHA, author, message string) (commitSHA, exportedBranch string, err error)`.
  - `(*Store).WriteMergeCandidateDiffs(ctx context.Context, outDir string, baseTreeSHA string, candidates map[string]string) error`.
  - `(*Store).CleanRunBranches(ctx context.Context, runID string) error`.

- [ ] **Step 1: Write failing tests in `cartd/internal/snapshot/store_test.go`**

Create a real temporary Git user repository in `t.TempDir()` and write tests covering:
- `TestCaptureRootWorktreeCaptureAndPerStepExport`: captures `root` from `HEAD`, verifies user repo working tree and `HEAD` remain untouched, creates orphan base (verifying `git rev-list --count HEAD` inside worktree is `1` and `git remote` is empty), modifies an allowed file in worktree, captures `candidateTreeSHA`, passes `VerifyBoundaries`, records accepted step → verifies `cart/<run-id>/<node-id>` branch exists in user repo with expected file contents, and `CleanRunBranches` removes it cleanly.
- `TestVerifyBoundariesRejectsOutOfScopeSymlinkEscapeAndIgnoresGitTampering` *(pins Review Focus #1)*:
  1. Modifying a file outside `allow_write` fails `VerifyBoundaries` with exact offending path in `Violations`.
  2. Creating a symlink `pkg/auth/leak -> /etc/passwd` or `pkg/auth/up -> ../../../outside` inside `allow_write` fails `VerifyBoundaries` with symlink-escape violation.
  3. Planting an executable `.git/hooks/pre-commit` that touches a host marker file (or deleting `.git` inside the worktree) MUST NOT execute the hook and MUST still capture workspace files accurately.
- `TestJoinTreesMultiParentCommitAndMergeDiffs`: joins two disjoint trees over `lcaTreeSHA`, verifies combined tree contains both edits without touching any working tree, records a 2-parent accepted commit in user repo, and verifies `WriteMergeCandidateDiffs` writes read-only unified diffs per candidate ID.

- [ ] **Step 2: Run tests to verify they fail**

Run: `cd cartd && CGO_ENABLED=0 go test ./internal/snapshot -v`
Expected: FAIL.

- [ ] **Step 3: Implement `store.go`, `boundary.go`, and `join.go`**

- All `git` subprocess calls go through a single helper passing `-c core.hooksPath=/dev/null -c core.fsmonitor=false` and clean git env (`GIT_TERMINAL_PROMPT=0`).
- `Open`: initializes private bare repo (`git init --bare`) if absent, configures `core.hooksPath=/dev/null`, never adds remotes.
- `CaptureWorkspace`: walks/indexes `<attemptDir>` using a temporary `GIT_INDEX_FILE` outside the worktree while explicitly excluding `.git` (so Executor `.git` tampering or deletion has zero effect) and respecting `.gitignore`/`.cartignore`, then runs `git write-tree`.
- `VerifyBoundaries`: runs `git diff-tree --no-renames -r <base> <cand>`, checks every changed path against `plan.MatchAny(allowWrite, path)`, and inspects every `120000` (symlink) tree entry via `git cat-file blob` to verify `filepath.Clean(filepath.Join(filepath.Dir(path), target))` is relative and does not escape workspace root.
- `JoinTrees`: computes `diff-tree` of each branch against `lcaTreeSHA`, builds a fresh temp index starting from `lcaTreeSHA` via `git read-tree`, applies each branch's non-overlapping `update-index` / removals, and emits `git write-tree`.
- `RecordAcceptedStep`: creates commit via `git commit-tree <treeSHA> -p <p1> [-p <p2>...]` in private bare store, updates `refs/cart/runs/<runID>/nodes/<nodeID>`, and fetches/pushes strictly that ref into user repo's `refs/heads/cart/<runID>/<nodeID>` without touching user's `HEAD` or index.

- [ ] **Step 4: Run tests and verify pass**

Run: `cd cartd && CGO_ENABLED=0 go test ./internal/snapshot -v`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cartd/internal/snapshot/
git commit -m "feat(snapshot): add private bare Git store, detached worktrees, boundary check, and join"
```

---

### Task 4: Embedded NATS JetStream Event Log, WorkQueues, KV Caches & Blobs (`cartd/internal/store`)

**Files:**
- Create: `cartd/internal/store/blobs.go`
- Create: `cartd/internal/store/nats.go`
- Test: `cartd/internal/store/store_test.go`

**Interfaces:**
- Consumes: `github.com/nats-io/nats-server/v2/server`, `github.com/nats-io/nats.go/jetstream`
- Produces:
  - `store.BlobStore` (`Put([]byte) (sha string, err error)`, `Get(sha string) ([]byte, error)`).
  - `store.Store` opened via `store.Open(stateDir string) (*Store, error)` and closed via `Close()`.
  - `(*Store).AppendEvent(ctx context.Context, runID string, msgID string, payload []byte) (seq uint64, err error)`.
  - `(*Store).ReadEvents(ctx context.Context, runID string, fromSeq uint64) ([]StoredEvent, error)`.
  - `(*Store).SubscribeEvents(ctx context.Context, runID string, fromSeq uint64) (<-chan StoredEvent, func(), error)`.
  - `(*Store).EnqueueWork(ctx context.Context, subject string, msgID string, payload []byte) error`.
  - `(*Store).ConsumeWork(ctx context.Context, consumerName, filterSubject string, maxAckPending int, handler func(context.Context, WorkMsg) error) (func(), error)`.
  - `(*Store).GetEffectCache(ctx context.Context, key string) ([]byte, bool, error)` and `PutEffectCache(ctx context.Context, key string, val []byte) error`.
  - `(*Store).GetReplayIndex(ctx context.Context, key string) ([]byte, bool, error)` and `PutReplayIndex(ctx context.Context, key string, val []byte) error`.

- [ ] **Step 1: Write failing tests in `cartd/internal/store/store_test.go`**

```go
func TestEmbeddedNATSPersistenceDedupAndReplay(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// Duplicate msgID must deduplicate (Review Focus #4)
	seq1, err := s.AppendEvent(ctx, "run-1", "run-1:n1:1:started", []byte(`{"type":"AttemptStarted"}`))
	seq2, err := s.AppendEvent(ctx, "run-1", "run-1:n1:1:started", []byte(`{"type":"AttemptStarted"}`))
	if err != nil || seq1 != seq2 {
		t.Fatalf("expected deduplicated seq, got %d vs %d (err=%v)", seq1, seq2, err)
	}
	_ = s.PutEffectCache(ctx, "eff-1", []byte(`{"passed":true}`))
	s.Close()

	// Reopen from same dir: verify durability
	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	evs, err := s2.ReadEvents(ctx, "run-1", 1)
	if err != nil || len(evs) != 1 {
		t.Fatalf("expected 1 persisted event after restart, got %d (err=%v)", len(evs), err)
	}
	if _, ok, _ := s2.GetEffectCache(ctx, "eff-1"); !ok {
		t.Fatal("expected effect cache entry to survive restart")
	}
}
```
Also test `BlobStore` atomic write + round-trip, `SubscribeEvents` historical catch-up + live push, and `WorkQueue` ack/redelivery with `maxAckPending`.

- [ ] **Step 2: Run tests to verify they fail**

Run: `cd cartd && CGO_ENABLED=0 go test ./internal/store -v`
Expected: FAIL.

- [ ] **Step 3: Implement `blobs.go` and `nats.go`**

- `blobs.go`: write temp file in `<stateDir>/blobs/.tmp-*`, `Sync()`, close, atomic `os.Rename` to `<stateDir>/blobs/<sha256>`.
- `nats.go`: boot `server.NewServer(&server.Options{DontListen: true, JetStream: true, StoreDir: filepath.Join(stateDir, "jetstream")})`, connect strictly via `nats.Connect("", nats.InProcessServer(ns))`, ensure streams `CART_EVENTS` (`runs.*.events`, FileStorage, Dedup window) and `CART_WORK` (`work.>`, WorkQueuePolicy, FileStorage) and KV buckets `CART_EFFECT_CACHE` and `CART_REPLAY_INDEX`.

- [ ] **Step 4: Run tests and verify pass**

Run: `cd cartd && CGO_ENABLED=0 go test ./internal/store -v`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cartd/internal/store/
git commit -m "feat(store): add embedded NATS JetStream event log, queues, KV caches, and blob store"
```

---

### Task 5: Pluggable `Runner`, Harness Adapters (`mock`, `agy`, `claude`), Oracle & Failure Summary (`cartd/internal/runner`)

**Files:**
- Create: `cartd/internal/runner/runner.go`
- Create: `cartd/internal/runner/harness.go`
- Create: `cartd/internal/runner/oracle.go`
- Create: `cartd/internal/runner/summary.go`
- Test: `cartd/internal/runner/runner_test.go`

**Interfaces:**
- Consumes: `cartd/internal/config`, `cartd/internal/plan.OracleSpec`, `cartd/internal/store.Store`
- Produces:
  - `runner.Runner` interface: `Run(ctx context.Context, req ProcessRequest) (*ProcessResult, error)` (`ProcessRequest{Command []string, Dir string, Env []string, Timeout time.Duration, OnOutput func([]byte)}`, `ProcessResult{ExitCode int, Output []byte, Duration time.Duration}`).
  - `runner.LocalSubprocessRunner` implementing `Runner`.
  - `runner.HarnessAdapter` interface (`Name()`, `CheckReady(ctx, bin)`, `LoginCommand(bin)`, `BuildExecCommand(bin, prompt, workDir)`), plus `Registry` with built-in `mock`, `agy` (`agy -p <prompt>`), and `claude` (`claude -p <prompt> --output-format stream-json`).
  - `runner.OracleExecutor` (`Evaluate(ctx, workDir, snapshotTreeSHA string, spec plan.OracleSpec, revalidate bool) (*OracleOutcome, error)`).
  - `runner.FormatBoundaryFailure(violations []string, maxBytes int) string` and `runner.FormatOracleFailure(cmd string, exitCode int, output []byte, humanHint string, maxBytes int) string`.

- [ ] **Step 1: Write failing tests in `cartd/internal/runner/runner_test.go`**

- `TestOracleNonHermeticDefaultNeverCaches` *(pins Review Focus #3)*: runs a bare `cmd(...)` Oracle that appends a line to a counter file twice against the exact same `snapshotTreeSHA`; asserts command ran **twice** (`CacheHit == false` both times) and `CART_EFFECT_CACHE` remains empty.
- `TestOracleHermeticCachesAndInvalidatesOnEnvChange` *(pins Review Focus #3)*: runs `hermetic(cmd(...), env_vars=["CART_TEST_VAR"], toolchain=["go version"])` twice with identical `snapshotTreeSHA` & env → second call returns `CacheHit == true` without re-executing command; changing `CART_TEST_VAR` causes cache miss and re-execution; setting `revalidate=true` bypasses cache.
- `TestFailureSummaryRespectsByteBudget`: feeds 64 KB of output into `FormatOracleFailure(..., maxBytes=4096)` → asserts output length `<= 4096`, includes command, exit code, tail lines, and human hint.
- `TestHarnessAdaptersCommandShapes`: verifies `agy`, `claude`, and `mock` adapter command construction and `LoginCommand` (`agy login`, `claude login`) without invoking external binaries.

- [ ] **Step 2: Run tests to verify they fail**

Run: `cd cartd && CGO_ENABLED=0 go test ./internal/runner -v`
Expected: FAIL.

- [ ] **Step 3: Implement `runner.go`, `harness.go`, `oracle.go`, and `summary.go`**

- `LocalSubprocessRunner`: runs `exec.CommandContext`, sets `Dir` and scrubbed `Env`, streams combined/split stdout+stderr to `OnOutput` while buffering output, kills process group cleanly on cancellation/timeout.
- `OracleExecutor`: handles `KindCmd` and recursive `KindAllOf`; computes `env_fingerprint` from `runtime.GOOS+"/"+runtime.GOARCH`, sorted declared `EnvVars`, and stdout of each `Toolchain` probe; reads/writes `store.GetEffectCache`/`PutEffectCache` ONLY when `spec.Hermetic == true` and `!revalidate`.
- `summary.go`: deterministic head/tail truncation with clear `[... truncated N bytes ...]` marker, default budget `4096` bytes.
- `mock` adapter: deterministic test harness script/helper driven by env or test callback so Tasks 6 and 9 test real end-to-end execution with zero LLM network calls.

- [ ] **Step 4: Run tests and verify pass**

Run: `cd cartd && CGO_ENABLED=0 go test ./internal/runner -v`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cartd/internal/runner/
git commit -m "feat(runner): add pluggable Runner, agy/claude/mock adapters, and hermetic Oracle cache"
```

---

### Task 6: Pure Functional Reducer & Orchestrator Engine (`cartd/internal/engine`)

**Files:**
- Create: `cartd/internal/engine/types.go`
- Create: `cartd/internal/engine/reducer.go`
- Create: `cartd/internal/engine/orchestrator.go`
- Test: `cartd/internal/engine/reducer_test.go`
- Test: `cartd/internal/engine/orchestrator_test.go`

**Interfaces:**
- Consumes: `internal/config`, `internal/plan`, `internal/snapshot`, `internal/store`, `internal/runner`
- Produces:
  - Pure `engine.Reduce(state RunState, ev Event) (RunState, []Command)` (zero I/O, zero clocks, zero randomness).
  - `engine.Orchestrator`:
    - `StartRun(ctx, repoDir string, graph *plan.GraphIR, opts StartOptions) (runID string, err error)`
    - `RecoverRuns(ctx) error`
    - `HandleHumanAction(ctx, runID, nodeID string, action HumanAction) error`
    - `GetRunState(ctx, runID string) (*RunState, error)`
    - `ListRuns(ctx) ([]RunSummary, error)`

- [ ] **Step 1: Write failing pure reducer tests in `cartd/internal/engine/reducer_test.go`**

Test pure `Reduce` transitions without NATS, Git, or subprocesses:
- `PlanFrozen` emits schedule commands for all root-ready nodes (`node`, `gate`, `join`).
- `BoundaryChecked(passed=false)` or `OracleChecked(passed=false)` decrements retries and emits retry command with failure summary until retries reach 0 → transitions node to `PausedFailed` while leaving independent sibling branches running.
- `AttemptBlocked` immediately transitions node to `PausedBlocked` without burning remaining retries.
- Reaching a `gate` transitions it to `AwaitingHuman` without emitting any Executor command; `HumanActed(Approve)` emits `NodeAccepted` and unlocks downstream nodes.
- Completing the target node emits `RunFinished(Completed)`.

- [ ] **Step 2: Write failing orchestrator integration tests in `cartd/internal/engine/orchestrator_test.go`**

Using real `snapshot.Store` + real embedded `store.Store` + `mock` harness:
- `TestOrchestratorUnackedHarnessFailsFast` *(pins Review Focus #5)*: starting a Run using unacknowledged `agy` fails before scheduling any work.
- `TestOrchestratorPerHarnessConcurrencyLimit` *(pins Review Focus #5)*: two parallel ready nodes on a harness with `max_concurrency = 1` execute strictly serially (verified via atomic in-flight counter never exceeding 1), while a concurrent node on a second harness overlaps.
- `TestOrchestratorPrefixReplayAndRevalidate` *(pins Review Focus #3)*: runs a 2-step Plan (`step1 -> step2`), edits `step2` in a revised Plan, re-freezes → asserts `step1` replays from `CART_REPLAY_INDEX` with **0** Executor invocations and only `step2` executes; then re-runs with `Revalidate: true` on a non-hermetic check and verifies it re-executes.
- `TestOrchestratorCrashRecovery` *(pins Review Focus #4)*: seeds `CART_EVENTS` with `PlanFrozen` + `AttemptStarted` (no terminal event), invokes `RecoverRuns(ctx)` on a fresh `Orchestrator`, verifies unfinished node re-executes cleanly to completion and already-accepted nodes are not re-run.
- `TestOrchestratorGateAndFinishByHand`: pauses on `gate`, tests `Approve` AND paused-node `FinishByHand` (verifying `allow_write` + Oracle re-run before advancing).

- [ ] **Step 3: Run tests to verify they fail**

Run: `cd cartd && CGO_ENABLED=0 go test ./internal/engine -v`
Expected: FAIL.

- [ ] **Step 4: Implement `types.go`, `reducer.go`, and `orchestrator.go`**

- Keep `reducer.go` 100% pure (no imports of `store`, `snapshot`, `runner`, or `os`).
- In `orchestrator.go`: validate `config.RequireAcked` for all harnesses referenced in `GraphIR` before appending `PlanFrozen`; compute `replay_key = sha256(input_snapshot_sha + node_id + goal + inputs + allow_write + executor + oracle_def)`; drive JetStream `CART_WORK` consumers per harness with `maxAckPending = cfg.ConcurrencyFor(harness)`; check `blocked` sentinel/marker on attempt output; export step branch on every `NodeAccepted`.

- [ ] **Step 5: Run tests and verify pass**

Run: `cd cartd && CGO_ENABLED=0 go test ./internal/engine -v`
Expected: PASS.

- [ ] **Step 6: Commit**

```bash
git add cartd/internal/engine/
git commit -m "feat(engine): add pure event-sourced reducer, orchestrator, replay, and crash recovery"
```

---

### Task 7: Workflow-Scoped PTY Manager (`cartd/internal/ptymgr`)

**Files:**
- Create: `cartd/internal/ptymgr/manager.go`
- Test: `cartd/internal/ptymgr/manager_test.go`

**Interfaces:**
- Consumes: `github.com/creack/pty`
- Produces:
  - `ptymgr.Kind` (`KindPlanning`, `KindVendorLogin`, `KindPausedNodeShell`).
  - `ptymgr.Manager` (`StartSession(ctx, StartPTYRequest) (sessionID string, err error)`, `Attach(sessionID string) (replay []byte, live <-chan []byte, detach func(), err error)`, `WriteInput(sessionID string, data []byte) error`, `Resize(sessionID string, rows, cols uint16) error`, `Wait(sessionID string) (exitCode int, err error)`).

- [ ] **Step 1: Write failing tests in `cartd/internal/ptymgr/manager_test.go`**

Test starting a real `/bin/sh -c "printf 'hello-pty\n'; read line; echo got:$line"` PTY session, attaching after initial output (verifying bounded replay ring-buffer delivers `hello-pty`), detaching and re-attaching (verifying session survived detach!), writing input + `Resize(40, 120)`, and asserting clean exit code `0`.

- [ ] **Step 2: Run tests to verify they fail**

Run: `cd cartd && CGO_ENABLED=0 go test ./internal/ptymgr -v`
Expected: FAIL.

- [ ] **Step 3: Implement `cartd/internal/ptymgr/manager.go`**

Manage OS PTYs via `creack/pty.StartWithSize`, maintain a thread-safe bounded raw byte ring-buffer (default 256 KB per session) for re-attaching clients (feeding Milestone 2's `libghostty-vt` cleanly), fan out live bytes to attached subscribers, and handle `pty.Setsize` on `Resize`. Reject unknown `Kind` values so only the 3 workflow-scoped PTY types can be created.

- [ ] **Step 4: Run tests and verify pass**

Run: `cd cartd && CGO_ENABLED=0 go test ./internal/ptymgr -v`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cartd/internal/ptymgr/
git commit -m "feat(ptymgr): add workflow-scoped PTY manager with bounded replay ring-buffer"
```

---

### Task 8: Transport-Agnostic gRPC Control Plane (`cartd/internal/rpc`)

**Files:**
- Create: `cartd/internal/rpc/auth.go`
- Create: `cartd/internal/rpc/server.go`
- Create: `cartd/internal/rpc/client.go`
- Test: `cartd/internal/rpc/rpc_test.go`

**Interfaces:**
- Consumes: `cartd/gen/proto/go/cart/v1`, `internal/config`, `internal/plan`, `internal/engine`, `internal/ptymgr`, `internal/runner`, `internal/store`
- Produces:
  - `rpc.Server` (`NewServer(deps Deps) *Server`, `ServeUnix(ctx, sockPath string) error`, `ServeTLS(ctx, addr, certFile, keyFile, bearerToken string) error`).
  - `rpc.DialUnix(ctx, sockPath string) (cartv1.CartServiceClient, *grpc.ClientConn, error)` and `rpc.DialTLS(ctx, addr, caOrInsecure, bearerToken string) (...)`.

- [ ] **Step 1: Write failing tests in `cartd/internal/rpc/rpc_test.go`**

- `TestUnixSocketPermissionsAndEvalRunStream`: starts `Server.ServeUnix` in `t.TempDir()`, asserts socket file mode is strictly `0600`, dials with `DialUnix`, calls `EvalPlan`, `Doctor`, `AckHarnessRisk`, `ApproveAndStartRun`, and consumes `SubscribeRunEvents` stream until `RunFinished`.
- `TestRemoteTLSRequiresValidBearerToken`: starts `Server.ServeTLS` on `127.0.0.1:0` with a test self-signed cert and static bearer token; asserts unauthenticated or wrong-token RPC fails with `codes.Unauthenticated`, and valid bearer token succeeds.
- `TestAttachPTYBidirectionalStream`: starts a workflow-scoped PTY session, connects via `AttachPTY` gRPC bidirectional stream, sends resize + stdin, reads stdout + exit frame.

- [ ] **Step 2: Run tests to verify they fail**

Run: `cd cartd && CGO_ENABLED=0 go test ./internal/rpc -v`
Expected: FAIL.

- [ ] **Step 3: Implement `auth.go`, `server.go`, and `client.go`**

- `ServeUnix`: removes stale socket if dead, creates parent dir `0700`, listens on `unix`, enforces `os.Chmod(sockPath, 0600)`.
- `ServeTLS`: refuses empty `bearerToken` or missing TLS cert/key (never allows plaintext unauthenticated TCP!), attaches unary + stream constant-time bearer-token interceptors (`subtle.ConstantTimeCompare`).
- Wire all `CartService` RPCs cleanly onto `plan.Eval`, `engine.Orchestrator`, `ptymgr.Manager`, `runner.Registry`, `config.Config`, and `store.Store`.

- [ ] **Step 4: Run tests and verify pass**

Run: `cd cartd && CGO_ENABLED=0 go test ./internal/rpc -v`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cartd/internal/rpc/
git commit -m "feat(rpc): add transport-agnostic gRPC server/client for Unix socket and TLS/TCP"
```

---

### Task 9: `cartd` Daemon, Headless `cart` CLI & End-to-End Integration Test (`cartd/cmd/...`)

**Files:**
- Create: `cartd/cmd/cartd/main.go`
- Create: `cartd/cmd/cart/main.go`
- Test: `cartd/e2e_test.go`

**Interfaces:**
- Consumes: `internal/config`, `internal/store`, `internal/snapshot`, `internal/runner`, `internal/engine`, `internal/ptymgr`, `internal/rpc`
- Produces:
  - `cartd` binary (`--socket`, `--state-dir`, `--remote-listen`, `--tls-cert`, `--tls-key`, `--bearer-token`).
  - `cart` CLI binary with subcommands: `eval <plan.star>`, `run <plan.star> [--approve] [--revalidate]`, `status [run-id]`, `logs <run-id> [--jsonl]`, `doctor`, `ack <harness>`, `login <harness>`, `approve <run-id> <gate-id>`, `retry <run-id> <node-id> [--hint ...]`, `attach <session-id>`, `clean <run-id>` (auto-starts local `cartd` on demand when connecting to local socket).

- [ ] **Step 1: Write failing end-to-end test in `cartd/e2e_test.go`**

Builds both `cartd` and `cart` binaries with `CGO_ENABLED=0` and runs a full real-process end-to-end scenario against a temp Git repo:
1. `cart doctor` reports harnesses; `cart ack mock` succeeds.
2. `cart eval plan.star` prints deterministic DAG preview and digest.
3. `cart run plan.star --approve` executes a real Plan with:
   - 2 parallel `mock` nodes (one fails `allow_write` on attempt 1, succeeds on retry 2 via compressed failure summary),
   - deterministic `join(...)`,
   - a human `gate(...)` (verified in `cart status` as `awaiting_human`, then unblocked with `cart approve <run-id> <gate-id>`),
   - a `hermetic(cmd(...))` Oracle check.
4. Verifies exported per-step branches (`cart/<run-id>/<node-id>`) exist in the user repo, final branch has both parallel edits, user's `main` branch and working tree are untouched, `cart logs <run-id> --jsonl` outputs valid JSONL, and editing the tail of `plan.star` + re-running replays unchanged upstream steps with zero extra mock executions.
5. `cart clean <run-id>` removes exported run branches cleanly.

- [ ] **Step 2: Run test to verify it fails**

Run: `cd cartd && CGO_ENABLED=0 go test . -run TestEndToEnd -v`
Expected: FAIL.

- [ ] **Step 3: Implement `cartd/cmd/cartd/main.go` and `cartd/cmd/cart/main.go`**

- `cartd/main.go`: loads config, opens embedded NATS `store.Store`, runs `orchestrator.RecoverRuns`, starts `rpc.Server` on Unix socket (and optional TLS/TCP listener if configured), handles `SIGINT`/`SIGTERM` cleanly.
- `cart/main.go`: implements all CLI subcommands cleanly using stdlib `flag` (or lightweight CLI dispatch), auto-spawns `cartd` in background if local Unix socket isn't listening yet, streams `attach` raw terminal stdin/stdout + `SIGWINCH` when attached to a TTY.

- [ ] **Step 4: Run full test suite and static build check**

Run: `cd cartd && CGO_ENABLED=0 go test ./... && CGO_ENABLED=0 go build ./cmd/cartd ./cmd/cart` (and optionally `go test -race ./...` with cgo enabled to check for data races).
Expected: ALL PASS, zero `cgo` dependencies in built binaries, both binaries compile cleanly.

- [ ] **Step 5: Commit**

```bash
git add cartd/cmd/ cartd/e2e_test.go
git commit -m "feat(cmd): add cartd daemon, headless cart CLI, and full end-to-end test"
```

---

## Next Plan (Milestone 2 — Follow-Up)

Once Milestone 1 passes end-to-end, draft `docs/superpowers/plans/<date>-prototype-milestone2-cart-gui.md` for `cart-gui/` (Rust Cargo crate: GPUI + `libghostty-vt` + Tonic gRPC client generated from root `proto/cart/v1/cart.proto`) delivering the minimalist desktop UI against the live `cartd` daemon.
