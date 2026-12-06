# AGENTS.md — Autobot Architecture & Engineering Guardrails

Read this file alongside [CLAUDE.md](CLAUDE.md) before making any code, workflow, or operational change in this repository.

## 1. Configuration Boundaries (Where Every Setting Belongs)

Autobot strictly separates **instance administration**, **user-owned shared resources**, **workspace infrastructure**, and **canvas-first workflow logic**. Never blur these boundaries.

| Tier | Scope & Ownership | What Belongs Here | What Does NOT Belong Here |
| --- | --- | --- | --- |
| **Global (Admin) Settings** | Instance-wide; admins only (`/users`, shared `/presets`) | Public site URL, trusted LAN hosts, user accounts & roles, workspace creation & membership, shared presets, global log/page retention. | Per-repo review logic, Discord channels, label rules, PR hygiene timers. |
| **User-Owned Shared Resources** | Owned by the creating member; lent to workspaces they belong to (`/providers`, `/machines`, `/discord`) | **API Keys / LLM & Search Providers**, **Test Hardware / Donated Machines**, **Discord Bots** (sealed token, app ID, Ed25519 public key, Gateway WebSocket). Owners control lending; admins never edit another user's owned resources. | Workflow routing, channel selection, message copy, or repo-specific actions. |
| **Workspace Infrastructure** | Per-repo (`owner/repo`) in Workspace Settings (`/w/{owner}/{repo}/settings`) | GitHub identity & token, concurrency limit (`max_runs`), maintenance mode pause, opt-out tag (`{repo:opt_out}`), attached provider/machine/bot loans, Project Charter, local git mirror & item index status. | Workflow triggers, Discord merge-queue channel/purge rules, conflict nudge/auto-close timers, label policies, or review prompts. |
| **Workflow Canvas** | Per-repo, per-kind (`pr`, `issue`, `discord`, `lfa:*`); visible, connected, versioned, draftable | **ALL workflow behavior:** event triggers, conditions, case-file writing (`no_case_entry`), backlog ordering/skip labels, Merge Queue outputs & Discord channel/purge settings, PR conflict/hygiene nudges & auto-close, GitHub/Discord posts, DMs, label applications, PR opens/closes, approvals, test runs, model overrides, loops. | Credentials, API keys, bot tokens, hardware tokens. |

## 2. Canvas-First Rules (Mandatory — Prevent Drift)

1. **Every workflow behavior must be visible and configurable on the canvas.**
   - Never add invisible background loops or hardcoded timers/messages that mutate GitHub or Discord without a corresponding live block on the workspace's canvas.
   - If a repo doesn't want an automation (e.g., conflict herding, merge-queue Discord publishing, draft labeling), removing or toggling `Trial` on that block on the canvas MUST cleanly disable it.
2. **Never hardcode workflow block IDs, block names, or magic output tag names in Go.**
   - Users must be able to rename, rearrange, or replace any block on the canvas without breaking `/merge-ready`, Discord cards, `PR Backlog`, or `Condition` routing.
   - Instead of scraping magic `case_values` names in Go, wire outputs explicitly through canvas blocks (e.g., `Merge Queue` binds its own `{review_report}`, `{value_prop}`, `{merge_risk}`, etc.; `Condition` inspects tags directly via structured `TagRules`).
3. **Prefer general canvas primitives over one-off Go hacks.**
   - When a workflow needs a new capability (e.g., checking multiple tags, closing a PR, sending a Discord DM, configuring backlog priority/skip labels), add or upgrade the canvas block + UI + validation rather than sneaking a special-case built-in tag or SQL exception into Go.

## 3. Case-File Integrity Rules

1. **Case files are the source of truth for an item's review history — never pollute them.**
   - Every block with `"Write to the case file"` unchecked (`NoCaseEntry: true`) — including `Agent`, `Decision`, `Classify`, and `Apply Labels` — MUST keep its output tags in memory (`rs.tags`) for downstream blocks in the **same run**, and MUST **NEVER** auto-open a new case file in SQLite.
   - Lightweight side-effect chains (such as `PR Draft → Classify Draft → Apply Draft Labels`) must set `NoCaseEntry: true` so they apply GitHub labels without falsely marking an unreviewed PR as having an open case file.
2. **Every PR must be provably evaluated before skipping gates.**
   - Never assume `"triggered by PR Activity"` means `"already passed Value Proposition"` or `"already completed Round-1 review"`. Always gate skip/re-review Conditions on actual persisted case tags (e.g., `value_proposition.report` is set AND `final_review.report` is set).
3. **Never silently hide broken state.**
   - Fix root causes so every reviewed PR genuinely produces its expected case entries and published artifacts rather than masking empty outputs.

## 4. MCP Tooling Parity (Mandatory)

1. **No back-door-only configuration.** Every canvas block type, block setting, validation rule, and workspace resource lookup needed to build or reconfigure workflows MUST be exposed through the native MCP server (`internal/web/mcp.go`, `internal/web/mcp_tools.go`).
2. Whenever you add or modify a canvas block or setting:
   - Update `defaultSettingsForMCP`, `get_workflow`, `get_node`, `edit_workflow` (add/patch/delete/link), `checkGraphModels`, and `checkTrialNotWeakened` (every external-write block — `Post`, `ApplyLabels`, `OpenPR`, `ClosePR`, `DiscordDM`, `MergeQueue` — MUST default to `trial=true` and refuse disabling `trial` with draft-scoped tokens).
   - Expose workspace-attached resource metadata (e.g. attached Discord bot channels, available models, machines, labels) in `get_workspace` so MCP callers never have to guess IDs.
   - Update `mcpEngineeringGuide` in `internal/web/mcp.go` to document the new block/settings.
   - Add MCP unit tests in `internal/web/mcp_test.go`.
3. Never use direct production SQL edits as a substitute for missing UI/MCP capabilities; if you ever need to migrate live workflows, prefer the workflow save/MCP path and ensure the capability exists in both UI and MCP.

## 5. Safety, Testing & Deployment Guardrails

- **Strict CSP (`default-src 'self'`):** Zero inline JavaScript (`onclick`, `onsubmit`, etc.) and zero inline `<style>` attributes in templates. All interactive modal behavior lives in static JS files under `internal/web/static/`.
- **SQLite migrations:** `store.migrations` in `internal/store/store.go` is strictly append-only; never edit a released migration.
- **Deploy safety on `triage`:** Never restart `autobot.service` while any `test_runs` row is `queued` or `running`. Check `SELECT COUNT(*) FROM test_runs WHERE state IN ('queued','running')` before deploying.
- **Tests:** Every new block, condition operator, case-file rule, and MCP op must have targeted unit/end-to-end tests that fail when the invariant is broken (`go vet ./...` + `go test`).
- **Secrets & hygiene:** Never commit secrets, tokens, internal IPs, or `.DS_Store`. Always restore `gh auth switch --user flare-autobot` after pushing with `yatesdr`.

## 6. Model-Tier Harness & Prompting Guardrails (Frontier vs. Non-Frontier)

See [docs/MODEL_HARNESS_NOTES.md](docs/MODEL_HARNESS_NOTES.md) (distilled from *Freehand: The Bitter Lesson Comes to Agent Harnesses*, arXiv:2612.02442) before editing agent preambles, prompts, tools, or the Test Engineer:

- **Non-frontier / local models (`DeepSeek-V4.1-Flash`, `GLM-5.3-Flash`):** Structure is a **crutch** (empirical +5.1 pp gain for DeepSeek V4.1 Flash). Keep explicit single-purpose lenses, numbered protocols, curated read-only tools, and guided scratchpad/compaction reminders.
- **Frontier reasoning models (`Gemini-4-Neon`, `Claude Opus 5.5`, `GPT-6-astra`):** Heavy presets become a **cage** (Freehand gains +2.5 to +7.6 pp at ~49% lower cost). Keep prompts concise and outcome-focused (no turn-by-turn rituals or naggy reminders), give model-controlled command timeouts (`timeout_sec`) and a per-turn resource **meter** (turns/context/elapsed time), and enforce safety in container/sandbox boundaries rather than bloated prompt rules.
- **Test Engineer:** Pair frontier models with a clear decision objective (*minimum evidence to validate risk, stop immediately once answered*), a visible time/budget meter, and model-timed `bash` execution inside a hard-capped sandbox. Keep tighter structured checklists if running Test Engineer on a non-frontier model.
