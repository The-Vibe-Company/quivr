"""Offline contracts for the public diarization scoring protocol."""
import contextlib
import io
import json
import os
import unittest
from unittest.mock import patch

from diarization_eval import (
    COMMUNITY, HYBRID_ARM, NEMOTRON_ARM, Model, Turn, Word, align_words, cpwer, der,
    format_tsv_row, main, parse_words, score_recording, summarize, verify_model_card, wder,
)


class DiarizationErrorTest(unittest.TestCase):
    def test_mapping_maximizes_total_overlap_instead_of_taking_largest_pair(self):
        # A/X=4, A/Y=3, B/X=3. Choosing A/X first loses two seconds.
        reference = [Turn(0, 7, "A"), Turn(7, 10, "B")]
        hypothesis = [Turn(0, 4, "X"), Turn(4, 7, "Y"), Turn(7, 10, "X")]
        result = der(reference, hypothesis, 10)
        self.assertEqual(result["mapping"], {"X": "B", "Y": "A"})
        self.assertEqual(result["rate"], 0.4)

    def test_collar_masks_only_125_ms_on_each_side_of_reference_boundaries(self):
        reference = [Turn(0, 1, "A"), Turn(1, 2, "B")]
        hypothesis = [Turn(0, 1.2, "X"), Turn(1.2, 2, "Y")]
        self.assertAlmostEqual(der(reference, hypothesis, 2)["rate"], 0.1)
        collared = der(reference, hypothesis, 2, collar=0.25)
        self.assertAlmostEqual(collared["total"], 1.5)
        self.assertAlmostEqual(collared["confusion"], 0.075)
        self.assertAlmostEqual(collared["rate"], 0.05)

    def test_counts_overlap_silence_and_unmatched_speakers(self):
        reference = [Turn(0, 2, "A"), Turn(1, 2, "B"), Turn(0.5, 1.5, "A")]
        hypothesis = [Turn(0, 2, "X"), Turn(2, 2.5, "X"), Turn(2.5, 5, "extra")]
        self.assertEqual(der(reference, hypothesis, 3), {
            "rate": 2 / 3, "false_alarm": 1.0, "missed": 1.0, "confusion": 0.0,
            "total": 3.0, "mapping": {"X": "A"},
        })

    def test_silence_false_alarms_survive_micro_averaging(self):
        speech = [Turn(0, 3, "A")]
        scores = [
            score_recording(speech, speech, 3, [], None, NEMOTRON_ARM),
            score_recording([], [Turn(0, 1, "X")], 3, [], None, NEMOTRON_ARM),
        ]
        self.assertIsNone(scores[1]["der_0"]["rate"])
        metrics = summarize(scores)
        self.assertEqual(metrics["der_0"]["rate"], 1 / 3)
        self.assertIsNone(metrics["viterbi"]["cpwer"]["rate"])
        self.assertEqual(summarize([])["der_0.25"], {
            "rate": None, "missed": 0.0, "false_alarm": 0.0, "confusion": 0.0, "total": 0.0,
        })


class TranscriptScoringTest(unittest.TestCase):
    def test_cpwer_permutation_and_unmatched_speaker_insertions(self):
        reference = [Word(0, 1, "Bonjour!", "A"), Word(1, 2, "Hello there", "B")]
        hypothesis = [Word(0, 1, "bonjour", "Y"), Word(1, 2, "HELLO there.", "X"),
                      Word(2, 3, "oops", "extra")]
        self.assertEqual(cpwer(reference, hypothesis), {"rate": 1 / 3, "errors": 1, "total": 3})
        self.assertEqual(cpwer(reference, [])["errors"], 3)

    def test_wder_uses_matches_substitutions_and_diarization_map(self):
        reference = [Word(0, 1, "a", "A"), Word(1, 2, "b", "B"), Word(2, 3, "c", "B")]
        hypothesis = [Word(0, 1, "a", "Y"), Word(1, 2, "substitution", "Y"),
                      Word(2, 3, "c", "Z"), Word(3, 4, "insertion", "Y")]
        self.assertEqual(wder(reference, hypothesis, {"Y": "A", "Z": "B"}),
                         {"rate": 1 / 3, "errors": 1, "total": 3})

    def test_viterbi_snaps_transition_to_punctuation_or_pause(self):
        words = [Word(0.0, 0.2, "one"), Word(0.2, 0.4, "two."),
                 Word(0.4, 0.6, "three"), Word(0.6, 0.8, "four")]
        turns = [Turn(0, 0.52, "A"), Turn(0.52, 0.8, "B")]
        self.assertEqual([w.speaker for w in align_words(words, turns, "midpoint")], list("AAAB"))
        tags = align_words(words, turns, "viterbi", sentence_penalty=True)
        self.assertEqual([w.speaker for w in tags], list("AABB"))
        self.assertEqual([w[:3] for w in tags], [w[:3] for w in words])
        paused = [Word(0.0, 0.2, "one"), Word(0.2, 0.4, "two"),
                  Word(0.6, 0.8, "three"), Word(0.8, 1.0, "four")]
        self.assertEqual([w.speaker for w in align_words(
            paused, [Turn(0, 0.72, "A"), Turn(0.72, 1.0, "B")], "viterbi",
        )], list("AABB"))

    def test_timing_gaps_and_zero_length_words(self):
        words = [Word(0, 0, "hey"), Word(0.14, 0.16, "there"), Word(0.8, 1.0, "wait")]
        turns = [Turn(0, 0.16, "A")]
        for strategy in ("midpoint", "viterbi"):
            with self.subTest(strategy=strategy):
                self.assertEqual([w.speaker for w in align_words(words, turns, strategy)], ["A", "A", None])
                self.assertTrue(all(w.speaker is None for w in align_words(words, [], strategy)))

    def test_same_recording_scores_both_fusion_strategies(self):
        words = [Word(0, 0.2, "one"), Word(0.2, 0.4, "two."),
                 Word(0.4, 0.6, "three"), Word(0.6, 0.8, "four")]
        reference_words = [word._replace(speaker=speaker) for word, speaker in zip(words, "AABB")]
        scores = score_recording([Turn(0, 0.4, "A"), Turn(0.4, 0.8, "B")],
                                 [Turn(0, 0.52, "X"), Turn(0.52, 0.8, "Y")],
                                 0.8, words, reference_words, HYBRID_ARM)
        self.assertEqual(scores["viterbi"]["cpwer"]["rate"], 0)
        self.assertEqual(scores["viterbi"]["wder"]["rate"], 0)
        self.assertEqual(scores["midpoint"]["cpwer"]["rate"], 0.5)
        self.assertEqual(scores["midpoint"]["wder"]["rate"], 0.25)

    def test_parse_preserves_cohere_seconds_and_rejects_malformed_intervals(self):
        self.assertEqual(parse_words([{"start": 0.01, "end": 0.27, "word": "Cohere"}]),
                         [Word(0.01, 0.27, "Cohere")])
        for start, end in [(-1, 0), (0.3, 0.2), (0, float("inf")), (float("nan"), 1)]:
            with self.subTest(start=start, end=end), self.assertRaises(ValueError):
                parse_words([{"start": start, "end": end, "word": "bad"}])


class ProtocolAdmissionTest(unittest.TestCase):
    def test_model_card_gate_rejects_noncommercial_weights_and_license_drift(self):
        blocked = Model("BUT-FIT/diarizen-wavlm-large-s80-md-v2", "main", "cc-by-nc-4.0")
        with self.assertRaisesRegex(ValueError, "Disallowed"):
            verify_model_card(blocked, blocked.license, False)
        verify_model_card(COMMUNITY, "cc-by-4.0", "auto")
        for license_id, gated in [(None, "auto"), ("apache-2.0", "auto"),
                                  ("cc-by-4.0", False), ("cc-by-4.0", None)]:
            with self.subTest(license=license_id, gated=gated), self.assertRaises(ValueError):
                verify_model_card(COMMUNITY, license_id, gated)

    def test_ci_refuses_live_and_allows_dry_run(self):
        with patch.dict(os.environ, {"CI": "true"}):
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr), self.assertRaises(SystemExit) as exit_:
                main([])
            self.assertEqual(exit_.exception.code, 2)
            self.assertIn("disabled in CI", stderr.getvalue())
            with contextlib.redirect_stdout(io.StringIO()) as output:
                self.assertEqual(main(["--dry-run"]), 0)
        self.assertEqual(json.loads(output.getvalue())["synthetic_scores"]["der_0.25"]["rate"], 0)

    def test_discarded_ledger_row_has_fixed_columns_and_one_line_reason(self):
        values = dict(iter=12, wave=2, exp_id="exp", arm_group="audio", family="modular",
                      primary={"der": 0.1}, guardrails={"rtfx": 23}, delta_vs_base=None,
                      held_out={}, status="DISCARDED", notes="Failed speed\tthreshold\r\n")
        with self.assertRaises(ValueError):
            format_tsv_row(**(values | {"notes": ""}))
        self.assertEqual(format_tsv_row(**values),
                         '12\t2\texp\taudio\tmodular\t{"der":0.1}\t{"rtfx":23}\tnull\t{}\tDISCARDED\tFailed speed threshold  ')


if __name__ == "__main__":
    unittest.main()
