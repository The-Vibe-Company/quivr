# Conformal Abstention & QPP Diagnostic Examples

Synthetic, deterministic example inputs for `scripts/eval/conformal_floor.py`
and `scripts/eval/qpp_report.py`. All rows are generated from fixed seeds with
neutral synthetic IDs (zero private or held-out evaluation data).

## Files

- `calibration_sample.jsonl`: 200 synthetic queries (120 `cal`, 80 `eval`)
  from a historical pipeline using `google/embeddinggemma-2` and
  `Qwen/Qwen3-Reranker-4B`. Its visual scores are available for report-only
  calibration.
- `qpp_paired_sample.jsonl`: 60 synthetic paired Stage-1 vs reranked queries
  with Stage-1 dense/lexical/fused candidate score arrays, `top1_logit`,
  multimodal `vlm_text_disagreement` (on a subset), and latencies.
- `ledger_template.tsv`: Neutral campaign ledger TSV header illustrating
  template-matched column output for `W2-conformal-qpp_measured`.

## Quick Smoke Commands

Fit split-conformal (`alpha` in `0.05, 0.1, 0.2`) and LTT joint grid thresholds
at `alpha = 0.1`, `delta = 0.1`:

```bash
python3 scripts/eval/conformal_floor.py \
  --input scripts/eval/examples/conformal/calibration_sample.jsonl \
  --allow-unpinned-score-scale \
  --alphas 0.05,0.1,0.2 \
  --target-alpha 0.1 \
  --delta 0.1 \
  --out-dir /tmp/conformal-smoke
```

Run the QPP diagnostic and emit speed x precision ledger TSV rows matching the
template header (including held-out abstention rows from `calibration.json`):

```bash
python3 scripts/eval/qpp_report.py \
  --input scripts/eval/examples/conformal/qpp_paired_sample.jsonl \
  --ledger-template scripts/eval/examples/conformal/ledger_template.tsv \
  --track-column W2-conformal-qpp_measured \
  --conformal-json /tmp/conformal-smoke/calibration.json \
  --suite synthetic-example \
  --out-dir /tmp/qpp-smoke
```
