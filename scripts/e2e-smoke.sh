#!/usr/bin/env bash
#
# Agentic OLS model compatibility smoke (make product-e2e-smoke).
#
# Deploys (or reuses) the operator once, then runs TestModelSmoke: one
# analysis-only AgenticRun per (route, model) pair from
# test/models/model-versions.yaml against the single smoke-tagged scenario of
# rhobs/troubleshooting-scenarios.
#
# Usage:
#   IMG=quay.io/... ARTIFACT_DIR="$PWD/artifacts" <credentials> bash scripts/e2e-smoke.sh
#
# Required env (credentials for every smoke-enabled route; none is skipped):
#   IMG or SNAPSHOT                — operator image
#   SANDBOX_IMAGE                  — real agentic sandbox image (the mock agent is rejected)
#   VERTEX_PROVIDER_KEY_PATH       — GCP SA JSON (claude, gemini)
#   VERTEX_PROJECT_ID              — GCP project ID (claude, gemini)
#   OPENAI_PROVIDER_KEY_PATH       — OpenAI API key file (openai)
#   AZUREOPENAI_PROVIDER_KEY_PATH  — Azure OpenAI API key file (azure-openai)
#   ANTHROPIC_PROVIDER_KEY_PATH    — Anthropic API key file (anthropic)
#   BEDROCK_AWS_ACCESS_KEY_ID      — AWS access key ID (bedrock-claude, bedrock-openai)
#   BEDROCK_AWS_SECRET_ACCESS_KEY  — AWS secret access key (bedrock-claude, bedrock-openai)
#
# Optional env:
#   E2E_SMOKE_ROUTES         — local runs only: comma-separated routes to run
#                              (e.g. openai). Credentials are then required only
#                              for these routes and the summary is marked
#                              partial. CI must not set it.
#   E2E_SMOKE_TIMEOUT        — per-entry deadline (default: 8m)
#   E2E_SUITE_TIMEOUT        — Go test deadline (default: entries x (timeout + 2m) + 25m;
#                              25m covers scenario setup, cleanup and startup)
#   E2E_OPERATOR_COMMIT      — commit reported in the summary (default: SNAPSHOT
#                              source revision, else a commit-SHA IMG tag,
#                              else git HEAD)
#   OPERATOR_NAMESPACE       — default: openshift-lightspeed
#   VERTEX_REGION            — default: global
#   AZURE_OPENAI_ENDPOINT    — default: https://ols-test.openai.azure.com/
#   BEDROCK_REGION, BEDROCK_URL — default: us-east-1, Bedrock Mantle
#   ARTIFACT_DIR             — smoke/<route>/<model>/ diagnostics and smoke-summary.{json,md}
#   KONFLUX_COMPONENT_NAME   — component name for SNAPSHOT parsing
#   E2E_OTEL_ENABLED, E2E_OTEL_IMAGE — see e2e-cluster.sh

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

# shellcheck source=scripts/e2e-lib.sh
source "$SCRIPT_DIR/e2e-lib.sh"

NAMESPACE="${OPERATOR_NAMESPACE:-openshift-lightspeed}"
export OPERATOR_NAMESPACE="$NAMESPACE"
export VERTEX_REGION="${VERTEX_REGION:-global}"
export AZURE_OPENAI_ENDPOINT="${AZURE_OPENAI_ENDPOINT:-https://ols-test.openai.azure.com/}"
export BEDROCK_REGION="${BEDROCK_REGION:-us-east-1}"
export BEDROCK_URL="${BEDROCK_URL:-https://bedrock-mantle.us-east-1.api.aws}"
export E2E_SMOKE_TIMEOUT="${E2E_SMOKE_TIMEOUT:-8m}"
SCENARIOS_TMPDIR=""
STAGING_DIR=""

# go test runs from test/e2e, so relative paths are resolved against the
# invocation directory here, once, for the shell, Go and the redactor alike.
abs_path() { if [[ "$1" == /* ]]; then echo "$1"; else echo "$PWD/$1"; fi; }
# A relative TMPDIR would make mktemp return relative paths that break after cd.
if [[ -n "${TMPDIR:-}" ]]; then TMPDIR="$(abs_path "$TMPDIR")"; export TMPDIR; fi
for var in VERTEX_PROVIDER_KEY_PATH OPENAI_PROVIDER_KEY_PATH AZUREOPENAI_PROVIDER_KEY_PATH \
    ANTHROPIC_PROVIDER_KEY_PATH E2E_MODEL_VERSIONS E2E_MODEL_HISTORY; do
    if [[ -n "${!var:-}" ]]; then export "$var=$(abs_path "${!var}")"; fi
done
if [[ -n "${ARTIFACT_DIR:-}" ]]; then
    mkdir -p "$ARTIFACT_DIR"
    ARTIFACT_DIR="$(cd "$ARTIFACT_DIR" && pwd)"
    export ARTIFACT_DIR
fi

# check_smoke_credentials ROUTE... reports every missing credential at once.
check_smoke_credentials() {
    local missing=() route var
    for route in "$@"; do
        local files=() vars=()
        case "$route" in
            claude|gemini) files=(VERTEX_PROVIDER_KEY_PATH); vars=(VERTEX_PROJECT_ID) ;;
            openai) files=(OPENAI_PROVIDER_KEY_PATH) ;;
            azure-openai) files=(AZUREOPENAI_PROVIDER_KEY_PATH); vars=(AZURE_OPENAI_ENDPOINT) ;;
            anthropic) files=(ANTHROPIC_PROVIDER_KEY_PATH) ;;
            bedrock-claude|bedrock-openai) vars=(BEDROCK_AWS_ACCESS_KEY_ID BEDROCK_AWS_SECRET_ACCESS_KEY) ;;
            *) missing+=("$route: no credential mapping for route"); continue ;;
        esac
        for var in "${files[@]}"; do
            if [[ -z "${!var:-}" ]]; then
                missing+=("$route: $var is not set")
            elif [[ ! -r "${!var}" || -z "$(tr -d '[:space:]' < "${!var}")" ]]; then
                missing+=("$route: $var is not a readable, non-empty file")
            fi
        done
        for var in "${vars[@]}"; do
            [[ -n "${!var:-}" ]] || missing+=("$route: $var is not set")
        done
    done
    if [[ ${#missing[@]} -gt 0 ]]; then
        log_error "Smoke credentials missing; no route is skipped:"
        printf '  %s\n' "${missing[@]}" >&2
        return 1
    fi
}

# select_routes CATALOG_ROUTE... prints the routes to run: all of them, or the
# E2E_SMOKE_ROUTES selection, which must name smoke-enabled routes only.
select_routes() {
    if [[ -z "${E2E_SMOKE_ROUTES:-}" ]]; then
        printf '%s\n' "$@"
        return
    fi
    local selected route unknown=()
    IFS=',' read -ra selected <<< "$E2E_SMOKE_ROUTES"
    for route in "${selected[@]}"; do
        # Trim the ends only, like the Go test, so both reject "open ai".
        route="${route#"${route%%[![:space:]]*}"}"
        route="${route%"${route##*[![:space:]]}"}"
        [[ -n "$route" ]] || continue
        if [[ " $* " == *" $route "* ]]; then
            echo "$route"
        else
            unknown+=("$route")
        fi
    done
    if [[ ${#unknown[@]} -gt 0 ]]; then
        log_error "E2E_SMOKE_ROUTES names routes that are not smoke-enabled: ${unknown[*]}"
        return 1
    fi
}

# require_real_sandbox_image fails when smoke would run against the mock agent,
# which accepts any model and would make every entry pass.
require_real_sandbox_image() {
    if [[ -z "${SANDBOX_IMAGE:-}" ]]; then
        log_error "SANDBOX_IMAGE must be set to a real agentic sandbox image for model smoke"
        return 1
    fi
    if [[ "$SANDBOX_IMAGE" == *mock-agent* ]]; then
        log_error "SANDBOX_IMAGE is the mock agent ($SANDBOX_IMAGE); model smoke needs a real sandbox"
        return 1
    fi
}

# check_cluster_sandbox_image fails when the deployed configuration cannot be
# read or still points at the mock agent (deploy_operator does not overwrite a
# pre-existing configuration).
check_cluster_sandbox_image() {
    local spec
    if ! spec="$(oc get configmap lightspeed-agentic-configuration -n "$NAMESPACE" \
        -o jsonpath='{.data.sandbox-pod-spec}' 2>&1)"; then
        log_error "Cannot read lightspeed-agentic-configuration in $NAMESPACE: $spec"
        return 1
    fi
    if [[ -z "$spec" ]]; then
        log_error "lightspeed-agentic-configuration in $NAMESPACE has no sandbox-pod-spec"
        return 1
    fi
    if [[ "$spec" == *mock-agent* ]]; then
        log_error "lightspeed-agentic-configuration in $NAMESPACE uses the mock agent; update its sandbox image to $SANDBOX_IMAGE"
        return 1
    fi
    if [[ -n "$spec" && "$spec" != *"$SANDBOX_IMAGE"* ]]; then
        log_warn "lightspeed-agentic-configuration in $NAMESPACE does not use SANDBOX_IMAGE=$SANDBOX_IMAGE"
    fi
}

# duration_seconds converts a Go duration (5m, 90s, 1h30m) to whole seconds.
duration_seconds() {
    python3 - "$1" <<'EOF'
import re, sys
value = sys.argv[1]
parts = re.findall(r"(\d+(?:\.\d+)?)(h|ms|m|s)", value)
if not parts or "".join(n + u for n, u in parts) != value:
    sys.exit(f"invalid duration: {value}")
scale = {"h": 3600, "m": 60, "s": 1, "ms": 0.001}
total = sum(float(n) * scale[u] for n, u in parts)
if total > 9223372036.854775807:  # Go's maximum time.Duration
    sys.exit(f"duration is too large: {value}")
seconds = int(total)
if seconds <= 0:
    sys.exit(f"duration must be at least 1s: {value}")
print(seconds)
EOF
}

operator_commit() {
    if [[ -n "${E2E_OPERATOR_COMMIT:-}" ]]; then
        echo "$E2E_OPERATOR_COMMIT"
        return
    fi
    # A matching snapshot component with no revision must not stop the
    # resolution: fall through to the image tag and git HEAD.
    local rev=""
    if [[ -n "${SNAPSHOT:-}" && -n "${KONFLUX_COMPONENT_NAME:-}" ]]; then
        rev="$(jq -r --arg c "$KONFLUX_COMPONENT_NAME" \
            '.components[] | select(.name == $c) | .source.git.revision // empty' <<< "$SNAPSHOT")"
    fi
    if [[ -n "$rev" ]]; then
        echo "$rev"
    elif [[ "${IMG:-}" =~ :([0-9a-f]{40})$ ]]; then
        # Konflux tags operator builds with their source commit.
        echo "${BASH_REMATCH[1]}"
    else
        git -C "$REPO_ROOT" rev-parse HEAD 2>/dev/null || true
    fi
}

# shellcheck disable=SC2329 # Invoked indirectly by the EXIT trap.
_cleanup_on_exit() {
    log_info "Running cleanup..."
    cleanup_e2e_otel "$NAMESPACE"
    cleanup_operator
    if [[ -n "${SCENARIOS_TMPDIR:-}" && -d "$SCENARIOS_TMPDIR" ]]; then
        rm -rf "$SCENARIOS_TMPDIR"
    fi
    # Unredacted diagnostics never leave staging.
    if [[ -n "${STAGING_DIR:-}" && -d "$STAGING_DIR" ]]; then
        rm -rf "$STAGING_DIR"
    fi
}

log_info "=== e2e-smoke.sh ==="
check_prerequisites
modelversions validate
require_real_sandbox_image
matrix="$(modelversions matrix)"
mapfile -t catalog_routes < <(jq -r '.[].route' <<< "$matrix" | awk '!seen[$0]++')
routes_text="$(select_routes "${catalog_routes[@]}")"
if [[ -z "$routes_text" ]]; then
    log_error "No smoke routes selected (E2E_SMOKE_ROUTES=${E2E_SMOKE_ROUTES:-})"
    exit 1
fi
mapfile -t routes <<< "$routes_text"
entries="$(jq --args '[.[] | select(.route | IN($ARGS.positional[]))] | length' "${routes[@]}" <<< "$matrix")"
if [[ -n "${E2E_SMOKE_ROUTES:-}" ]]; then
    log_warn "Partial run: E2E_SMOKE_ROUTES limits the matrix to ${routes[*]} (local use only)"
fi
log_info "Smoke matrix: $entries entries across routes: ${routes[*]}"
check_smoke_credentials "${routes[@]}"
smoke_seconds="$(duration_seconds "$E2E_SMOKE_TIMEOUT")"
suite_timeout="${E2E_SUITE_TIMEOUT:-$(( entries * (smoke_seconds + 120) + 1500 ))s}"
E2E_OPERATOR_COMMIT="$(operator_commit)"
export E2E_OPERATOR_COMMIT
parse_snapshot

if [[ -n "${ARTIFACT_DIR:-}" ]]; then
    # The test writes raw diagnostics to private staging; only redacted files
    # are published to ARTIFACT_DIR. mktemp honours TMPDIR, so make sure the
    # staging directory is not inside the published tree.
    STAGING_DIR="$(mktemp -d)"
    STAGING_DIR="$(cd "$STAGING_DIR" && pwd -P)"
    artifacts_real="$(cd "$ARTIFACT_DIR" && pwd -P)"
    if [[ "$artifacts_real" == / || "$STAGING_DIR/" == "$artifacts_real/"* ]]; then
        rm -rf "$STAGING_DIR"
        STAGING_DIR=""
        log_error "Staging must be outside ARTIFACT_DIR ($artifacts_real); set TMPDIR elsewhere or choose another ARTIFACT_DIR"
        exit 1
    fi
    mkdir -p "$STAGING_DIR/smoke"
fi

cd "$REPO_ROOT"

trap _cleanup_on_exit EXIT
deploy_operator
check_cluster_sandbox_image
ensure_e2e_otel "$NAMESPACE"

SCENARIOS_TMPDIR="$(mktemp -d)"
SCENARIOS_TMPDIR="$(cd "$SCENARIOS_TMPDIR" && pwd -P)"
log_info "Cloning rhobs/troubleshooting-scenarios → $SCENARIOS_TMPDIR"
git clone --depth 1 https://github.com/rhobs/troubleshooting-scenarios.git "$SCENARIOS_TMPDIR"

# Unbuffered, so test output streams live instead of in 4-8KB bursts.
redact=(python3 -u "$SCRIPT_DIR/e2e-redact.py")
# The output log is staged too, so it is published only after the scrub.
output_log=/dev/null
if [[ -n "$STAGING_DIR" ]]; then
    output_log="$STAGING_DIR/smoke/smoke-output.log"
fi

log_info "--- Running model smoke (timeout per entry $E2E_SMOKE_TIMEOUT, suite $suite_timeout) ---"
test_rc=0
env -u E2E_PROVIDER -u E2E_MODEL -u E2E_PROVIDER_KEY_PATH \
    E2E_SCENARIOS_DIR="$SCENARIOS_TMPDIR" \
    E2E_SCENARIO_TAGS=smoke \
    E2E_SKIP_SCENARIOS= \
    TEST_NAMESPACE="$NAMESPACE" \
    ARTIFACT_DIR="$STAGING_DIR" \
    go test -tags=product_e2e ./test/e2e/ -run '^TestModelSmoke$' -count=1 -v -timeout "$suite_timeout" \
    2>&1 | E2E_REDACT_STRICT=1 "${redact[@]}" | tee "$output_log" || test_rc=$?

if [[ -n "$STAGING_DIR" ]]; then
    oc logs deployment/controller-manager -n "$NAMESPACE" --tail=2000 \
        > "$STAGING_DIR/smoke/operator-logs.txt" 2>/dev/null || true
    # Redact in staging, then publish. If redaction fails, nothing is
    # published, and smoke artifacts from an earlier run are removed too.
    # Strict: an unreadable key file fails the scrub instead of being skipped.
    if find "$STAGING_DIR" -type f -print0 | E2E_REDACT_STRICT=1 xargs -0 -r "${redact[@]}" --in-place; then
        # Replace, not overlay: a reused ARTIFACT_DIR must not mix files
        # from an earlier run into the current summary.
        rm -rf "${ARTIFACT_DIR:?}/smoke" "${ARTIFACT_DIR:?}"/smoke-summary.*
        cp -a "$STAGING_DIR"/. "$ARTIFACT_DIR"/
    else
        log_error "Failed to redact smoke artifacts; removing them"
        rm -rf "${ARTIFACT_DIR:?}/smoke" "${ARTIFACT_DIR:?}"/smoke-summary.*
        test_rc=1
    fi
    rm -rf "$STAGING_DIR"
fi

if [[ "$test_rc" -ne 0 ]]; then
    log_error "Model smoke failed (see smoke-summary.md)"
fi
exit "$test_rc"
