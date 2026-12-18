# Specification: Fix Flag Ordering in `cartd/bin/actualize-initial-adrs.sh`

- **Date:** 2026-12-18
- **Status:** Approved
- **Target File:** `docs/cart/2026-12-18-cart-git-main-cartd-bin-actualize-initial-adrs-spec.md`

---

## 1. Problem & Root Cause

Running the local bootstrap helper `./cartd/bin/actualize-initial-adrs.sh` fails at the first approval transition:

```text
==> Validating docs/adr/
OK: 15 ADRs validated
==> Checking initial ADR set
==> Approving
error: usage: cart adr approve [--commit] [--repo <dir>] <id>
```

### Root Cause

1. In `cartd/bin/actualize-initial-adrs.sh` (lines 71–73), the `cart_adr` wrapper appends `--repo "$REPO"` **after** all arguments:
   ```bash
   cart_adr() {
     "$CART" adr "$@" --repo "$REPO"
   }
   ```
   - For zero-argument subcommands (`validate`, `list`), this produces `cart adr validate --repo "$REPO"` and `cart adr list --repo "$REPO"`, which succeed.
   - For positional subcommands (`approve "$id"`, `implement "$id"`), this produces `cart adr approve "$id" --repo "$REPO"`, placing `--repo` **after** the positional `<id>`.
2. `cartd/cmd/cart/main.go` parses subcommand flags with Go's standard library `flag.FlagSet.Parse`, which stops scanning flags at the first non-flag argument. As a result, `runCmdADRTransition` sees `fs.NArg() == 3` instead of `1` and exits with code `2` and the usage error above.
3. The `DRY_RUN=1` preview branch in `run_transition()` (line 85) has the same wrong argument ordering:
   ```bash
   echo "[dry-run] $CART adr $verb $id --repo $REPO"
   ```

---

## 2. Decisions (Agreed During Analysis)

| Decision Area | Selected | Alternatives Rejected & Why |
| --- | --- | --- |
| **Fix scope** | **Fix `cartd/bin/actualize-initial-adrs.sh` only**; keep Go's standard `flag` ordering in `cartd/cmd/cart/main.go` unchanged. | Supporting GNU-style interspersed flags in `cartd/cmd/cart/main.go` (across all subcommands or `cart adr` only) was explicitly rejected to keep CLI flag parsing unchanged. |
| **Tracking & execution model** | **Keep `cartd/bin/actualize-initial-adrs.sh` untracked** under gitignored `cartd/bin/` and apply the fix manually outside `cart run`. | Moving the script to a tracked path (e.g., `scripts/`) would reverse the "never committed" decision in `docs/cart/2026-12-18-create-initial-adr-that-describes-implemented-spec.md` for a one-off bootstrap helper. |

---

## 3. Scope

### 3.1 In Scope

Update only the untracked local helper script `cartd/bin/actualize-initial-adrs.sh` in two places:

1. **`cart_adr()` (lines 71–73):** place `--repo "$REPO"` immediately after the `adr` subcommand and before any positional arguments:
   ```bash
   cart_adr() {
     local sub="$1"
     shift
     "$CART" adr "$sub" --repo "$REPO" "$@"
   }
   ```
2. **`run_transition()` dry-run preview (line 85):** match the corrected CLI invocation order so copy-pasted dry-run commands are valid:
   ```bash
   if [[ "$DRY_RUN" == "1" ]]; then
     echo "[dry-run] $CART adr $verb --repo $REPO $id"
   else
     cart_adr "$verb" "$id"
   fi
   ```

### 3.2 Non-Goals

- **No changes to tracked repository code:** `cartd/cmd/cart/main.go`, `cartd/cmd/cart/main_test.go`, `cartd/internal/**`, `proto/**`, `go.mod`, and `go.sum` remain untouched.
- **No changes to `.gitignore`:** `cartd/bin/` stays gitignored and `cartd/bin/actualize-initial-adrs.sh` stays untracked.
- **No `cart plan` / `cart run` required:** because `cartd/bin/actualize-initial-adrs.sh` is gitignored, `cart run` snapshots (even with `--include-dirty`) cannot see or edit it. The 2-site edit is applied directly to the local file.
- **No refactoring of other script logic:** preflight checks, `status_of()`, idempotency behavior, `DRY_RUN` semantics, and no-commit policy remain unchanged.
- **No edits to historical documents:** `docs/cart/2026-12-18-create-initial-adr-that-describes-implemented-spec.md` and `docs/superpowers/**` remain immutable.

---

## 4. Affected Files & Interfaces

- **Modified locally (untracked, gitignored):** `cartd/bin/actualize-initial-adrs.sh`
  - `cart_adr()` invocation contract: first argument MUST be a `cart adr` subcommand (`validate`, `list`, `approve`, `implement`); remaining arguments follow `--repo "$REPO"`.
  - `run_transition()` dry-run stdout format: `[dry-run] <cart-bin> adr <verb> --repo <repo> <id>`.
- **Tracked files modified by this fix:** none (this specification file only).
- **Downstream files mutated when the human runs the fixed script:** the 15 ADR files under `docs/adr/` (status transitions `proposed -> approved` for all 15, then `approved -> implemented` for #1–#12, with `approved_at` / `implemented_at` frontmatter timestamps written by `cartd`), left uncommitted in the working tree for human review and manual commit.

---

## 5. Edge Cases & Constraints

- **All `cart_adr` call sites remain valid:**
  - `cart_adr validate` -> `"$CART" adr validate --repo "$REPO"`
  - `cart_adr list` -> `"$CART" adr list --repo "$REPO"`
  - `cart_adr approve "$id"` -> `"$CART" adr approve --repo "$REPO" "$id"`
  - `cart_adr implement "$id"` -> `"$CART" adr implement --repo "$REPO" "$id"`
- **Whitespace in `$REPO` or `$CART`:** `"$CART"`, `"$sub"`, `"$REPO"`, and `"$@"` are double-quoted in `cart_adr()`, so paths containing spaces are passed safely as single argv tokens.
- **Empty call guard:** under `set -euo pipefail`, calling `cart_adr` with no arguments fails fast via unbound `$1` instead of invoking `cart adr --repo ...`.
- **Idempotency preserved:** ADRs already at `approved` skip `approve`; ADRs already at `implemented` skip both `approve` and `implement`; planned ADRs (#13–#15) already at `implemented` still fail preflight before any file is modified.
- **No automatic Git commits:** the script never passes `--commit` to `cart adr approve|implement`.

---

## 6. Objective Verification Criteria

After applying the 2-site edit to `cartd/bin/actualize-initial-adrs.sh`:

1. **Shell syntax check:**
   ```bash
   bash -n cartd/bin/actualize-initial-adrs.sh
   ```
   Exits `0`.
2. **Dry-run check (non-mutating):**
   ```bash
   DRY_RUN=1 ./cartd/bin/actualize-initial-adrs.sh
   ```
   - Exits `0` and prints `Dry run complete; nothing was modified.`.
   - Every `[dry-run]` line places `--repo <repo>` **before** `<id>`.
   - `grep -c '^status: proposed$' docs/adr/*.md` still totals `15`.
3. **Actual promotion run:**
   ```bash
   ./cartd/bin/actualize-initial-adrs.sh
   ```
   - Exits `0` and ends with `OK: 12 implemented, 3 approved.`.
4. **Idempotency re-run:**
   ```bash
   ./cartd/bin/actualize-initial-adrs.sh
   ```
   - Exits `0`, skips all `approve` and `implement` transitions, and still ends with `OK: 12 implemented, 3 approved.`.
5. **Daemon-verified ADR state:**
   ```bash
   ./cartd/bin/cart adr validate --repo /home/blackcat/src/cart
   ./cartd/bin/cart adr list --repo /home/blackcat/src/cart --status implemented
   ./cartd/bin/cart adr list --repo /home/blackcat/src/cart --status approved
   ./cartd/bin/cart adr list --repo /home/blackcat/src/cart --status proposed
   ```
   - `validate` exits `0` (`OK: 15 ADRs validated`).
   - `--status implemented` lists exactly the 12 current-state ADRs (#1–#12).
   - `--status approved` lists exactly the 3 planned ADRs (#13–#15).
   - `--status proposed` lists 0 ADRs (header line only).
6. **Repository cleanliness:**
   - `git status --porcelain -- cartd/bin/actualize-initial-adrs.sh` produces no output (script remains untracked/ignored).
   - `git diff -- cartd/` produces no output (no tracked Go/code files modified).
