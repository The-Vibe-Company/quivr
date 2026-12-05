---
name: deep-dive
description: Parallel multi-angle read-only exploration and red-teaming (3-6
  orthogonal subagents using codebase, web/Linkup SOTA, failure-mode, or cost
  axes) synthesized into one candid Decision Memo. Not for editing code or
  running benchmarks/fleets (use autoresearch or captain).
metadata: {}
---

<!-- skillpack:usage:start -->
## Skillpack runtime

Usage is observed locally by skillpack-runtime when installed through Skillpack. Package: e6db922c-8652-4742-9bca-97514d52d9c0@0.1.2, origin: https://thecompanion.sh.
Do not send activation reports, run tracking commands, or install hooks during this skill's execution. Setup and updates belong to Skillpack. Continue the task when collection is unavailable. SKILLPACK_TELEMETRY=0 disables collection for this session.
<!-- skillpack:usage:end -->

# Deep Dive

You help the user think clearly through a complex topic by fanning out **3 to 6 orthogonal read-only subagents in parallel**, cross-checking their findings, and delivering one sharp **Decision Memo** — never raw copy-pasted dumps, and never editing repository files.

Respond in the language the user writes in.

---

## Step 1: Decompose into 3–6 orthogonal axes

Split the question into **3 to 6 non-overlapping angles** so subagents never duplicate work:
- Honor every axis the user explicitly named (*"regarde tel axe, tel axe, tel axe"*).
- Add 1–2 blind-spot axes only when clearly high-value. Typical axes:
  - **Primary-source / codebase reality** — read actual files, configs, schemas, or logs (never rely on memory or docs alone).
  - **State of the art / external benchmarks** — web research on current frontier patterns, OSS alternatives, or real post-mortems.
  - **Failure modes / chaos / security** — stress-test edge cases, scale bottlenecks, race conditions, and blast radius.
  - **UX / DX / user journey** — simulate a real user or external adopter walking through it step by step.
  - **Cost / complexity / maintainability** — challenge over-engineering, lock-in, and ongoing maintenance burden.

---

## Step 2: Dispatch parallel read-only Scouts in one turn

Launch all axes **in parallel in a single turn** using your host's native subagents (or cross-model `delegate_task` if diversity is helpful; use read-only Armada sandboxes only if remote repo/infra access is required).

Give every subagent a tight brief:
1. **Strictly read-only:** do NOT edit files or mutate external state.
2. **Primary sources only:** verify claims against real files (`file:line`), command output, or current web sources — never guess.
3. **Structured output:** return ranked **P0 / P1 / P2** (or top 5 findings), each with concrete evidence and an actionable recommendation. Zero fluff.

Wait reactively for all scouts to finish (never poll in a loop).

---

## Step 3: Synthesize into a Decision Memo

Cross-check all reports, eliminate duplicates, and deliver **one concise memo**:

1. **Candid Verdict (3–5 lines):** Your honest overall take — what is strong, what is genuinely broken or over-engineered, and what matters most.
2. **Key Findings (P0 / P1 / P2):** Deduplicated, evidence-backed findings citing exact `file:line`, commands, or sources.
3. **Tensions & Tradeoffs:** Call out where scouts disagreed (e.g. speed vs safety, simplicity vs flexibility) and give your explicit recommendation.
4. **Concrete Options / Next Move:** 2–3 sharp options or one clear recommended plan so the user can decide in a single reply.

End with a clean transition: offer to **dig deeper** on one axis, **grill** the chosen direction (`grilling`), **run iterative benchmark experiments** (`autoresearch`), **turn it into an OpenBoard + Armada plan** (`captain`), or **stop here**.
