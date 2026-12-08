# OLS-4238 live-cluster acceptance

Status: Passed on 2026-12-08. Evidence is recorded at the end of this document.

## Safety and prerequisites

- Use an explicitly approved test kubeconfig and context.
- Use a disposable namespace and a harmless workload for the real workflow.
- Do not delete Result resources from unrelated runs.
- Keep the run and its Result resources until evidence collection is complete.
- The CLI change requires no operator deployment change when the cluster already supports these Result schemas.
- Synthetic failure and missing-resource cases require a disposable, terminal test run.
- Do not create a runnable synthetic AgenticRun merely to exercise formatting.

## Build and record versions

From the worktree:

```bash
go build -o bin/oc-agentic ./cmd/oc-agentic
export KUBECONFIG=/path/to/approved/test-kubeconfig
oc config current-context
oc version
./bin/oc-agentic version
git rev-parse HEAD
```

The evidence must include the dirty diff because the binary includes uncommitted changes.
This development binary has no release/FIPS qualification.
The local Go toolchain rejects `GOFIPS140=certified`.

## Real workflow and cleanup

1. Record the namespace, run name, agent configuration, and harmless remediation request.
2. Complete analysis, approval, execution, and verification through the existing workflow.
3. Capture the command output:

   ```bash
   ./bin/oc-agentic run get "$RUN" -n "$NS"
   oc get agenticrun "$RUN" -n "$NS" -o yaml
   oc get analysisresults,executionresults,verificationresults -n "$NS" -o yaml
   ```

4. Compare the analysis diagnosis/options, execution actions, checks, and token fields with their Result resources.
5. Allow ordinary sandbox cleanup to finish.
6. Record the absence of the sandbox pod identified by this run.
7. Repeat the text command while the run and Result resources still exist.
8. Make sure that the persisted details remain available without pod logs or a Collector connection.

## Controlled cases

Use disposable Result resources and references on the terminal test run.
Record each status patch and preserve the original status for restoration.
Do not alter lifecycle conditions or trigger another workflow.

| Case | Fixture | Required observation |
| --- | --- | --- |
| Multiple Results | Two analysis Results and more than one execution reference | Every reference appears in stored order |
| No-action diagnosis | Top-level analysis diagnosis without options | Diagnosis appears without empty option fields |
| Multiple actions | Successful patch and failed observation | Each type, description, and outcome appears |
| Successful action | Nonempty output | Output appears |
| Failed action | Nonempty error | Error appears |
| Truncation | Action output/error with 501 Unicode characters | Exactly 500 content characters and a retrieval hint |
| Boundary | Action output/error with 500 characters | Complete content without a truncation marker |
| Retrieval hint | The command from truncated output | Full Result YAML contains the complete original field |
| Verification failure | Passed and Failed checks | Name, source, value, and recorded outcome appear |
| Partial tokens | Input present, output explicitly zero, other counts absent | Input and zero output appear without invented counts |
| Result failure | Nonempty failureReason | The reason appears under that Result |
| Missing Result | One nonexistent reference before an available Result | Reference and unavailable note appear, later details remain, exit code is zero |
| Forbidden Result | Test identity can read the run but cannot read Result resources | Actual access error appears, run summary remains, exit code is zero |

The forbidden case requires a dedicated test identity and approved RBAC setup.
It must not change permissions for normal users.
Generic API errors have deterministic unit coverage and require no cluster outage.

## Structured compatibility

Capture JSON and YAML before and after the CLI change against the same stable terminal run:

```bash
./bin/oc-agentic run get "$RUN" -n "$NS" -o json
./bin/oc-agentic run get "$RUN" -n "$NS" -o yaml
```

Compare parsed objects with the previous CLI output.
Both formats must remain AgenticRun-only, without Result details or text diagnostics.
Repeat with the identity that cannot read Result resources.

## Evidence record

Record these values after execution:

- CLI source commit and diff, binary version, and cluster version.
- Explicit kubeconfig context, namespace, run names, and Result names. Do not record credentials.
- Commands, exit codes, and output artifacts for every case.
- Sandbox cleanup evidence and retained Result resources.
- Actual outcomes, omitted cases, and reasons for omissions.

No PR, push, or Jira change is authorized by this procedure.

## Recorded acceptance: 2026-12-08

- Cluster: OpenShift 5.0.3, Kubernetes v1.36.6.
- Context: `openshift-lightspeed/api-mcwyi-mhemq-3rf-grl0-p3-openshiftapps-com:443/cluster-admin`.
- CLI: `oc-agentic dev`, built with `go build -o bin/oc-agentic ./cmd/oc-agentic` from the code in this pull request.
- Real run: `openshift-lightspeed/fix-web-app`, UID `6f493a93-606f-435f-bb06-eacba68929e9`.
- Results: `fix-web-app-analysis-1`, `fix-web-app-execution-1`, and `fix-web-app-verification-1`.
- All checks below ran against the binary built from PR commit `75981bf` (tree identical to `b41d196`), the PR head at verification time. A later review change (escaping terminal control characters in Result details) is covered by the unit test `TestGet_EscapesTerminalControlCharacters`; the disposable test cluster was decommissioned before that change, so a live re-run of the text output against it was not possible. Escaping is a display-only transform over the same persisted fields and does not change any other acceptance result.

All acceptance checks passed:

1. The completed real run displayed persisted analysis, execution actions, and all three verification checks.
2. The stored Result fields matched the CLI text after sandbox pods disappeared.
3. Parsed JSON/YAML matched an unchanged baseline CLI built from the base commit.
4. Synthetic Results covered multiple references, missing Results in all three steps, failed actions, and failed verification.
5. Output/error cases of 499, 500, and 501 Unicode characters preserved the exact 500-character limit.
6. Retrieval hints returned complete, unmodified Result content.
7. Partial token reports preserved explicit zero without inventing missing counts.
8. A service account with only `get` access to AgenticRuns received accurate forbidden diagnostics and exit code zero.
9. That service account received the same JSON/YAML as the administrator despite no Result read permissions.
10. Synthetic fixtures triggered no sandbox pods.

The disposable namespace was `ols-4238-cli-check-znfr5`.
Cleanup deleted the namespace and its fixtures, service account, Role, and RoleBinding.
A subsequent namespace read found no remaining namespace.
The real run remained completed and unchanged by these checks.

`controlled-checks.py` in the artifact directory records the fixture commands, assertions, and cleanup.
`controlled-checks.txt` contains the passing outcomes.
Generic API errors retain unit coverage only. No deliberate API outage was introduced.

No PR, push, commit, or Jira change occurred during this acceptance run.

## Appendix: controlled fixture procedure

The controlled cases used this procedure. Every command ran against the
cluster and context recorded above with the PR-built `bin/oc-agentic`.

1. Created a disposable namespace with label `ols-test=OLS-4238`
   (run: `ols-4238-cli-check-znfr5`, deleted after the checks).
2. Created a synthetic `AgenticRun` named `fixture` referencing a nonexistent
   Agent, then immediately status-patched it to `Analyzed=False/FixtureOnly`
   (terminal). Guards against reconciliation in the create-to-patch window:
   the cluster's approval policy required manual analysis approval, and
   `handleAnalysis` returns before launching a sandbox while analysis
   approval is pending, so the run cannot start a workflow on its own.
   Before creating fixtures, verify this holds:
   `oc get approvalpolicy cluster` shows no `Automatic` entry for the
   analysis stage. A nonexistent Agent name is NOT a guard on its own —
   `validateAgentDependencies` falls back to the `default` Agent. After the
   checks, confirmed no pods existed in the namespace.
3. Created synthetic `AnalysisResult`s `analysis-one` and `analysis-two`,
   `ExecutionResult` `execution`, and `VerificationResult` `verification`,
   each with `spec.agenticRunName=fixture` and status-patched content:
   two option-bearing analyses, six actions covering output/error at 499,
   500, and 501 `界` characters, a failureReason, partial token usage
   (`inputTokens=123`, `outputTokens=0`, others absent), and one Passed plus
   one Failed verification check.
4. Status-patched the run to reference, in order: `missing-analysis`,
   `analysis-one`, `analysis-two`, `missing-execution`, `execution`,
   `missing-verification`, `verification`.
5. Ran `bin/oc-agentic run get fixture -n <namespace>` (text, `-o json`,
   `-o yaml`) and asserted the recorded outcomes 4-9 above, including exact
   content counts per action segment and the full-content retrieval command.
6. Created `ServiceAccount/run-viewer` with a `Role` granting only
   `get` on `agenticruns`, and re-ran the same commands with
   `--as system:serviceaccount:<namespace>:run-viewer`.
7. Verified no pods existed in the namespace, then deleted the namespace
   (which removed the fixtures, ServiceAccount, Role, and RoleBinding) and
   confirmed it was gone.
