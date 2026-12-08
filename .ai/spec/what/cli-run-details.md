# Human-readable AgenticRun results

Feature: [OLS-4238](https://redhat.atlassian.net/browse/OLS-4238)
Date: 2026-12-08
Status: Approved, implemented, and live-cluster validated on 2026-12-08. See `docs/OLS-4238-live-check.md`.

## Problem statement

Cluster administrators need to read what an agent diagnosed, changed, and checked after an AgenticRun.
The current text command prints Result resource names and outcomes, but not their persisted details.
Sandbox cleanup deletes live pod logs. Administrators must inspect Result YAML to read the durable details.

## Value and success criteria

`oc agentic run get NAME` displays persisted analysis, execution, and verification details without a verbose flag.
Administrators can read those details after sandbox cleanup, while the run and its Result resources still exist.
The command preserves its existing JSON/YAML contract and does not change cluster state.

## Approaches

- **Default text expansion (selected):** Display persisted Result details automatically. This meets the ticket without another command or flag.
- **Opt-in details flag:** Keep the current short output. This hides the requested information behind another flag.
- **Log-based details:** Depend on live or stored logs. This adds an unnecessary dependency because Result resources already contain the required data.

The user selected default text expansion for all three steps.
No architectural decision record is necessary for this additive CLI change.

## Behavioral rules

1. **Text scope:** The command must retain the existing run metadata, step summaries, Result references, escalation section, and conditions.
   It must add details for every referenced AnalysisResult, ExecutionResult, and VerificationResult in the run namespace.
   It must preserve reference order within each step and item order within each Result.
   It must not select only successful Results or only the latest Result.

2. **Analysis:** Each available AnalysisResult must display its top-level diagnosis summary and root cause when present.
   Each option must display its title and its diagnosis summary and root cause when present.
   Absent optional diagnosis fields must not produce invented content.
   Full remediation plans, RBAC rules, and adapter-specific components are outside this feature.

3. **Execution:** Each available ExecutionResult must display every action's type, description, and outcome.
   Successful actions must display output when present. Failed actions must display error when present.
   Each displayed action output or error must contain at most 500 Unicode characters of stored content.
   The truncation marker and retrieval hint are additional text, outside that limit.
   Content of exactly 500 characters must not receive a truncation marker.
   Truncation must not split a UTF-8 character or change the persisted content.
   Every truncated field must identify the command for its full Result:

   ```text
   … (truncated; use: oc get executionresult <result-name> -n <namespace> -o yaml)
   ```

4. **Verification:** Each available VerificationResult must display every check's name, source, observed value, and Passed/Failed result.
   Verification output must not infer success from the overall run phase.

5. **Usage and failures:** Each available Result must display token usage and failureReason when present.
   Token fields must preserve the distinction between absent values and explicit zero.
   Reported input, output, reasoning, tool, peak-input, and model fields must retain their existing meanings.
   Reasoning is part of output. Tool tokens estimate part of input. Peak input measures context occupancy.
   The command must not sum these fields into a misleading total.

6. **Missing Results:** A missing Result must not fail the command or hide other Result details.
   The command must retain the stored reference name and outcome, followed by `Details unavailable: result not found`.
   This rule applies to all three Result kinds.

6a. **Terminal safety:** Text output must escape C0/C1 control characters and DEL in all stored
   Result content (action types, descriptions, output, errors, check names, sources, values,
   diagnoses, option titles, failure reasons) as visible escape sequences. Ordinary line breaks
   and tabs must pass through unchanged. The stored Result CR and `-o json`/`-o yaml` output
   must remain unmodified.

7. **Structured output:** `-o json` and `-o yaml` must remain AgenticRun-only outputs.
   They must not fetch Result resources or include the added text details.
   The truncation hint must not suggest these flags as a way to retrieve Result content.

8. **Read-only operation:** The command must use the caller's Kubernetes credentials and current namespace selection.
   It must not create resources, change status, request additional privileges, or depend on sandbox pods or telemetry storage.
   An unavailable AgenticRun must retain the current command failure behavior.

## Other Result read errors

The user approved this behavior with the specification:

- Permission errors and other Result read errors retain the reference and recorded outcome.
- The command identifies the affected Result and reports the actual read error, rather than claiming that the Result is missing.
- The command continues with other Results and exits successfully after a successful AgenticRun read.

This proposal preserves the existing run summary for callers without access to Result resources.

## Illustrative text output

The labels and indentation are illustrative. The required content is defined by the behavioral rules.

```text
Analysis:          True (Success)
  Result:          fix-crash-analysis-1 (outcome=Succeeded)
    Option:        Increase memory limit
      Diagnosis:   The container exceeded its memory limit.
      Root cause:  The configured limit is below the workload requirement.

Execution:         True (Success)
  Result:          fix-crash-execution-1 (outcome=Succeeded)
    Action:        patch (outcome=Succeeded)
      Description: Increased the deployment memory limit.
      Output:      deployment.apps/web patched
    Tokens:        input=1200 output=300

Verification:      True (Success)
  Result:          fix-crash-verification-1 (outcome=Succeeded)
    Check:         deployment-available (result=Passed)
      Source:      oc get deployment web -n demo
      Value:       Available
```

## Technical context and constraints

- Repository: `openshift/lightspeed-agentic-operator`, local directory `agentic-operator`.
- Current text output: `cli/run/get.go`. Unit coverage: `cli/run/get_test.go`.
- Result schemas already contain the required fields. No CRD, controller, or sandbox change is required.
- Step references contain a Result name and recorded outcome, not the complete Result status.
- Analysis revisions can produce multiple analysis Results. Result arrays do not imply automatic execution retries.
- Existing lifecycle rules prohibit execution retries after verification failure.
- Details remain available only while Result resources exist. This feature does not extend retention.
- No new verbose flag, log retrieval behavior, cost calculation, or detailed escalation rendering is in scope.

## Acceptance and evidence

Unit tests in `cli/run/get_test.go` must cover:

- Analysis diagnosis, option titles, and absent optional fields.
- Multiple references, multiple actions, and multiple verification checks in stored order.
- Successful output, failed-action error, and Result-level failureReason.
- Output/error lengths of 499, 500, and 501 characters, including multibyte characters.
- The namespace and Result name in each truncation hint.
- Missing Results without loss of other sections or command failure.
- Token presence, explicit zero, partial reports, and no invented totals.
- Unchanged AgenticRun-only JSON/YAML with no Result reads.
- Non-NotFound Result read errors, with a visible diagnostic and continued output.
- Escaped control characters in stored Result content, including headers built from stored names (rule 6a).

A live-cluster check is required in addition to unit tests.
An automated E2E check or a recorded manual check satisfies this requirement.
Live-cluster checks passed on OpenShift 5.0.3. The evidence record is `docs/OLS-4238-live-check.md`.

The live-cluster evidence must cover:

- A completed workflow with readable analysis, execution actions, and verification checks.
- The same details after ordinary sandbox cleanup, while Result resources still exist.
- Failed-action details and long output with a working full-content retrieval hint.
- A missing Result reference that does not break the remaining output.
- Unchanged JSON/YAML output.

Controlled fixtures in a disposable namespace can supply failure, truncation, and missing-resource cases.
A real completed workflow must supply the sandbox-cleanup case.
The evidence must record the CLI version, cluster version, namespace, run names, commands, and observed outcomes.

## Dependencies and rollback

The live-cluster check requires a deployed operator, compatible CLI, and suitable workflow configuration.
No external feature dependency is known from the inspected code.
An earlier CLI version restores the previous text output without a data migration.

## References

- [CLI architecture](../how/cli.md)
- [Run lifecycle](run-lifecycle.md), especially revision handling and the no-retry rule
- [CRD API](crd-api.md)
- [Shared token usage contract](crd-api.md) (rule 6c, `TokenUsage` struct)
