#!/usr/bin/env bash
#
# Prepares one fresh OpenShift 5 cluster for the multicluster T2 E2E test
# (make mc-product-e2e). The cluster is both the hub and its own spoke, with
# MCE as the cluster inventory, as in a Konflux ephemeral cluster:
#
#   1. MCE (not ACM) with hub self-management and every component the test does
#      not use disabled, to keep memory usage low.
#   2. The cluster imported again as an ordinary ManagedCluster (default
#      "hub-self"); hub discovery always skips local-cluster.
#   3. lightspeed-agentic-operator from this checkout, and the sandbox
#      ConfigMap in bare-pod mode.
#   4. The lightspeed-hub controller, from the commit HUB_IMAGE was built from
#      (default: the newest lightspeed-hub main commit with a Konflux image).
#   5. HubConfig in mce mode -> discovered SpokeCluster.
#   6. LLM provider, Agent "default" and an all-Automatic ApprovalPolicy.
#
# The hub's alerts adapter keeps its default empty receiver list, so it never
# creates runs during the test. Every step is idempotent; re-running converges.
# See run-e2e.md, "Single-cluster MCE setup".
#
# Usage:
#   KUBECONFIG=/path/to/cluster-admin.kubeconfig \
#   IMG=<operator image> OPENAI_PROVIDER_KEY_PATH=/path/to/key \
#     make mc-product-e2e-setup
#
# Required env:
#   KUBECONFIG                cluster-admin kubeconfig with a static token or client
#                             certificate (also used to auto-import the cluster)
#   IMG or SNAPSHOT           operator image (SNAPSHOT also needs KONFLUX_COMPONENT_NAME)
#   OPENAI_PROVIDER_KEY_PATH  OpenAI API key file (not needed with SKIP_LLM_SETUP=true)
#
# Optional env:
#   HUB_IMAGE                 lightspeed-hub controller image (default: the Konflux image
#                             of the newest HUB_BRANCH commit that has one, searching
#                             the last HUB_SEARCH_DEPTH commits)
#   HUB_IMAGE_REPO            default: Konflux lightspeed-hub repository
#   HUB_BRANCH                default: main
#   HUB_SEARCH_DEPTH          default: 20
#   HUB_REF                   lightspeed-hub git ref whose manifests are deployed
#                             (default: the commit HUB_IMAGE was built from, else main)
#   HUB_REPO                  default: https://github.com/openshift/lightspeed-hub.git
#   SANDBOX_IMAGE             default: Konflux lightspeed-agentic-sandbox:main
#   SANDBOX_MEMORY_LIMIT      sandbox container memory limit (default: 1Gi); an
#                             unbounded sandbox can exhaust a small test cluster
#   SANDBOX_CPU_LIMIT         sandbox container CPU limit (default: 1)
#   ALERTS_ADAPTER_IMAGE      default: Konflux lightspeed-agentic-alerts-adapter:main
#   OPERATOR_NAMESPACE        default: openshift-lightspeed
#   SPOKE_NAME                ManagedCluster/SpokeCluster name (default: hub-self)
#   E2E_MODEL                 Agent/default model (default: openai primary in
#                             test/models/model-versions.yaml)
#   E2E_OPENAI_URL            optional OpenAI-compatible API root
#   SKIP_LLM_SETUP            "true" keeps the existing LLMProvider/Agent
#   MCE_CHANNEL               MCE subscription channel (default: package default channel)
#   MCE_DISABLED_COMPONENTS   space-separated MultiClusterEngine components to disable

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

# shellcheck source=scripts/e2e-lib.sh
source "$SCRIPT_DIR/e2e-lib.sh"

KONFLUX_REGISTRY="quay.io/redhat-user-workloads/crt-nshift-lightspeed-tenant"
HUB_IMAGE="${HUB_IMAGE:-}"
HUB_REF="${HUB_REF:-}"
HUB_REPO="${HUB_REPO:-https://github.com/openshift/lightspeed-hub.git}"
HUB_IMAGE_REPO="${HUB_IMAGE_REPO:-${KONFLUX_REGISTRY}/lightspeed-hub}"
HUB_BRANCH="${HUB_BRANCH:-main}"
HUB_SEARCH_DEPTH="${HUB_SEARCH_DEPTH:-20}"
SANDBOX_IMAGE="${SANDBOX_IMAGE:-${KONFLUX_REGISTRY}/lightspeed-agentic-sandbox:main}"
SANDBOX_MEMORY_LIMIT="${SANDBOX_MEMORY_LIMIT:-1Gi}"
SANDBOX_CPU_LIMIT="${SANDBOX_CPU_LIMIT:-1}"
ALERTS_ADAPTER_IMAGE="${ALERTS_ADAPTER_IMAGE:-${KONFLUX_REGISTRY}/lightspeed-agentic-alerts-adapter:main}"
OPERATOR_NAMESPACE="${OPERATOR_NAMESPACE:-openshift-lightspeed}"
SPOKE_NAME="${SPOKE_NAME:-hub-self}"
SKIP_LLM_SETUP="${SKIP_LLM_SETUP:-false}"
MCE_CHANNEL="${MCE_CHANNEL:-}"
# Keep only what the hub needs: server-foundation (cluster import, work-manager),
# cluster-manager (ManagedCluster, ManifestWork), cluster-proxy-addon and
# managedserviceaccount. local-cluster is disabled: the cluster is imported as SPOKE_NAME.
MCE_DISABLED_COMPONENTS="${MCE_DISABLED_COMPONENTS:-local-cluster assisted-service cluster-api cluster-api-provider-aws cluster-api-provider-metal3 cluster-api-provider-openshift-assisted cluster-lifecycle cluster-permission console-mce discovery fleet-navigation hive hypershift hypershift-local-hosting image-based-install-operator}"
export OPERATOR_NAMESPACE

MCE_NS="multicluster-engine"
MCE_PACKAGE="multicluster-engine"
MCE_NAME="multiclusterengine"
HUB_DEPLOYMENT="lightspeed-hub-controller-manager"
HUB_CONTROL_PLANE_LABEL="hub-controller-manager"
AGENTIC_DEPLOYMENT="controller-manager"
ADAPTER_DEPLOYMENT="lightspeed-hub-alerts-adapter"
LLM_SECRET="llm-credentials"
SPOKE_ADDONS=(cluster-proxy managed-serviceaccount work-manager)

WORK_DIR="$(mktemp -d)"
trap 'rm -rf "$WORK_DIR"' EXIT

die() { log_error "$*"; exit 1; }
exists() { oc get "$@" >/dev/null 2>&1; }

# wait_for <description> <timeout-seconds> <command...>: retries the command every 10s.
wait_for() {
    local desc="$1" timeout="$2"; shift 2
    local deadline=$((SECONDS + timeout))
    until "$@" >/dev/null 2>&1; do
        if (( SECONDS >= deadline )); then
            die "timed out after ${timeout}s waiting for: ${desc}"
        fi
        sleep 10
    done
    log_info "ready: ${desc}"
}

# condition_true <resource> <name> <type> [namespace]
condition_true() {
    local ns_args=()
    [[ -n "${4:-}" ]] && ns_args=(-n "$4")
    [[ "$(oc get "$1" "$2" "${ns_args[@]}" -o jsonpath="{.status.conditions[?(@.type==\"$3\")].status}" 2>/dev/null)" == "True" ]]
}

# ---------------------------------------------------------------------------
# 1. Preflight
# ---------------------------------------------------------------------------
preflight() {
    log_info "=== Preflight ==="
    check_prerequisites
    [[ -n "${KUBECONFIG:-}" && -f "${KUBECONFIG}" ]] || die "KUBECONFIG must point to a cluster-admin kubeconfig file"
    parse_snapshot
    if [[ "$SKIP_LLM_SETUP" != "true" ]]; then
        [[ -r "${OPENAI_PROVIDER_KEY_PATH:-}" ]] || die "OPENAI_PROVIDER_KEY_PATH must name a readable key file (or SKIP_LLM_SETUP=true)"
    fi
    local version
    version="$(oc get clusterversion version -o jsonpath='{.status.desired.version}')"
    [[ "$version" == 5.* ]] || die "OpenShift 5.x required, cluster reports ${version}"
    if [[ -n "$(oc config view --minify --raw -o jsonpath='{.users[0].user.exec}')" ]]; then
        die "KUBECONFIG uses exec-based auth; a static token or client certificate is required for the auto-import"
    fi
    [[ "$(oc auth can-i '*' '*' --all-namespaces)" == "yes" ]] || die "KUBECONFIG must be cluster-admin"
    if [[ -z "$HUB_IMAGE" ]]; then
        latest_hub_image
    elif [[ -z "$HUB_REF" ]]; then
        HUB_REF="$(hub_ref_from_image "$HUB_IMAGE")"
    fi
    log_info "cluster: $(oc whoami --show-server), OpenShift ${version}"
    log_info "operator: ${IMG}"
    log_info "hub: ${HUB_IMAGE} (manifests from ${HUB_REF})"
    log_info "sandbox: ${SANDBOX_IMAGE} (limits: cpu ${SANDBOX_CPU_LIMIT}, memory ${SANDBOX_MEMORY_LIMIT})"
    log_info "alerts adapter: ${ALERTS_ADAPTER_IMAGE}"
}

# latest_hub_image sets HUB_IMAGE and HUB_REF to the newest HUB_BRANCH commit with a
# Konflux image. Images are tagged by commit SHA and appear only after the push build.
latest_hub_image() {
    local history="$WORK_DIR/hub-history" sha
    git init -q "$history"
    git -C "$history" fetch -q --depth "$HUB_SEARCH_DEPTH" --filter=blob:none "$HUB_REPO" "$HUB_BRANCH"
    for sha in $(git -C "$history" rev-list FETCH_HEAD); do
        if oc image info --filter-by-os=linux/amd64 "${HUB_IMAGE_REPO}:${sha}" >/dev/null 2>&1; then
            HUB_IMAGE="${HUB_IMAGE_REPO}:${sha}"
            HUB_REF="${HUB_REF:-$sha}"
            log_info "newest hub ${HUB_BRANCH} commit with an image: ${sha}"
            return
        fi
        log_info "no hub image for ${HUB_BRANCH} commit ${sha}, trying an older one"
    done
    die "no ${HUB_IMAGE_REPO} image for the last ${HUB_SEARCH_DEPTH} ${HUB_BRANCH} commits; set HUB_IMAGE"
}

# hub_ref_from_image prints the commit HUB_IMAGE was built from: a full-SHA tag,
# else the image's vcs-ref label, else main.
hub_ref_from_image() {
    local image="$1" tag ref
    tag="${image##*:}"
    if [[ "$image" != *@* && "$tag" =~ ^[0-9a-f]{40}$ ]]; then
        echo "$tag"
        return
    fi
    ref="$(oc image info --filter-by-os=linux/amd64 -o json "$image" 2>/dev/null | jq -r '.config.config.Labels["vcs-ref"] // empty')" || true
    if [[ "$ref" =~ ^[0-9a-f]{40}$ ]]; then
        echo "$ref"
    else
        log_warn "cannot determine the commit of ${image}; deploying hub manifests from main"
        echo "main"
    fi
}

# ---------------------------------------------------------------------------
# 2. MCE
# ---------------------------------------------------------------------------
install_mce_operator() {
    log_info "=== Installing the MCE operator ==="
    exists namespace "$MCE_NS" || oc create namespace "$MCE_NS" >/dev/null
    if [[ -z "$(oc get operatorgroup -n "$MCE_NS" -o name 2>/dev/null)" ]]; then
        oc apply -f - >/dev/null <<EOF
apiVersion: operators.coreos.com/v1
kind: OperatorGroup
metadata:
  name: ${MCE_NS}
  namespace: ${MCE_NS}
spec:
  targetNamespaces:
  - ${MCE_NS}
EOF
        log_info "created OperatorGroup"
    fi
    if ! exists subscription.operators.coreos.com "$MCE_PACKAGE" -n "$MCE_NS"; then
        local source channel
        source="$(oc get packagemanifest "$MCE_PACKAGE" -n openshift-marketplace -o jsonpath='{.status.catalogSource}')" \
            || die "package ${MCE_PACKAGE} not found in openshift-marketplace"
        channel="${MCE_CHANNEL:-$(oc get packagemanifest "$MCE_PACKAGE" -n openshift-marketplace -o jsonpath='{.status.defaultChannel}')}"
        oc apply -f - >/dev/null <<EOF
apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata:
  name: ${MCE_PACKAGE}
  namespace: ${MCE_NS}
spec:
  name: ${MCE_PACKAGE}
  channel: ${channel}
  source: ${source}
  sourceNamespace: openshift-marketplace
  installPlanApproval: Automatic
EOF
        log_info "created Subscription (channel ${channel}, source ${source})"
    fi
    wait_for "MCE operator CSV Succeeded" 900 mce_csv_succeeded
    wait_for "MultiClusterEngine CRD" 300 oc get crd multiclusterengines.multicluster.openshift.io
}

mce_csv_succeeded() {
    local csv
    csv="$(oc get subscription.operators.coreos.com "$MCE_PACKAGE" -n "$MCE_NS" -o jsonpath='{.status.installedCSV}')"
    [[ -n "$csv" ]] && [[ "$(oc get csv "$csv" -n "$MCE_NS" -o jsonpath='{.status.phase}')" == "Succeeded" ]]
}

# mce_components prints the spec.overrides.components JSON list disabling MCE_DISABLED_COMPONENTS
mce_components() {
    local component json="[]"
    for component in $MCE_DISABLED_COMPONENTS; do
        json="$(jq -c --arg name "$component" '. + [{name: $name, enabled: false}]' <<< "$json")"
    done
    echo "$json"
}

create_mce() {
    jq -n --arg name "$MCE_NAME" --arg ns "$MCE_NS" --argjson components "$(mce_components)" '{
        apiVersion: "multicluster.openshift.io/v1",
        kind: "MultiClusterEngine",
        metadata: {name: $name},
        spec: {targetNamespace: $ns, availabilityConfig: "Basic", overrides: {components: $components}}
    }' | oc apply -f -
}

configure_mce() {
    log_info "=== Configuring MultiClusterEngine (disabled: ${MCE_DISABLED_COMPONENTS}) ==="
    local existing
    existing="$(oc get multiclusterengine -o name 2>/dev/null)"
    if [[ -n "$existing" && "$existing" != "multiclusterengine.multicluster.openshift.io/${MCE_NAME}" ]]; then
        die "another MultiClusterEngine exists (${existing}); the hub expects exactly one"
    fi
    if [[ -z "$existing" ]]; then
        # The MultiClusterEngine webhook may not be serving right after the CSV succeeds.
        wait_for "MultiClusterEngine created" 600 create_mce
    else
        # Merge the disabled components into the existing overrides, keeping other entries.
        local patch
        patch="$(oc get multiclusterengine "$MCE_NAME" -o json | jq -c --argjson disabled "$(mce_components)" '
            (.spec.overrides.components // []) as $current
            | ($disabled | map(.name)) as $names
            | {spec: {availabilityConfig: "Basic",
                      overrides: {components: ([$current[] | select(.name as $n | $names | index($n) | not)] + $disabled)}}}')"
        oc patch multiclusterengine "$MCE_NAME" --type merge -p "$patch" >/dev/null
        log_info "patched existing MultiClusterEngine"
    fi
    wait_for "MultiClusterEngine Available" 1800 \
        bash -c "[[ \"\$(oc get multiclusterengine ${MCE_NAME} -o jsonpath='{.status.phase}')\" == Available ]]"
    wait_for "ManagedCluster CRD" 300 oc get crd managedclusters.cluster.open-cluster-management.io
    wait_for "ManagedServiceAccount CRD" 300 oc get crd managedserviceaccounts.authentication.open-cluster-management.io
    wait_for "no local-cluster (self-management disabled)" 900 \
        bash -c "! oc get managedcluster local-cluster >/dev/null 2>&1"
}

# ---------------------------------------------------------------------------
# 3. Import the cluster as SPOKE_NAME
# ---------------------------------------------------------------------------
import_spoke() {
    log_info "=== Importing the cluster as ManagedCluster ${SPOKE_NAME} ==="
    exists namespace "$SPOKE_NAME" || oc create namespace "$SPOKE_NAME" >/dev/null
    oc apply -f - >/dev/null <<EOF
apiVersion: cluster.open-cluster-management.io/v1
kind: ManagedCluster
metadata:
  name: ${SPOKE_NAME}
  labels:
    cloud: auto-detect
    vendor: auto-detect
spec:
  hubAcceptsClient: true
EOF
    if condition_true managedcluster "$SPOKE_NAME" ManagedClusterConditionAvailable; then
        log_info "${SPOKE_NAME} already joined"
    elif ! exists secret auto-import-secret -n "$SPOKE_NAME"; then
        (umask 077; oc config view --minify --flatten > "$WORK_DIR/import-kubeconfig")
        oc create secret generic auto-import-secret -n "$SPOKE_NAME" \
            --from-literal=autoImportRetry=5 \
            --from-file=kubeconfig="$WORK_DIR/import-kubeconfig" >/dev/null
        rm -f "$WORK_DIR/import-kubeconfig"
        log_info "created auto-import-secret"
    fi
    wait_for "ManagedCluster ${SPOKE_NAME} Available" 900 \
        condition_true managedcluster "$SPOKE_NAME" ManagedClusterConditionAvailable
    local addon
    for addon in "${SPOKE_ADDONS[@]}"; do
        wait_for "addon ${addon} Available on ${SPOKE_NAME}" 900 \
            condition_true managedclusteraddon "$addon" Available "$SPOKE_NAME"
    done
    if [[ "$(oc get managedcluster "$SPOKE_NAME" -o jsonpath='{.metadata.labels.local-cluster}')" == "true" ]]; then
        die "ManagedCluster ${SPOKE_NAME} carries local-cluster=true; hub discovery would skip it"
    fi
}

# ---------------------------------------------------------------------------
# 4. Agentic operator
# ---------------------------------------------------------------------------
deploy_agentic_operator() {
    log_info "=== Deploying lightspeed-agentic-operator ==="
    make -C "$REPO_ROOT" deploy IMG="$IMG" OPERATOR_NAMESPACE="$OPERATOR_NAMESPACE" SANDBOX_MODE=bare-pod >/dev/null
    # Bound every sandbox Pod: the hub, MCE and all phase sandboxes share one node.
    jq -n --arg image "$SANDBOX_IMAGE" --arg memory "$SANDBOX_MEMORY_LIMIT" --arg cpu "$SANDBOX_CPU_LIMIT" '{
        containers: [{
            name: "agent", image: $image, imagePullPolicy: "Always",
            resources: {requests: {cpu: "100m", memory: "256Mi"}, limits: {cpu: $cpu, memory: $memory}},
            securityContext: {allowPrivilegeEscalation: false, runAsNonRoot: true,
                              capabilities: {drop: ["ALL"]}, seccompProfile: {type: "RuntimeDefault"}}
        }],
        securityContext: {runAsNonRoot: true, seccompProfile: {type: "RuntimeDefault"}}
    }' > "$WORK_DIR/sandbox-pod-spec.json"
    oc create configmap lightspeed-agentic-configuration -n "$OPERATOR_NAMESPACE" \
        --from-literal=sandbox-mode=bare-pod \
        --from-file=sandbox-pod-spec="$WORK_DIR/sandbox-pod-spec.json" \
        --dry-run=client -o yaml | oc apply -f - >/dev/null
    oc rollout status "deployment/${AGENTIC_DEPLOYMENT}" -n "$OPERATOR_NAMESPACE" --timeout=600s >/dev/null
    log_info "agentic operator ready"
}

# ---------------------------------------------------------------------------
# 5. Hub controller
# ---------------------------------------------------------------------------
deploy_hub() {
    log_info "=== Deploying the lightspeed-hub controller ==="
    local src="$WORK_DIR/lightspeed-hub"
    git init -q "$src"
    git -C "$src" fetch -q --depth 1 "$HUB_REPO" "$HUB_REF"
    git -C "$src" checkout -q FETCH_HEAD
    log_info "hub manifests from $(git -C "$src" log -1 --format='%h %s')"
    make -C "$src" kustomize >/dev/null
    local kustomize="$src/bin/kustomize"
    (cd "$src/config/manager" && "$kustomize" edit set image "controller=${HUB_IMAGE}")
    sed -i "s|--alerts-adapter-image=.*|--alerts-adapter-image=${ALERTS_ADAPTER_IMAGE}|" "$src/config/manager/manager.yaml"

    # spec.selector is immutable: a Deployment from older manifests must be recreated.
    local selector
    selector="$(oc get deployment "$HUB_DEPLOYMENT" -n "$OPERATOR_NAMESPACE" -o jsonpath='{.spec.selector.matchLabels.control-plane}' 2>/dev/null || true)"
    if [[ -n "$selector" && "$selector" != "$HUB_CONTROL_PLANE_LABEL" ]]; then
        log_info "recreating ${HUB_DEPLOYMENT} (selector control-plane=${selector})"
        oc delete deployment "$HUB_DEPLOYMENT" -n "$OPERATOR_NAMESPACE" --wait=true >/dev/null
    fi
    "$kustomize" build "$src/config/default" | oc apply -f - >/dev/null
    oc rollout status "deployment/${HUB_DEPLOYMENT}" -n "$OPERATOR_NAMESPACE" --timeout=600s >/dev/null
    log_info "hub controller ready"
}

# ---------------------------------------------------------------------------
# 6. HubConfig (mce) and the discovered SpokeCluster
# ---------------------------------------------------------------------------
configure_hubconfig() {
    log_info "=== Configuring HubConfig (mce) and waiting for SpokeCluster/${SPOKE_NAME} ==="
    local mode
    mode="$(oc get hubconfig cluster -o jsonpath='{.spec.clusterRegistryMode}' 2>/dev/null || true)"
    if [[ -n "$mode" && "$mode" != "mce" ]]; then
        die "HubConfig/cluster exists with clusterRegistryMode=${mode}; delete it before running this setup"
    fi
    oc apply -f - >/dev/null <<EOF
apiVersion: hub.openshift.io/v1alpha1
kind: HubConfig
metadata:
  name: cluster
spec:
  clusterRegistryMode: mce
EOF
    wait_for "SpokeCluster/${SPOKE_NAME} discovered" 600 oc get spokecluster "$SPOKE_NAME"
    local cond
    for cond in Connected Provisioned AdaptersReady Ready; do
        wait_for "SpokeCluster/${SPOKE_NAME} ${cond}=True" 600 condition_true spokecluster "$SPOKE_NAME" "$cond"
    done
    wait_for "Deployment ${ADAPTER_DEPLOYMENT}" 300 oc get deployment "$ADAPTER_DEPLOYMENT" -n "$OPERATOR_NAMESPACE"
}

# ---------------------------------------------------------------------------
# 7. LLM and approvals
# ---------------------------------------------------------------------------
configure_llm_and_approvals() {
    if [[ "$SKIP_LLM_SETUP" == "true" ]]; then
        log_info "=== Skipping LLM setup (SKIP_LLM_SETUP=true) ==="
    else
        local model
        model="$(resolve_model openai)" || die "cannot resolve the openai model"
        log_info "=== Configuring LLMProvider/openai and Agent/default (model ${model}) ==="
        # Never echo the key; strip a trailing newline from the key file.
        oc create secret generic "$LLM_SECRET" -n "$OPERATOR_NAMESPACE" \
            --from-literal=OPENAI_API_KEY="$(tr -d '\r\n' < "$OPENAI_PROVIDER_KEY_PATH")" \
            --dry-run=client -o yaml | oc apply -f - >/dev/null
        jq -n --arg secret "$LLM_SECRET" --arg url "${E2E_OPENAI_URL:-}" '{
            apiVersion: "agentic.openshift.io/v1alpha1", kind: "LLMProvider",
            metadata: {name: "openai"},
            spec: {type: "OpenAI", openAI: ({credentialsSecret: {name: $secret}} + (if $url == "" then {} else {url: $url} end))}
        }' | oc apply -f - >/dev/null
        jq -n --arg model "$model" '{
            apiVersion: "agentic.openshift.io/v1alpha1", kind: "Agent",
            metadata: {name: "default"},
            spec: {llmProvider: {name: "openai"}, model: $model}
        }' | oc apply -f - >/dev/null
    fi

    log_info "=== Configuring ApprovalPolicy/cluster (all stages Automatic) ==="
    oc apply -f - >/dev/null <<EOF
apiVersion: agentic.openshift.io/v1alpha1
kind: ApprovalPolicy
metadata:
  name: cluster
spec:
  stages:
  - name: Analysis
    approval: Automatic
  - name: Execution
    approval: Automatic
  - name: Verification
    approval: Automatic
  - name: Escalation
    approval: Automatic
EOF
}

main() {
    cd "$REPO_ROOT"
    preflight
    install_mce_operator
    configure_mce
    import_spoke
    deploy_agentic_operator
    deploy_hub
    configure_hubconfig
    configure_llm_and_approvals

    log_info "=== Setup complete. Run the multicluster T2 E2E test with: ==="
    cat <<EOF
    export MC_HUB_KUBECONFIG=${KUBECONFIG}
    export MC_SPOKE_KUBECONFIG=${KUBECONFIG}
    export MC_SPOKE_NAME=${SPOKE_NAME}
    make mc-product-e2e
EOF
}

main "$@"
