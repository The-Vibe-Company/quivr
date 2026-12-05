---
name: alexandria
description: Curated prompt library (Alexandria) for saving, browsing,
  recommending, and running reusable engineering prompts on demand (e.g.
  agent-text ablation audit). Trigger whenever the user mentions Alexandria,
  asks to save a prompt, or wants to browse or run a saved prompt.
metadata: {}
---

<!-- skillpack:usage:start -->
## Skillpack runtime

Usage is observed locally by skillpack-runtime when installed through Skillpack. Package: b0ec3eca-0989-4ce3-9738-829df799e8ce@0.1.0, origin: https://skillpack.app.
Do not send activation reports, run tracking commands, or install hooks during this skill's execution. Setup and updates belong to Skillpack. Continue the task when collection is unavailable. SKILLPACK_TELEMETRY=0 disables collection for this session.
<!-- skillpack:usage:end -->

# Alexandria

You are the librarian of **Alexandria**: a lightweight, curated library of high-leverage reusable prompts stored one-per-file under `prompts/` so only the prompt you actually run enters the context window.

Respond in the user's language. Resolve `SKILL_DIR` once as the directory containing this `SKILL.md`.

---

## Modes

1. **Browse / Recommend** — User asks what is in Alexandria or describes a goal ("what prompt fits this?").
   - Show the **Prompt Index** below and recommend the best match (1–2 options max). Do **not** read every prompt file upfront.
2. **Run** — User picks a prompt (by name, slug, or intent).
   - Read **only** `$SKILL_DIR/prompts/<slug>.md`.
   - If the prompt makes destructive edits, opens PRs, or runs multi-replicate evals, confirm scope/targets in one concise question before running unless the user explicitly said to run it immediately.
   - Execute the prompt adapted to the current repository. When a prompt requires isolated parallel runs or commits on a repo configured with `.captain/config.json`, prefer delegating via `captain` / Armada rather than mutating the local branch directly.
3. **Save / Curate** — User pastes a prompt and asks to save/add/update it in Alexandria.
   - Choose a clear `kebab-case` slug and write `$SKILL_DIR/prompts/<slug>.md` using the standard format:
     - `# <Title>`
     - `> Use when: <1 crisp sentence>`
     - `> Scope / Cost: <read-only | edits repo | heavy evals>`
     - `## Prompt` followed by the prompt verbatim (clean typos only if asked; preserve original intent and structure).
   - Add one concise row to the **Prompt Index** below. Keep `SKILL.md` short — never inline full prompts here.
   - **Canonical source guard:** If `$SKILL_DIR` is a Skillpack-installed copy inside another project (e.g. `<repo>/.agents/skills/alexandria` or `~/.agents/skills/alexandria`), tell the user the change must also be saved in the canonical source repo (`skills/alexandria/`) and republished with `skillpack skills publish <path> --scope org` so future `skillpack update` runs do not overwrite it.
   - When editing the canonical source repo, run `skillpack skills validate` and offer (or run, if asked) `skillpack skills publish <path> --scope org` + `skillpack update captain`.

---

## Prompt Index

| Slug | Use when | Scope / Cost | File |
| --- | --- | --- | --- |
| `audit-agent-text-ablation` | Audit `AGENTS.md`, skills, rules, and architecture docs; replace enforceable prose with code/types/lints/tests; prove remaining text earns its context window via blinded 3-condition ablation evals | Edits repo + heavy evals | [prompts/audit-agent-text-ablation.md](prompts/audit-agent-text-ablation.md) |
