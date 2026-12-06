# Model-Tier Harness & Prompting Notes (Frontier vs. Non-Frontier)

**Source:** Zeng et al. (Microsoft Research / XJTU / ZJU / Fudan), *"Freehand: The Bitter Lesson Comes to Agent Harnesses"* ([arXiv:2612.02442](https://arxiv.org/abs/2612.02442), Dec 2026).

These notes capture durable engineering guidance for how Autobot prompts, equips, and meters **non-frontier / fast local models** (e.g., `DeepSeek-V4.1-Flash`, `GLM-5.3-Flash`) versus **frontier reasoning models** (e.g., `Gemini-4-Neon` / `Gemini 4 Carbon`, `Claude Opus 5.5`, `GPT-6-astra`).

---

## 1. Core Empirical Finding: The "Crutch → Cage" Reversal

Every harness preset — procedural system-prompt checklists (`A1`), specialized tool wrappers and fixed command timeouts (`A2`), and threshold-based auto-compaction (`A3`) — is a **decision made before the model sees the task**.

A preset helps only while the mistakes it prevents outweigh the better in-task adjustments it blocks. The paper proves empirically across **5 domains and 191 evaluation rounds** that this balance **flips sharply between lower-tier and frontier models**:

| Tier | Model | Structured First-Party Harness | Minimal `Freehand` (shell + memory + meter) | Delta (`Freehand − First-Party`) | Takeaway |
| --- | --- | --- | --- | --- | --- |
| **Lower-tier (Crutch)** | **DeepSeek V4.1 Flash** *(our local `cn4` model!)* | **28.9%** (DeepSeek Harness) | 23.8% | **−5.1 pp** | **Structure HELPS** |
| **Lower-tier (Crutch)** | GPT-6 Sol | **34.9%** (Codex) | 29.2% | **−5.7 pp** | **Structure HELPS** |
| **Lower-tier (Crutch)** | Claude Sonnet 5.5 | **41.6%** (Claude Code) | 34.9% | **−6.7 pp** | **Structure HELPS** |
| **Frontier (Cage)** | **Gemini 4 Carbon** *(Gemini 4 family)* | 49.5% · $13.72 (Gemini CLI) | **57.1% · $8.76** | **+7.6 pp, −36% cost** | **Autonomy WINS** |
| **Frontier (Cage)** | GPT-6-astra | 54.6% · $5.88 (Codex) | **57.1% · $3.12** | **+2.5 pp, −47% cost** | **Autonomy WINS** |
| **Frontier (Cage)** | Claude Opus 5.5 | 54.9% · $4.91 (Claude Code) | **61.9% · $3.38** | **+7.0 pp, −31% cost** | **Autonomy WINS** |

Across all 11 frontier settings, `Freehand` beat every first-party harness by **+5.1 pp** on average at **49% lower cost** and **17–62% faster wall-clock time**. Controlled ablations show:
- **Re-introducing prescriptive prompts + specialized tools** (`+Codex Prompt+Tools`) is the #1 driver of **both accuracy loss (−2.5 to −3.8 pp) and cost inflation (+53% to +68%)** on frontier models.
- **Even bash-only with a fixed 30s timeout + 6-step checklist** (`mini-swe-agent`) loses −3.5 pp at +35% cost because fixed cutoffs turn a single wait into hundreds of polling turns.
- **Host responsibility stays strictly at boundaries:** permissions, container/VM sandboxing, and hard total budgets limit *what* an agent may do, **never *how* it solves the task**.

---

## 2. Two-Tier Design Rules for Autobot

Autobot deliberately runs a **two-tier architecture** (cheap local `DeepSeek-V4.1-Flash` for high-volume screening/lenses + frontier `Gemini-4-Neon` for high-risk adjudication, Frontier Review, Follow-ups, and eventually Test Engineering). **Do not prompt or scaffold both tiers the same way.**

### Tier A — Non-Frontier / Fast Local Models (`DeepSeek-V4.1-Flash`, `GLM-5.3-Flash`, etc.)
**Principle: Presets are a helpful CRUTCH. Keep explicit structure.**

1. **Explicit task decomposition & checklists (`A1`):**
   - Keep specialized, single-focus canvas lenses (`explore`, `Code correctness`, `Gates and contracts`, `Subtraction and simplicity`, `Value Proposition`, `Post summary`).
   - Keep clear numbered audit protocols, explicit output schemas, and anti-pedantry exclusion lists (e.g., *"DO NOT report unobservable CI runs or style nits"*).
   - Keep `Closing: report` / scratchpad-backed workflows where long context would otherwise cause drift.
2. **Curated read-only tools & guardrails (`A2`):**
   - Focused structured tools (`read_file`, `search_code`, `read_diff`, `list_items`) prevent trial-and-error shell waste on smaller models.
   - Keep explicit partitioning guidance (`spawn_agent` rules for large PRs).
3. **Guided compaction (`A3`):**
   - Threshold reminders (70% / 85% context window) and structured scratchpad entries remain beneficial so smaller models don't lose track of verified findings.

### Tier B — Frontier Reasoning Models (`Gemini-4-Neon`, `Claude Opus 5.5`, `GPT-6-astra`)
**Principle: Presets become a CAGE. Give clear outcomes, real levers, and a meter — then get out of the way.**

1. **Outcome-focused, concise prompts — NO procedural choreography (`A1`):**
   - State the **goal**, **hard invariants/boundaries** (e.g., output heading contract for `/merge-ready` parsing), and **available evidence** — do **not** prescribe turn-by-turn rituals (*"Turn 1 do X, Turn 2 call Y, always search with Z before reading"*).
   - Keep frontier blocks (`Frontier Follow-up`, `Frontier Review`, `Test Engineer` when on frontier) lean: avoid stacking multi-thousand-word behavioral scripts or repeating rules from upstream local-model prompts.
   - Never inject naggy recurring mid-run `<system-reminder>` loops.
2. **General execution primitive + model-controlled pacing (`A2`):**
   - When a frontier agent has sandbox access (e.g., **Test Engineer**, LFA coding/debugging), prefer a clean **shell primitive with model-chosen `timeout_sec`** over a sprawling 20-tool wrapper menu. Let the model write targeted probe/test scripts and wait cleanly for builds/GPU kernels instead of polling.
   - When read-only tools are used (code review without sandbox), avoid forcing bloated whole-file dumps when targeted grep/slices suffice.
3. **Give a real-time resource METER instead of blind rules (`A3`):**
   - Append a concise one-line status footer after each turn showing **turn count, active context tokens / window %, cumulative tokens & estimated cost, and elapsed time / remaining budget** (e.g., `[meter] turn 6/30 | ctx 42k/200k | elapsed 2.1m / 10m`).
   - A meter lets frontier models self-pace naturally without arbitrary prompt rules.
4. **Enforce safety in the environment, not via giant prompt rules:**
   - Sandboxing, read-only mounts, credential scoping, network isolation, and hard wall-clock/cost ceilings belong in the **harness/container** (`internal/agent`, `internal/connector`), not in 2,000-word prompt warnings (which the paper shows even cause false refusals on benign tasks!).

---

## 3. Direct Implications for Autobot's **Test Engineer**

This paper directly explains why LLM test engineers tend to **over-test** and burn GPU/dev hardware:
- **Why it over-tests today:** Without a visible **time/compute meter** and with verbose procedural testing checklists, an LLM plays it "safe" by running broad suites to prove thoroughness.
- **How to build a sharp frontier `Test Engineer`:**
  1. **Give it a concrete meter & hard budget ceiling:** Expose elapsed wall-clock time, remaining hardware budget (e.g., `budget: 5m GPU time on spark`), and machine availability right in the per-turn status footer — plus enforce the hard wall-clock cap in the connector/sandbox.
  2. **State the decision objective, not a testing ritual:** *"Your job is to obtain the **minimum** empirical evidence needed to confirm or refute the PR's claimed behavior and highest-risk regression surface. Stop as soon as the merge decision is answered; running unrelated suites wastes shared GPU hardware."*
  3. **Let frontier models write targeted probes via `bash(command, timeout_sec)`:** Instead of forcing rigid test-runner wrappers or fixed 30s timeouts (which break CUDA compiles and benchmark runs!), let the frontier model set `timeout_sec` per command and run a single surgical pytest/cargo test or minimal reproducer script.
  4. **Gate invocation cleanly:** Trigger automatically only on `Ready to Merge` + `Merge Risk >= Medium` (or manual "Send to Testing"), and target dedicated org/CI GPU runners once available rather than contending with dev GPUs.
  5. **If running `Test Engineer` on a non-frontier model (`DeepSeek`):** Keep an explicit structured test-plan template and tighter guardrails — do **not** assume Freehand autonomy transfers down-tier.

---

## 4. Candidate Autobot Harness Upgrades (`internal/agent/` & `internal/web/agentrun.go`)

When iterating on Autobot's agent loop, prioritize these high-leverage, low-complexity improvements:
1. **Per-turn status meter footer (`internal/agent/agent.go`):** Append a 1-line `[meter] turn X/Y | ctx Ak/Bk | elapsed Xm/Ym` footer to tool results for all agents (zero extra tokens of static prompt, massive self-pacing win for frontier models and Test Engineer).
2. **Tier-aware preamble (`internal/web/agentrun.go`):** Keep the structured scratchpad/compaction guidance preamble for non-frontier models (`ModelTier != "super"`), and offer a leaner, descriptive preamble for frontier (`ModelTier == "super"`) runs so we don't cage `gemini-4-neon` with scaffolding built for smaller models.
3. **Avoid double-session closing overhead on frontier blocks:** Keep `Closing: "none"` (already used on `Final review`, `Re-review`, and `Frontier Follow-up`) so frontier models deliver directly in one pass without paying for a second writer session.
4. **Sandbox tool parsimony for frontier runs:** When `SandboxTools` (`bash` with `timeout_sec`) is active on a frontier model, avoid piling redundant wrapper tools alongside `bash` — keep the container boundary strict and the tool surface minimal.
