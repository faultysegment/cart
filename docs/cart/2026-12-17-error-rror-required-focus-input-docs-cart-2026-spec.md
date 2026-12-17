# Specification: Pre-Flight `inputs` Validation, Dirty-State Diagnostics, and Spec Auto-Commit

- **Date:** 2026-12-17
- **Status:** Approved
- **Target File:** `docs/cart/2026-12-17-error-rror-required-focus-input-docs-cart-2026-spec.md`

---

## 1. Problem Statement & Root Cause Analysis

When running a Starlark plan whose nodes declare `inputs` (such as a newly authored specification under `docs/cart/`), execution failed after launching LLM executors with:

> `Required focus input docs/cart/2026-12-17-let-add-adr-support-adr-has-3-statuses-proposed-spec.md does not exist in this workspace snapshot`

even though the file visibly existed in the user's working tree and had been staged (`git status -s` showed `A  docs/cart/...-spec.md`).

### Observed Root Causes

1. **Staged/untracked files are absent from clean `HEAD` snapshots:** `snapshot.Store.CaptureRoot(ctx, false)` fetches only `HEAD` into `cartd`'s private bare Git store. Both failed runs (`run-20261217-194624-7c76451f` and `run-20261217-210715-fd1523e9`) ran with the default `include_dirty=false`, so the staged-but-uncommitted spec file was never present in `rootTree` or in any isolated attempt worktree.
2. **No pre-flight validation before freezing or dispatching:** `Orchestrator.StartRun` froze `EventPlanFrozen` and dispatched parallel executors (`adr-domain`, `proto-contract`) without checking whether declared `inputs` existed in the captured snapshot. Both nodes burned LLM turns (plus a wasted human retry) merely to discover the missing file.
3. **Opaque failure diagnostics:** Neither `cartd`, `cart tui`, nor `cart run` explained *why* a file present on disk was absent from the isolated snapshot (staged vs. untracked vs. gitignored vs. truly nonexistent) or how to resolve it (`git commit` vs. `--include-dirty` / `[d]`).
4. **Uncommitted-spec hazard in the Analyze → Spec Review → Plan flow:** `BuildAnalysisPrompt` asked the analysis agent to run `git add` + plain `git commit` (which is probabilistic, fails with `Author identity unknown` on hosts without `user.name`/`user.email` configured even after `git add` succeeds, and can also sweep unrelated staged files if plain `git commit` is used). After analysis exited, `ModalSpecReview` showed no Git status for the spec and did not commit it before advancing to planning.

---

## 2. Goals & Non-Goals

### Goals

1. **Daemon-side DAG-aware pre-flight `inputs` validation (`StartRun`):** Fail fast *before* persisting `EventPlanFrozen` or launching executors when any node's `inputs` pattern cannot exist in the captured snapshot, reporting all violations at once with exact working-tree diagnostics (`staged`, `untracked`, `ignored`, `directory`, `absent`) and concrete remedies.
2. **Pre-dispatch `baseTree` `inputs` check (`executeNodeCommand`):** Before provisioning a worktree or invoking an executor for a `node`/`merge`, deterministically verify that every declared `inputs` pattern matches at least one path in the resolved `baseTree`; if not, emit `EventAttemptBlocked` without burning an LLM call.
3. **Read-only `PreflightPlan` gRPC RPC:** Expose the exact same daemon-side pre-flight analysis (both blocking `missing_inputs` and non-blocking `dirty_inputs` warnings) over gRPC while keeping `EvalPlan` 100% pure and supporting both local Unix socket and `CART_REMOTE` modes.
4. **Live pre-flight UX in `ModalPlanReview` and `cart run`:**
   - Display missing-input errors and modified-input warnings in `ModalPlanReview`, re-evaluating live on `[d]` (`include-dirty`) toggle and `[r]` refresh.
   - Disable `Enter` (`Approve & Run`) locally in `ModalPlanReview` while `missing_inputs` is non-empty, directing the user to toggle `[d]`, commit and press `[r]`, or edit the plan.
   - Print pre-flight errors and dirty-input warnings in `cart run` (preview mode and `--approve` mode).
5. **Deterministic spec auto-commit in `ModalSpecReview` + safer analysis flow:**
   - Display the spec file's Git status in `ModalSpecReview`.
   - When the spec file is uncommitted (`untracked`, `staged`, or `modified`) inside a Git repository, pressing `Enter` (`Commit & Proceed to Plan`) performs a safe single-file commit (`git add -- <spec>` + `git commit --only -m "<msg>" -- <spec>`) leaving unrelated staged/working-tree files untouched, staying in `ModalSpecReview` with an error banner if commit fails.
   - Update `BuildAnalysisPrompt` to recommend `git commit --only -m ... -- <spec>`.
   - Print a non-mutating stderr reminder on CLI `cart analyze` exit if the spec file exists and is still uncommitted.

### Non-Goals

- Do **not** change the default `include_dirty=false` behavior of `CaptureRoot`, `cart run`, or `ModalPlanReview`.
- Do **not** introduce any filesystem or Git I/O into `cartd/internal/plan` (`plan.Eval` remains strictly pure).
- Do **not** physically hide files outside `inputs` from attempt worktrees (v1 Snapshot contract remains unchanged).
- Do **not** fail runs on `gate.inspect` patterns (gates are human-facing inspection hints, not executor prerequisites).
- Do **not** auto-commit arbitrary working-tree files, nor auto-commit from CLI `cart analyze` or `ModalPlanReview`.
- Do **not** add any new external Go dependencies (`CGO_ENABLED=0`, `cartd/go.mod` and `cartd/go.sum` unchanged).

---

## 3. Architectural Invariants Preserved

- **Invariant 1 (Deterministic Harness):** Missing/uncommitted input detection and single-file spec commit are executed deterministically by `cart`/`cartd`, never delegated to an untrusted LLM.
- **Invariant 2 (Pure Plan → Frozen Graph):** `plan.Eval` and `EvalPlan` remain side-effect-free. Pre-flight repository checks live strictly in `PreflightPlan` and `StartRun` (after `plan.Eval`).
- **Invariant 3 (No Wasted Entropy):** Invalid/missing `inputs` fail before `EventPlanFrozen` or before spawning an executor (`EventAttemptBlocked` with zero model calls).
- **Invariant 4 (Clean Snapshots):** Clean `HEAD` remains the default root snapshot; unrelated local files are never implicitly dragged into runs or commits.
- **Self-Contained Binary & Transport Agnosticism:** Pure Go (`CGO_ENABLED=0`), standard `git` CLI only, gRPC contract works over local Unix socket and `CART_REMOTE` TLS/TCP.

---

## 4. Detailed Design

### 4.1 Snapshot & Working-Tree Inspection (`cartd/internal/snapshot`)

Add read-only inspection helpers on `snapshot.Store` (and package-level repo helpers where no bare-store mutation is required), all invoking `git` with `-c core.hooksPath=/dev/null -c core.fsmonitor=false` and `GIT_TERMINAL_PROMPT=0`:

1. **`ListTreeFiles(ctx context.Context, treeSHA string) ([]string, error)`**
   - Runs `git --git-dir <bareDir> ls-tree -r --name-only -z <treeSHA>` and returns sorted repo-relative forward-slash paths.
   - Used by `StartRun` (against `rootTree`) and `executeNodeCommand` (against `baseTree`).

2. **`ListPreflightFiles(ctx context.Context, includeDirty bool) (snapshotFiles []string, headFiles []string, status *WorktreeStatus, err error)`** (read-only; MUST NOT create commits or mutate `userRepoDir` or `bareDir` refs):
   - Always computes `headFiles` via `git -C <userRepoDir> ls-tree -r --name-only -z HEAD` (empty slice + error if `HEAD` cannot be resolved).
   - Computes `status` via:
     - `git -C <userRepoDir> status --porcelain=v1 -z --untracked-files=all --ignored=matching` (note: parse `-z` records carefully, including rename/copy `R`/`C` two-path entries where the second NUL-terminated string is the source path and the first is the destination path).
     - Classify each reported path into deterministic buckets:
       - `StagedAdded`: index status `A` (new file staged, not in `HEAD`).
       - `Untracked`: status `??` (not in `HEAD`, not ignored by `.gitignore`).
       - `Ignored`: status `!!` (ignored by `.gitignore` or excludes).
       - `Modified`: file exists in `HEAD` and has staged or unstaged edits (`M`, `R`, `C`, `T` in X or Y, or deleted in working tree `D`).
     - Additionally honor `.cartignore` from `HEAD` (via `git -C <userRepoDir> show HEAD:.cartignore`, falling back to regular file `.cartignore` only if absent from `HEAD` — matching `captureDirLocked` trust rules) when determining which untracked files would be excluded even under `include_dirty=true`:
       - Any untracked file excluded by `.cartignore` is moved from `Untracked` into `Ignored` for pre-flight accuracy.
   - Computes `snapshotFiles`:
     - When `includeDirty == false`: `snapshotFiles = headFiles`.
     - When `includeDirty == true`: compute the exact set of paths `captureDirLocked` would capture without creating any bare-store commit (using a temporary `GIT_INDEX_FILE` + `read-tree`/`ls-files` or `headFiles` minus working-tree deletions plus `StagedAdded` plus non-`.cartignore`d `Untracked`, verified to match `CaptureRoot(ctx, true)` in tests — specifically, using a temporary `GIT_INDEX_FILE` in `os.MkdirTemp` seeded from `HEAD` with `core.excludesFile=<trusted .cartignore>` and `git add -A -- .` followed by `git ls-files -z` is 100% faithful to `captureDirLocked` while writing zero objects/commits if `--dry-run` or `ls-files --cached --others --exclude-standard` is used; see note below).
     - **Important implementation requirement:** `PreflightPlan` MUST NOT write objects into the user's `.git` directory or create commits in `bareDir`. Using `git -C <userRepoDir>` read-only commands:
       - `headFiles`: `git -C <userRepoDir> ls-tree -r --name-only -z HEAD`
       - `status`: `git -C <userRepoDir> status --porcelain=v1 -z --untracked-files=all --ignored=matching`
       - For `includeDirty == true`: derive `snapshotFiles` purely in-memory from `headFiles` and `status` (plus filtering `Untracked` through `git -C <userRepoDir> -c core.excludesFile=<tmpCartIgnore> check-ignore -z --stdin` when `.cartignore` exists in `HEAD`), removing paths deleted on disk (`os.Lstat` returns `ENOENT` or working-tree status `D`) and adding `StagedAdded` + remaining non-ignored `Untracked` paths. This guarantees zero writes to both `userRepoDir/.git` and `bareDir`, sub-20ms latency, and exact parity with `CaptureRoot(ctx, true)`.

3. **Directory detection helper:**
   - Given `files []string` and a normalized literal pattern `pat` (containing no glob metacharacters `*`, `?`, `[`), `pat` matches a non-empty directory in `files` iff any path `p` in `files` has prefix `pat + "/"`.

### 4.2 DAG-Aware Input Validation & Diagnostics (`cartd/internal/engine`)

Add a deterministic validator shared by `Orchestrator.PreflightPlan` and `Orchestrator.StartRun`:

#### 4.2.1 Ancestor Write-Scope Closure

For any node `N` with `N.Kind == plan.KindNode || N.Kind == plan.KindMerge`:
- Walk backwards from `N.BaseID` to `graph.RootID` (memoized/visited set):
  - `KindNode` / `KindMerge`: record all `allow_write` patterns of the ancestor, then continue to ancestor's `BaseID`.
  - `KindJoin`: continue to every `pid` in ancestor's `ParentIDs`.
  - `KindGate`: set `hasGateAncestor = true` (humans may introduce arbitrary files when approving a gate via intervention), then continue to ancestor's `BaseID`.
- Note for `KindMerge`: a merge node's workspace is checked out from `N.BaseID` (`CandidateIDs` are exposed only as read-only `.diff` files in the sibling `candidates/` directory), so ancestor reachability follows `N.BaseID`.

#### 4.2.2 Matching & Issue Classification

For every `node` / `merge` in `graph.Order` and every pattern `pat` in `n.Inputs`:
1. **Strict matching:** Test `plan.MatchAny([]string{pat}, p)` across `snapshotFiles`.
2. **If zero paths in `snapshotFiles` match `pat`:**
   - Check if `hasGateAncestor` is true OR any ancestor `allow_write` pattern `aw` satisfies `plan.PatternsMayOverlap(pat, aw)`.
   - If **yes**: skip (valid upstream-produced input; will be verified against exact `baseTree` at dispatch time).
   - If **no**: record a blocking **`MissingInput`** issue `(NodeID: n.ID, Pattern: pat)` classified by inspecting `snapshotFiles` and `WorktreeStatus` (in priority order):
     1. **`INPUT_ISSUE_KIND_DIRECTORY`**: `pat` has no glob wildcards (`*`, `?`, `[`) and `snapshotFiles` contains paths with prefix `pat + "/"`.
        - Detail: `input %q is a directory in the snapshot; use %q to match files inside it` (with `pat + "/**"`).
     2. **`INPUT_ISSUE_KIND_STAGED`**: `includeDirty == false` and any path in `status.StagedAdded` matches `pat`.
        - Detail: `input %q is missing from HEAD snapshot, but exists staged in your Git index (not committed); commit it (e.g. git commit --only -- %s) or run with --include-dirty`
     3. **`INPUT_ISSUE_KIND_UNTRACKED`**: `includeDirty == false` and any path in `status.Untracked` matches `pat`.
        - Detail: `input %q is missing from HEAD snapshot, but exists as an untracked file in your working tree; git add & commit it or run with --include-dirty`
     4. **`INPUT_ISSUE_KIND_IGNORED`**: any path in `status.Ignored` matches `pat` (regardless of `includeDirty`).
        - Detail: `input %q is missing from the snapshot because matching file(s) are ignored by .gitignore/.cartignore (even --include-dirty excludes ignored untracked files); force-track & commit them or remove the pattern from inputs`
     5. **`INPUT_ISSUE_KIND_ABSENT`**: no matching file exists in the snapshot or working tree (and if `pat` is a literal directory on disk with untracked/staged files inside, also note that `pat + "/**"` is required).
        - Detail: `input %q matches no files in the snapshot and no upstream node can create it`
3. **If at least one path in `snapshotFiles` matches `pat` AND `includeDirty == false`:**
   - Check whether any path in `status.Modified` matches `pat` (or any path in `status.StagedAdded` / `status.Untracked` matches a glob `pat` such as `docs/cart/**`).
   - If **yes**: record a non-blocking **`DirtyInput`** warning (`INPUT_ISSUE_KIND_MODIFIED`) listing matched dirty paths (up to 3 sample paths + `(+N more)`):
     - Detail: `input %q has uncommitted local changes (%s); HEAD version will be used unless committed or --include-dirty is enabled`
4. **Deterministic ordering:** Sort issues by `(graph.Order index of NodeID, Pattern)` and deduplicate identical `(NodeID, Pattern)` entries.

#### 4.2.3 Integration in `Orchestrator.StartRun`

In `cartd/internal/engine/orchestrator.go`:
1. After harness ack checks and `CaptureRoot(ctx, opts.IncludeDirty)` — and strictly **before** generating/persisting `EventPlanFrozen`:
   - List `rootFiles` via `snapStore.ListTreeFiles(ctx, rootTree)` and read `WorktreeStatus` (best-effort if working tree query fails, falling back to `ABSENT` classification so validation never silently skips).
   - Run the DAG-aware validator against `rootFiles`.
   - If `len(missing) > 0`, return a clear multi-line error summarizing every missing `(node_id, pattern)` with its diagnostic detail. Zero events are written to `CART_EVENTS`, zero runs are created in `CART_RUNS`, and zero executors are started.

#### 4.2.4 Pre-Dispatch Check in `Orchestrator.executeNodeCommand`

In `cartd/internal/engine/orchestrator.go`:
1. After resolving `baseTree` and persisting `EventAttemptStarted` — and strictly **before** `CreateOrphanBase`, `ProvisionWorktree`, or invoking `o.runner.Run`:
   - If `len(nodeIR.Inputs) > 0`:
     - List `baseFiles` via `snapStore.ListTreeFiles(ctx, baseTree)`.
     - Verify every `pat` in `nodeIR.Inputs` matches at least one path in `baseFiles` via `plan.MatchAny`.
     - If one or more patterns match zero files in `baseFiles`:
       - Emit `EventAttemptBlocked` with deterministic summary:
         `Pre-dispatch input check failed: required focus input(s) missing from base snapshot (<shortBaseTree>): <list of patterns (with directory hint if applicable)>. Intervene to add the missing file(s) or reject to replan.`
       - Return immediately (zero worktree created, zero executor process spawned, zero LLM tokens spent).
       - Node transitions to `StatusPausedBlocked` and run pauses cleanly via existing `Reduce` rules.

---

### 4.3 Protobuf & gRPC Contract (`proto/cart/v1/cart.proto`, `cartd/internal/rpc`)

Keep `EvalPlan` untouched and 100% pure. Add one read-only RPC to `CartService`:

```protobuf
service CartService {
  rpc EvalPlan(EvalPlanRequest) returns (EvalPlanResponse);
  rpc PreflightPlan(PreflightPlanRequest) returns (PreflightPlanResponse);
  // ... existing RPCs unchanged ...
}

enum InputIssueKind {
  INPUT_ISSUE_KIND_UNSPECIFIED = 0;
  INPUT_ISSUE_KIND_ABSENT = 1;
  INPUT_ISSUE_KIND_STAGED = 2;
  INPUT_ISSUE_KIND_UNTRACKED = 3;
  INPUT_ISSUE_KIND_IGNORED = 4;
  INPUT_ISSUE_KIND_DIRECTORY = 5;
  INPUT_ISSUE_KIND_MODIFIED = 6;
}

message InputIssue {
  string node_id = 1;
  string pattern = 2;
  InputIssueKind kind = 3;
  string detail = 4;
  repeated string matched_paths = 5;
}

message PreflightPlanRequest {
  string repo_dir = 1;
  string filename = 2;
  bytes source = 3;
  bool include_dirty = 4;
}

message PreflightPlanResponse {
  string graph_digest = 1;
  repeated InputIssue missing_inputs = 2;
  repeated InputIssue dirty_inputs = 3;
}
```

#### Server Behavior (`cartd/internal/rpc/server.go`)

- `PreflightPlan`:
  1. Validates `repo_dir` is non-empty (`codes.InvalidArgument` if empty).
  2. Evaluates plan via `plan.Eval(filename, req.GetSource(), plan.DefaultEvalOptions())` (`codes.InvalidArgument` on Starlark/DAG error).
  3. Calls `s.deps.Orchestrator.PreflightPlan(ctx, req.GetRepoDir(), g, req.GetIncludeDirty())` (`codes.FailedPrecondition` on invalid Git repo / unresolvable `HEAD`).
  4. Returns `PreflightPlanResponse` with `graph_digest`, `missing_inputs`, and `dirty_inputs`.
- Regenerate/update `cartd/gen/proto/go/cart/v1/cart.pb.go` and `cart_grpc.pb.go` cleanly in sync with `proto/cart/v1/cart.proto` (without modifying `go.mod`/`go.sum`).

---

### 4.4 Prompt Update (`cartd/internal/plan/planner_prompt.go`)

Update `BuildAnalysisPrompt`:
- Replace the generic `git commit` instruction with explicit single-file `--only` guidance:
  `git add -- <spec> && git commit --only -m "docs(cart): add spec <basename>" -- <spec>`
  so an analysis agent never sweeps unrelated already-staged files into the spec commit.
- Keep `BuildAnalysisPrompt` pure and deterministic.

---

### 4.5 Spec Git Status & Auto-Commit in `ModalSpecReview` (`cartd/internal/tui`)

#### 4.5.1 Spec Git Status Classification

Add a small local Git helper in `cartd/internal/tui` (invoking `git -C <repoDir>` with `GIT_TERMINAL_PROMPT=0` and `-c core.hooksPath=/dev/null` for read-only queries; standard git commit hooks remain enabled on user-triggered commits, or see below):

States (`SpecGitStatus`):
- `SpecGitUnknown` (e.g., `CART_REMOTE` mode or before load)
- `SpecGitNotRepo` (`repoDir` is not inside a Git working tree)
- `SpecGitOutsideRepo` (resolved spec path is outside `repoDir`)
- `SpecGitCommitted` (tracked in `HEAD` and clean in both index and working tree)
- `SpecGitStaged` (new file staged in index `A `, or staged edits)
- `SpecGitUntracked` (`??`, not tracked in `HEAD`, not ignored)
- `SpecGitModified` (tracked in `HEAD`, modified in working tree/index)
- `SpecGitIgnored` (`!!`, ignored by `.gitignore`)

Checked inside `loadSpecFileCmd` (when `!isRemote`), so status is fresh both on initial analysis exit and after returning from `$EDITOR` (`e`).

#### 4.5.2 `ModalSpecReview` Rendering & Key Handling

- Display a single compact Git status line below the title when `!m.cfg.IsRemote`:
  - `SpecGitCommitted`: muted `Git: committed`
  - `SpecGitStaged`: warning `Git: staged (not committed) — pressing Enter will auto-commit this spec`
  - `SpecGitUntracked`: warning `Git: untracked — pressing Enter will auto-commit this spec`
  - `SpecGitModified`: warning `Git: modified (uncommitted) — pressing Enter will auto-commit this spec`
  - `SpecGitIgnored`: warning `Git: ignored by .gitignore — clean HEAD runs will not see this spec`
  - `SpecGitOutsideRepo`: warning `Git: outside repository — runs will not see this spec`
  - `SpecGitNotRepo`: omitted (keeps non-Git test repos clean)
- Footer label:
  - When `SpecGitStaged`, `SpecGitUntracked`, or `SpecGitModified`:
    `Enter: Commit & Proceed to Plan  •  e: Edit in $EDITOR  •  s: Re-open Analysis  •  Esc: close`
  - Otherwise:
    `Enter: Proceed to Plan  •  e: Edit in $EDITOR  •  s: Re-open Analysis  •  Esc: close`
- Pressing `Enter` in `ModalSpecReview` (when spec loaded and non-empty and not remote):
  - If status is `SpecGitCommitted`, `SpecGitNotRepo`, `SpecGitOutsideRepo`, `SpecGitIgnored`, or `SpecGitUnknown`:
    - Proceed immediately and synchronously to `m.openPlanModal(specPath)` (preserving existing synchronous behavior in non-Git unit tests).
  - If status is `SpecGitStaged`, `SpecGitUntracked`, or `SpecGitModified`:
    - Dispatch `commitSpecFileCmd(m.cfg.RepoDir, specPath, status)`:
      1. Compute repo-relative path `relPath` (rejecting paths outside `repoDir`).
      2. Run `git -C <repoDir> add -- <relPath>` (with `GIT_TERMINAL_PROMPT=0`).
      3. Choose deterministic commit message:
         - If `status == SpecGitModified` (already tracked in `HEAD`): `docs(cart): update spec <basename>`
         - Otherwise (`untracked` / `staged`): `docs(cart): add spec <basename>`
      4. Resolve commit identity without modifying Git config:
         - Check whether both `user.name` and `user.email` are configured (`git -C <repoDir> config --get user.name` and `user.email`, or already set in `GIT_AUTHOR_*`/`GIT_COMMITTER_*` environment variables).
         - If configured, use the user's native Git identity verbatim.
         - If either name or email is unset/empty, inject fallback environment variables `GIT_AUTHOR_NAME=cart:spec`, `GIT_AUTHOR_EMAIL=cart@local`, `GIT_COMMITTER_NAME=cart:spec`, `GIT_COMMITTER_EMAIL=cart@local` (matching `snapshot.Store.commitTreeLocked` conventions) on the `git commit` subprocess only, without mutating `.git/config`.
      5. Run `git -C <repoDir> commit --only -m <msg> -- <relPath>` (with `GIT_TERMINAL_PROMPT=0` and fallback identity env only when needed).
         - `--only` guarantees that any unrelated staged files in the user's index are **not** included in this commit and remain safely staged in the index!
    - On `specCommittedMsg`:
      - **If `err != nil`**: **stay in `ModalSpecReview`**, set error status banner (`Auto-commit spec failed: <err>`), and re-check status so the user can fix the Git issue (e.g., failing pre-commit hook or index lock) and retry `Enter`.
      - **If `err == nil`**: update status message (`Committed spec <relPath>`), mark `specGitStatus = SpecGitCommitted`, and call `m.openPlanModal(specPath)`.

---

### 4.6 Live Pre-Flight UX in `ModalPlanReview` (`cartd/internal/tui`)

1. **Triggering `PreflightPlan`:**
   - Whenever `ModalPlanReview` receives a successful `planEvalMsg`, immediately dispatch `preflightPlanCmd(m.client, m.cfg.RepoDir, m.planReviewPath, m.planReviewSource, m.planIncludeDirty)` tagged with a monotonic request sequence (`planPreflightSeq`) so stale out-of-order responses are dropped.
   - Pressing `[d]` (`include-dirty` toggle) flips `m.planIncludeDirty` and immediately dispatches a new `preflightPlanCmd` with the updated `include_dirty`.
   - Pressing `[r]` explicitly re-runs `preflightPlanCmd` (so after committing a file in another terminal, the user presses `r` to clear the block).
2. **Rendering inside `ModalPlanReview`:**
   - Reserve vertical space cleanly in `ModalPlanReview` (clamping preview lines so layout never overflows small terminals).
   - If pre-flight is loading: muted line `Pre-flight: checking inputs...`
   - If pre-flight RPC failed: error line `Pre-flight check failed: <err> (press [r] to retry)`
   - If `len(missing_inputs) > 0`:
     - Render an error block showing up to 4 missing items (`• <node_id>: <detail>`) plus `... (+N more)` if longer.
     - Footer shows `r: Re-check  •  d: Toggle include-dirty  •  e: Edit in $EDITOR  •  p: Re-open Planner  •  Esc: close` (with `Enter` omitted/muted as blocked).
   - Else if `len(dirty_inputs) > 0` (non-blocking warnings):
     - Render a warning block showing up to 3 modified-input warnings (`! <node_id>: <detail>`) plus `... (+N more)`.
     - Footer shows `Enter: Approve & Run  •  r: Re-check  •  e: Edit in $EDITOR  •  p: Re-open Planner  •  Esc: close`.
   - Else (clean):
     - Standard footer with `r: Re-check` available.
3. **`Enter` guard (Option B):**
   - While `m.planPreflightLoading` is true or `m.planPreflightErr != ""` or `len(m.planPreflight.GetMissingInputs()) > 0`:
     - Pressing `Enter` does **not** call `ApproveAndStartRun`; instead it sets an inline status error in the modal:
       - If missing inputs: `"Cannot start run: resolve missing inputs first (commit & press [r] to re-check, or toggle [d] include-dirty)."`
       - If still checking: `"Pre-flight check still running; wait a moment."`
       - If pre-flight RPC failed: `"Pre-flight check failed; press [r] to retry."`
   - Note: `StartRun` on `cartd` still performs the authoritative check regardless of client state.

---

### 4.7 CLI Updates (`cartd/cmd/cart/main.go`)

1. **`cart analyze`:**
   - After `attachSession` returns (when `os.Getenv("CART_REMOTE") == ""` and `targetSpec != ""`):
     - Inspect the spec file's Git status locally (if the file exists on disk inside a Git repo).
     - If uncommitted (`staged`, `untracked`, `modified`, or `ignored`), print a clear stderr note without mutating Git state:
       - e.g. `note: spec %q is %s (not committed to HEAD); commit it (e.g. git add -- %s && git commit --only -m "docs(cart): add spec %s" -- %s) or pass --include-dirty when running a plan`
2. **`cart run`:**
   - After `EvalPlan` succeeds, call `client.PreflightPlan(ctx, &cartv1.PreflightPlanRequest{RepoDir: targetRepo, Filename: ..., Source: src, IncludeDirty: *includeDirty})`.
   - Print any `dirty_inputs` warnings to `stderr` (in both preview and `--approve` modes).
   - Print any `missing_inputs` errors to `stderr`:
     - In preview mode (without `--approve`): print the missing inputs clearly and exit non-zero (exit code 1) so scripting/CI catches missing inputs even before `--approve`!
     - In `--approve` mode: proceed to `ApproveAndStartRun` (or fail fast directly via `ApproveAndStartRun` / `PreflightPlan`) and exit non-zero with the exact missing-input diagnostics.

---

## 5. Affected Files & Interfaces

| File | Responsibility |
| --- | --- |
| `proto/cart/v1/cart.proto` | Add `PreflightPlan` RPC, `InputIssueKind`, `InputIssue`, `PreflightPlanRequest`, `PreflightPlanResponse`. |
| `cartd/gen/proto/go/cart/v1/cart.pb.go` | Regenerated/updated protobuf message & descriptor stubs. |
| `cartd/gen/proto/go/cart/v1/cart_grpc.pb.go` | Regenerated/updated gRPC client/server stubs for `PreflightPlan`. |
| `cartd/internal/plan/planner_prompt.go` | Tighten `BuildAnalysisPrompt` to instruct `git commit --only -m ... -- <spec>`. |
| `cartd/internal/plan/planner_prompt_test.go` | Update/add prompt assertions for `--only` commit instruction. |
| `cartd/internal/snapshot/store.go` | Add `ListTreeFiles`, `WorktreeStatus`, and read-only `ListPreflightFiles` (honoring `.gitignore` and trusted `.cartignore`). |
| `cartd/internal/snapshot/store_test.go` | Unit/integration tests for `ListTreeFiles`, `ListPreflightFiles` (staged, untracked, modified, ignored, `.cartignore`, renames, clean HEAD vs `include_dirty=true` parity with `CaptureRoot`). |
| `cartd/internal/engine/preflight.go` *(new)* | DAG ancestor closure, `ValidateGraphInputs`, `PreflightPlan`, and diagnostic formatting. |
| `cartd/internal/engine/orchestrator.go` | Call pre-flight validation in `StartRun` before `EventPlanFrozen`; add pre-dispatch `baseTree` `inputs` check in `executeNodeCommand`; expose `PreflightPlan`. |
| `cartd/internal/engine/orchestrator_test.go` | Unit/integration tests for DAG-aware `StartRun` rejection, staged/untracked/ignored/directory/modified diagnostics, upstream-created inputs allowed, `gate` ancestor handling, and pre-dispatch `EventAttemptBlocked` with zero executor calls. |
| `cartd/internal/rpc/server.go` | Implement `PreflightPlan` RPC and map `InputIssue` proto messages. |
| `cartd/internal/rpc/rpc_test.go` | gRPC tests for `PreflightPlan` (`include_dirty=false` vs `true`) and `ApproveAndStartRun` fail-fast on missing inputs. |
| `cartd/internal/tui/spec_git.go` *(new)* | Local Git status detection and safe single-file `git add -- <rel> && git commit --only -m <msg> -- <rel>` helper. |
| `cartd/internal/tui/types.go`, `commands.go`, `model.go`, `view.go` | `ModalSpecReview` Git status & auto-commit on `Enter`; `ModalPlanReview` live `PreflightPlan` panel, `[d]`/`[r]` re-check, disabled `Enter` while `missing_inputs` is non-empty. |
| `cartd/internal/tui/model_test.go` | TUI tests for `ModalSpecReview` auto-commit (new/staged/modified, unrelated staged file preserved, commit failure stays in modal, non-Git repo proceeds synchronously) and `ModalPlanReview` (blocking missing inputs, `Enter` disabled, `[d]`/`[r]` clearing block, dirty warnings non-blocking, stale pre-flight response dropped). |
| `cartd/cmd/cart/main.go` | `cart analyze` uncommitted-spec stderr reminder; `cart run` `PreflightPlan` display & exit code. |
| `cartd/e2e_test.go` | End-to-end tests covering: (1) staged-not-committed spec failing fast in `cart run` with actionable diagnostic and passing after `--include-dirty` or commit; (2) full TUI `Analyze -> SpecReview [Enter auto-commit] -> Plan -> PlanReview [Preflight clean] -> Approve & Run` succeeding with `include_dirty=false` while preserving an unrelated staged file. |

---

## 6. Edge Cases & Constraints

1. **Unrelated staged files during `ModalSpecReview` auto-commit:** MUST use `git commit --only -m <msg> -- <relPath>` (never plain `git commit`) so any unrelated file the user previously ran `git add` on remains staged and is NOT committed.
2. **Staged + also modified on disk (`AM` or `MM` in `git status --porcelain`):** Running `git add -- <relPath>` before `git commit --only -- <relPath>` ensures the latest on-disk content of the spec (including `$EDITOR` tweaks) is what gets committed.
3. **Empty `inputs=[]`:** Always valid (zero checks fail).
4. **Upstream-created files & parallel joins:** A Stage 2+ node with `inputs=["cartd/internal/adr/**"]` downstream of an ancestor whose `allow_write=["cartd/internal/adr/**"]` MUST pass `StartRun` pre-flight, and if the ancestor finishes without actually creating any file matching `cartd/internal/adr/**`, the Stage 2+ node MUST fail deterministically at pre-dispatch (`EventAttemptBlocked`) without invoking the executor.
5. **Gate ancestors:** Because a human can add arbitrary files while approving a `gate`, `StartRun` treats any `gate` ancestor as potentially producing missing inputs (deferring exact verification to the post-gate pre-dispatch `baseTree` check).
6. **Merge nodes:** Workspace comes from `BaseID`; ancestor write-scope closure follows `BaseID` (and `ParentIDs` of any `join` ancestors), NOT `CandidateIDs`.
7. **Renamed files in `git status -z`:** NUL-delimited `R ` / `C ` entries emit two NUL-terminated path strings (`dest\0src\0`); parser MUST consume both so subsequent status entries are never misaligned.
8. **Ignored files under `include_dirty=true`:** Files matched by `.gitignore` or trusted `.cartignore` are excluded by `CaptureRoot(ctx, true)`; `PreflightPlan` and `StartRun` MUST still report `INPUT_ISSUE_KIND_IGNORED` even when `include_dirty=true`.
9. **Literal directory path in `inputs` (e.g., `"docs/cart"`):** Strict `plan.MatchAny` semantics apply (does not match `"docs/cart/foo.md"`), and the diagnostic explicitly suggests `"docs/cart/**"`.
10. **Non-ASCII / spaced filenames:** Always use `-z` flags on `git ls-tree` and `git status` and `--` path separators before path arguments.
11. **`CART_REMOTE` mode:** `PreflightPlan` executes on `cartd` over gRPC, so `ModalPlanReview` and `cart run` display full pre-flight diagnostics in remote mode too; `ModalSpecReview` remains disabled in remote mode per existing guard.
12. **Stale async TUI responses:** `ModalPlanReview` tags every `preflightPlanCmd` with a monotonic sequence number and drops responses whose sequence or `include_dirty` no longer matches current modal state.
13. **Zero mutation during `PreflightPlan`:** Calling `PreflightPlan` repeatedly (e.g., toggling `[d]` ten times) MUST NOT modify `.git/index`, working tree files, or create commits/refs in `bareDir`.
14. **Missing Git `user.name`/`user.email` during `ModalSpecReview` auto-commit:** When `user.name` or `user.email` is unset in Git config and env, `ModalSpecReview` auto-commit MUST fall back to `cart:spec <cart@local>` on the commit subprocess without modifying `.git/config`; when configured, it MUST preserve the user's configured identity.

---

## 7. Objective Verification & Oracle Criteria

All checks MUST run with `CGO_ENABLED=0` and `-mod=readonly` (`cartd/go.mod` and `cartd/go.sum` byte-identical):

1. **Build & Vet:**
   - `cd cartd && CGO_ENABLED=0 go build -mod=readonly ./...`
   - `cd cartd && CGO_ENABLED=0 go vet -mod=readonly ./...`
2. **Proto Roundtrip & Contract Check:**
   - Verify `PreflightPlan` method exists on `CartService_ServiceDesc` and `PreflightPlanRequest`, `PreflightPlanResponse`, `InputIssue`, and `InputIssueKind` enum values marshal/unmarshal cleanly via `proto.Equal`.
3. **Unit & Race Tests (all packages):**
   - `cd cartd && CGO_ENABLED=0 go test -mod=readonly -count=1 ./...`
   - `cd cartd && go test -mod=readonly -race -count=1 ./internal/plan ./internal/snapshot ./internal/engine ./internal/rpc ./internal/tui`
4. **Required Specific Test Coverage:**
   - **Snapshot (`internal/snapshot`):**
     - `ListPreflightFiles` parity with `CaptureRoot` for both `includeDirty=false` and `includeDirty=true` across staged-added, untracked, modified, deleted, `.gitignore`d, `.cartignore`d, and renamed files.
     - Zero mutation check: `git rev-parse HEAD`, `.git/index` checksum, and `bareDir` ref list unchanged after `ListPreflightFiles`.
   - **Engine (`internal/engine`):**
     - `StartRun` fails fast before `EventPlanFrozen` (zero runs created, zero executor calls) when an input is staged-not-committed, untracked, ignored, absent, or a bare directory; error includes exact cause and remedy.
     - `StartRun` succeeds when `include_dirty=true` for staged/untracked inputs, and still fails when `include_dirty=true` for `.gitignore`d/`.cartignore`d inputs.
     - `StartRun` allows downstream inputs covered by an ancestor `node`/`merge` `allow_write` or a `gate` ancestor.
     - `executeNodeCommand` emits `EventAttemptBlocked` with zero executor invocations if an upstream node succeeds without creating a file required by a downstream node's `inputs`.
     - `PreflightPlan` reports `dirty_inputs` warning (non-blocking) when an input exists in `HEAD` and is modified locally with `include_dirty=false`, and clears the warning when `include_dirty=true`.
   - **RPC (`internal/rpc`):**
     - `PreflightPlan` returns structured `missing_inputs` and `dirty_inputs` over gRPC, leaves `EvalPlan` pure, and `ApproveAndStartRun` fails with `codes.FailedPrecondition` on missing inputs.
   - **TUI (`internal/tui`):**
     - `ModalSpecReview` displays Git status, auto-commits **only** the spec file on `Enter` while leaving an unrelated staged file staged in `.git/index`, preserves configured `user.name`/`user.email` when set, falls back to `cart:spec <cart@local>` without editing `.git/config` when unset, and stays in `ModalSpecReview` with an error banner when `git commit` fails (e.g., failing hook).
     - `ModalSpecReview` still proceeds synchronously on `Enter` in non-Git directories and when spec is already committed.
     - `ModalPlanReview` displays `missing_inputs`, blocks `Enter` locally while missing inputs exist, re-runs `PreflightPlan` on `[d]` and `[r]`, allows `Enter` once resolved (including when only non-blocking `dirty_inputs` warnings remain), and drops out-of-order pre-flight responses.
   - **End-to-End (`e2e_test.go`):**
     - Repro regression: plan referencing a staged-but-uncommitted `docs/cart/*-spec.md` fails fast in `cart run --approve` with zero executor runs and a clear staged-file diagnostic; passes with `--include-dirty` or after committing.
     - Full TUI flow: `Analyze -> SpecReview [Enter auto-commits spec only, preserving unrelated staged file] -> Plan -> PlanReview [Preflight clean] -> Approve & Run` completes with `include_dirty=false`.
     - CLI `cart analyze` prints uncommitted-spec stderr note when the mock analysis script writes a spec without committing it.
