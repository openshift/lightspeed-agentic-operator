# Readable Run Results Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Display persisted analysis, execution, and verification details in default CLI text output.

**Architecture:** Keep structured output on its current early-return path. Expand each text Result reference through the existing typed Kubernetes client. Keep presentation helpers in a focused file.

**Tech Stack:** Go, Cobra, controller-runtime client and fake client, standard testing.

**Spec:** `.ai/spec/what/cli-run-details.md` (approved in conversation).

## Global Constraints

- No push, PR, or Jira modification before live-cluster testing.
- Action output/error cap: 500 Unicode characters, excluding the hint.
- No Result reads for JSON/YAML. No resource writes or new flags.
- All referenced Results in stored order, caller credentials, run namespace.
- Missing and unreadable Results retain references and do not fail the command.
- Use `make test` for the full main/API suite.

## Review Focus

- Missing first Result must not hide later Results.
- Permission denial must not masquerade as NotFound.
- Missing token fields must not appear as zero or inflate totals.
- Multibyte content must preserve UTF-8 at the 500-character boundary.
- Structured output must work even without Result read permissions.

### Task 1: Expand persisted Result details

**Files:** Modify `cli/run/get.go`, `cli/run/get_test.go`; create `cli/run/get_results.go`.

**Interfaces:** `printDetail(ctx context.Context, p *agenticv1alpha1.AgenticRun)` invokes step-specific rendering. Helpers consume typed Result status and write through GetOptions.IOStreams. No external interfaces change.

- [ ] Add `TestGet_ResultDetails`: real fake-client fixtures with analysis revision history, multiple actions/checks, no-action diagnosis, failure reasons, partial tokens, and namespaced resources. Assert visible content and order, including missing-first continuation.
- [ ] Add `TestGet_ActionTruncation`: output and error with 499/500/501 Unicode characters, full-content command, no truncation at 500, valid UTF-8.
- [ ] Add `TestGet_ResultReadErrors`: NotFound, Forbidden, and generic API error for each Result kind, visible diagnostic and continuation.
- [ ] Add `TestGet_StructuredDoesNotReadResults`: JSON/YAML decode to the original AgenticRun, intercept Result reads as failures, assert zero Result reads.
- [ ] Run `make test` and observe assertion failures for absent result details. Expected: new details tests fail, existing suite remains green.
- [ ] Implement text Result reads in `get.go` and focused rendering helpers in `get_results.go`; preserve structured early return. Expected: no writes and no new flags.
- [ ] Run `make fmt` and `make test`. Expected: all main/API tests pass.
- [ ] Update spec status and spec navigation. Add `docs/OLS-4238-live-check.md` with disposable-fixture and real-workflow manual checks.
- [ ] Build CLI via `go build -o bin/oc-agentic ./cmd/oc-agentic` (development binary only). Expected: local binary ready for live testing.
- [ ] Review full diff and record findings. Retain worktree and changes for cluster testing; do not push.

### Task 2: Live-cluster acceptance (blocked on cluster)

**Files:** `docs/OLS-4238-live-check.md`, evidence from the supplied test cluster.

**Interfaces:** Uses the CLI binary from Task 1 and existing cluster workflow resources.

- [ ] Obtain the test kubeconfig/context from the user before contacting a cluster.
- [ ] Complete a real workflow and compare text output before/after ordinary sandbox cleanup.
- [ ] Exercise disposable fixtures for failed actions, truncation, missing resources, and partial token reporting.
- [ ] Compare JSON/YAML and record CLI/cluster versions, commands, run names, and outcomes.
- [ ] Report acceptance evidence and obtain next-step instructions. No automatic PR or ticket creation.
