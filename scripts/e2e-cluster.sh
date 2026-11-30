#!/usr/bin/env bash
#
# Usage:
#   # Tekton (SNAPSHOT set by pipeline):
#   bash scripts/e2e-cluster.sh
#
#   # Local (specify providers and IMG directly):
#   IMG=quay.io/... VERTEX_PROVIDER_KEY_PATH=/path/to/creds.json \
#     VERTEX_PROJECT_ID=my-project OPENAI_PROVIDER_KEY_PATH=/path/to/key \
#     bash scripts/e2e-cluster.sh claude openai
#
# Required env:
#   IMG or SNAPSHOT          — operator image
#   VERTEX_PROVIDER_KEY_PATH          — GCP SA JSON (for claude/gemini)
#   VERTEX_PROJECT_ID                 — GCP project ID (for claude/gemini)
#   OPENAI_PROVIDER_KEY_PATH          — OpenAI API key file (for openai)
#   AZUREOPENAI_PROVIDER_KEY_PATH     — Azure OpenAI API key file (for azure-openai)
#   ANTHROPIC_PROVIDER_KEY_PATH       — Anthropic API key file (for anthropic)
#   BEDROCK_AWS_ACCESS_KEY_ID         — AWS access key ID (for bedrock-deepseek and bedrock-claude)
#   BEDROCK_AWS_SECRET_ACCESS_KEY     — AWS secret access key (for bedrock-deepseek and bedrock-claude)
#
# Optional env:
#   OPERATOR_NAMESPACE       — default: openshift-lightspeed
#   VERTEX_REGION            — default: global
#   E2E_POLL_TIMEOUT          — default: 20m
#   E2E_MODEL                — override default model for the provider
#   E2E_SUITE_TIMEOUT        — Go suite timeout (default: 120m)
#   ARTIFACT_DIR             — directory for test artifacts
#   KONFLUX_COMPONENT_NAME   — component name for SNAPSHOT parsing
#   E2E_OTEL_ENABLED         — deploy persistent OTEL/Postgres collector for
#                              sandbox-log artifacts (default: true)
#   E2E_OTEL_IMAGE           — override the OTEL collector image

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

# shellcheck source=scripts/e2e-lib.sh
source "$SCRIPT_DIR/e2e-lib.sh"

PROVIDERS="${*:-claude gemini openai azure-openai bedrock-claude bedrock-openai anthropic}"
NAMESPACE="${OPERATOR_NAMESPACE:-openshift-lightspeed}"
export OPERATOR_NAMESPACE="$NAMESPACE"
SCENARIOS_TMPDIR=""

# shellcheck disable=SC2329 # Invoked indirectly by the EXIT trap.
_cleanup_on_exit() {
    local rc=$?
    local cleanup_rc=0
    log_info "Running cleanup..."
    local deferred_operator_cleanup=false
    if [[ "${E2E_DISCONNECTED:-false}" == true && -n "${E2E_DISCONNECTED_OPERATOR_STATE:-}" ]]; then
        deferred_operator_cleanup=true
        # Save ownership before potentially interrupted resource cleanup. Publish
        # atomically so the outer runner never sources a partial state file.
        local state_tmp="$E2E_DISCONNECTED_OPERATOR_STATE.tmp"
        for name in OPERATOR_NAMESPACE _OPERATOR_DEPLOYED_BY_SCRIPT \
            _E2E_READER_RBAC_CREATED_BY_SCRIPT _E2E_MANAGER_RB_CREATED_BY_SCRIPT \
            _E2E_MANAGER_ROLE_CREATED_BY_SCRIPT; do
            printf '%s=%q\n' "$name" "${!name:-0}"
        done > "$state_tmp" && mv "$state_tmp" "$E2E_DISCONNECTED_OPERATOR_STATE" || cleanup_rc=$?
    fi
    # Keep the operator alive while aborted runs execute their finalizers.
    if [[ "${E2E_DISCONNECTED:-false}" == true ]]; then
        if bash "$SCRIPT_DIR/e2e-disconnected-cleanup.sh"; then
            if [[ -n "${E2E_DISCONNECTED_CLEANUP_MARKER:-}" ]]; then
                touch "$E2E_DISCONNECTED_CLEANUP_MARKER" || cleanup_rc=$?
            fi
        else
            cleanup_rc=$?
        fi
    fi
    cleanup_e2e_otel "$NAMESPACE"
    if [[ "$deferred_operator_cleanup" == false ]]; then
        if [[ "$cleanup_rc" -eq 0 ]]; then
            cleanup_operator
        else
            log_info "Preserving operator and CRDs after disconnected cleanup failure"
        fi
    fi
    if [[ -n "${SCENARIOS_TMPDIR:-}" && -d "$SCENARIOS_TMPDIR" ]]; then
        log_info "Removing scenarios clone: $SCENARIOS_TMPDIR"
        rm -rf "$SCENARIOS_TMPDIR"
    fi
    if [[ "$rc" -eq 0 && "$cleanup_rc" -ne 0 ]]; then exit "$cleanup_rc"; fi
}

log_info "=== e2e-cluster.sh ==="
log_info "Providers: $PROVIDERS"
log_info "Namespace: $NAMESPACE"

check_prerequisites
modelversions validate
parse_snapshot

cd "$REPO_ROOT"

trap _cleanup_on_exit EXIT
deploy_operator
ensure_e2e_otel "$NAMESPACE"

# Clone troubleshooting scenarios from rhobs for product_e2e tests.
SCENARIOS_TMPDIR="$(mktemp -d)"
log_info "Cloning rhobs/troubleshooting-scenarios → $SCENARIOS_TMPDIR"
git clone --depth 1 https://github.com/rhobs/troubleshooting-scenarios.git "$SCENARIOS_TMPDIR"
export E2E_SCENARIOS_DIR="$SCENARIOS_TMPDIR"

declare -A results
overall_rc=0

run_provider() {
    local provider="$1"
    local model
    model="$(resolve_model "$provider")" || return 1
    local key_path=""
    local bedrock_access_key=""
    local bedrock_secret_key=""

    case "$provider" in
        claude|gemini)
            key_path="${VERTEX_PROVIDER_KEY_PATH:?Missing VERTEX_PROVIDER_KEY_PATH}"
            ;;
        openai)
            key_path="${OPENAI_PROVIDER_KEY_PATH:?Missing OPENAI_PROVIDER_KEY_PATH}"
            ;;
        azure-openai)
            key_path="${AZUREOPENAI_PROVIDER_KEY_PATH:?Missing AZUREOPENAI_PROVIDER_KEY_PATH}"
            ;;
        anthropic)
            key_path="${ANTHROPIC_PROVIDER_KEY_PATH:?Missing ANTHROPIC_PROVIDER_KEY_PATH}"
            ;;
        bedrock-claude|bedrock-openai)
            bedrock_access_key="${BEDROCK_AWS_ACCESS_KEY_ID:?Missing BEDROCK_AWS_ACCESS_KEY_ID}"
            bedrock_secret_key="${BEDROCK_AWS_SECRET_ACCESS_KEY:?Missing BEDROCK_AWS_SECRET_ACCESS_KEY}"
            ;;
        *)
            log_error "Unknown provider: $provider"
            return 1
            ;;
    esac

    log_info "--- Running e2e for provider=$provider model=$model ---"

    local e2e_env=(
        E2E_PROVIDER="$provider"
        E2E_MODEL="$model"
        E2E_PROVIDER_KEY_PATH="$key_path"
        E2E_BEDROCK_ACCESS_KEY_ID="$bedrock_access_key"
        E2E_BEDROCK_SECRET_ACCESS_KEY="$bedrock_secret_key"
        E2E_POLL_TIMEOUT="${E2E_POLL_TIMEOUT:-20m}"
        VERTEX_PROJECT_ID="${VERTEX_PROJECT_ID:-}"
        VERTEX_REGION="${VERTEX_REGION:-global}"
        AZURE_OPENAI_ENDPOINT="${AZURE_OPENAI_ENDPOINT:-https://ols-test.openai.azure.com/}"
        BEDROCK_REGION="${BEDROCK_REGION:-us-east-1}"
        BEDROCK_URL="${BEDROCK_URL:-https://bedrock-mantle.us-east-1.api.aws}"
        TEST_NAMESPACE="$NAMESPACE"
    )

    local test_rc=0
    # Provider credentials must never reach runner output or artifacts.
    local output_filter=(env E2E_PROVIDER_KEY_PATH="$key_path" \
        E2E_BEDROCK_ACCESS_KEY_ID="$bedrock_access_key" \
        E2E_BEDROCK_SECRET_ACCESS_KEY="$bedrock_secret_key" \
        python3 "$SCRIPT_DIR/e2e-redact.py")
    if [[ "${E2E_DISCONNECTED:-false}" == true ]]; then
        output_filter=(python3 "$SCRIPT_DIR/e2e-redact.py")
    fi

    # Product e2e (troubleshooting scenarios against real LLMs).
    # Mock-only tests (failure_test.go etc.) run in precommit CI via `make test-e2e`.
    if [[ -n "${E2E_SCENARIOS_DIR:-}" ]]; then
        log_info "--- Running product e2e for provider=$provider ---"
        if [[ -n "${ARTIFACT_DIR:-}" ]]; then
            mkdir -p "$ARTIFACT_DIR/$provider"
            env "${e2e_env[@]}" E2E_SCENARIOS_DIR="$E2E_SCENARIOS_DIR" \
                go test -tags=product_e2e ./test/e2e/... -count=1 -v -timeout "${E2E_SUITE_TIMEOUT:-120m}" \
                2>&1 | "${output_filter[@]}" | tee "$ARTIFACT_DIR/$provider/product-e2e-output.log" || test_rc=$?
        else
            env "${e2e_env[@]}" E2E_SCENARIOS_DIR="$E2E_SCENARIOS_DIR" \
                go test -tags=product_e2e ./test/e2e/... -count=1 -v -timeout "${E2E_SUITE_TIMEOUT:-120m}" 2>&1 | "${output_filter[@]}" || test_rc=$?
        fi
    fi

    # Disconnected diagnostics are collected/redacted by the product harness
    # and timeout fallback; the connected collector writes unredacted logs.
    if [[ "${E2E_DISCONNECTED:-false}" != true ]]; then collect_artifacts "$provider"; fi

    # Harness and collector artifacts are written unredacted; scrub them in place.
    if [[ -n "${ARTIFACT_DIR:-}" && -d "$ARTIFACT_DIR/$provider" ]]; then
        find "$ARTIFACT_DIR/$provider" -type f -print0 \
            | xargs -0 -r env E2E_PROVIDER_KEY_PATH="$key_path" \
                E2E_BEDROCK_ACCESS_KEY_ID="$bedrock_access_key" \
                E2E_BEDROCK_SECRET_ACCESS_KEY="$bedrock_secret_key" \
                python3 "$SCRIPT_DIR/e2e-redact.py" --in-place \
            || { log_error "Failed to redact $provider artifacts; removing them"; rm -rf "${ARTIFACT_DIR:?}/$provider"; test_rc=1; }
    fi

    return "$test_rc"
}

for provider in $PROVIDERS; do
    set +e
    run_provider "$provider"
    provider_rc=$?
    set -e
    results["$provider"]=$provider_rc
    (( overall_rc = overall_rc || provider_rc )) || true
done

log_info "=== Results ==="
printf "%-12s %s\n" "PROVIDER" "STATUS" >&2
printf "%-12s %s\n" "--------" "------" >&2
for provider in $PROVIDERS; do
    if [[ "${results[$provider]}" -eq 0 ]]; then
        printf "%-12s %s\n" "$provider" "PASS" >&2
    else
        printf "%-12s %s\n" "$provider" "FAIL" >&2
    fi
done

if [[ "$overall_rc" -ne 0 ]]; then
    log_error "One or more providers failed"
fi

exit "$overall_rc"
