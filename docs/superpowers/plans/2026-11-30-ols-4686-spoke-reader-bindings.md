# OLS-4686 Spoke Reader Bindings Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Discover eligible baseline roles per spoke and reliably revoke the dedicated grants created for each remote phase.

**Architecture:** Discover and validate through the standing spoke client; persist deterministic binding names on the hub before creating grants. Use the same ownership-checked, named cleanup primitives across setup rollback, phase release, terminal cleanup, and deletion, without changing stop outcome semantics.

**Tech Stack:** Go, Kubernetes RBAC and controller-runtime, existing fake/HTTP-backed controller fixtures.

**Spec:** [Multicluster agent baseline RBAC](https://github.com/openshift/ols/blob/main/.ai/spec/what/multicluster-agent-rbac.md); see [OLS-4686](https://redhat.atlassian.net/browse/OLS-4686) for operator scope.

## Global Constraints

- Remote only; local discovery/cache, approved execution-specific RBAC, and sandbox credential flow stay unchanged.
- Exact seed identity: `openshift-lightspeed-managed/lightspeed-agent`. Exact exception role names: `cluster-reader`, `cluster-monitoring-view`. Other roles permit only `get`, `list`, `watch` and exclude core Secrets and RBAC, including wildcard matches.
- No new CRD fields or automatic widening of the standing identity. Named teardown never lists spoke bindings. Never mutate source bindings or role definitions.
- Ordinary terminal retry window is 10 minutes from `status.terminalTime`; no implicit phase rerun, TTL extension, or change in suspension success criteria.
- Follow `AGENTS.md`: Create + `AlreadyExists`, optimistic-lock patches where required, `make test` (not direct `go test`), Jira-prefixed commits. Do not ship individual commits separately.

## Review Focus

1. Spoke response reorders sources or repeats a RoleRef; name/eligibility must be unchanged (Task 1).
2. An owned-looking binding is replaced between inspection and DELETE; replacement must survive (Task 2).
3. Controller restarts after the terminal TTL is recorded but before legacy checks finish; retry must work without new inventory (Task 3).
4. A Pod/claim exists but status was never patched; a setup retry must not revoke grants from the launched sandbox (Task 2).
5. Inventory patch and accepted stop compete; a failed guard or optimistic write must not create grants, and committed inventory is remote-access evidence (Tasks 2–3).

---

### Task 1: Discover and validate the spoke role set

**Files:** Create `controller/agenticrun/spoke_reader_rbac.go` and `spoke_reader_rbac_test.go` in the same directory. Leave the old spoke entry points wired until Task 2.

**Interfaces:** `discoverSpokeReaderRoles(ctx context.Context, c client.Reader) ([]rbacv1.RoleRef, error)` returns a stable, deduplicated list or an actionable setup error. `validateSpokeReaderRole(role *rbacv1.ClusterRole) error` validates the effective policy after a successful read.

- [ ] Add `TestDiscoverSpokeReaderRoles` table cases asserting exact ServiceAccount kind/name/namespace, two spoke clients returning different role sets, duplicate/admin sources and reversed ordering yielding the same RoleRef list, and no use of `readerBindings`. Assert missing/forbidden role reads (including exempt names), forbidden List, invalid RoleRef, and zero eligible results return errors; an unsafe role alongside a safe one yields only the safe role and logs the source and cause.
- [ ] Add `TestValidateSpokeReaderRole` cases for both exact exceptions with arbitrary writes, binding-name lookalikes and near-match role names, wildcard verbs/groups/resources, core aliases, `*/<subresource>` and `secrets/<subresource>`, and RBAC group reads. Repeat discovery after changing an aggregated role’s effective `Rules`; assert the widened non-exempt role is excluded without restarting.
- [ ] Run `make test`; expect the new functions to be undefined. Implement both functions: list via the supplied reader, require valid ClusterRole RoleRefs, fetch each distinct role at setup, verify all reads before returning, and sort the result. Match the same policy boundary as hub OLS-4685 without importing hub code or changing local validation.
- [ ] Run `make fmt` and `make test`; expect success. Commit `OLS-4686: Discover eligible reader roles on each spoke`.

### Task 2: Write ahead, grant safely, and release by name

**Files:** Modify `controller/agenticrun/{spoke_reader_rbac.go,spoke_reader_rbac_test.go,rbac.go,rbac_test.go,sandbox_manager.go,sandbox_manager_test.go,spoke.go,spoke_test.go,helpers.go}`. Create `controller/agenticrun/spoke_reader_inventory.go` for the annotation codec and hub patches.

**Interfaces:** Consumes `discoverSpokeReaderRoles`. Produces `type spokeReaderInventory map[string][]string`, `readSpokeReaderInventory(run *agenticv1alpha1.AgenticRun) (spokeReaderInventory, error)`, `spokeReaderBindingName(runUID types.UID, step string, roleRef rbacv1.RoleRef) string`, `(*SandboxManager).ensureSpokeReaderBindings(ctx context.Context, run *agenticv1alpha1.AgenticRun, step string, spoke *SpokeAccess) error`, and `cleanupSpokeReaderBindings(ctx context.Context, hub client.Client, run *agenticv1alpha1.AgenticRun, step string, spoke *SpokeAccess) error`.

- [ ] Add `TestEnsureSpokeReaderBindings_WriteAhead` (inspect persisted JSON at the first spoke Create, fail the hub patch, assert no create on conflict/accepted-stop, and verify the JSON unions prior names); `TestEnsureSpokeReaderBindings_ConvergesBeforeLaunch` (stale grant removed, unsafe role not recreated, valid `AlreadyExists` reused, concurrent run UIDs isolated); and `TestCreate_SpokeRetryPreservesLaunchedSandbox` (test deterministic hub Pod and claim ownership without saved status; no grant mutation on reuse). Test collision with mismatched ownership even when RoleRef and subject match. `TestReconcile_SpokeReaderCollision` asserts the phase condition is `False/SpokeReaderBindingCollision`, names the spoke/binding, and no Pod/claim or token request is made. Exercise an optimistic-lock status conflict; do not silently return success on a failed status write.
- [ ] Add `TestCleanupSpokeReaderBindings_NamedOnly`: simulate restart using persisted inventory and deleted sources; reject List; cover legacy name/indexes 0 and 1, NotFound, malformed inventory, foreign and ambiguous ownership, UID-precondition failure on a replacement, and a DELETE that returns success but the binding remains. Assert unrelated objects survive, confirmed-absent names are pruned, and other owned candidates are attempted despite errors. Replace existing fixed-list setup expectations in `rbac_test.go` and HTTP/fake spoke fixtures with seed subjects and readable roles.
- [ ] Run `make test`; expect failure on absent behavior. Implement the JSON codec for `agentic.openshift.io/spoke-reader-bindings`, validating phase keys and candidate name shape; invalid state must not authorize deletion. Give new names a distinct format and hash the full, unambiguous RoleRef. Read the current run via `readRunnableRun`, persist a sorted union with `MergeFromWithOptimisticLock`, and recheck runnable state before granting. Have cleanup merge removals into the latest inventory with the same locking, without dropping unrelated phases or unresolved entries.
- [ ] Implement `ensureSpokeReaderBindings` in `spoke_reader_rbac.go`; call it from the spoke SA path before TokenRequest. Guard against already-launched work using both saved sandbox status and deterministic hub Pod/claim identity, rather than trusting status alone. Use Create + live Get on `AlreadyExists`; verify owner labels, full RoleRef, sole subject, and no pending deletion. Compare legacy candidates by exact historical name, run/component labels, and subject; require the step label on new names. Use typed collision errors and map them to the appropriate phase condition in `failStep` without changing generic failure handling. Retry the status write on conflict after a fresh runnable check; do not rerun setup merely to recover the status report.
- [ ] Implement named cleanup and call it from `cleanupStepRBAC` for spoke runs, including setup rollback and per-phase release. Use live Get, ownership checks, UID-preconditioned Delete, and Get to confirm absence. Retain unresolved inventory and attempt other deletes; a write-back failure is retryable. Remove the legacy fixed source-name list and its setup helpers; keep historical index naming only for migration. Preserve local code paths and execution grants.
- [ ] Run `make fmt` and `make test`; expect success. Commit `OLS-4686: Persist and safely manage spoke reader grants`.

### Task 3: Wire terminal and finalizer recovery

**Files:** Modify `controller/agenticrun/{sandbox_agent.go,reconciler.go,handlers.go,spoke_reader_inventory.go,ttl_test.go,reconciler_test.go,spoke_test.go,suspension_test.go}`. Reuse Task 2 functions; keep the existing local release behavior.

**Interfaces:** `(*SandboxAgentCaller).releaseSpokeRunAccess(ctx context.Context, run *agenticv1alpha1.AgenticRun, spoke *SpokeAccess) error` attempts named access cleanup for all four steps without requiring sandbox status. `terminalSpokeCleanupWindow = 10 * time.Minute`. Use controller-owned `agentic.openshift.io/spoke-reader-terminal-cleanup-complete` containing the `TerminalTime` timestamp to record a successful terminal pass, including legacy checks; a nonempty inventory is not ignored even if the marker matches.

- [ ] Add `TestReconcile_TerminalSpokeReaderCleanup` cases: a `Completed` run has TTL set and no sandbox refs; a temporary spoke error leaves the name pending and schedules another pass; a restarted controller finishes cleanup within the original window; a legacy-only failed check retries and then records completion; an expired window emits a warning, keeps pending names, and yields no cleanup requeue. Assert the run conditions and TTL are unchanged. Test a failed debug sandbox remains available for diagnosis and ordinary local behavior is unchanged. Do not sleep for 10 minutes in tests: use fixed timestamps or a clock seam.
- [ ] Add `TestReconcile_DeleteSpokeRunWithoutSandboxReference` cases for all four steps, ordinary missing kubeconfig exception, other spoke errors retaining the finalizer, and deletion after terminal expiry still cleaning access. In stop tests, assert an inventory-only run is recognized as remote-access evidence and the new ordinary retry loop does not alter accepted-stop outcomes or perform config-controller spoke I/O.
- [ ] Run `make test`; expect the new recovery cases to fail. Wire `releaseSpokeRunAccess` into bulk/finalizer release independently of claim references. Avoid duplicate release of the same step in one pass; keep hub-side sandbox/Secret cleanup best-effort where the spoke is unavailable. Keep access cleanup separate from deletion of a debug-preserved workload. Include the write-ahead inventory in the run controller’s existing remote-evidence check without changing the stop deadline or confirmation rules.
- [ ] Split ordinary terminal recording from pending spoke access recovery in `reconciler.go`; a recorded TTL is not proof of access cleanup. Attempt cleanup immediately at terminal entry; use capped `RequeueAfter` for unresolved work within the original ten-minute window, and never start an ordinary retry after that window. Use the durable completion marker for legacy-only work so successful runs stop retrying. Emit an unresolved-cleanup Warning Event on expiry and retain the inventory. Keep finalization on its separate path. Remove any now-duplicated spoke handling in `handleFailed`; preserve its local behavior.
- [ ] Run `make fmt` and `make test`; expect success. Commit `OLS-4686: Bound terminal retries for spoke grant cleanup`.

### Task 4: Align operator specs and verify release scope

**Files:** Modify `.ai/spec/what/sandbox-execution.md` (rules 21a, 24, 35, 35a) and `.ai/spec/how/reconciler.md`. Review [OLS-4686](https://redhat.atlassian.net/browse/OLS-4686) and the canonical parent specs for wording discrepancies; report any remaining external updates rather than changing other repos or Jira without approval.

- [ ] Describe all four phase setup paths, exact exemptions and their implications, per-spoke standing credential requirements, write-ahead annotation semantics, named and legacy cleanup, ten-minute terminal cutoff, and the ordinary finalizer exception. Distinguish local cache behavior and approved execution RBAC from remote baseline discovery. Confirm no new API schema or generated manifests are required.
- [ ] Run `make test` and `git diff --check`; expect both to pass. Verify the final diff preserves token handling, local discovery and RBAC, and suspension outcomes. Report real cross-cluster acceptance as separate, not executed by this plan.
- [ ] Commit `OLS-4686: Align spoke reader binding specs`.
