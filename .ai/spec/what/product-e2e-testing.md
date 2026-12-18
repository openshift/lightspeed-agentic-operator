# Product E2E testing

Behavioral specification for product-level tests exercising the AgenticRun
lifecycle on real OpenShift clusters with real LLM providers. Distinct from
`make test-e2e` mock-agent tests, which validate operator logic in isolation.

## Relationship to other specs

| Spec | Relationship |
|------|-------------|
| [run-lifecycle.md](run-lifecycle.md) | Defines the workflow phases and terminal outcomes |
| [sandbox-execution.md](sandbox-execution.md) | Defines sandbox wiring and stable run labels |
| [approval.md](approval.md) | Product tests use automatic approval |
| [../how/disconnected-product-e2e.md](../how/disconnected-product-e2e.md) | Restricted-network implementation and provisioning contract |

## Standard product E2E (`make product-e2e`)

`scripts/e2e-cluster.sh` deploys/reuses the operator, clones
`rhobs/troubleshooting-scenarios`, and runs the `product_e2e`-tagged suite per
selected real provider. It does not invoke the mock-agent suite.

Scenario discovery reads `evals/scenarios/*/evals.yaml`. Membership is defined
by scenario tags, not a fixed scenario count. `E2E_SCENARIO_TAGS` defaults to
`core` and is a comma-separated AND filter. Standard connected runs may use
`E2E_SKIP_SCENARIOS`; the disconnected variant must not.

### Scenario flow (OLS-3739)

1. Register scenario cleanup before setup so it also runs after setup failure.
2. Run `setup.sh` to inject broken state.
3. Create an AgenticRun with the scenario request, target namespaces and skills,
   using the real-provider fixtures and automatic approval policy.
4. Wait for the scenario's expected terminal phase (default `Completed`).
5. For completed runs, assert AnalysisResult, ExecutionResult and
   VerificationResult existence/owner references and no failed workflow
   conditions. Other expected terminal outcomes require an AnalysisResult.
6. Archive available diagnostics before deleting the run, then execute cleanup
   before the next scenario.

Tests are sequential to avoid state interference. Result quality, LLM judges
and behavioral correctness of fixes remain out of scope.

### Inputs

- `E2E_PROVIDER`, `E2E_MODEL`, provider credentials: real-provider fixtures.
- `E2E_OPENAI_URL`: optional custom OpenAI-compatible API root, passed to
  `LLMProvider.spec.openAI.url`; unset preserves the provider default.
- `E2E_SCENARIOS_DIR`: checkout containing `evals/scenarios`.
- `E2E_SCENARIO_TIMEOUT`: per-scenario deadline, default 20m.
- `E2E_SUITE_TIMEOUT`: runner's Go test deadline, default 120m for connected
  runs; configure above the selected scenario count times its deadline plus
  setup/cleanup overhead.
- `ARTIFACT_DIR`: provider logs, run records and sandbox diagnostics.

## Disconnected Gemma product E2E (OLS-4226)

1. `make product-e2e-disconnected` MUST provide a connected provisioning phase
   followed by restricted runtime execution. It MUST clone `lightspeed-service`
   at a required, verified full commit SHA. The operator caller MUST orchestrate
   that checkout's individual RHOAI scripts/manifests and select its existing
   `gemma-4-31b` profile, following the service calling-script pattern. Reused
   provisioning assets MUST NOT be copied here; no separate service provisioning
   entrypoint is required. The operator MUST discover the internal Service
   endpoint/ports/selector and confirm the exact model with an authenticated
   models request, producing the handoff for restricted execution.
2. Gemma MUST reuse the existing OpenAI provider, with its exact model ID and
   cluster-internal `/v1` URL returned by provisioning. No new provider type.
3. The suite MUST reuse standard `product_e2e` discovery and assertions with
   `E2E_SCENARIO_TAGS=core`, without a disconnected scenario allowlist or skips.
4. The variant MUST use bare-pod sandbox mode. All configured sandbox images
   and every selected scenario's skill image MUST be validated/replaced with
   cluster-local pullspecs before scenario setup, fixtures and AgenticRuns are
   created. Public or unresolved references MUST fail; kubelet pulls are not
   constrained by Pod NetworkPolicy.
5. Temporary egress policies MUST select all sandbox run Pods and the exact
   actual inference backing-Pod set. They MUST deny external egress and allow
   only discovered single-address DNS/API peers and sandbox-to-vLLM traffic.
   Pre-existing additive egress policies MUST cause setup failure.
6. Before tests, policy-selected probes MUST prove working DNS, authenticated
   Kubernetes API access and authenticated vLLM `/v1/models` access with the
   expected model. A certificate-verified HTTPS canary MUST work before policy
   installation and its proven-reachable IPs MUST be denied afterward from both
   runtime policy sets. DNS failure alone MUST NOT count as egress denial.
7. During tests, sandbox Pod inspection MUST fail on missing stable run labels,
   external container/skill pullspecs, host networking, image-pull failures or
   lost inspection coverage. Normal watch reconnects MUST retain the last
   resourceVersion; expired event history MUST fail. Unrecoverable watch
   failures or boundary violations MUST cancel active scenario work and abort
   remaining scenarios, while preserving diagnostics and registered cleanup.
   Intentional watcher shutdown during cleanup MUST NOT fail the suite.
8. Failures after restriction MUST remain failures. The harness MUST NOT
   restore external access and retry. Cleanup MUST preserve the original exit
   status and remove only harness-created policies/probes/temporary credentials.
9. Diagnostics MUST be collected before destructive cleanup and redact known
   CI credentials. Include per-run conditions/results, sandbox status/logs,
   inference status/logs, events, policies and selector evidence. Do not archive
   Secret contents.
10. The disconnected suite timeout MUST exceed all selected per-scenario
    deadlines plus cleanup/preflight overhead; the default is 12h. Too-short
    deadlines MUST fail clearly before scenario execution.

### Constraints and exclusions

- Requires a GPU OpenShift test cluster with enforceable NetworkPolicy and
  internal-registry image access, plus connected model preparation.
- CI owns image mirroring, the cluster/job and provisioning-resource teardown.
  Service owns reusable GPU/model-serving scripts, manifests and model profiles;
  the operator owns their orchestration and the restricted-test handoff.
- Probe images must provide Python 3. This variant permits DNS/API/vLLM only;
  optional OTEL/MCP/RHOKP dependencies require future explicit policy extensions.
- Out of scope: LSEval, LLM judges, new Gemma adapters, sandbox-claim coverage,
  disconnected-only scenario membership and classic-operator bundle changes.

## Model compatibility smoke (OLS-4817)

> **Status:** Rules 1-7 and 19-22 [DONE: OLS-4946, OLS-4947]; rules 8-16,
> 14a and 14b [DONE: OLS-4817]; rules 17-18 [PLANNED: OLS-4948].

A periodic job that proves each supported provider route still works with the
latest models. It configures Agentic OLS through the real `LLMProvider` and
`Agent` CRs, then runs one analysis per `(route, model)` pair. It checks
compatibility only. Model quality, RCA correctness and remediation behavior
belong to evals (epic OLS-3758).

### Model versions file

1. `test/models/model-versions.yaml` MUST be the single source of real-provider
   model IDs for `make product-e2e` and `make product-e2e-smoke`.
   `resolve_model()` in `scripts/e2e-lib.sh` MUST read route primaries from it
   instead of hardcoding them. An explicit `E2E_MODEL` still overrides the
   file for local runs. Harnesses read the file from the checked-out source;
   no run-time fetch is performed.
2. Every model value MUST be an explicit, deployable model ID, never an alias.
   Route-specific identifiers (Bedrock inference-profile IDs, Azure deployment
   names) are stored exactly as the route expects them.
3. Route keys equal the `E2E_PROVIDER` values accepted by the real-provider
   fixtures. Extras are defined per route because routes in the same family
   can need different model identifiers. See the catalog for current IDs.

   ```yaml
   routes:
     <route>:
       family: anthropic | google | openai
       primary: <model-id>       # used by product-e2e and smoke
       smoke: true | false       # optional, default true
       extras: [<model-id>, ...] # optional; smoke-only models for this route
   ```

4. The file MUST be validated before any cluster changes. Validation fails
   on an unknown route key, a missing or incorrect family, a missing primary,
   extras on a route with `smoke: false`, or an empty model ID. All
   `bedrock-openai` model IDs MUST start with `openai.` to select Mantle.

### Smoke matrix

5. The matrix MUST contain:
   - one `(route, primary)` pair for every route with `smoke` not set to
     `false`;
   - one `(route, extra)` pair for each extra listed by a smoke-enabled route.

   Duplicate pairs are collapsed. Primaries appear first, then extras, both
   in catalog route order. The same model on separate routes is tested twice.
6. In-scope routes are Vertex/Anthropic (`claude`), Bedrock/Anthropic
   (`bedrock-claude`), Vertex/Gemini (`gemini`), native OpenAI (`openai`),
   Azure OpenAI (`azure-openai`), and Bedrock OpenAI (`bedrock-openai`).
   OLS-4946 configures 17 smoke pairs across these six routes: six primaries
   and eleven route-specific extras. Direct Anthropic (`anthropic`) is added
   with its fixture in OLS-4947, for 20 pairs across seven routes. Bedrock OpenAI requires a sandbox image with
   [OLS-4986](https://redhat.atlassian.net/browse/OLS-4986) for Mantle's OpenAI
   API. Verify its primary and both extras live through the sandbox. Bedrock
   DeepSeek is retired from product E2E and is not a fallback.
   OpenAI-compatible/vLLM routes are out of scope.
7. The real-provider fixtures MUST support `E2E_PROVIDER=anthropic`: a Secret
   with key `ANTHROPIC_API_KEY` and `LLMProvider.spec.type=Anthropic`. Existing
   fixtures cover the other in-scope routes. `bedrock-claude` and
   `bedrock-openai` use the same AWS credentials and `LLMProvider.spec.type=Bedrock`.

### Scenario

8. The job MUST select its scenario from `rhobs/troubleshooting-scenarios`
   with `E2E_SCENARIO_TAGS=smoke`, through the standard discovery path. The
   `smoke` tag is initially applied only to `crashlooping_pod_alert`. That
   scenario needs real investigation: it is alert-driven, mounts the
   `investigate-alert` OCI skill, and the root cause is only visible in the
   container logs. Changing the scenario means moving the tag; it needs no
   operator change.
9. Discovery MUST match exactly one scenario. Zero or several matches fail the
   job before any AgenticRun is created.
10. Scenario `setup.sh` runs once before the matrix, with the 20m
    product-e2e scenario budget (alert-driven setup waits for the alert to
    fire). `cleanup.sh` is registered before setup and runs once after the
    matrix, including after failures.

### Execution and pass criteria

11. Matrix entries MUST run sequentially, after one operator deployment. Each
    entry creates its own route Secret, `LLMProvider` and `Agent` with the
    entry's model. It then creates one AgenticRun from the scenario's
    `openshift_agentic_run_spec`: its request and skills. (`AgenticRunSpec`
    has no target-namespace field.)
    The entry's run, agent, provider and Secret are deleted before the next
    entry starts.
12. The run is analysis-only. Smoke fixtures MUST NOT auto-approve execution,
    so the run stops at `Proposed`. The scenario's
    `expected_openshift_agentic_run_status` is ignored. An entry passes when,
    within `E2E_SMOKE_TIMEOUT` (default 8m), the run has `Analyzed=True`, an
    owned AnalysisResult exists, and the run is `Proposed` or `Completed`
    because the analysis found nothing to do (`NoActionRequired`, noted in
    the summary). Smoke checks that the service runs with the model, not the
    quality of the analysis: content, RCA correctness and tool-call counts
    are not asserted. Checks that finish after the deadline do not count.
    Observed times to `Proposed` for the smoke scenario are 35-140s in
    nightly product E2E and 101-205s in local smoke runs (including the
    skill-image pull); 8m leaves headroom for slower extras. A timeout means
    the deadline was missed, which may be a hang or a very slow model. Failed
    sandboxes are kept with `agentic.openshift.io/preserve-sandbox` until the
    entry's run is deleted.
13. A failing entry MUST NOT stop the remaining entries. The job exits
    non-zero if any entry fails. No entry is retried automatically.
14. Credentials for every route in the matrix MUST be present before scenario
    setup. A missing credential fails the job; the route is never silently
    skipped.
14a. Local runs MAY limit the matrix with `E2E_SMOKE_ROUTES` (comma-separated
    route keys), for example to test one provider. The selection is explicit:
    unknown or non-smoke routes and an empty selection fail, credentials are
    required only for the selected routes, and the summary records the
    filter and is marked as a partial run. CI MUST NOT set it.
14b. Smoke MUST run against a real sandbox image. The runner fails when
    `SANDBOX_IMAGE` is unset or names the mock agent, or when the deployed
    `lightspeed-agentic-configuration` cannot be read or still points at the
    mock agent: the mock accepts any model and would make every entry pass.

### Results and notification

15. Each failed entry MUST be classified from AgenticRun conditions, sandbox
    termination messages and sandbox logs:
    - `model_unavailable`: the provider reports an unknown, retired or
      undeployed model, or a model the account is not entitled to (valid
      credentials without access to that model);
    - `credentials`: an authentication or authorization failure;
    - `timeout`: the pass criteria were not met within `E2E_SMOKE_TIMEOUT`;
    - `product`: any other failure, including provider API or parameter
      incompatibilities (for example OLS-4931).

    Provider evidence takes precedence over the deadline: an entry that keeps
    receiving authentication errors until it times out is `credentials`.
    Condition messages are provider evidence. From logs, termination
    messages and OTEL records only provider-client lines count (HTTP client
    request lines, provider SDK errors), because those sources also contain
    tool output from the investigated cluster. A run that could never be read
    is `product`, not `timeout`.
16. Per-entry diagnostics go under `$ARTIFACT_DIR/smoke/<route>/<model>/`:
    AgenticRun YAML, Result CRs, sandbox status and logs, events, and OTEL
    artifacts when enabled. They are collected before the entry's resources
    are deleted. The job also writes `smoke-summary.json` and
    `smoke-summary.md`: a route × model table with result, failure class,
    duration and date, plus the operator commit and the model-versions file
    content. Swapped models from unexpired history records appear as locked
    rows; in the JSON they are kept in a separate `swapped` array so that
    `modelversions swap` never reads them as a last run. Secret contents and
    known credentials MUST NOT appear in artifacts: the test writes raw
    diagnostics and the runner writes the redacted test output to private
    staging outside `$ARTIFACT_DIR`; they are published there only after
    redaction succeeds. A configured credential file that cannot be read when
    redaction starts fails the redaction, both for the live output filter
    and for the artifact scrub. If redaction fails, no artifacts are
    published. Each entry starts from an empty directory, and two catalog
    entries that would share one directory fail the run before setup. If an
    entry directory cannot be emptied, the entry does not fail: it writes to
    a run-stamped sibling directory instead, so stale files still cannot
    become evidence for the entry. If that directory cannot be created
    either, the entry runs without file artifacts.
    Publication replaces the runner-owned `smoke` tree and summary files
    from any earlier run in `$ARTIFACT_DIR`; unrelated artifacts are kept.
17. The job runs on Konflux as an optional (non-gating)
    `IntegrationTestScenario` named `agentic-model-smoke`. It uses the same
    nightly snapshot trigger as `agentic-product-e2e`.
18. When any entry fails, a final pipeline step MUST send a notification
    containing the summary table and a link to the PipelineRun. It reuses or
    mirrors the existing FBC-test failure-notification mechanism. A passing
    job sends no notification.

### Model swap history

19. `test/models/model-history.yaml` records swapped-out models. A record
    stores `slot` (`routes.<route>.primary` or `routes.<route>.extras`),
    `model`, optional `replacedBy`, `swappedAt`, `expiresAt`, and `lastRun`.
    Dates use `YYYY-MM-DD`. `lastRun` is null or contains `date`, `route`,
    and `result` (`passed` or `failed`).
20. `modelversions swap` replaces one model in its slot and appends a record.
    It takes `lastRun` from the latest matching route/model in the smoke
    summary, or warns and uses null when no row matches. The summary's
    `results` array includes `date`, `route`, `model`, and `result` per row.
    Expand YAML aliases in the catalog before swapping so only one slot changes.
21. Records expire six calendar months after the swap (clamped to the end of
    the target month). The swap helper prunes expired records and validates
    both files before writing them. CI does not rewrite the files.
22. `make check-model-history` warns about removed slot/model entries without
    records and expired records still present. These warnings do not block CI.

### Constraints and exclusions

- Credentials for all smoke-enabled routes must be available to the Konflux
  tenant pipeline.
- The scenario's skill image is referenced by a mutable tag in
  `troubleshooting-scenarios`. A broken skill push can fail every entry with
  class `product`, unrelated to the models.
- Classic OLS smoke (OLS-4819) and automated model-version updates
  (OLS-4818) are separate work. Consumers outside this repository read the
  file from this repository.
- Out of scope: execution and verification phases, LLM judges, RCA
  correctness, and OpenAI-compatible/vLLM and Gemma routes.

## Multicluster e2e (agentic-operator share)

The operator participates in the cross-repo **multicluster test suite** that
validates hub-managed fleet operations. The suite's tier definitions, ownership
split, and shared kubeconfig contract live in the parent spec
(`ols/.ai/spec/what/multicluster-testing.md`); the primary owner and its
mechanics are in `lightspeed-hub/.ai/spec/what/multicluster-testing.md`. This
section records the operator's share.

### Scope

- **In scope:** `spec.targetCluster` reconcile, ephemeral SA creation on a
  *separate* spoke apiserver (24h bound token via the TokenRequest API),
  cross-cluster cleanup (finalizer removes spoke-side resources; resources carry
  `hub.openshift.io/spoke-cluster` and `hub.openshift.io/agentic-run` labels; the
  periodic stale-SA sweep runs), and sandbox wiring against a real spoke.
- **T1** asserts a full AgenticRun lifecycle with the **mock agent** against a
  real spoke reaches `Completed`, and that the ephemeral token is RBAC-scoped:
  read access remains available across namespaces, but execution modifications
  are denied outside namespaces named by approved namespace-scoped RBAC rules.
- **T2** reuses the phase-transition assertions above (Pending → Analyzing →
  Proposed → Executing → Verifying → Completed) against a real hosted spoke with
  a real provider.
- **T2 baseline reader RBAC (OLS-4632):** the same provider-backed run first
  adds test-owned reader ClusterRoles to the selected SpokeCluster's
  `spec.agentRBAC.additionalClusterRoles`, then requires for analysis,
  execution and verification:
  - one dedicated binding per eligible role, covering the stock
    `cluster-reader` and `cluster-monitoring-view` defaults and the test roles;
  - only the phase SA as subject;
  - get/list access to the custom resources the test roles grant;
  - execution-only writes.

  The test roles grant PerformanceProfile and Tuned when the spoke serves them.
  Otherwise (for example on HyperShift hosted clusters) the test creates a
  per-run cluster-scoped CRD with one reader role, logs that PerformanceProfile
  and Tuned were not inspected, and deletes the CRD at cleanup.
  `MC_E2E_FORCE_PROBE_CRD=true` forces the CRD.

  After completion, dedicated bindings are removed and pre-existing seed-SA
  bindings are unchanged. Cleanup restores `spec.agentRBAC` exactly and deletes
  the test roles. Preflight checks the hub API with a strict dry-run and reports
  which custom resources will be inspected. Isolation between spokes, failure modes
  and escalation are covered by hub and controller tests, not T2.
- **Out of scope:** same boundary as the troubleshooting scenarios above —
  sandbox output quality and behavioral correctness of fixes.

### Single-cluster MCE setup (OLS-4687)

`make mc-product-e2e-setup` (`scripts/mc-e2e-setup.sh`) prepares one fresh
OpenShift 5 cluster as the hub and its own spoke (`hub-self`) for local runs and
Konflux ephemeral clusters. It installs MCE with unused components disabled and
imports `hub-self` as an MCE `ManagedCluster`. After deploying the agentic operator
and the hub, it applies `HubConfig/cluster` with `spec: {}` to enable discovery
of all eligible managed clusters, including `hub-self`. It then deploys the LLM
fixtures and an all-Automatic approval policy. Sandbox
Pods are resource-limited because the hub, MCE and sandboxes share the cluster.
Without the alerts adapter enabled, the setup creates no runs of its own.
See `run-e2e.md`.

The Konflux pipeline `.tekton/integration-tests/pipelines/agentic-mc-e2e-pipeline.yaml`
runs this setup and `make mc-product-e2e` for each operator build, on a HyperShift
ephemeral OpenShift 5 cluster with one worker node. It takes the operator commit and
image (and the sandbox and alerts adapter images when present) from the snapshot,
uses the newest lightspeed-hub `main` build unless `hub-image` is set, and archives
setup and test logs plus cluster diagnostics without Secrets. Its
IntegrationTestScenario is managed outside this repository.

### Build tag

Distinct from this repo's `e2e` / `product_e2e` tags. T1 files:

```go
//go:build mc_e2e
```

T2 files:

```go
//go:build mc_product_e2e
```

### Operator risk paths (CI gating)

T1 MUST run per-PR and block merge when a PR touches: `targetCluster` reconcile,
ephemeral-SA and cross-cluster-cleanup code, sandbox wiring, or the `mc_e2e`
tests. It MAY be skipped otherwise (Prow `run_if_changed`; regex lives in
`openshift/release`).

## Commands

```bash
make test          # unit tests (no cluster, no credentials)
make test-e2e      # mock-agent e2e (cluster + operator, no real LLM)
make product-e2e   # full product e2e including troubleshooting scenarios
make product-e2e-disconnected # provision Gemma, then restricted core product e2e
make product-e2e-smoke # analysis-only smoke per (route, model) from test/models/model-versions.yaml
E2E_SMOKE_ROUTES=openai make product-e2e-smoke # local partial run (rule 14a)
make test-product-e2e-unit # cluster-free product harness tests
```
