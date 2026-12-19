# Specification: Rename TUI ADR "Propose" Action Labels to "New ADR"

- **Date:** 2026-12-19
- **Status:** Approved
- **Target File:** `docs/cart/2026-12-19-lets-add-to-tui-option-to-brainstorm-new-adr-spec.md`
- **Related ADRs:** `2026-12-18-adr-lifecycle-and-enforcement`, `2026-12-18-interactive-pty-workflows-and-tui`, `2026-12-18-documentation-conventions`

---

## 1. Goal & Motivation

`cart tui` already supports interactively brainstorming and drafting a new Architecture Decision Record (ADR) via `A:ADRs` (`ModalADRs`) → `n` (`ModalADRPropose`) → `StartPTY(PTY_KIND_ADR_PROPOSE)` → `ModalADRReview`. However, labeling that action **`propose`** (`n: propose`, `Propose New ADR`, `Propose harness:`, `launch ADR propose PTY`) made it easy to overlook when looking for a way to create or brainstorm a new ADR.

This change renames the user-facing TUI action labels (and corresponding `README.md` TUI reference text) from **"Propose"** to **"New ADR"** for clarity and discoverability, while keeping the entry point grouped inside `A:ADRs` and leaving all CLI commands, gRPC/Protobuf contracts, daemon prompts, and ADR lifecycle statuses unchanged.

---

## 2. Decisions & Approaches

### 2.1 Requirements & Design Decisions (Agreed During Analysis)

| Decision Area | Selected | Alternatives Rejected & Why |
| --- | --- | --- |
| **Workflow architecture** | Reuse the existing `A:ADRs` → `n` → `StartPTY(PTY_KIND_ADR_PROPOSE)` interactive flow. | Adding a separate "Brainstorm ADR" PTY kind or mode duplicates existing functionality and would violate the closed 5-kind PTY enum in `2026-12-18-interactive-pty-workflows-and-tui`. |
| **TUI entry point** | Keep the action inside `A:ADRs` (`ModalADRs`) on hotkey `n`; rename only its user-facing labels to "New ADR". | Adding a new top-level main-screen shortcut (e.g., `N`) crowds an already 14-item main footer and introduces modal-return divergence on `Esc`. |
| **Scope of rename** | User-facing TUI strings (`cartd/internal/tui/view.go`, `cartd/internal/tui/model.go`), TUI tests (`cartd/internal/tui/model_test.go`), and `README.md` TUI reference lines only. | Renaming the `cart adr propose` CLI subcommand, `PTY_KIND_ADR_PROPOSE` proto enum, or `proposed` ADR status would break documented contracts in implemented ADRs (`2026-12-18-adr-lifecycle-and-enforcement`, `2026-12-18-interactive-pty-workflows-and-tui`). Renaming internal Go symbols adds unnecessary churn. |

---

## 3. Scope

### 3.1 In Scope

1. Update user-facing TUI labels, empty-state hint, and status/error notices for starting a new ADR in `cartd/internal/tui/view.go` and `cartd/internal/tui/model.go`.
2. Update and expand unit tests in `cartd/internal/tui/model_test.go` to verify the renamed strings, remote-mode notice, PTY error notices, and clean rendering across narrow and wide terminal dimensions.
3. Update the `cart tui` reference table and remote-mode callout in `README.md` to match the updated TUI labels.

### 3.2 Non-Goals & Constraints

- **No new main-screen shortcut:** Do NOT modify the main screen footer, status banner, or `handleMainKey` bindings.
- **No CLI changes:** `cart adr propose` and `cartd/cmd/cart/main.go` (plus `cartd/cmd/cart/main_test.go`) MUST remain unchanged.
- **No Protobuf/gRPC or daemon changes:** `proto/cart/v1/cart.proto`, `PTY_KIND_ADR_PROPOSE`, `cartd/internal/rpc/server.go`, and `cartd/internal/plan/planner_prompt.go` (`BuildADRProposePrompt`) MUST remain unchanged.
- **No ADR status terminology changes:** The `proposed` lifecycle state, `[PROPOSED]` badge, and lifecycle error messages (`"only proposed ADRs can be approved"`) MUST remain unchanged.
- **No internal Go identifier renames:** Keep `ModalADRPropose`, `openADRProposeModal`, `adrProposeFocusField`, `startADRProposePTYCmd`, `adrProposePTYStartedMsg`, `adrProposePTYExitedMsg`, etc. as-is so internal code stays aligned with `PTY_KIND_ADR_PROPOSE`.
- **No ADR or prior-spec edits:** Do NOT create or modify files under `docs/adr/` or any prior specs under `docs/cart/`.
- **Pure-Go build constraint:** Preserve `CGO_ENABLED=0` static builds with no new dependencies.

---

## 4. Exact Interface & Copy Changes

### 4.1 `cartd/internal/tui/view.go`

| Location | Current String | Replacement String |
| --- | --- | --- |
| `ModalADRs` footer | `"↑/↓: select  •  Enter: view  •  n: propose  •  a: approve  •  i: implement  •  c: commit  •  r: refresh  •  Esc: close"` | `"↑/↓: select  •  Enter: view  •  n: new ADR  •  a: approve  •  i: implement  •  c: commit  •  r: refresh  •  Esc: close"` |
| `ModalADRs` empty state (local mode) | `"(no ADRs yet — press 'n' to propose one)"` | `"(no ADRs yet — press 'n' to create a new ADR)"` |
| `ModalADRPropose` title | `"Propose New ADR (StartPTY ADR_PROPOSE)"` | `"New ADR (StartPTY ADR_PROPOSE)"` |
| `ModalADRPropose` field 3 label (unfocused) | `"  Propose harness:         "` | `"  ADR harness:             "` |
| `ModalADRPropose` field 3 label (focused) | `"▸ Propose harness:         "` | `"▸ ADR harness:             "` |
| `ModalADRPropose` footer | `"Tab/↑/↓: field  •  ←/→: choice  •  Space: toggle ADR  •  Enter: launch ADR propose PTY  •  Esc: cancel"` | `"Tab/↑/↓: field  •  ←/→: choice  •  Space: toggle ADR  •  Enter: launch New ADR PTY  •  Esc: cancel"` |

Notes:
- `"  ADR harness:             "` and `"▸ ADR harness:             "` maintain 27-character width alignment with `"  Topic / title (optional):"` and `"  ADR file path:           "`.
- Remote-mode empty state in `ModalADRs` (`"(no ADRs found)"`) remains unchanged.
- All keybindings (`n`, `a`, `i`, `c`, `r`, `Enter`, `Esc`, `Tab`/`Shift+Tab`, `↑`/`↓`, `←`/`→`, `Space`) and modal transitions remain identical.

### 4.2 `cartd/internal/tui/model.go`

| Location | Current String | Replacement String |
| --- | --- | --- |
| `ModalADRs` `'n'` remote-mode guard | `"Remote mode (CART_REMOTE): proposing a new ADR via local PTY is disabled."` | `"Remote mode (CART_REMOTE): creating a new ADR via local PTY is disabled."` |
| `adrProposePTYStartedMsg` error status | `"Start ADR propose PTY failed: "+msg.err.Error()` | `"Start New ADR PTY failed: "+msg.err.Error()` |
| `adrProposePTYExitedMsg` error status | `"ADR propose PTY error: "+msg.err.Error()` | `"New ADR PTY error: "+msg.err.Error()` |

### 4.3 `README.md`

- In the `cart tui` workflow table row for **ADRs (`A:ADRs`)**: update the `n` action description from `propose a new \`proposed\` ADR interactively (\`n\`)` to `create a new \`proposed\` ADR interactively (\`n: new ADR\`)`.
- In the **Remote mode (`CART_REMOTE`)** callout under `cart tui`: update `ADR \`n: Propose\`/\`e: Edit\`` to `ADR \`n: new ADR\`/\`e: Edit\``.
- Leave the **Headless CLI Workflow** section (`cart adr propose`) unchanged.

### 4.4 `cartd/internal/tui/model_test.go`

- Update `TestModelADRModalsRenderCleanlyAtZeroAndNarrowSizes`:
  - Assert `ModalADRPropose` renders `"New ADR"` and does NOT render `"Propose New ADR"` across all tested terminal sizes (`{0,0}`, `{40,16}`, `{60,18}`, `{80,24}`, `{140,40}`), and verify `ModalADRs` still stays within vertical height bounds (`gotLines <= sz[1]`) after the footer text grows by 1 character (`n: propose` → `n: new ADR`).
- Add/extend unit assertions covering:
  - `ModalADRs` footer displays `n: new ADR` (and not `n: propose`), and local empty state displays `(no ADRs yet — press 'n' to create a new ADR)`.
  - `ModalADRPropose` at standard width (e.g., `120x34`) displays `"New ADR (StartPTY ADR_PROPOSE)"`, `"ADR harness:"`, and `"Enter: launch New ADR PTY"`, and does not display `"Propose New ADR"`, `"Propose harness:"`, or `"launch ADR propose PTY"`.
  - Remote-mode `'n'` in `ModalADRs` blocks opening the modal and sets a status error containing `"creating a new ADR"`.
  - `adrProposePTYStartedMsg` and `adrProposePTYExitedMsg` error messages include `"Start New ADR PTY failed:"` and `"New ADR PTY error:"`.

---

## 5. Edge Cases

- **Narrow terminal widths (`40x16`, `60x18`):** `ModalADRs` footer wraps cleanly inside `wrapW` (`modalW - 4`), and `ModalADRs` dynamic line budget (`footerLines := lipgloss.Height(...)`) already accounts for wrapped footer height. `TestModelADRModalsRenderCleanlyAtZeroAndNarrowSizes` must continue passing with zero vertical overflow.
- **Title truncation at minimum width (`40x16`):** `modalW` clamps to 36 (`innerW = 30`). `"New ADR (StartPTY ADR_PROPOSE)"` is exactly 30 runes, so it fits cleanly without truncation even at minimum width.
- **Remote mode (`CART_REMOTE`):** Pressing `n` in `ModalADRs` remains disabled with an error banner and does not open `ModalADRPropose` or call `StartPTY`.

---

## 6. Objective Verification & Oracle Criteria

Implementation is complete and accepted only when all of the following objective checks pass:

1. **TUI test suite passes:**
   ```bash
   cd cartd && CGO_ENABLED=0 go test -v ./internal/tui -run 'TestModelADR'
   cd cartd && CGO_ENABLED=0 go test ./internal/tui/...
   ```
2. **Full Go test suite & static binary build pass:**
   ```bash
   cd cartd && CGO_ENABLED=0 go test ./...
   cd cartd && CGO_ENABLED=0 go build ./cmd/cart
   ```
3. **Zero stale TUI/README "Propose" labels & required new labels present:**
   - None of `n: propose`, `press 'n' to propose one`, `Propose New ADR`, `Propose harness:`, `launch ADR propose PTY`, `proposing a new ADR`, `Start ADR propose PTY failed:`, `ADR propose PTY error:` appear in `cartd/internal/tui/view.go` or `cartd/internal/tui/model.go`.
   - `n: Propose` does not appear in `README.md`, while `n: new ADR` does appear in `README.md`.
   - `n: new ADR`, `(no ADRs yet — press 'n' to create a new ADR)`, `New ADR (StartPTY ADR_PROPOSE)`, `ADR harness:`, and `Enter: launch New ADR PTY` appear in `cartd/internal/tui/view.go`.
   - `cart adr propose` remains intact in `cartd/cmd/cart/main.go` and `README.md`.
4. **Allowed write boundary:** Only `cartd/internal/tui/view.go`, `cartd/internal/tui/model.go`, `cartd/internal/tui/model_test.go`, and `README.md` are modified.
