"""Owner tests for manifest loading, negotiation, derived caches and schema validators."""
from __future__ import annotations

import dataclasses
import hashlib
import tempfile
import time
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

import yaml

from quivr_plugin import ConfigurationError
from quivr_plugin import manifest as manifest_mod
from quivr_plugin.api_versions import FEATURE_SINCE, SUPPORTED_PLUGIN_API_VERSIONS
from quivr_plugin.manifest import (
    LoadedManifest,
    ManifestError,
    _SUPPORTED_VERSIONS,
    load_manifest,
    negotiate_plugin_api,
    strictly_speaks_plugin_api,
)

DATA = Path(__file__).resolve().parent / "data"
MANIFEST = DATA / "quivr-plugin.yaml"
SUBSCRIPTION_MANIFEST = DATA / "subscription-plugin.yaml"
CONTRIBUTIONS = ("normalizer", "subscription", "connector", "ingestion", "retrieval")


def _legacy_negotiate(declared_range: str) -> str | None:
    """The pre-cache implementation, kept to prove parity and measure the gain."""
    comparators = []
    for token in declared_range.split():
        match = manifest_mod._COMPARATOR.match(token)
        if not match:
            return None
        comparators.append((match.group(1) or "=", tuple(int(g) for g in match.group(2, 3, 4))))
    tests = {">=": lambda a, b: a >= b, ">": lambda a, b: a > b, "<=": lambda a, b: a <= b,
             "<": lambda a, b: a < b, "=": lambda a, b: a == b}
    for version in reversed(SUPPORTED_PLUGIN_API_VERSIONS):
        candidate = tuple(int(n) for n in version.split("."))
        if comparators and all(tests[op](candidate, bound) for op, bound in comparators):
            return version
    return None


class Negotiation(unittest.TestCase):
    def setUp(self) -> None:
        negotiate_plugin_api.cache_clear()
        strictly_speaks_plugin_api.cache_clear()

    def test_supported_versions_are_preparsed_in_order(self) -> None:
        self.assertEqual([version for version, _ in _SUPPORTED_VERSIONS],
                         list(SUPPORTED_PLUGIN_API_VERSIONS))
        for version, candidate in _SUPPORTED_VERSIONS:
            self.assertIsInstance(candidate, tuple)
            self.assertEqual(candidate, tuple(int(part) for part in version.split(".")))

    def test_negotiates_the_highest_admitted_supported_version(self) -> None:
        cases = {
            ">=0.1.0 <0.2.0": "0.1.0",
            ">=0.1.0 <0.3.0": "0.2.0",
            ">=0.3.0 <0.3.2": "0.3.1",
            "=0.3.0": "0.3.0",
            "0.3.0": "0.3.0",
            ">0.3.0 <=0.3.1": "0.3.1",
            ">0.3.0 <0.3.2": "0.3.1",
            ">=0.27.0 <0.29.0": "0.28.0",
            ">=0.28.0": "0.28.0",
            "  >=0.1.0   <0.2.0  ": "0.1.0",
        }
        for declared_range, expected in cases.items():
            with self.subTest(declared_range=declared_range):
                self.assertEqual(negotiate_plugin_api(declared_range), expected)

        for version in SUPPORTED_PLUGIN_API_VERSIONS:
            with self.subTest(version=version):
                self.assertEqual(negotiate_plugin_api(f"={version}"), version)

    def test_rejects_empty_unsatisfiable_and_malformed_ranges(self) -> None:
        for declared_range in (
            "",
            "   ",
            "<0.1.0",
            ">=0.29.0",
            ">=0.1.0 <0.2.0 >=0.1.5",
            ">0.3.1 <0.4.0",
            ">=0.1",
            "~0.1.0",
            ">=0.1.0, <0.2.0",
            "= 0.1.0",
            "v0.1.0",
        ):
            with self.subTest(declared_range=declared_range):
                self.assertIsNone(negotiate_plugin_api(declared_range))

    def test_strictly_speaks_requires_every_admitted_version_to_have_the_feature(self) -> None:
        cases = {
            ("normalizer", "=0.1.0"): True,
            ("normalizer", ">=0.1.0 <0.3.0"): True,
            ("normalizer", "=0.28.0"): True,
            ("subscription", ">=0.1.0 <0.3.0"): False,
            ("subscription", ">=0.2.0 <0.3.0"): True,
            ("subscription", "=0.1.0"): False,
            ("attachments", ">=0.3.0 <0.5.0"): False,
            ("attachments", ">=0.4.0 <0.5.0"): True,
            ("attachments", "=0.3.0"): False,
            ("instance_scope", "=0.3.1"): True,
            ("instance_scope", "=0.3.0"): False,
            ("instance_scope", ">=0.3.0 <0.3.2"): False,
            ("push", ">=0.5.0 <0.6.0"): True,
            ("candidate_temporal", ">=0.28.0"): True,
            ("candidate_temporal", ">=0.27.0"): False,
            ("missing_feature", "=0.28.0"): False,
            ("normalizer", "<0.1.0"): False,
            ("normalizer", ""): False,
            ("normalizer", "not-a-range"): False,
            ("normalizer", ">=0.1.0, <0.2.0"): False,
        }
        for (feature, declared_range), expected in cases.items():
            with self.subTest(feature=feature, declared_range=declared_range):
                self.assertIs(strictly_speaks_plugin_api(declared_range, feature), expected)

        for feature, since in FEATURE_SINCE.items():
            with self.subTest(feature=feature, since=since):
                self.assertTrue(strictly_speaks_plugin_api(f"={since}", feature))
                self.assertTrue(strictly_speaks_plugin_api(f">={since}", feature))

    def test_negotiation_results_are_cached(self) -> None:
        declared_range = ">=0.1.0 <0.2.0"
        self.assertEqual(negotiate_plugin_api(declared_range), "0.1.0")
        self.assertEqual(negotiate_plugin_api.cache_info().misses, 1)
        self.assertEqual(negotiate_plugin_api.cache_info().hits, 0)
        for _ in range(5):
            self.assertEqual(negotiate_plugin_api(declared_range), "0.1.0")
        info = negotiate_plugin_api.cache_info()
        self.assertEqual((info.hits, info.misses), (5, 1))

        self.assertTrue(strictly_speaks_plugin_api("=0.1.0", "normalizer"))
        self.assertEqual(strictly_speaks_plugin_api.cache_info().misses, 1)
        for _ in range(5):
            self.assertTrue(strictly_speaks_plugin_api("=0.1.0", "normalizer"))
        info = strictly_speaks_plugin_api.cache_info()
        self.assertEqual((info.hits, info.misses), (5, 1))


class LoadedManifestValues(unittest.TestCase):
    def setUp(self) -> None:
        self.loaded = load_manifest(MANIFEST)

    def test_digest_matches_the_bytes_and_is_cached(self) -> None:
        expected = "sha256:" + hashlib.sha256(MANIFEST.read_bytes()).hexdigest()
        self.assertEqual(self.loaded.digest, expected)
        with mock.patch.object(manifest_mod.hashlib, "sha256",
                               side_effect=AssertionError("digest must be cached")):
            for _ in range(10):
                self.assertEqual(self.loaded.digest, expected)

    def test_contributions_are_ordered_and_cached_after_the_first_read(self) -> None:
        class Declared:
            def __init__(self) -> None:
                object.__setattr__(self, "normalizer", object())
                object.__setattr__(self, "subscription", None)
                object.__setattr__(self, "connector", None)
                object.__setattr__(self, "ingestion", object())
                object.__setattr__(self, "retrieval", object())
                object.__setattr__(self, "reads", 0)

            def __getattribute__(self, name: str):
                if name in CONTRIBUTIONS:
                    reads = object.__getattribute__(self, "reads")
                    object.__setattr__(self, "reads", reads + 1)
                return object.__getattribute__(self, name)

        declared = Declared()
        loaded = LoadedManifest(path=Path("bench"), raw=b"", model=SimpleNamespace(contributions=declared))
        self.assertEqual(loaded.contributions, ["normalizer", "ingestion", "retrieval"])
        self.assertEqual(declared.reads, len(CONTRIBUTIONS))
        for _ in range(10):
            self.assertEqual(loaded.contributions, ["normalizer", "ingestion", "retrieval"])
        self.assertEqual(declared.reads, len(CONTRIBUTIONS))
        self.assertIsInstance(loaded._contributions, tuple)

    def test_plugin_api_and_strict_feature_queries_use_the_declared_range(self) -> None:
        self.assertEqual(self.loaded.plugin_api, "0.1.0")
        self.assertTrue(self.loaded.strictly_speaks("normalizer"))
        self.assertFalse(self.loaded.strictly_speaks("subscription"))

    def test_cached_derivations_keep_frozen_dataclass_semantics(self) -> None:
        other = load_manifest(MANIFEST)
        self.loaded.digest
        self.loaded.contributions
        self.assertEqual(self.loaded, other)
        self.assertTrue(dataclasses.is_dataclass(LoadedManifest))
        self.assertTrue(LoadedManifest.__dataclass_params__.frozen)
        with self.assertRaises(dataclasses.FrozenInstanceError):
            self.loaded.raw = b"replaced"
        self.assertEqual(dataclasses.replace(self.loaded), self.loaded)

    def test_load_manifest_accepts_a_directory_and_resolves_the_path(self) -> None:
        loaded = load_manifest(DATA)
        self.assertEqual(loaded.path, MANIFEST.resolve())
        self.assertEqual(loaded.digest, self.loaded.digest)

    def test_load_manifest_reports_missing_invalid_and_schema_mismatched_files(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            with self.assertRaisesRegex(ManifestError, "cannot read"):
                load_manifest(root / "missing.yaml")

            invalid = root / "invalid.yaml"
            invalid.write_text("id: [", encoding="utf-8")
            with self.assertRaisesRegex(ManifestError, "is not valid YAML"):
                load_manifest(invalid)

            mismatched = root / "mismatched.yaml"
            mismatched.write_text("id: example\n", encoding="utf-8")
            with self.assertRaisesRegex(ManifestError, "does not match the plugin manifest schema"):
                load_manifest(mismatched)


class YamlLoading(unittest.TestCase):
    def test_prefers_the_c_safe_loader_when_available(self) -> None:
        self.assertIs(manifest_mod._YAML_LOADER, getattr(yaml, "CSafeLoader", yaml.SafeLoader))

    def test_load_manifest_uses_the_configured_loader(self) -> None:
        with mock.patch.object(manifest_mod.yaml, "load", wraps=yaml.load) as loading:
            load_manifest(MANIFEST)
        self.assertIs(loading.call_args.kwargs["Loader"], manifest_mod._YAML_LOADER)

    def test_yaml_only_scalars_are_converted_the_same_with_either_safe_loader(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "dated.yaml"
            path.write_text(MANIFEST.read_text(encoding="utf-8") + "\ndescription: 2026-01-02\n",
                            encoding="utf-8")
            for loader in {yaml.SafeLoader, getattr(yaml, "CSafeLoader", yaml.SafeLoader)}:
                with self.subTest(loader=loader.__name__):
                    with mock.patch.object(manifest_mod, "_YAML_LOADER", loader):
                        self.assertEqual(load_manifest(path).model.description, "2026-01-02")


class SchemaValidation(unittest.TestCase):
    def setUp(self) -> None:
        self.loaded = load_manifest(SUBSCRIPTION_MANIFEST)

    def test_schema_validators_are_reused_for_identity_and_equal_schemas(self) -> None:
        class IdentitySchema(dict):
            def __eq__(self, other):
                raise AssertionError("an identical schema object must not be compared")

            __hash__ = None

        schema = IdentitySchema({"type": "object"})
        validator = SimpleNamespace(schema=schema)
        with mock.patch.object(manifest_mod, "compile_schema", return_value=validator) as compile_schema:
            self.assertIs(self.loaded._schema_validator("identity", schema), validator)
            self.assertIs(self.loaded._schema_validator("identity", schema), validator)
            compile_schema.assert_called_once_with(schema)

        equal_copy = {"type": "object", "properties": {}}
        validator.schema = equal_copy
        self.loaded._validators["identity"] = validator
        with mock.patch.object(manifest_mod, "compile_schema",
                               side_effect=AssertionError("equal schema must be reused")):
            self.assertIs(self.loaded._schema_validator("identity", {"properties": {}, "type": "object"}),
                          validator)

    def test_configuration_expression_and_subscription_errors_keep_their_pointers(self) -> None:
        with self.assertRaises(ConfigurationError) as caught:
            self.loaded.validate_configuration({"mode": "bogus"})
        self.assertTrue(any(problem.startswith("/mode:") for problem in caught.exception.problems),
                        caught.exception.problems)

        expression_problems = self.loaded.validate_expression({"kind": "regex", "text": "x"})
        self.assertTrue(any(problem.startswith("/") for problem in expression_problems), expression_problems)
        configuration_problems = self.loaded.validate_subscription_configuration({"case_sensitive": "yes"})
        self.assertTrue(any(problem.startswith("/case_sensitive:") for problem in configuration_problems),
                        configuration_problems)

        self.assertEqual(self.loaded.validate_expression({"kind": "substring", "text": "x"}), [])
        self.assertEqual(self.loaded.validate_subscription_configuration({"case_sensitive": True}), [])

    def test_nullable_schemas_skip_validation(self) -> None:
        normalizer = load_manifest(MANIFEST)
        self.assertIsNone(normalizer._schema_validator("absent", None))
        normalizer.validate_configuration({"mode": "ok"})
        self.assertEqual(normalizer.validate_expression({"anything": True}), [])


class ManifestBenchmark(unittest.TestCase):
    RANGES = (
        "=0.1.0",
        ">=0.1.0 <0.2.0",
        ">=0.3.0 <0.3.2",
        ">=0.4.0 <0.5.0",
        ">=0.27.0 <0.29.0",
        ">=0.28.0",
    )

    def best_of(self, run, loops=5) -> float:
        best = float("inf")
        for _ in range(loops):
            started = time.perf_counter()
            run()
            best = min(best, time.perf_counter() - started)
        return best

    def test_paired_benchmark_for_cached_negotiation(self) -> None:
        for declared_range in self.RANGES:
            self.assertEqual(negotiate_plugin_api(declared_range), _legacy_negotiate(declared_range))
        negotiate_plugin_api.cache_clear()
        for declared_range in self.RANGES:
            negotiate_plugin_api(declared_range)

        repetitions = 400

        def legacy() -> None:
            for _ in range(repetitions):
                for declared_range in self.RANGES:
                    _legacy_negotiate(declared_range)

        def cached() -> None:
            for _ in range(repetitions):
                for declared_range in self.RANGES:
                    negotiate_plugin_api(declared_range)

        before = self.best_of(legacy)
        after = self.best_of(cached)
        speedup = before / after
        print(f"negotiate_plugin_api: before {before * 1000:.2f} ms, "
              f"after {after * 1000:.2f} ms ({speedup:.1f}x faster)")
        self.assertGreaterEqual(
            speedup, 2.0,
            f"cached negotiation {after * 1000:.2f} ms vs legacy {before * 1000:.2f} ms",
        )

    def test_paired_benchmark_for_cached_digest(self) -> None:
        loaded = load_manifest(MANIFEST)
        expected = loaded.digest

        def legacy() -> None:
            for _ in range(2000):
                "sha256:" + hashlib.sha256(loaded.raw).hexdigest()

        def cached() -> None:
            for _ in range(2000):
                loaded.digest

        before = self.best_of(legacy)
        after = self.best_of(cached)
        speedup = before / after
        print(f"LoadedManifest.digest: before {before * 1000:.2f} ms, "
              f"after {after * 1000:.2f} ms ({speedup:.1f}x faster)")
        self.assertEqual(loaded.digest, expected)
        self.assertGreaterEqual(
            speedup, 2.0,
            f"cached digest {after * 1000:.2f} ms vs recompute {before * 1000:.2f} ms",
        )


if __name__ == "__main__":
    unittest.main()
