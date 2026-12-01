#!/usr/bin/env python3
"""Redact known CI credentials from runner output.

Filters stdin to stdout by default. With ``--in-place FILE...``, rewrites the
given files instead.

With ``E2E_REDACT_STRICT=1``, a key path that is set but cannot be read is an
error: the caller then treats the scrub as failed instead of publishing files
that may still contain that key. By default such paths are skipped.
"""
import json
import os
from pathlib import Path
import sys

keys = [os.environ.get(name, "") for name in (
    "VLLM_API_KEY",
    "HUGGING_FACE_HUB_TOKEN",
    "E2E_BEDROCK_ACCESS_KEY_ID",
    "E2E_BEDROCK_SECRET_ACCESS_KEY",
    "BEDROCK_AWS_ACCESS_KEY_ID",
    "BEDROCK_AWS_SECRET_ACCESS_KEY",
)]
for name in (
    "E2E_PROVIDER_KEY_PATH",
    "OPENAI_PROVIDER_KEY_PATH",
    "AZUREOPENAI_PROVIDER_KEY_PATH",
    "ANTHROPIC_PROVIDER_KEY_PATH",
    "VERTEX_PROVIDER_KEY_PATH",
):
    path = os.environ.get(name)
    if not path:
        continue
    try:
        content = Path(path).read_text().strip()
    except OSError as err:
        if os.environ.get("E2E_REDACT_STRICT") == "1":
            sys.exit(f"cannot read {name}: {err.strerror}")
        continue
    keys.append(content)
    # A service-account private key can leak on its own, raw or JSON-escaped.
    try:
        private_key = json.loads(content).get("private_key", "")
    except (ValueError, AttributeError):
        private_key = ""
    if isinstance(private_key, str) and private_key:
        keys += [private_key, json.dumps(private_key)[1:-1]]
        # The output filter works line by line, so PEM body lines are redacted
        # individually; shorter lines (e.g. "==") would mangle unrelated output
        # and reveal nothing about the key.
        keys += [line for line in private_key.splitlines() if len(line) >= 8]
keys = sorted(set(filter(None, keys)), key=len, reverse=True)


def redact(text):
    for key in keys:
        text = text.replace(key, "[REDACTED]")
    return text


if sys.argv[1:2] == ["--in-place"]:
    for name in sys.argv[2:]:
        target = Path(name)
        original = target.read_text(errors="surrogateescape")
        redacted = redact(original)
        if redacted != original:
            target.write_text(redacted, errors="surrogateescape")
else:
    for line in sys.stdin:
        sys.stdout.write(redact(line))
