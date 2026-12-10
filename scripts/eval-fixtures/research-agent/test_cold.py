"""Cold launcher boundary tests. All credential values are synthetic."""
import json
import os
from pathlib import Path
import subprocess
import sys
import unittest
from unittest.mock import patch

import cold


class ColdLauncherTest(unittest.TestCase):
    def test_sentinel_values_reach_only_the_provider_children(self):
        sentinel = {
            "AZURE_FOUNDRY_ENDPOINT": "https://foundry.invalid/openai/v1",
            "AZURE_FOUNDRY_KEY": "synthetic-foundry-sentinel",
            "AZURE_FOUNDRY_MODEL": "gpt-6.2-sol",
            "EVAL_EMBEDDING_URL": "https://embed.invalid/v1",
            "EMBED_API_KEY": "synthetic-embed-sentinel",
            "DEMO_SECURE_COOKIE": "true",
            "DEMO_STATE_FILE": "synthetic-state-sentinel",
            "QUIVR_ADMIN_KEY": "synthetic-admin-sentinel",
            "DOCKER_HOST": "tcp://unreachable.invalid:2376",
            "GIT_CONFIG_COUNT": "1",
            "NODE_OPTIONS": "--use-env-proxy",
            "CI_UNKNOWN_TOKEN": "synthetic-unrelated-sentinel",
        }
        args = [sys.executable, "-c", "import json,os; print(json.dumps(dict(os.environ)))"]
        with patch.dict(os.environ, sentinel, clear=True):
            provider, base = cold.clean_environment()
            ordinary = json.loads(cold.run(args, capture_output=True).stdout)
            eval_env = {**base, "QUIVR_EVAL_API_KEY": "synthetic-eval-sentinel"}
            evaluator = json.loads(cold.run(args, env=eval_env, capture_output=True).stdout)
            demo_env = cold.demo_environment(base, provider, {"HOST": "127.0.0.1"})
            demo = json.loads(cold.run(args, env=demo_env, capture_output=True).stdout)
            embed_env = {**base, **cold.embedding_environment(provider, Path("fixture.json"))}
            embed = json.loads(cold.run(args, env=embed_env, capture_output=True).stdout)
        self.assertFalse(set(sentinel) & ordinary.keys())
        self.assertFalse(set(sentinel) & evaluator.keys())
        self.assertEqual(set(sentinel) & demo.keys(),
                         {"AZURE_FOUNDRY_ENDPOINT", "AZURE_FOUNDRY_KEY", "AZURE_FOUNDRY_MODEL", "DEMO_SECURE_COOKIE"})
        self.assertEqual(demo["DEMO_SECURE_COOKIE"], "false")
        self.assertEqual(set(sentinel) & embed.keys(), {"EMBED_API_KEY"})

    def test_diagnostic_flag_is_dev_only_and_off_by_default(self):
        for split, flag, ok in (("heldout", "--diagnose", False), ("dev", "--diagnose", True)):
            with patch.object(sys, "argv", ["cold.py", "e", "h", "r", split, "o", flag]), \
                 patch.object(cold, "run", side_effect=RuntimeError("stopped after argument validation")):
                with self.assertRaises(RuntimeError if ok else SystemExit) as caught:
                    cold.main()
                self.assertEqual(ok, "validation" in str(caught.exception))

    def test_deadline_ends_unresponsive_child(self):
        with self.assertRaises(subprocess.TimeoutExpired):
            cold.run([sys.executable, "-c", "import signal; signal.pause()"], timeout=0)


if __name__ == "__main__":
    unittest.main()
