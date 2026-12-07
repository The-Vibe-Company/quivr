"""Measure K=50 CPU rerank preparation with Transformers 5.19.0 and local pinned Qwen tokenizer files.

Use --repo with the base checkout to run the same fixture before and after a change.
Pass --packed-batch-size 50 to add a tuned FA3 planning row on the candidate.
Set TOKENIZERS_PARALLELISM=true and RAYON_NUM_THREADS=4 for both runs.
Timings include real tokenization and mock tensor preparation on CPU.
"""
import argparse
import math
from pathlib import Path
import statistics
import sys
from time import perf_counter_ns
from unittest.mock import patch

SENTENCES = (
    "The coastal observation team recorded wind direction and water levels hourly. "
    "Their report describes how a cold front crossed the bay, delaying the first ferry departure. ",
    "Field notes compare the restored wetlands with older maps of the estuary. "
    "Researchers measured salinity and tracked changes after the spring tides. ",
    "Le bulletin décrit les précipitations et la circulation sur les routes côtières. "
    "Les équipes locales ont inspecté les quais après la tempête. ",
    "The regional timetable lists alternate connections, maintenance dates and overnight restrictions. "
    "Passengers can find revised arrival estimates in the station bulletin. ",
)


def percentile(samples):
    return statistics.median(samples), sorted(samples)[math.ceil(0.95 * len(samples)) - 1]


def run(tokenizer, mode, samples, batch_size=None):
    from inference_h100_core import ScoreRequest
    from reranker_api import QWEN_PREFIX, QWEN_SUFFIX, qwen_pair
    from test_inference_h100 import _SimpleCharTokenizer, fake_torch_module, load_entrypoint

    env = {'RERANKER_ATTN': mode}
    if batch_size is not None:
        env.update(RERANKER_MAX_BATCH_SIZE=str(batch_size), RERANKER_COMPILE='1')
    module, _ = load_entrypoint(env)
    worker = object.__new__(module.Inference)
    worker.tokenizer = tokenizer
    worker.prefix = tokenizer.encode(QWEN_PREFIX, add_special_tokens=False)
    worker.suffix = tokenizer.encode(QWEN_SUFFIX, add_special_tokens=False)
    query = ('Which reports explain the impact of storms and tidal changes on coastal infrastructure, '
             'ferry schedules and regional travel?')
    instruction = ('Find passages that answer the query with specific observations; '
                   'favor operational updates and evidence about the affected region.')
    pairs = tuple((query, (f'Observation {i + 1}. ' + ''.join(SENTENCES[i % 4:] + SENTENCES[:i % 4]) * 4)
                   [:1200 + (i * 37) % 801]) for i in range(50))
    req = ScoreRequest(pairs, instruction, False, 'right')
    full = tokenizer([qwen_pair(q, doc, instruction) for q, doc in pairs], add_special_tokens=False)['input_ids']
    timings = [[], [], []]
    with patch.dict(sys.modules, {'torch': fake_torch_module()}):
        pad = _SimpleCharTokenizer().pad
        static_ids = worker._text_static_prefix_ids(instruction)
        for i in range(samples + 10):
            start = perf_counter_ns()
            prepared = worker._prepare(req)
            tokenized = perf_counter_ns()
            plan = worker._build_score_plan(prepared, static_ids=static_ids, pad_fn=pad)
            end = perf_counter_ns()
            if i >= 10:
                for sink, ns in zip(timings, (tokenized - start, end - tokenized, end - start)):
                    sink.append(ns / 1e6)
    if [row['input_ids'] for row in prepared] != [worker.prefix + ids + worker.suffix for ids in full]:
        raise ValueError('prepared token IDs differ from full-string tokenization')
    slices = plan['packed_batches'] or plan['batches']
    results = ' | '.join(f'{p50:.3f} / {p95:.3f}' for p50, p95 in map(percentile, timings))
    label = mode if batch_size is None else f'{mode} compile=1 batch_size={batch_size}'
    print(f'{label} | {results} | {len(slices)} | token IDs equal on {len(full)}/{len(pairs)} documents')


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument('tokenizer', type=Path)
    parser.add_argument('--repo', type=Path, help='benchmark inference code from this checkout')
    parser.add_argument('--samples', type=int, default=120)
    parser.add_argument('--packed-batch-size', type=int)
    args = parser.parse_args()
    if args.samples < 1:
        parser.error('--samples must be positive')
    if args.repo is not None:
        modal_dir = args.repo.resolve() / 'deploy' / 'modal'
        if not (modal_dir / 'inference_h100.py').is_file():
            parser.error('--repo must point to an inference checkout')
        sys.path.insert(0, str(modal_dir))
    from transformers import AutoTokenizer

    tokenizer = AutoTokenizer.from_pretrained(args.tokenizer, local_files_only=True, trust_remote_code=False)
    print('mode | tokenization p50 / p95 ms | slicing + mock tensors p50 / p95 ms | total p50 / p95 ms | slices | parity')
    run(tokenizer, 'sdpa', args.samples)
    run(tokenizer, 'fa3', args.samples)
    if args.packed_batch_size is not None:
        run(tokenizer, 'fa3', args.samples, args.packed_batch_size)
