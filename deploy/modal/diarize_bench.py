"""Run an isolated, scale-to-zero H100 diarization benchmark.

    modal run deploy/modal/diarize_bench.py --arm e2e-nemotron3 --manifest clips.json

See scripts/eval/diarization_eval.py for the manifest schema. Include silence,
one-speaker and six-speaker recordings to pass the smoke guardrail, and
independent reference words in both dev and held-out lanes to score cpWER.
Reuse the same exported WAVs and Cohere verbose_json for every arm. Community-1
requires accepting the Hugging Face gate and exporting HF_TOKEN before `modal run`.

RTFx measures synchronized inference and primary word fusion (including feature
extraction and clustering), excluding checkpoint loads, upload, WAV decoding
and scoring. Peak CUDA allocator bytes include the resident models. Ledger
rows are appended locally; use --discard-reason to log an accuracy rejection
after comparing arms. The legacy arm IDs are stable ledger keys. The modular
and fallback backends use Apache-2.0 CAM++ and spectral clustering.
"""
from collections import defaultdict
from hashlib import sha256
import io
import json
import os
from pathlib import Path
import sys
import time

import modal

EVAL_PATH = (Path(__file__).parent / "../../scripts/eval").resolve()
if EVAL_PATH.is_dir():
    sys.path.insert(0, str(EVAL_PATH))

from diarization_eval import (
    ARMS, CAMPLUS, COMMUNITY, COMMUNITY_ARM, DATASETS, HYBRID_ARM, MIN_RTFX,
    MODULAR_ARM, NEMOTRON, SMOKE_CASES, Turn, align_words, format_tsv_row,
    parse_turns, parse_words, require_live, require_permissive, score_recording,
    summarize, verify_model_card,
)

APP_NAME = "quivr-diarize-research"
SAMPLE_RATE = 16000
DEFAULT_LEDGER = ".captain/experiments/audio-diarization/results.tsv"
require_live()
app = modal.App(APP_NAME)
image = (
    modal.Image.debian_slim(python_version="3.12")
    .apt_install("ffmpeg", "libsndfile1")
    .pip_install(
        "torch==2.9.1", "torchaudio==2.9.1", "torchcodec==0.8.1",
        "transformers==5.19.0", "pyannote.audio==4.2.0", "funasr==1.4.29",
        "scikit-learn==1.7.2", "soundfile==0.13.1",
    )
    .env({"PYANNOTE_METRICS_ENABLED": "0"})
    .add_local_file(EVAL_PATH / "diarization_eval.py", "/root/diarization_eval.py", copy=True)
    .add_local_file(EVAL_PATH / "ci_guard.py", "/root/ci_guard.py", copy=True)
)


def _checkpoint(model):
    from huggingface_hub import HfApi

    token = os.environ.get("HF_TOKEN") if model.gated else False
    if model.gated and not token:
        raise ValueError(f"{model.repo} requires accepted access and HF_TOKEN")
    require_permissive(model.license)
    info = HfApi().model_info(model.repo, revision=model.revision, token=token)
    verify_model_card(model, info.card_data and info.card_data.license, info.gated)
    if info.sha != model.revision:
        raise ValueError(f"Unexpected checkpoint revision for {model.repo}")
    return {"revision": model.revision, "token": token}


def _load_model(model):
    checkpoint = _checkpoint(model)
    if model == NEMOTRON:
        import torch
        from transformers import AutoModelForAudioFrameClassification, AutoProcessor

        processor = AutoProcessor.from_pretrained(model.repo, trust_remote_code=False, **checkpoint)
        network = AutoModelForAudioFrameClassification.from_pretrained(
            model.repo, trust_remote_code=False, dtype=torch.bfloat16, **checkpoint,
        ).to("cuda").eval()
        # Offline-style (30.4 s buffer), using cache-connected chunks for long recordings.
        processor.streaming_modes["benchmark"] = (340, 40)
        processor.set_streaming_mode("benchmark")
        return processor, network
    if model == COMMUNITY:
        import torch
        from pyannote.audio import Pipeline

        return Pipeline.from_pretrained(model.repo, **checkpoint).to(torch.device("cuda"))

    import torch
    from funasr.models.campplus.model import CAMPPlus
    from huggingface_hub import hf_hub_download

    path = hf_hub_download(CAMPLUS.repo, "campplus_cn_common.bin", **checkpoint)
    network = CAMPPlus(memory_efficient=False)
    network.load_state_dict(torch.load(path, map_location="cpu", weights_only=True))
    return network.to("cuda").eval()


def _nemotron_inputs(processor, audio):
    start = 0
    end = processor.num_samples_first_audio_chunk
    frame = 0
    while True:
        last = end >= len(audio)
        yield processor(
            audio[start:end], sampling_rate=SAMPLE_RATE, is_streaming=True,
            is_first_audio_chunk=frame == 0, is_last_audio_chunk=last, return_tensors="pt",
        )
        if last:
            break
        frame += processor.num_mel_frames_per_step
        start = processor.audio_chunk_start(frame)
        end = start + processor.num_samples_per_audio_chunk


def _nemotron(model, audio):
    import torch
    from transformers.models.nemotron3_diarization.modeling_nemotron3_diarization import (
        Nemotron3DiarizationSpeakerCache,
    )

    processor, network = model
    speaker_cache = Nemotron3DiarizationSpeakerCache(
        network.config.streaming_config,
        fifo_length=network.config.fifo_length,
        speaker_cache_update_period=network.config.speaker_cache_update_period,
    )
    logits = []
    for inputs in _nemotron_inputs(processor, audio.numpy()):
        output = network(**inputs.to(network.device, dtype=network.dtype), speaker_cache=speaker_cache)
        logits.append(output.logits.float().cpu())
        speaker_cache = output.speaker_cache
    segments = processor.extract_speaker_dict(torch.cat(logits, dim=1))[0]
    return [Turn(row["Start"], row["End"], str(row["Speaker"])) for row in segments]


def _speech_windows(words, sample_count):
    """Merge ASR speech across gaps up to 200 ms, then tile 1.5 s/0.75 s."""
    regions = []
    for word in words:
        start, end = round(word.start * SAMPLE_RATE), min(sample_count, round(word.end * SAMPLE_RATE))
        if end <= start:
            continue
        if regions and start - regions[-1][1] <= SAMPLE_RATE // 5:
            regions[-1] = (regions[-1][0], max(end, regions[-1][1]))
        else:
            regions.append((start, end))
    window, step = 24000, 12000
    for left, right in regions:
        windows = []
        for start in range(left, right, step):
            end = min(start + window, right)
            windows.append((max(left, end - window), end))
            if end == right:
                break
        yield windows


def _spectral_labels(embeddings):
    import numpy as np
    from sklearn.cluster import KMeans

    if len(embeddings) == 1:
        return [0]
    normalized = embeddings / np.maximum(np.linalg.norm(embeddings, axis=1, keepdims=True), 1e-12)
    similarity = normalized @ normalized.T
    # Keep positive edges above the CAM++ similarity threshold, with self-loops
    # so even an isolated embedding has a well-defined normalized affinity.
    affinity = np.where(similarity >= 0.31, similarity, 0.0)
    np.fill_diagonal(affinity, 1.0)
    degree = np.sqrt(affinity.sum(axis=1))
    eigenvalues, vectors = np.linalg.eigh(affinity / degree[:, None] / degree[None, :])
    # Include the gap from the last retained eigenvalue to zero so n speakers
    # are possible when all n embeddings are mutually dissimilar.
    gaps = -np.diff(np.r_[eigenvalues[::-1].clip(min=0), 0.0])
    count = int(np.argmax(gaps)) + 1
    if count == len(embeddings):
        return list(range(count))
    if count == 1:
        return [0] * len(embeddings)
    projection = vectors[:, -count:]
    projection /= np.maximum(np.linalg.norm(projection, axis=1, keepdims=True), 1e-12)
    return KMeans(n_clusters=count, n_init=10, random_state=0).fit_predict(projection).tolist()


def _modular(network, audio, words):
    import torch
    from funasr.models.campplus.utils import extract_feature
    from torch.nn.functional import pad

    windows = list(_speech_windows(words, audio.numel()))
    flat = [window for region in windows for window in region]
    if not flat:
        return []
    embeddings = []
    for start in range(0, len(flat), 64):
        chunks = [pad(audio[left:right], (0, 24000 - (right - left)))
                  for left, right in flat[start:start + 64]]
        features, _, _ = extract_feature(chunks)
        embeddings.append(network(features.to("cuda")).cpu())
    labels = iter(_spectral_labels(torch.cat(embeddings).numpy()))

    turns = []
    for region in windows:
        centers = [(start + end) / 2 for start, end in region]
        boundaries = [region[0][0], *((a + b) / 2 for a, b in zip(centers, centers[1:])), region[-1][1]]
        for left, right in zip(boundaries, boundaries[1:]):
            start, end, speaker = left / SAMPLE_RATE, right / SAMPLE_RATE, str(next(labels))
            if turns and turns[-1].speaker == speaker and turns[-1].end == start:
                turns[-1] = Turn(turns[-1].start, end, speaker)
            else:
                turns.append(Turn(start, end, speaker))
    return turns


def _infer(models, arm, audio, words):
    if arm == COMMUNITY_ARM:
        output = models[COMMUNITY]({"waveform": audio.unsqueeze(0), "sample_rate": SAMPLE_RATE})
        return [Turn(turn.start, turn.end, speaker)
                for turn, _, speaker in output.exclusive_speaker_diarization.itertracks(yield_label=True)], False
    if arm == MODULAR_ARM:
        return _modular(models[CAMPLUS], audio, words), False
    turns = _nemotron(models[NEMOTRON], audio)
    if arm == HYBRID_ARM and len({turn.speaker for turn in turns}) > 7:
        return _modular(models[CAMPLUS], audio, words), True
    return turns, False


@app.cls(image=image, gpu="H100", min_containers=0, max_containers=1, timeout=900)
class Research:
    arm: str = modal.parameter()

    @modal.enter()
    def load(self):
        require_live()
        self.models = {model: _load_model(model) for model in ARMS[self.arm]}

    @modal.method()
    def measure(self, wav, cohere):
        import soundfile
        import torch
        from torchaudio.functional import resample

        require_live()
        words = parse_words(cohere)
        samples, rate = soundfile.read(io.BytesIO(wav), dtype="float32", always_2d=True)
        if not len(samples):
            raise ValueError("Audio must have a positive duration")
        duration = len(samples) / rate
        audio = torch.from_numpy(samples).mean(dim=1)
        if rate != SAMPLE_RATE:
            audio = resample(audio, rate, SAMPLE_RATE)
        if any(word.end > duration + 0.01 for word in words):
            raise ValueError("Cohere word timestamps exceed the audio duration")

        torch.cuda.synchronize()
        torch.cuda.reset_peak_memory_stats()
        start = time.perf_counter()
        with torch.inference_mode():
            turns, overflow = _infer(self.models, self.arm, audio, words)
            turns = [Turn(turn.start, min(turn.end, duration), turn.speaker)
                     for turn in turns if min(turn.end, duration) > turn.start]
            tagged = align_words(words, turns, "viterbi", sentence_penalty=self.arm == HYBRID_ARM)
        torch.cuda.synchronize()
        elapsed = time.perf_counter() - start
        return {
            "duration": duration, "elapsed": elapsed, "rtfx": duration / elapsed,
            "peak_vram_bytes": torch.cuda.max_memory_allocated(),
            "peak_reserved_bytes": torch.cuda.max_memory_reserved(),
            "overflow_fallback": overflow, "turns": turns, "words": [word._asdict() for word in tagged],
        }


def _recordings(manifest):
    content = manifest.read_bytes()
    rows = json.loads(content)["recordings"]
    if not rows:
        raise ValueError("Manifest must include recordings")
    ids = set()
    for row in rows:
        identifier = row["id"]
        if not isinstance(identifier, str) or not identifier or identifier in ids:
            raise ValueError("Expected unique nonempty recording identifiers")
        ids.add(identifier)
        row["reference_turns"] = parse_turns(row["reference_turns"])
        if "reference_words" in row:
            row["reference_words"] = parse_words(row["reference_words"], reference=True)
        parse_words(row["cohere"]["words"])
        smoke = row.get("smoke")
        if smoke is not None:
            if len({turn.speaker for turn in row["reference_turns"]}) != SMOKE_CASES[smoke]:
                raise ValueError(f"Invalid reference speaker count for {smoke}")
            row["lane"] = "smoke"
        else:
            dataset = DATASETS[row["dataset"]]
            require_permissive(dataset["license"])
            row["lane"] = dataset["splits"][row["split"]]
        row["audio"] = manifest.parent / row["audio"]
        if not row["audio"].is_file():
            raise ValueError(f"Missing WAV for {identifier}")
    return rows, sha256(content)


@app.local_entrypoint()
def main(
    arm: str, manifest: str, ledger: str = DEFAULT_LEDGER, iteration: int = 0,
    wave: int = 0, exp_id: str = "", arm_group: str = "audio-diarization", discard_reason: str = "",
):
    require_live()
    if arm not in ARMS:
        raise ValueError(f"Unknown arm {arm!r}. Choose from {', '.join(ARMS)}")

    # Make the destination writable before committing GPU time.
    path = Path(ledger)
    path.parent.mkdir(parents=True, exist_ok=True)
    scores = defaultdict(list)
    measured, failed, smoke_passed = [], [], set()
    audio_lanes = {}
    input_hash = None
    completed = False
    with path.open("a", encoding="utf-8") as stream:
        try:
            rows, input_hash = _recordings(Path(manifest))
            worker_cls = Research
            if COMMUNITY in ARMS[arm]:
                worker_cls = Research.with_options(secrets=[modal.Secret.from_local_environ(["HF_TOKEN"])])
            worker = worker_cls(arm=arm)
            for row in rows:
                try:
                    lane = row["lane"]
                    wav = row["audio"].read_bytes()
                    audio_hash = sha256(wav).digest()
                    input_hash.update(audio_hash)
                    if lane != "smoke" and audio_lanes.setdefault(audio_hash, lane) != lane:
                        failed.append(f"{row['id']} (duplicate audio across dev and held-out)")
                        continue
                    result = worker.measure.remote(wav, row["cohere"]["words"])
                    if lane == "smoke":
                        smoke_passed.add(row["smoke"])
                    else:
                        if any(turn.end > result["duration"] + 0.01 for turn in row["reference_turns"]):
                            raise ValueError("Reference turns exceed the audio duration")
                        score = score_recording(
                            row["reference_turns"], parse_turns(result["turns"]), result["duration"],
                            parse_words(row["cohere"]["words"]), row.get("reference_words"), arm,
                        )
                        scores[lane].append(score)
                        measured.append(result)
                except Exception as error:
                    failed.append(f"{row['id']} ({type(error).__name__})")
            completed = True
        except Exception as error:
            failed.append(f"setup ({type(error).__name__})")
            raise
        finally:
            wall_time = sum(result["elapsed"] for result in measured)
            rtfx = sum(result["duration"] for result in measured) / wall_time if wall_time else None
            guardrails = {
                "model_licenses": {m.repo: m.license for m in ARMS[arm]},
                "input_sha256": input_hash.hexdigest() if input_hash else None,
                "rtfx": rtfx, "min_rtfx": MIN_RTFX,
                "peak_vram_bytes": max((r["peak_vram_bytes"] for r in measured), default=None),
                "peak_reserved_bytes": max((r["peak_reserved_bytes"] for r in measured), default=None),
                "overflow_fallbacks": sum(r["overflow_fallback"] for r in measured),
                "smoke_passed": sorted(smoke_passed), "crashes": len(failed),
            }
            reasons = [discard_reason] if discard_reason else []
            if not completed:
                reasons.append("Benchmark stopped before visiting all recordings")
            if failed:
                reasons.append("Failed recordings: " + ", ".join(failed))
            if missing := SMOKE_CASES.keys() - smoke_passed:
                reasons.append("Missing successful smoke cases: " + ", ".join(sorted(missing)))
            if rtfx is None or rtfx < MIN_RTFX:
                reasons.append(f"RTFx below {MIN_RTFX}x or unavailable")
            dev = summarize(scores["dev"])
            held_out = summarize(scores["held_out"])
            for lane, summary in (("dev", dev), ("held-out", held_out)):
                if any(not summary[metric]["total"] for metric in ("der_0", "der_0.25")):
                    reasons.append(f"Missing scorable DER reference speech in {lane}")
                if not summary["viterbi"]["cpwer"]["total"]:
                    reasons.append(f"Missing cpWER reference words in {lane}")
            row = format_tsv_row(
                iter=iteration, wave=wave, exp_id=exp_id or arm, arm_group=arm_group, family=arm,
                primary=dev, guardrails=guardrails, delta_vs_base=None,
                held_out=held_out, status="DISCARDED" if reasons else "KEPT",
                notes="; ".join(reasons),
            )
            stream.write(row + "\n")
            print(row)
    if failed:
        raise RuntimeError("Diarization run failed. See the ledger for recording IDs and failure types.")
