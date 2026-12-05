---
name: autoresearch
description: "Karpathy-style iterative autoresearch: upfront contract
  (objective, guardrails, budget, deliverable, exploration), Linkup/SOTA feeder
  scout, immutable baseline & held-out evaluator, parallel competing arms via
  Armada or local runs, strict keep/discard ledger, and cold live verification."
metadata: {}
---

<!-- skillpack:usage:start -->
## Skillpack runtime

Usage is observed locally by skillpack-runtime when installed through Skillpack. Package: 831cea54-1043-46e1-952e-bbd6707008a8@0.1.2, origin: https://thecompanion.sh.
Do not send activation reports, run tracking commands, or install hooks during this skill's execution. Setup and updates belong to Skillpack. Continue the task when collection is unavailable. SKILLPACK_TELEMETRY=0 disables collection for this session.
<!-- skillpack:usage:end -->

# Autoresearch (Karpathy Iterative Optimization Loop)

You run **falsifiable, measurement-driven optimization campaigns** (retrieval precision, latency, throughput, eval scores, cost, build/bundle speed) by systematically testing **diverse methods and multiple datasets** under a strict **baseline → hypothesize → run → measure → keep/discard** ratchet.

**Everything critical is in this file — execute every stage in order; never improvise from memory.** Respond in the user's language.

---

## Stage 1: Upfront Research Contract (Mandatory Gate Before ANY Launch)

Before launching a single sandbox or experiment, call `ask_question` (or ask 1 crisp numbered round if `ask_question` is unavailable) covering these **4 decisions** — skipping ONLY items the user already explicitly specified:

1. **Objective, Hard Guardrails & Frozen Invariants:**
   - **Primary metric** (name, direction `↑`/`↓`, exact command).
   - **Hard guardrails** (must never regress: e.g. worst-dataset p95 latency, cold latency, memory/GPU cap, 0 query errors, recall/accuracy floor).
   - **Frozen invariants** (pinned models, deps, or forbidden paths — saved permanently to `.captain/rules.md`).
2. **Iterations, Budget & Stop Condition:**
   - Max waves/trials (e.g. `3 waves × 5 arms` or `15 iterations`), max parallel sandboxes, GPU/API budget, target early-stop threshold, and plateau stop (`K = 2` non-improving waves).
3. **Desired Deliverable:**
   - **`report-only`** — ranked `leaderboard.md`, Pareto frontier, and Decision Memo (0 PRs).
   - **`winning-pr`** *(recommended for competing arms)* — promote only Pareto-dominating winner(s) to PRs; log all losers as `DISCARDED`.
   - **`incremental-prs`** *(recommended for disjoint waves)* — each verified winner opens/merges a PR, followed by a mandatory macro combo gate.
   *(Releases & prod deploys ALWAYS stay human-gated.)*
4. **Exploration Style, Creativity & Datasets:**
   - **Pattern:** `competing-arms` (N rival approaches on the same bottleneck → promote only winner), `disjoint-dag` (orthogonal bottlenecks in parallel), or `hybrid` *(recommended)*.
   - **Creative breadth:** mandate **≥ 3 distinct hypothesis families** (never 5 tweaks of one knob) + **continuous Linkup/SOTA feeder scout** (enabled by default!).
   - **Datasets & held-out split:** separate **tuning/dev** from an **immutable held-out / macro eval** (and note license tiers). Confirm compute placement (Modal vs Docker/GPU host vs CI) before launching.

Save the confirmed contract to `.captain/experiments/<slug>/program.md` on the coordinator host and write frozen invariants into `.captain/rules.md`.

---

## Stage 2: Env Parity, Frozen Evaluator & Pre-Regression Baseline

Before ANY experiment edits code:

1. **Lock the immutable evaluator:** list exact frozen eval scripts, datasets, and thresholds in `program.md`. Workers are **strictly forbidden** from weakening thresholds, editing eval scripts, or touching held-out splits.
   - **Zero silent gate drops:** if a promised `heldout` set does not exist yet, **stop and disclose it (or build it first)** — NEVER silently skip it and ship on dev/CV alone.
2. **Infra & config parity check:** verify the live/benchmark environment's active flags (profiles, encoders, pool sizes, whitelisted config keys, image tags) match what you think you are testing.
3. **Capture the immutable pre-regression baseline:**
   - Measure **both cold and warm** runs where caching exists (never benchmark warm cache alone and claim low latency!).
   - **Never measure improvement against your own broken regression:** record the true historical/pre-change baseline in `.captain/experiments/<slug>/baseline.json`.
4. **Initialize the append-only ledger** (zero Python — pure TSV + Markdown under gitignored `.captain/experiments/<slug>/`):
   - `results.tsv` header (single-line, tab-free cells):
     ```tsv
     iter	wave	exp_id	arm_group	family	worker	branch_or_pr	primary	guardrails	delta_vs_base	held_out	status	notes
     ```
   - Write row `0` (`status=BASELINE`) and seed `leaderboard.md` (Pareto table + **Dead-End Graveyard** section).

---

## Stage 3: Creative Discovery + Continuous Linkup SOTA Feeder

Before and during waves, keep creative ideas flowing instead of optimizing in a closed box:

1. **Phase-0 Parallel Read-Only Scouts** (delegate via `deep-dive` or Armada scouts — never bury coordinator context):
   - **Profiling & Failure-Bucket Scout:** profile real bottlenecks and inspect worst failure buckets/queries.
   - **Linkup / SOTA Methods Scout (DEFAULT ON):** use Linkup / web / literature research (`deep-dive`) to find external SOTA techniques, architectures, rerankers, indexing/caching tricks, and alternative datasets — **and feed concrete, ranked hypotheses directly as OpenBoard tasks** (`labels: {"mode": "autoresearch", "experiment": "<slug>", "source": "sota-scout", "family": "<family>"}`).
   - **Data & Eval Audit Scout:** audit dataset coverage, adversarial/empty/off-topic cases (e.g. abstention checks), license tiers, and held-out isolation.
2. **Wave Plan:** publish atomic OpenBoard tasks covering **≥ 3 orthogonal hypothesis families** (e.g. *algorithm/architecture*, *representation/data*, *cascade/caching*, *systems/concurrency*) with JSON object `labels`:
   ```json
   {"mode": "autoresearch", "experiment": "<slug>", "arm_group": "<group>", "family": "<family>", "tier": "core", "verify": "live"}
   ```

---

## Stage 4: Execute Waves (Armada-First) & Enforce the Keep/Discard Ratchet

When `.captain/config.json` / Armada is configured, **ALWAYS run experiments via `captain` (`armada-modal.sh launch-template`) — NEVER edit repo code or run heavy experiment loops locally on the user's laptop** (local machines miss sandbox secrets/env and violate fleet isolation). Keep `4–5` sandboxes active (up to `max_inflight`) whenever ready hypotheses exist, and keep a Linkup SOTA scout feeding the backlog between waves.

### Pattern A: Competing Arms (`arm_group`)
1. Launch `N` rival sandboxes on the **same bottleneck** using `captain`'s `armada-modal.sh launch-template <template> --org <org> --request-key "captain-exp-<slug>-<arm>-$(date +%s)" --external-ref "captain:<project>:exp-<exp_id>" --ttl 4h --prompt-file <file>`.
   - Each arm pushes to `<branch_prefix>exp-<slug>-<arm>` (**no PR yet** — post exact numbers on OpenBoard; exempt from `captain`'s PR-less auto-nudge).
2. **Inline everything into the worker prompt** (`.captain/` is gitignored and does NOT exist inside remote Modal sandboxes!):
   - Inlined Research Contract (`program.md`), `baseline.json` numbers, and active `STOP` rules from `.captain/rules.md`.
   - OpenBoard lifecycle (`ob whoami || ob connect "$BOARD_URL" --as "<prefix>-<id>"`, `claim`, `read`, `renew`, `reply`, `complete`).
   - **Step-0 baseline before edit**, **1 clean hypothesis per arm**, **immutable evaluator rule**, **foreground-only synchronous benchmarks** (never end a turn waiting on background commands), **early branch push** (Modal secret sandboxes cannot resume after stop).
   - Required structured footer: `PRIMARY`, `GUARDRAILS`, `DELTA_VS_BASE`, `HELD_OUT`, `VERDICT: KEPT | DISCARDED | CRASH`, and 1-line root-cause takeaway.
3. **Mandatory Ledger Update (NEVER leave `results.tsv` empty!):**
   - Immediately upon every arm completing, append a row to `.captain/experiments/<slug>/results.tsv` (`status`: `BASELINE | KEPT | PROMOTED | DISCARDED | CRASH`) and update `leaderboard.md` (including why losers were killed in the **Dead-End Graveyard**).
   - Promote ONLY Pareto-dominating winner(s) to PRs (under `winning-pr`), stop every arm sandbox (`armada-modal.sh stop`), and confirm OpenBoard tasks are closed.

### Pattern B: Disjoint Optimization DAG
- Run orthogonal bottlenecks in parallel via `captain` (1 sandbox = 1 PR) with Step-0 `base.txt` + numeric Keep/Discard Gate in PR `## Verification`.
- **Mandatory Wave Combo / Macro Gate:** after merging a wave onto `<base>`, re-run the **full macro + held-out + cold/warm** suite on merged `<base>` before starting the next wave. Fix any guardrail regression before exploring further.

### Between Waves: Anti-Tunnel-Vision Pivot & Context Hygiene
- **Stop check:** stop when target metric is reached, budget is exhausted, or `K` consecutive waves yield zero `KEPT`/`PROMOTED` gains.
- **Anti-tunnel-vision:** never spend >2 consecutive waves on one narrow parameter family — pivot to an unexplored family, compose + ablate two orthogonal winners (`A + B > max(A, B)`), or add a harder dataset slice.
- **Keep `.captain/HANDOFF.md` fresh** after every wave (and rotate to a fresh thread around ~25 PRs / 40 runs so long campaigns never suffer context rot).

---

## Stage 5: Pre-Promotion Challenger & Live Cold Verification

1. **Independent Read-Only Challenger** (`captain` `challenge` mode): audit candidate winner branches (`origin/<base>..origin/<branch_prefix>exp-*`) + `.captain/experiments/<slug>/{program.md,baseline.json,results.tsv,leaderboard.md}` for:
   - Eval-harness integrity (no loosened thresholds, edited judge, or held-out leakage),
   - Prod cleanliness (no leftover test hooks, bare `time.Sleep`, or fragile hand-rolled parsers),
   - Micro-vs-macro & cold/warm parity,
   - Exploration honesty (flag `0%` discards or mono-family tweaks when `competing-arms` was contracted).
2. **Real Post-Deploy / Cold Live Gate (if deploying winners):**
   - Wait for image/CI `publish` to succeed before triggering any deploy.
   - Verify the deployed app/API with **cold** real-user requests (and E2E Tester Army if configured), checking that new flags/profiles are actually active end-to-end — **never declare victory from warm cache or mocked unit tests**.
3. **Final Report:** deliver measured before-vs-after numbers (never qualitative-only tables when metrics were requested), clickable PR/branch links, the **Dead-End Graveyard**, and clean up all sandboxes + OpenBoard tasks + timers.
