#!/usr/bin/env python3
"""Run one synthetic split on clean Docker dependencies and host processes."""
import base64
import json
import os
from pathlib import Path
import secrets
import signal
import subprocess
import sys
import time
import urllib.error
import urllib.request

ENGINE = "584f8e8545c81e0897a6616f1003e7674068d186"
HARNESS = "bf105029b933722eb03ddfd8bc80e2f3824b5524"  # local diagnostic: the agent with the dev stage counts (diag.ts)
FROZEN = "d4023bc17eec32b86243aa8e49f036d40d8f2f5b"
MODEL_APIS = {
    "gpt-6.2-sol": "responses",
    "DeepSeek-V4.1-Flash-1017": "chat",
    "mistral-large-4-latest": "chat",
}
ROUTING_ENV = {
    "AZURE_FOUNDRY_MODELS": ",".join(MODEL_APIS),
    "AZURE_FOUNDRY_MODEL_APIS": ",".join(f"{model}={api}" for model, api in MODEL_APIS.items()),
}


PROVIDER_VARIABLES = ("AZURE_FOUNDRY_ENDPOINT", "AZURE_FOUNDRY_KEY", "AZURE_FOUNDRY_MODEL",
                      "EVAL_EMBEDDING_URL", "EMBED_API_KEY")
BASE_VARIABLES = ("PATH", "HOME", "USER", "LOGNAME", "LANG", "LC_ALL", "TMPDIR",
                  "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "SSL_CERT_FILE", "SSL_CERT_DIR")


def clean_environment():
    provider = {name: os.environ[name] for name in PROVIDER_VARIABLES if name in os.environ}
    base = {name: os.environ[name] for name in BASE_VARIABLES if name in os.environ}
    base.update(DOCKER_CONTEXT="default", GIT_TERMINAL_PROMPT="0")
    os.environ.clear()
    os.environ.update(base)
    return provider, base


def demo_environment(base, provider, local_settings):
    # Never inherit cookie mode, demo state paths, admin routes, or embedding credentials.
    azure = {name: provider[name] for name in PROVIDER_VARIABLES if name.startswith("AZURE_")}
    return {**base, **local_settings, **azure, **ROUTING_ENV, "DEMO_SECURE_COOKIE": "false"}


def embedding_environment(provider, config_path):
    return {"EMBED_API_KEY": provider["EMBED_API_KEY"], "QUIVR_MULTIMODAL_EMBED_CONFIG": str(config_path)}


def run(command, *, timeout=30, check=True, capture_output=False, text=False, **kwargs):
    """Bound both the command and descendants that share its process group."""
    if capture_output:
        kwargs.update(stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    with subprocess.Popen(command, start_new_session=True, text=text, **kwargs) as process:
        try:
            stdout, stderr = process.communicate(timeout=timeout)
        except BaseException:
            try:
                os.killpg(process.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            process.wait(timeout=5)
            raise
        result = subprocess.CompletedProcess(command, process.returncode, stdout, stderr)
    if check:
        result.check_returncode()
    return result


def write_private(path, data):
    path.write_text(json.dumps(data, indent=2) + "\n")
    path.chmod(0o600)


def stack_phase(engine, project, phase, path):
    # Separate timed process: Stack.up may wait on multiple dependency builds.
    # Its input contains only synthetic engine credentials, never provider keys.
    os.chdir(engine)
    sys.path.insert(0, str(engine / "scripts"))
    import connector_plugin
    import local
    import normalizer_plugin
    import subscription_plugin

    if phase == "down":
        local.Stack(project).down(reset=False)
        return 0

    config = json.loads(path.read_text())

    class ResearchStack(local.Stack):
        def uses_tei(self):
            return False

        def uses_fast_ingestion(self):
            return False

        def config(self):
            super().config()
            for name in ("config.json", "worker.json"):
                path = self.directory / name
                engine_config = json.loads(path.read_text())
                engine_config["plugins"].extend(config["pins"])
                engine_config["ingestion"] = {"default": "multimodal.embed"}
                write_private(path, engine_config)
            path = self.directory / "secrets/QUIVR_API_KEYS"
            keys = json.loads(path.read_text())
            keys[config["mcp_key"]] = {
                "organization": "org_d", "actions": ["corpora:read", "content:read", "search:query"], "corpora": ["*"],
            }
            keys[config["eval_key"]] = {
                "organization": "org_d", "corpora": ["*"],
                "actions": ["corpora:read", "corpora:write", "content:read", "content:write", "blobs:read", "blobs:write"],
            }
            write_private(path, keys)

        def engine_environment(self, config_name):
            env = super().engine_environment(config_name)
            rings = json.loads(env.get("QUIVR_ENGINE_PLUGIN_KEYS", "{}"))
            rings.update({"audio-transcribe": config["ring"], "multimodal.embed": config["ring"]})
            env["QUIVR_ENGINE_PLUGIN_KEYS"] = json.dumps(rings)
            return env

    stack = ResearchStack(project)
    stack.mutate_state(lambda state: state.update(dev_profile="fast", push_plugin=False, fixture_plugin=False))
    normalizer_plugin.select(stack, "none")
    subscription_plugin.select(stack, False, "off", template=False)
    connector_plugin.select(stack, False)
    connector_plugin.select_first_party(stack, ["core-retrieve"])
    stack.up()
    return 0


def preflight(harness, runner):
    script = """
      import assert from "node:assert/strict";
      import { pathToFileURL } from "node:url";
      const [harness, runner, models, routing] = process.argv.slice(1);
      const load = (path) => import(pathToFileURL(path).href);
      const { readAgentConfig, apiOf, sessionFields } = await load(harness + "/quivr-search/agent/config.ts");
      const contract = await load(harness + "/quivr-search/agent/contract.ts");
      const evaluator = await load(runner + "/scripts/eval-fixtures/research-agent/wire.mjs");
      assert.equal(evaluator.ABSTENTION_TEXT, contract.ABSTENTION_TEXT);
      const expected = JSON.parse(routing);
      for (const model of Object.keys(expected)) {
        const config = readAgentConfig({
          DEMO_AGENT_ENABLED: "true", AZURE_FOUNDRY_ENDPOINT: "https://foundry.invalid/openai/v1",
          AZURE_FOUNDRY_KEY: "preflight-placeholder", AZURE_FOUNDRY_MODEL: model,
          AZURE_FOUNDRY_MODELS: models, AZURE_FOUNDRY_MODEL_APIS: Object.entries(expected).map(p => p.join("=")).join(","),
          QUIVR_API_URL: "http://127.0.0.1:8080", QUIVR_MCP_READ_API_KEY: "preflight-placeholder",
        });
        assert.equal(config.enabled, true);
        assert.equal(sessionFields(config).agent_default_model, model);
        assert.deepEqual(sessionFields(config).agent_models, Object.keys(expected));
        assert.equal(apiOf(config, model), expected[model]);
      }
      console.log("Public refusal and all three deployment routes verified offline");
    """
    run(["node", "--input-type=module", "-e", script, str(harness), str(runner),
         ROUTING_ENV["AZURE_FOUNDRY_MODELS"], json.dumps(MODEL_APIS)])



def main():
    os.umask(0o077)
    provider, common = clean_environment()
    if len(sys.argv) == 6 and sys.argv[1] == "--stack-phase":
        _, _, engine, project, phase, config = sys.argv
        if phase not in ("up", "down") or not project.startswith("quivr-research-35977-"):
            raise SystemExit("Invalid isolated stack phase")
        return stack_phase(Path(engine), project, phase, Path(config))
    if len(sys.argv) not in (6, 7) or sys.argv[4] not in {"dev", "heldout"} or sys.argv[6:] not in ([], ["--prepare-only"], ["--diagnose"]):
        raise SystemExit("usage: quivr-cold.py ENGINE HARNESS RUNNER dev|heldout NEW_OUT_DIR [--prepare-only|--diagnose]")
    diagnose = sys.argv[6:] == ["--diagnose"]
    if diagnose and sys.argv[4] != "dev":
        raise SystemExit("--diagnose records stage counts for the dev split only")
    engine, harness, runner = [Path(arg).resolve() for arg in sys.argv[1:4]]
    split, out = sys.argv[4], Path(sys.argv[5]).resolve()
    for tree, sha in ((engine, ENGINE), (harness, HARNESS), (runner, None)):
        head = run(["git", "-C", str(tree), "rev-parse", "HEAD"], text=True, capture_output=True).stdout.strip()
        dirty = run(["git", "-C", str(tree), "status", "--porcelain", "--untracked-files=no"], capture_output=True).stdout
        if (sha and head != sha) or dirty:
            raise SystemExit(f"Expected a clean pinned checkout in {tree}")
    runner_sha = run(["git", "-C", str(runner), "rev-parse", "HEAD"], text=True, capture_output=True).stdout.strip()
    files = ["scripts/eval-fixtures/research-agent/" + name for name in ("cases.mjs", "corpus.mjs", "audio.mjs")]
    run(["git", "-C", str(runner), "diff", "--exit-code", "--quiet", FROZEN, "--", *files], check=True)
    tracked_launcher = runner / "scripts/eval-fixtures/research-agent/cold.py"
    if tracked_launcher.read_bytes() != Path(__file__).read_bytes():
        raise SystemExit("Use the bootstrap shipped with the pinned runner checkout")
    preflight(harness, runner)
    cli = str(runner / "scripts/eval-research-agent.mjs")
    run(["node", cli, "--split", split, "--validate-only"])
    os.chdir(engine)
    sys.path.insert(0, str(engine / "scripts"))
    import connector_plugin
    import local
    import normalizer_plugin
    import ports

    if sys.argv[6:] == ["--prepare-only"]:
        print("Pinned checkouts and local stack imports verified")
        return 0

    for name in PROVIDER_VARIABLES:
        if not provider.get(name):
            raise SystemExit(f"Set {name} privately before launching")
    model = provider["AZURE_FOUNDRY_MODEL"]
    if model not in MODEL_APIS:
        raise SystemExit("Select one of the three pinned deployment IDs in AZURE_FOUNDRY_MODEL")
    embedding_url = provider["EVAL_EMBEDDING_URL"]
    foundry_url = provider["AZURE_FOUNDRY_ENDPOINT"]
    if not (foundry_url.startswith("https://")
            and foundry_url.rstrip("/").endswith("/openai/v1")
            and embedding_url.startswith("https://")):
        raise SystemExit("Use HTTPS Foundry /openai/v1 and EmbeddingGemma 2 embeddings base URLs")
    run(["docker", "compose", "version"])
    web = harness / "quivr-search"
    run(["npm", "ci", "--no-audit", "--no-fund"], cwd=web, timeout=300)
    run(["npm", "run", "build:agent"], cwd=web, timeout=120)
    out.mkdir(parents=True, exist_ok=False)
    # Opt-in, dev only: counts and enums per dev turn in diag.jsonl; the table of dev questions stays private.
    diag_table, diag_out = out / "diag-table.private.json", out / "diag.jsonl"
    if diagnose:
        run(["node", str(runner / "scripts/research-agent-diag.mjs"), "table", str(diag_table)], cwd=runner)
    project = f"quivr-research-35977-{split}-{secrets.token_hex(4)}"
    ring = {"active": "local", "keys": [{"id": "local", "secret":
            base64.urlsafe_b64encode(secrets.token_bytes(32)).decode().rstrip("=")}]}
    eval_key, mcp_key, transcribe_key, demo_password = (secrets.token_hex(32) for _ in range(4))
    pins, children = [], []

    stack = local.Stack(project)
    stack_config = stack.directory / "research-stack.json"
    stack_command = [sys.executable, str(tracked_launcher), "--stack-phase", str(engine), project]

    def start(command, cwd, env, logname):
        log = stack.directory / logname
        with log.open("w") as output:
            proc = subprocess.Popen(command, cwd=cwd, env=env, stdout=output, stderr=output, start_new_session=True)
        children.append(proc)
        return proc, log

    def await_http(proc, url, expected, log):
        deadline = time.monotonic() + 30
        while time.monotonic() < deadline and proc.poll() is None:
            try:
                with urllib.request.urlopen(url, timeout=1) as response:
                    if response.status == expected:
                        return
            except urllib.error.HTTPError as error:
                if error.code == expected:
                    return
            except OSError:
                pass
            time.sleep(.2)
        raise RuntimeError(f"No expected response at {url}. Inspect {log}")

    def build(name):
        executable = stack.directory / name
        run([local.GO, "build", "-o", str(executable), "."],
            cwd=engine / "plugins" / name, timeout=600)
        return executable

    def plugin(binary, manifest, configuration, env, **extra):
        port = ports.allocate()
        child_env = {**common, **env, "QUIVR_PLUGIN_HOST": "127.0.0.1", "QUIVR_PLUGIN_PORT": str(port),
                     "QUIVR_PLUGIN_MANIFEST": str(manifest), "QUIVR_PLUGIN_SIGNING_KEYS": json.dumps(ring)}
        proc, log = start([str(binary)], manifest.parent, child_env, binary.name + ".log")
        normalizer_plugin.await_sidecars([(proc, lambda: connector_plugin.healthy_port(port), str(log))])
        pins.append(dict(manifest=str(manifest), endpoint=f"http://127.0.0.1:{port}", configuration=configuration, **extra))

    def interrupted(*_):
        raise KeyboardInterrupt()

    signal.signal(signal.SIGTERM, interrupted)
    try:
        port = ports.allocate()
        audio_url = f"http://127.0.0.1:{port}"
        proc, log = start(["node", str(runner / "scripts/eval-fixtures/research-agent/audio.mjs")], runner,
                          {**common, "RESEARCH_EVAL_TRANSCRIPTION_PORT": str(port),
                           "RESEARCH_EVAL_TRANSCRIPTION_KEY": transcribe_key}, "audio-fixture.log")
        await_http(proc, audio_url, 404, log)
        plugin(build("audio-transcribe"), engine / "plugins/audio-transcribe/quivr-plugin.yaml",
               {"endpoint_url": audio_url, "api_key_env": "RESEARCH_EVAL_TRANSCRIPTION_KEY", "diarize": True},
               {"RESEARCH_EVAL_TRANSCRIPTION_KEY": transcribe_key}, routes=[{"media_type": "audio/wav", "mode": "required"}])
        embed = build("multimodal-embed")
        cfg = json.loads((engine / "plugins/multimodal-embed/examples/embeddinggemma-2.json").read_text())
        cfg["base_url"] = embedding_url
        path, manifest = (stack.directory / name for name in ("embedding-config.json", "embedding-manifest.json"))
        write_private(path, cfg)
        with manifest.open("w") as handle:
            run([str(embed), "configure", str(path)], stdout=handle)
        spaces = json.loads(manifest.read_text())["contributions"]["ingestion"]["spaces"]
        plugin(embed, manifest, cfg, embedding_environment(provider, path), spaces={space: "served" for space in spaces})

        write_private(stack_config, dict(pins=pins, ring=ring, mcp_key=mcp_key, eval_key=eval_key))
        run([*stack_command, "up", str(stack_config)], timeout=1800)
        stack.state = json.loads(stack.statefile.read_text())
        engine_url = f"http://127.0.0.1:{stack.state['api_port']}"
        mcp_url = engine_url + "/mcp"
        def mcp(method, **params):
            req = urllib.request.Request(mcp_url, method="POST",
                data=json.dumps({"jsonrpc": "2.0", "id": 1, "method": method, "params": params}).encode(),
                headers={"Authorization": "Bearer " + mcp_key, "Content-Type": "application/json",
                         "Accept": "application/json, text/event-stream"})
            with urllib.request.urlopen(req, timeout=10) as response:
                return json.load(response)["result"]

        tools = {tool["name"] for tool in mcp("tools/list")["tools"]}
        if not {"search", "facets", "read_record", "list_corpora"}.issubset(tools) or "ingest_text" in tools:
            raise RuntimeError("Expected read-only MCP tool catalogue")
        label = "Dev" if split == "dev" else "Holdout"
        names = ",".join(f"Research Eval {label} {kind} v1" for kind in ("Dated", "Undated"))
        # Match the runner's idempotent create payload before demo allowlist discovery.
        for name in names.split(","):
            fields = [{"name": "archive_publication_date", "type": "datetime", "roles": ["filter"],
                       "source_pointer": "/extensions/quivr.metadata/data/published_at"}] if " Dated " in name else []
            req = urllib.request.Request(engine_url + "/v0/corpora", method="POST",
                headers={"Authorization": "Bearer " + eval_key, "Content-Type": "application/json"},
                data=json.dumps({"name": name, "idempotency_key": name, "retrieval": {"fields": fields}}).encode())
            with urllib.request.urlopen(req, timeout=10) as response:
                if response.status != 201 or not json.load(response).get("corpus_id"):
                    raise RuntimeError("Could not create the isolated corpus")
        listed = mcp("tools/call", name="list_corpora", arguments={})
        corpora = listed.get("structuredContent") or json.loads(listed["content"][0]["text"])
        if not set(names.split(",")).issubset({item["name"] for item in corpora["items"]}):
            raise RuntimeError("MCP read key cannot see both selected fixture corpora")
        port = ports.allocate()
        agent_url = f"http://127.0.0.1:{port}"
        proc, log = start(["node", "server.mjs"], web,
            demo_environment(common, provider, {
                "PORT": str(port), "HOST": "127.0.0.1", "DEMO_PASSWORD": demo_password,
                "DEMO_AGENT_ENABLED": "true", "QUIVR_DEMO_WARM_FACETS": "false", "QUIVR_DEMO_CORPORA": names,
                "QUIVR_API_URL": engine_url, "QUIVR_API_KEY": stack.state["demo"],
                "QUIVR_MCP_URL": mcp_url, "QUIVR_MCP_READ_API_KEY": mcp_key,
                **({"QUIVR_AGENT_DIAG_TABLE": str(diag_table), "QUIVR_AGENT_DIAG_OUT": str(diag_out)} if diagnose else {}),
            }), "demo.log")
        await_http(proc, agent_url + "/healthz", 204, log)
        write_private(out / "bootstrap.json", dict(engine=ENGINE, harness=HARNESS, runner=runner_sha,
              split=split, model=model, model_api=MODEL_APIS[model], provider_verified=False, diagnostic=diagnose))
        code = run(["node", cli, "--split", split, "--agent-url", agent_url, "--quivr-url", engine_url,
              "--model", model, "--mode", "deep", "--out", str(out)],
              cwd=runner, timeout=5400, check=False, env={**common, "QUIVR_EVAL_API_KEY": eval_key, "DEMO_PASSWORD": demo_password}).returncode
        if diagnose:
            summary = run(["node", str(runner / "scripts/research-agent-diag.mjs"), "summary", str(diag_out)],
                          cwd=runner, check=False, capture_output=True, text=True)
            if summary.returncode == 0:
                write_private(out / "diag-summary.json", json.loads(summary.stdout))
            print("Stage counts: " + ("diag-summary.json written" if summary.returncode == 0 else "no turn was recorded"))
        return code
    finally:
        try:
            if stack_config.exists():
                run([*stack_command, "down", str(stack_config)], timeout=120)
        finally:
            for proc in reversed(children):
                if proc.poll() is None:
                    proc.terminate()
                    try:
                        proc.wait(timeout=8)
                    except subprocess.TimeoutExpired:
                        proc.kill()
                        proc.wait(timeout=5)
            print(f"Private state/logs: {stack.directory}. Remove retained volumes with QUIVR_PROJECT={project} make reset from the engine checkout.")


if __name__ == "__main__":
    sys.exit(main())
