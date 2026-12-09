"""Offline scoring protocol for the isolated Modal speaker diarization benchmark.

Times are seconds and intervals are half-open. DER scores the whole recorded
duration (including silence and overlapping speakers). A 0.25 s collar masks
125 ms on each side of every reference turn boundary. All rates are fractions.

The Modal runner consumes a JSON manifest with a "recordings" array. Each row
has id, dataset, split (or "smoke": "silence", "one-speaker", "six-speaker"),
audio (a path relative to the manifest), reference_turns ([start,end,speaker]
triples), cohere (verbose_json with word/start/end in its words array), and
optional reference_words (word/start/end/speaker objects). Reference text
must come from independent annotations. Export the evaluation clips and
annotations at the registry revisions before assembling the manifest.
"""
import argparse
from collections import Counter, defaultdict
from dataclasses import dataclass
import json
import math
import re
from typing import NamedTuple
import unicodedata

try:
    from .ci_guard import in_ci
except ImportError:
    from ci_guard import in_ci


@dataclass(frozen=True)
class Model:
    repo: str
    revision: str
    license: str
    gated: bool = False


NEMOTRON = Model("nvidia/Nemotron-3-Diarization",
                 "52a432672732425e4c19765b9fec9b5810e6f4ba", "openmdw-1.1")
CAMPLUS = Model("funasr/campplus", "e4b6ede7ce16997aff4ae69fbca1f0175e2afede", "apache-2.0")
COMMUNITY = Model("pyannote/speaker-diarization-community-1",
                  "3533c8cf8e369892e6b79ff1bf80f7b0286a54ee", "cc-by-4.0", gated=True)

NEMOTRON_ARM = "e2e-nemotron3"
MODULAR_ARM = "modular-cohere-vad-wespeaker"
COMMUNITY_ARM = "pyannote-community1"
HYBRID_ARM = "hybrid-nemotron3-vbx-reconciler"
ARMS = {
    NEMOTRON_ARM: (NEMOTRON,),
    MODULAR_ARM: (CAMPLUS,),
    COMMUNITY_ARM: (COMMUNITY,),
    HYBRID_ARM: (NEMOTRON, CAMPLUS),
}

DATASETS = {
    "diarizers-community/ami": {
        "license": "cc-by-4.0", "revision": "8cdaae2eaf968f3b000b6eb1204ab9b8db006ed0",
        "config": "ihm", "splits": {"validation": "dev", "test": "held_out"},
    },
    "diarizers-community/voxconverse": {
        "license": "cc-by-4.0", "revision": "3acfa1b45ca4b7419aee999d67d94c617f9c9d47",
        "splits": {"dev": "dev", "test": "held_out"},
    },
    "diarizers-community/simsamu": {
        "license": "mit", "revision": "47362e220ff0b978dc0cdd4a385248ac97fcbc54",
        "splits": {"train": "held_out"},
    },
}
SMOKE_CASES = {"silence": 0, "one-speaker": 1, "six-speaker": 6}
MIN_RTFX = 50
TSV_FIELDS = (
    "iter", "wave", "exp_id", "arm_group", "family", "primary", "guardrails",
    "delta_vs_base", "held_out", "status", "notes",
)


def require_live():
    if in_ci():
        raise RuntimeError("Live diarization benchmarks are disabled in CI")


def require_permissive(license_id):
    allowed = {"apache-2.0", "mit", "cc-by-4.0", "openmdw-1.1"}
    if not isinstance(license_id, str) or license_id.lower() not in allowed:
        raise ValueError(f"Disallowed or missing license: {license_id!r}")


def verify_model_card(model, license_id, gated):
    """Fail closed before any checkpoint download."""
    require_permissive(license_id)
    expected_access = gated in ("auto", "manual") if model.gated else gated is False
    if license_id.lower() != model.license or not expected_access:
        raise ValueError(f"Unexpected license or access policy for {model.repo}")


class Turn(NamedTuple):
    start: float
    end: float
    speaker: str


class Word(NamedTuple):
    start: float
    end: float
    word: str
    speaker: str | None = None


def parse_turns(rows):
    turns = [Turn(float(start), float(end), speaker) for start, end, speaker in rows]
    if any(not (0 <= t.start < t.end < math.inf)
           or not isinstance(t.speaker, str) or not t.speaker for t in turns):
        raise ValueError("Expected positive finite turns with nonempty speaker labels")
    return turns


def parse_words(rows, reference=False):
    words = [Word(float(row["start"]), float(row["end"]), row["word"],
                  row["speaker"] if reference else None) for row in rows]
    if any(not (0 <= w.start <= w.end < math.inf) or not isinstance(w.word, str)
           or not w.word.strip() or (reference and (not isinstance(w.speaker, str) or not w.speaker))
           for w in words):
        raise ValueError("Invalid word span, text or reference speaker")
    # Preserve ordering of words tied at the same start time.
    return sorted(words, key=lambda word: word.start)


def _assignment(cost):
    """Hungarian minimum-cost assignment for a square matrix, O(n³)."""
    size = len(cost)
    row_dual = [0] * (size + 1)
    col_dual = [0] * (size + 1)
    matched = [0] * (size + 1)
    previous = [0] * (size + 1)
    for row in range(1, size + 1):
        matched[0] = row
        column = 0
        visited = [False] * (size + 1)
        slack = [math.inf] * (size + 1)
        while True:
            visited[column] = True
            active_row = matched[column]
            delta, next_column = math.inf, 0
            for candidate in range(1, size + 1):
                if visited[candidate]:
                    continue
                reduced = cost[active_row - 1][candidate - 1] - row_dual[active_row] - col_dual[candidate]
                if reduced < slack[candidate]:
                    slack[candidate], previous[candidate] = reduced, column
                if slack[candidate] < delta:
                    delta, next_column = slack[candidate], candidate
            for candidate in range(size + 1):
                if visited[candidate]:
                    row_dual[matched[candidate]] += delta
                    col_dual[candidate] -= delta
                else:
                    slack[candidate] -= delta
            column = next_column
            if not matched[column]:
                break
        while column:
            source = previous[column]
            matched[column] = matched[source]
            column = source
    return [(matched[column] - 1, column - 1) for column in range(1, size + 1)]


def _rate(errors, total):
    return errors / total if total else None


def der(reference, hypothesis, duration, collar=0.0):
    """Integrate exact change points and maximize correctly attributed speaker time."""
    if not (math.isfinite(duration) and duration > 0 and math.isfinite(collar) and collar >= 0):
        raise ValueError("Expected positive finite duration and a nonnegative finite collar")
    # Integer nanoseconds keep identical boundaries identical after collar arithmetic.
    limit = round(duration * 1e9)
    half_collar = round(collar * 5e8)
    events = defaultdict(list, {0: [], limit: []})
    for source, turns in enumerate((reference, hypothesis)):
        for start, end, speaker in turns:
            start, end = round(start * 1e9), round(end * 1e9)
            if half_collar and source == 0:
                for boundary in (start, end):
                    left, right = max(0, boundary - half_collar), min(limit, boundary + half_collar)
                    if right > left:
                        events[left].append((2, "", 1))
                        events[right].append((2, "", -1))
            start, end = max(0, start), min(limit, end)
            if end > start:
                events[start].append((source, speaker, 1))
                events[end].append((source, speaker, -1))

    active = [Counter(), Counter(), Counter()]
    overlaps = Counter()
    ref_speakers, hyp_speakers = set(), set()
    missed = false_alarm = total = paired = 0
    boundaries = sorted(events)
    for start, end in zip(boundaries, boundaries[1:]):
        for source, speaker, delta in events[start]:
            active[source][speaker] += delta
            if not active[source][speaker]:
                del active[source][speaker]
        if active[2]:
            continue
        ref, hyp = active[:2]
        length = end - start
        ref_speakers.update(ref)
        hyp_speakers.update(hyp)
        total += length * len(ref)
        missed += length * max(0, len(ref) - len(hyp))
        false_alarm += length * max(0, len(hyp) - len(ref))
        paired += length * min(len(ref), len(hyp))
        for r in ref:
            for h in hyp:
                overlaps[r, h] += length

    refs, hyps = sorted(ref_speakers), sorted(hyp_speakers)
    size = max(len(refs), len(hyps))
    refs += [None] * (size - len(refs))
    hyps += [None] * (size - len(hyps))
    costs = [[-overlaps[r, h] for h in hyps] for r in refs]
    mapping = {}
    correct = 0
    for row, col in _assignment(costs):
        if costs[row][col]:
            mapping[hyps[col]] = refs[row]
            correct -= costs[row][col]
    confusion = paired - correct
    return {
        "rate": _rate(missed + false_alarm + confusion, total),
        "missed": missed / 1e9, "false_alarm": false_alarm / 1e9,
        "confusion": confusion / 1e9, "total": total / 1e9, "mapping": mapping,
    }


def _tokens(word):
    text = unicodedata.normalize("NFKC", word).casefold()
    return re.findall(r"[^\W_]+(?:['’][^\W_]+)*", text.replace("’", "'"))


def _edit(reference, hypothesis, trace=False):
    """Levenshtein distance with optional word pairs from the best edit path."""
    previous = list(range(len(hypothesis) + 1))
    directions = []
    for i, ref in enumerate(reference, 1):
        current = [i]
        direction = bytearray(len(hypothesis)) if trace else None
        for j, hyp in enumerate(hypothesis, 1):
            diagonal = previous[j - 1] + (ref != hyp)
            deletion, insertion = previous[j] + 1, current[-1] + 1
            best = min(diagonal, deletion, insertion)
            current.append(best)
            if trace:
                direction[j - 1] = 0 if best == diagonal else (1 if best == deletion else 2)
        previous = current
        if trace:
            directions.append(direction)
    pairs = []
    if trace:
        i, j = len(reference), len(hypothesis)
        while i and j:
            step = directions[i - 1][j - 1]
            if step == 0:
                pairs.append((i - 1, j - 1))
            i -= step != 2
            j -= step != 1
    return previous[-1], pairs


def _speaker_streams(words):
    by_speaker = defaultdict(list)
    for word in sorted(words, key=lambda w: w.start):
        tokens = _tokens(word.word)
        if tokens:
            by_speaker[word.speaker].extend(tokens)
    return list(by_speaker.values())


def cpwer(reference, hypothesis):
    """Concatenated minimum-permutation WER, including unmatched speaker streams."""
    refs, hyps = _speaker_streams(reference), _speaker_streams(hypothesis)
    total = sum(map(len, refs))
    size = max(len(refs), len(hyps))
    refs += [()] * (size - len(refs))
    hyps += [()] * (size - len(hyps))
    costs = [[_edit(ref, hyp)[0] for hyp in hyps] for ref in refs]
    errors = sum(costs[i][j] for i, j in _assignment(costs))
    return {"rate": _rate(errors, total), "errors": errors, "total": total}


def wder(reference, hypothesis, mapping):
    """Speaker error over correct and substituted words on a chronological edit path.

    The hypothesis-to-reference mapping is the recording's no-collar DER map.
    cpWER also accounts for insertions and deletions. See El Shafey et al. (2019),
    Joint Speech Recognition and Speaker Diarization via Sequence Transduction.
    """
    ref = [(token, word.speaker) for word in sorted(reference, key=lambda w: w.start)
           for token in _tokens(word.word)]
    hyp = [(token, word.speaker) for word in sorted(hypothesis, key=lambda w: w.start)
           for token in _tokens(word.word)]
    _, pairs = _edit([word for word, _ in ref], [word for word, _ in hyp], trace=True)
    errors = sum(mapping.get(hyp[j][1]) != ref[i][1] for i, j in pairs)
    return {"rate": _rate(errors, len(pairs)), "errors": errors, "total": len(pairs)}


def _word_evidence(words, turns):
    pending = iter(sorted(turns))
    following = next(pending, None)
    active = []
    for word in words:
        active = [turn for turn in active if turn.end > word.start]
        while following and following.start <= word.end:
            if following.end > word.start:
                active.append(following)
            following = next(pending, None)
        midpoint = (word.start + word.end) / 2
        overlap = {}
        at_midpoint = set()
        for start, end, speaker in active:
            shared = min(end, word.end) - max(start, word.start)
            if shared > 0:
                overlap[speaker] = max(overlap.get(speaker, 0), shared)
            if start <= midpoint < end:
                at_midpoint.add(speaker)
        yield overlap, at_midpoint


def align_words(words, turns, strategy, sentence_penalty=False):
    """Assign speakers without changing any Cohere word timestamp."""
    words = sorted(words, key=lambda word: word.start)
    evidence = list(_word_evidence(words, turns))
    if strategy == "midpoint":
        return [
            word._replace(speaker=min(midpoint, key=lambda s: (-overlap.get(s, 0), s), default=None))
            for word, (overlap, midpoint) in zip(words, evidence)
        ]
    if strategy != "viterbi":
        raise ValueError(f"Unknown word alignment strategy: {strategy}")
    if not words:
        return []

    speakers = sorted({turn.speaker for turn in turns}) + [None]
    scores = {speaker: 0.0 for speaker in speakers}
    history = []
    for index, (word, (overlap, midpoint)) in enumerate(zip(words, evidence)):
        previous = words[index - 1] if index else None
        punctuation = previous and previous.word.rstrip("\"'”’»)] ").endswith((".", "!", "?", ";", ":"))
        pause = previous and word.start - previous.end >= 0.20 - 1e-9
        penalty = 0.10 if pause or punctuation else (1.65 if sentence_penalty else 1.10)
        ranked = sorted(speakers, key=scores.__getitem__, reverse=True)
        next_scores, paths = {}, {}
        for speaker in speakers:
            # Prefer a real speaker when there is timing evidence and unknown in uncovered gaps.
            if speaker is None:
                emission = -1.5 if overlap or midpoint else 0.0
            else:
                emission = overlap.get(speaker, 0) / max(0.01, word.end - word.start)
                if speaker in midpoint and word.start == word.end:
                    emission = 1.0
                elif not emission:
                    emission = -1.0
            best_other = next((other for other in ranked if other != speaker), speaker)
            source = best_other if scores[best_other] - penalty > scores[speaker] else speaker
            paths[speaker] = source
            next_scores[speaker] = emission + scores[source] - (penalty if source != speaker else 0)
        history.append(paths)
        scores = next_scores
    speaker = max(speakers, key=scores.__getitem__)
    aligned = []
    for word, paths in zip(reversed(words), reversed(history)):
        aligned.append(word._replace(speaker=speaker))
        speaker = paths[speaker]
    return list(reversed(aligned))


def score_recording(reference, hypothesis, duration, asr_words, reference_words, arm):
    raw = der(reference, hypothesis, duration)
    collared = der(reference, hypothesis, duration, collar=0.25)
    results = {"der_0": raw, "der_0.25": collared}
    if reference_words is not None:
        for strategy in ("midpoint", "viterbi"):
            aligned = align_words(asr_words, hypothesis, strategy, sentence_penalty=arm == HYBRID_ARM)
            results[strategy] = {
                "cpwer": cpwer(reference_words, aligned),
                "wder": wder(reference_words, aligned, raw["mapping"]),
            }
    return results


def summarize(scores):
    """Micro-average per-recording error components within one evaluation lane."""
    summary = {}
    fields = ("missed", "false_alarm", "confusion", "total")
    for name in ("der_0", "der_0.25"):
        totals = Counter(dict.fromkeys(fields, 0.0))
        for score in scores:
            totals.update({key: score[name][key] for key in fields})
        errors = totals["missed"] + totals["false_alarm"] + totals["confusion"]
        summary[name] = {"rate": _rate(errors, totals["total"]), **totals}
    for strategy in ("midpoint", "viterbi"):
        scored = [score[strategy] for score in scores if strategy in score]
        summary[strategy] = {"recordings_with_reference_words": len(scored)}
        for metric in ("cpwer", "wder"):
            errors = sum(result[metric]["errors"] for result in scored)
            total = sum(result[metric]["total"] for result in scored)
            summary[strategy][metric] = {"rate": _rate(errors, total), "errors": errors, "total": total}
    return summary


def format_tsv_row(**values):
    if values.keys() != set(TSV_FIELDS):
        raise ValueError("A ledger row must supply exactly the protocol TSV fields")
    if values["status"] not in {"BASELINE", "KEPT", "PROMOTED", "DISCARDED", "CRASH"}:
        raise ValueError("Unknown ledger verdict")
    if values["status"] in {"DISCARDED", "CRASH"} and not str(values["notes"] or "").strip():
        raise ValueError("Discarded or crashed runs require a reason")

    def cell(value):
        if isinstance(value, str):
            return re.sub(r"[\t\r\n]", " ", value)
        return json.dumps(value, ensure_ascii=False, separators=(",", ":"), allow_nan=False)

    return "\t".join(cell(values[field]) for field in TSV_FIELDS)


def main(argv=None):
    parser = argparse.ArgumentParser(
        description="Frozen speaker diarization protocol. Run live via deploy/modal/diarize_bench.py.",
        epilog="See deploy/modal/diarize_bench.py for the Modal CLI and manifest format.",
    )
    parser.add_argument("--dry-run", action="store_true", help="Run the offline synthetic scorer")
    args = parser.parse_args(argv)
    if not args.dry_run:
        try:
            require_live()
        except RuntimeError as error:
            parser.error(str(error))
        parser.error("Specify --dry-run or use the Modal research runner for live evaluation")
    reference = [Turn(0, 1, "A"), Turn(1, 2, "B")]
    hypothesis = [Turn(0, 1.1, "2"), Turn(1.1, 2, "1")]
    words = [Word(0.1, 0.4, "Hello."), Word(1.2, 1.6, "Bonjour.")]
    reference_words = [word._replace(speaker=speaker) for word, speaker in zip(words, ("A", "B"))]
    print(json.dumps({
        "datasets": DATASETS,
        "arms": {name: [model.__dict__ for model in models] for name, models in ARMS.items()},
        "synthetic_scores": score_recording(reference, hypothesis, 2, words, reference_words, NEMOTRON_ARM),
        "tsv_fields": TSV_FIELDS,
    }, ensure_ascii=False, indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
