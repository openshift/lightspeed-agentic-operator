"""Cluster-free tests for the model smoke runner (e2e-smoke.sh)."""
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

SCRIPTS = Path(__file__).parent
MATRIX = [
    {"route": "claude", "model": "claude-haiku-5-5"},
    {"route": "openai", "model": "gpt-6-luna"},
    {"route": "anthropic", "model": "claude-haiku-5-5"},
    {"route": "bedrock-openai", "model": "openai.gpt-6-luna"},
    {"route": "openai", "model": "gpt-6.1-sol"},
]
SECRETS = {
    "openai": "sk-openai-sensitive",
    "anthropic": "sk-ant-sensitive",
    "bedrock_access": "AKIASENSITIVE",
    "bedrock_secret": "bedrock-secret-sensitive",
    "private_key": "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7sensitive\n-----END PRIVATE KEY-----\n",
}

STUB_LIB = '''
log_info() { echo "INFO: $*" >&2; }
log_error() { echo "ERROR: $*" >&2; }
log_warn() { echo "WARN: $*" >&2; }
check_prerequisites() { :; }
modelversions() { [[ "$1" == matrix ]] && echo "$SMOKE_MATRIX"; return 0; }
parse_snapshot() { :; }
deploy_operator() { touch "$CALLS/deploy"; }
ensure_e2e_otel() { :; }
cleanup_e2e_otel() { :; }
cleanup_operator() { touch "$CALLS/cleanup"; }
'''

# Stub `go test`: records its environment and leaks every credential through
# output, a per-entry artifact and the summary.
STUB_GO = r'''#!/bin/bash
env > "$CALLS/go-env"
printf '%s\n' "$*" > "$CALLS/go-args"
leak="$(cat "$OPENAI_PROVIDER_KEY_PATH") $(cat "$ANTHROPIC_PROVIDER_KEY_PATH") $BEDROCK_AWS_ACCESS_KEY_ID $BEDROCK_AWS_SECRET_ACCESS_KEY"
echo "leaked: $leak"
python3 -c 'import json,sys; print(json.dumps(json.load(open(sys.argv[1]))["private_key"]))' "$VERTEX_PROVIDER_KEY_PATH"
mkdir -p "$ARTIFACT_DIR/smoke/openai/gpt-6-luna"
echo "$leak" > "$ARTIFACT_DIR/smoke/openai/gpt-6-luna/sandbox-ls-analysis-e2e-smoke-1.log"
python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["private_key"])' "$VERTEX_PROVIDER_KEY_PATH" \
    >> "$ARTIFACT_DIR/smoke/openai/gpt-6-luna/sandbox-ls-analysis-e2e-smoke-1.log"
echo "| openai | gpt-6-luna | failed | $leak |" > "$ARTIFACT_DIR/smoke-summary.md"
if [[ -n "${REMOVE_KEY_MID_RUN:-}" ]]; then
    rm -f "$ANTHROPIC_PROVIDER_KEY_PATH"
fi
exit "${GO_EXIT:-0}"
'''

STUB_GIT = '''#!/bin/bash
[[ "$1" == clone ]] && mkdir -p "${@: -1}"
[[ "$*" == *rev-parse* ]] && echo localcommit
exit 0
'''

STUB_OC = '''#!/bin/bash
if [[ "$1 $2" == "get configmap" ]]; then
    if [[ -n "${CONFIGMAP_ERROR:-}" ]]; then echo "$CONFIGMAP_ERROR" >&2; exit 1; fi
    if [[ -n "${CONFIGMAP_EMPTY:-}" ]]; then exit 0; fi
    echo "{\\"containers\\":[{\\"image\\":\\"${CLUSTER_SANDBOX_IMAGE:-$SANDBOX_IMAGE}\\"}]}"
    exit 0
fi
echo "operator log mentions $BEDROCK_AWS_SECRET_ACCESS_KEY"
'''


class SmokeRunnerTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)
        scripts = self.root / "repo/scripts"
        scripts.mkdir(parents=True)
        for name in ("e2e-smoke.sh", "e2e-redact.py"):
            (scripts / name).write_text((SCRIPTS / name).read_text())
        (scripts / "e2e-lib.sh").write_text(STUB_LIB)
        self.script = scripts / "e2e-smoke.sh"
        self.bin = self.root / "bin"
        self.bin.mkdir()
        for name, body in (("go", STUB_GO), ("git", STUB_GIT), ("oc", STUB_OC)):
            path = self.bin / name
            path.write_text(body)
            path.chmod(0o755)
        self.calls = self.root / "calls"
        self.calls.mkdir()
        self.artifacts = self.root / "artifacts"
        keys = self.root / "keys"
        keys.mkdir()
        (keys / "openai").write_text(SECRETS["openai"] + "\n")
        (keys / "anthropic").write_text(SECRETS["anthropic"])
        (keys / "vertex.json").write_text(json.dumps({"type": "service_account", "private_key": SECRETS["private_key"]}))
        self.creds = {
            "VERTEX_PROVIDER_KEY_PATH": str(keys / "vertex.json"),
            "VERTEX_PROJECT_ID": "project",
            "OPENAI_PROVIDER_KEY_PATH": str(keys / "openai"),
            "ANTHROPIC_PROVIDER_KEY_PATH": str(keys / "anthropic"),
            "BEDROCK_AWS_ACCESS_KEY_ID": SECRETS["bedrock_access"],
            "BEDROCK_AWS_SECRET_ACCESS_KEY": SECRETS["bedrock_secret"],
        }

    def tearDown(self):
        self.tmp.cleanup()

    def run_smoke(self, creds=None, cwd=None, **env):
        drop = set(self.creds) | {"E2E_SMOKE_TIMEOUT", "E2E_SUITE_TIMEOUT", "E2E_OPERATOR_COMMIT", "SNAPSHOT",
                                  "E2E_PROVIDER", "E2E_MODEL", "AZUREOPENAI_PROVIDER_KEY_PATH", "E2E_SMOKE_ROUTES",
                                  "SANDBOX_IMAGE", "IMG"}
        full_env = {
            **{k: v for k, v in os.environ.items() if k not in drop},
            "PATH": f"{self.bin}:{os.environ['PATH']}",
            "ARTIFACT_DIR": str(self.artifacts),
            "CALLS": str(self.calls),
            "SMOKE_MATRIX": json.dumps(MATRIX),
            "E2E_PROVIDER": "openai",
            "SANDBOX_IMAGE": "quay.io/example/lightspeed-agentic-sandbox:abc",
            **(self.creds if creds is None else creds),
            **env,
        }
        return subprocess.run(["bash", str(self.script)], env=full_env, capture_output=True, text=True, cwd=cwd)

    def go_env(self):
        return dict(line.split("=", 1) for line in (self.calls / "go-env").read_text().splitlines() if "=" in line)

    def test_missing_credentials_fail_before_cluster_work(self):
        creds = {k: v for k, v in self.creds.items() if k not in ("ANTHROPIC_PROVIDER_KEY_PATH", "BEDROCK_AWS_SECRET_ACCESS_KEY")}
        result = self.run_smoke(creds)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("anthropic: ANTHROPIC_PROVIDER_KEY_PATH is not set", result.stderr)
        self.assertIn("bedrock-openai: BEDROCK_AWS_SECRET_ACCESS_KEY is not set", result.stderr)
        self.assertFalse((self.calls / "deploy").exists())
        self.assertFalse((self.calls / "go-env").exists())

    def test_empty_key_file_is_missing(self):
        empty = self.root / "empty"
        empty.write_text("\n")
        result = self.run_smoke({**self.creds, "OPENAI_PROVIDER_KEY_PATH": str(empty)})
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("openai: OPENAI_PROVIDER_KEY_PATH is not a readable, non-empty file", result.stderr)
        self.assertFalse((self.calls / "go-env").exists())

    def test_runs_single_smoke_test_with_scenario_settings(self):
        result = self.run_smoke(E2E_OPERATOR_COMMIT="abc123")
        self.assertEqual(result.returncode, 0, result.stderr)
        args = (self.calls / "go-args").read_text()
        self.assertIn("-run ^TestModelSmoke$", args)
        self.assertIn("-count=1", args)
        # 5 entries x (8m + 2m) + 25m
        self.assertIn(f"-timeout {5 * 600 + 1500}s", args)
        env = self.go_env()
        self.assertEqual(env["E2E_SCENARIO_TAGS"], "smoke")
        self.assertEqual(env["E2E_SKIP_SCENARIOS"], "")
        self.assertEqual(env["E2E_SMOKE_TIMEOUT"], "8m")
        self.assertEqual(env["E2E_OPERATOR_COMMIT"], "abc123")
        self.assertNotIn("E2E_PROVIDER", env)
        self.assertTrue(env["E2E_SCENARIOS_DIR"])
        self.assertTrue((self.calls / "cleanup").exists())

    def test_suite_timeout_follows_smoke_timeout(self):
        result = self.run_smoke(E2E_SMOKE_TIMEOUT="90s")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(f"-timeout {5 * 210 + 1500}s", (self.calls / "go-args").read_text())

    def test_invalid_smoke_timeout_fails(self):
        result = self.run_smoke(E2E_SMOKE_TIMEOUT="soon")
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse((self.calls / "go-env").exists())

    def test_operator_commit_from_snapshot(self):
        snapshot = json.dumps({"components": [{"name": "op", "source": {"git": {"revision": "snap123"}}}]})
        result = self.run_smoke(SNAPSHOT=snapshot, KONFLUX_COMPONENT_NAME="op")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.go_env()["E2E_OPERATOR_COMMIT"], "snap123")

    def test_operator_commit_falls_back_when_snapshot_revision_is_empty(self):
        # A matching component with no revision must not stop resolution:
        # the image tag and git HEAD fallbacks still run.
        sha = "5b5b7dea4400da18a48e55afd9a3b877831e0861"
        for snapshot in (
            json.dumps({"components": [{"name": "op"}]}),
            json.dumps({"components": [{"name": "op", "source": {"git": {"revision": ""}}}]}),
        ):
            result = self.run_smoke(SNAPSHOT=snapshot, KONFLUX_COMPONENT_NAME="op",
                                    IMG=f"quay.io/example/lightspeed-agentic-operator:{sha}")
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(self.go_env()["E2E_OPERATOR_COMMIT"], sha, snapshot)

    def test_operator_commit_falls_back_to_git_head_when_snapshot_revision_is_empty(self):
        snapshot = json.dumps({"components": [{"name": "op"}]})
        result = self.run_smoke(SNAPSHOT=snapshot, KONFLUX_COMPONENT_NAME="op",
                                IMG="quay.io/example/lightspeed-agentic-operator:latest")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.go_env()["E2E_OPERATOR_COMMIT"], "localcommit")

    def test_operator_commit_from_image_tag(self):
        sha = "5b5b7dea4400da18a48e55afd9a3b877831e0861"
        result = self.run_smoke(IMG=f"quay.io/example/lightspeed-agentic-operator:{sha}")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.go_env()["E2E_OPERATOR_COMMIT"], sha)

    def test_operator_commit_falls_back_to_git_head(self):
        result = self.run_smoke(IMG="quay.io/example/lightspeed-agentic-operator:latest")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.go_env()["E2E_OPERATOR_COMMIT"], "localcommit")

    def test_failed_smoke_exits_non_zero(self):
        result = self.run_smoke(GO_EXIT="1")
        self.assertNotEqual(result.returncode, 0)
        self.assertTrue((self.calls / "cleanup").exists())

    def test_route_filter_needs_only_selected_credentials(self):
        result = self.run_smoke({"OPENAI_PROVIDER_KEY_PATH": self.creds["OPENAI_PROVIDER_KEY_PATH"]},
                                E2E_SMOKE_ROUTES="openai")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("Partial run", result.stderr)
        self.assertIn("Smoke matrix: 2 entries across routes: openai", result.stderr)
        # 2 entries x (8m + 2m) + 25m
        self.assertIn(f"-timeout {2 * 600 + 1500}s", (self.calls / "go-args").read_text())
        self.assertEqual(self.go_env()["E2E_SMOKE_ROUTES"], "openai")

    def test_route_filter_rejects_unknown_routes(self):
        result = self.run_smoke(E2E_SMOKE_ROUTES="openai,vllm")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("not smoke-enabled: vllm", result.stderr)
        self.assertFalse((self.calls / "deploy").exists())

    def test_route_filter_must_select_something(self):
        result = self.run_smoke(E2E_SMOKE_ROUTES=" , ")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("No smoke routes selected", result.stderr)

    def test_sandbox_image_required_and_not_mock(self):
        for image, message in (("", "SANDBOX_IMAGE must be set"),
                               ("quay.io/openshift-lightspeed/ols-qe:lightspeed-mock-agent", "is the mock agent")):
            result = self.run_smoke(SANDBOX_IMAGE=image)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn(message, result.stderr)
            self.assertFalse((self.calls / "deploy").exists())

    def test_existing_mock_configuration_fails_before_tests(self):
        result = self.run_smoke(CLUSTER_SANDBOX_IMAGE="quay.io/openshift-lightspeed/ols-qe:lightspeed-mock-agent")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("uses the mock agent", result.stderr)
        self.assertFalse((self.calls / "go-env").exists())
        self.assertTrue((self.calls / "cleanup").exists())

    def test_relative_paths_resolve_against_invocation_directory(self):
        work = self.root / "work"
        (work / "keys").mkdir(parents=True)
        (work / "keys/openai").write_text(SECRETS["openai"])
        result = self.run_smoke({"OPENAI_PROVIDER_KEY_PATH": "keys/openai"}, cwd=work,
                                E2E_SMOKE_ROUTES="openai", ARTIFACT_DIR="artifacts")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.go_env()["OPENAI_PROVIDER_KEY_PATH"], str(work / "keys/openai"))
        self.assertTrue((work / "artifacts/smoke-summary.md").is_file())
        self.assertNotIn(SECRETS["openai"], (work / "artifacts/smoke-summary.md").read_text())

    def test_go_writes_to_private_staging(self):
        result = self.run_smoke()
        self.assertEqual(result.returncode, 0, result.stderr)
        staging = self.go_env()["ARTIFACT_DIR"]
        self.assertNotEqual(staging, str(self.artifacts))
        self.assertFalse(Path(staging).exists(), "staging must be removed after publishing")

    def test_redaction_failure_publishes_nothing(self):
        # A redactor that fails on --in-place, independent of file permissions
        # (root ignores them); stdin is passed through for the output filter.
        (self.script.parent / "e2e-redact.py").write_text(
            "import sys\n"
            "if '--in-place' in sys.argv:\n"
            "    sys.exit('redaction failed')\n"
            "sys.stdout.write(sys.stdin.read())\n")
        result = self.run_smoke()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Failed to redact smoke artifacts; removing them", result.stderr)
        self.assertEqual([p for p in self.artifacts.rglob("*") if p.is_file()], [])
        self.assertFalse(Path(self.go_env()["ARTIFACT_DIR"]).exists())

    def test_unreadable_key_fails_the_scrub(self):
        # The anthropic key vanishes after the test leaked it: the strict
        # scrub cannot redact it, so nothing is published.
        result = self.run_smoke(REMOVE_KEY_MID_RUN="1")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("cannot read ANTHROPIC_PROVIDER_KEY_PATH", result.stderr)
        self.assertEqual([p for p in self.artifacts.rglob("*") if p.is_file()], [])

    def test_staging_inside_artifact_dir_is_rejected(self):
        tmp = self.artifacts / "tmp"
        tmp.mkdir(parents=True)
        result = self.run_smoke(TMPDIR=str(tmp))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Staging must be outside ARTIFACT_DIR", result.stderr)
        self.assertFalse((self.calls / "deploy").exists())
        self.assertEqual(list(tmp.iterdir()), [])

    def test_root_artifact_dir_is_rejected(self):
        result = self.run_smoke(ARTIFACT_DIR="/")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Staging must be outside ARTIFACT_DIR (/)", result.stderr)
        self.assertFalse((self.calls / "deploy").exists())

    def test_relative_tmpdir_yields_absolute_temp_paths(self):
        work = self.root / "work"
        (work / "tmp").mkdir(parents=True)
        result = self.run_smoke(cwd=work, TMPDIR="tmp")
        self.assertEqual(result.returncode, 0, result.stderr)
        env = self.go_env()
        for name in ("ARTIFACT_DIR", "E2E_SCENARIOS_DIR"):
            self.assertTrue(env[name].startswith(str(work / "tmp") + "/"), (name, env[name]))
        self.assertEqual(list((work / "tmp").iterdir()), [], "temporary directories must be removed")

    def test_empty_cluster_sandbox_spec_fails(self):
        result = self.run_smoke(CONFIGMAP_EMPTY="1")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("has no sandbox-pod-spec", result.stderr)
        self.assertFalse((self.calls / "go-env").exists())

    def test_unrepresentable_smoke_timeout_rejected_before_deploy(self):
        for value in ("9223372037s", "9223372036.9s"):
            result = self.run_smoke(E2E_SMOKE_TIMEOUT=value, E2E_SUITE_TIMEOUT="1m")
            self.assertNotEqual(result.returncode, 0, value)
            self.assertIn("too large", result.stderr)
            self.assertFalse((self.calls / "deploy").exists())

    def test_unreadable_cluster_configuration_fails(self):
        result = self.run_smoke(CONFIGMAP_ERROR="connection refused")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Cannot read lightspeed-agentic-configuration", result.stderr)
        self.assertFalse((self.calls / "go-env").exists())

    def test_route_names_with_inner_spaces_are_rejected(self):
        result = self.run_smoke(E2E_SMOKE_ROUTES=" open ai , openai ")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("not smoke-enabled: open ai", result.stderr)

    def test_zero_smoke_timeout_rejected_before_deploy(self):
        result = self.run_smoke(E2E_SMOKE_TIMEOUT="0s")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("at least 1s", result.stderr)
        self.assertFalse((self.calls / "deploy").exists())

    def test_publication_replaces_previous_run_artifacts(self):
        # A reused ARTIFACT_DIR (local re-run) must not keep files from an
        # earlier run beside the current summary.
        stale = self.artifacts / "smoke/openai/gpt-6-luna/old-run.log"
        stale.parent.mkdir(parents=True)
        stale.write_text("stale")
        (self.artifacts / "smoke-summary.md").write_text("old summary")
        result = self.run_smoke()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(stale.exists())
        self.assertNotIn("old summary", (self.artifacts / "smoke-summary.md").read_text())

    def test_credentials_redacted_from_output_and_artifacts(self):
        result = self.run_smoke()
        self.assertEqual(result.returncode, 0, result.stderr)
        files = [p for p in self.artifacts.rglob("*") if p.is_file()]
        self.assertEqual(
            sorted(str(p.relative_to(self.artifacts)) for p in files),
            ["smoke-summary.md", "smoke/openai/gpt-6-luna/sandbox-ls-analysis-e2e-smoke-1.log",
             "smoke/operator-logs.txt", "smoke/smoke-output.log"],
        )
        texts = {"output": result.stdout + result.stderr, **{str(p): p.read_text() for p in files}}
        escaped = json.dumps(SECRETS["private_key"])[1:-1]
        key_body = SECRETS["private_key"].splitlines()[1]
        for name, text in texts.items():
            for secret in (SECRETS["openai"], SECRETS["anthropic"], SECRETS["bedrock_access"], SECRETS["bedrock_secret"], escaped, key_body):
                self.assertNotIn(secret, text, name)
        self.assertIn("[REDACTED]", texts["output"])


class RedactTests(unittest.TestCase):
    def run_redact(self, path, **env):
        return subprocess.run(["python3", str(SCRIPTS / "e2e-redact.py"), "--in-place", str(path)],
                              env={**{k: v for k, v in os.environ.items() if k != "E2E_REDACT_STRICT"}, **env},
                              capture_output=True, text=True)

    def test_short_pem_lines_are_redacted_in_streamed_output(self):
        with tempfile.TemporaryDirectory() as directory:
            key = Path(directory) / "sa.json"
            pem = "-----BEGIN PRIVATE KEY-----\n" + "A" * 64 + "\nshortTail9==\n-----END PRIVATE KEY-----\n"
            key.write_text(json.dumps({"type": "service_account", "private_key": pem}))
            result = subprocess.run(["python3", str(SCRIPTS / "e2e-redact.py")], input=pem + "x == y\n",
                                    env={**os.environ, "VERTEX_PROVIDER_KEY_PATH": str(key)}, capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertNotIn("shortTail9==", result.stdout)
            self.assertNotIn("A" * 64, result.stdout)
            self.assertIn("x == y", result.stdout)

    def test_strict_output_filter_fails_on_unreadable_key(self):
        result = subprocess.run(["python3", str(SCRIPTS / "e2e-redact.py")], input="line\n",
                                env={**os.environ, "OPENAI_PROVIDER_KEY_PATH": "/nonexistent/key", "E2E_REDACT_STRICT": "1"},
                                capture_output=True, text=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(result.stdout, "")

    def test_strict_mode_fails_on_unreadable_key(self):
        with tempfile.TemporaryDirectory() as directory:
            log = Path(directory) / "a.log"
            log.write_text("nothing\n")
            missing = str(Path(directory) / "missing-key")
            tolerant = self.run_redact(log, OPENAI_PROVIDER_KEY_PATH=missing)
            self.assertEqual(tolerant.returncode, 0, tolerant.stderr)
            strict = self.run_redact(log, OPENAI_PROVIDER_KEY_PATH=missing, E2E_REDACT_STRICT="1")
            self.assertNotEqual(strict.returncode, 0)
            self.assertIn("cannot read OPENAI_PROVIDER_KEY_PATH", strict.stderr)
            self.assertNotIn(missing, strict.stderr)

    def test_non_string_private_key_does_not_crash(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            key = root / "sa.json"
            key.write_text(json.dumps({"type": "service_account", "private_key": 123}))
            leaked = root / "leaked.log"
            leaked.write_text(key.read_text() + "\n")
            result = subprocess.run(["python3", str(SCRIPTS / "e2e-redact.py"), "--in-place", str(leaked)],
                                    env={**os.environ, "VERTEX_PROVIDER_KEY_PATH": str(key)}, capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(leaked.read_text(), "[REDACTED]\n")


if __name__ == "__main__":
    unittest.main()
