# AgenticRun namespace upgrade guidance

Starting with this release, the OpenShift Lightspeed agentic operator reconciles `AgenticRun` resources only in the operator install namespace, usually `openshift-lightspeed`.

`AgenticRun` resources created in other namespaces are intentionally ignored. They remain visible through the Kubernetes API and console, but the operator does not add finalizers, create approvals, launch sandbox pods, create result resources, create run-scoped RBAC, or update their status.

Component adapters that previously created `AgenticRun` resources in their own product namespace must be updated to create runs in the operator install namespace instead. Any Secrets referenced by `spec.tools.requiredSecrets` must also be created in that same namespace.

## Upgrade impact for existing out-of-namespace runs

Clusters upgraded from an earlier version may already contain `AgenticRun` resources outside the operator install namespace. Earlier versions may have partially or fully reconciled those runs before the upgrade.

After the upgrade, those out-of-namespace runs are no longer reconciled. This means the operator may not continue their workflow, update their status, remove their finalizers, or clean up run-labelled resources that were created before the upgrade.

Administrators should inspect and manually clean up any pre-existing out-of-namespace `AgenticRun` resources and their associated resources.

## Manual cleanup for legacy out-of-namespace AgenticRuns

1. Identify the operator install namespace.

   In most installations this is:

   ```bash
   INSTALL_NAMESPACE=openshift-lightspeed
   ```

   If the operator was installed into a different namespace, use that namespace instead.

2. List `AgenticRun` resources outside the install namespace.

   ```bash
   oc get agenticruns.agentic.openshift.io -A
   ```

   Look for runs whose namespace is not `$INSTALL_NAMESPACE`.

3. For each legacy out-of-namespace run, record its namespace, name, and UID.

   ```bash
   RUN_NAMESPACE=<run-namespace>
   RUN_NAME=<run-name>

   RUN_UID="$(oc get agenticrun "$RUN_NAME" -n "$RUN_NAMESPACE" -o jsonpath='{.metadata.uid}')"

   echo "$RUN_NAMESPACE/$RUN_NAME uid=$RUN_UID"
   ```

4. Inspect resources labelled for that run UID.

   The operator labels run-owned resources with `agentic.openshift.io/run=<run-uid>`.

   ```bash
   oc get pods,configmaps,secrets,serviceaccounts,roles,rolebindings \
     -A \
     -l agentic.openshift.io/run="$RUN_UID"

   oc get clusterroles,clusterrolebindings \
     -l agentic.openshift.io/run="$RUN_UID"

   oc get analysisresults,executionresults,verificationresults,escalationresults \
     -A \
     -l agentic.openshift.io/run="$RUN_UID" \
     --ignore-not-found

   oc get agenticrunapproval "$RUN_NAME" -n "$RUN_NAMESPACE" \
     --ignore-not-found \
     -o yaml
   ```

   Review the output before deleting anything. Do not delete resources that are not labelled with the legacy run UID. `AgenticRunApproval` resources use the same namespace/name as their run; confirm the approval's owner reference points to the legacy run UID before deleting it.

5. Delete run-scoped resources that belong to the legacy run.

   ```bash
   oc delete pods,configmaps,secrets,serviceaccounts,roles,rolebindings \
     -A \
     -l agentic.openshift.io/run="$RUN_UID" \
     --ignore-not-found

   oc delete clusterroles,clusterrolebindings \
     -l agentic.openshift.io/run="$RUN_UID" \
     --ignore-not-found

   oc delete analysisresults,executionresults,verificationresults,escalationresults \
     -A \
     -l agentic.openshift.io/run="$RUN_UID" \
     --ignore-not-found

   oc delete agenticrunapproval "$RUN_NAME" -n "$RUN_NAMESPACE" \
     --ignore-not-found
   ```

6. Check for target-namespace or spoke reader access artifacts.

   Some workflows may have created access in target namespaces or on a spoke cluster. Inspect labelled RBAC first:

   ```bash
   oc get roles,rolebindings \
     -A \
     -l agentic.openshift.io/run="$RUN_UID"

   oc get clusterroles,clusterrolebindings \
     -l agentic.openshift.io/run="$RUN_UID"
   ```

   Delete only resources that are clearly associated with the legacy run UID.

7. Remove operator finalizers from the legacy out-of-namespace `AgenticRun`, if present.

   After associated resources are cleaned up, check whether the run still has operator-added finalizers:

   ```bash
   oc get agenticrun "$RUN_NAME" -n "$RUN_NAMESPACE" -o jsonpath='{.metadata.finalizers}'
   ```

   The operator-added finalizers are:

   - `agentic.openshift.io/execution-rbac-cleanup`
   - `agentic.openshift.io/templog-cleanup`

   If the run is stuck because the upgraded operator no longer reconciles that namespace, remove those finalizers manually. If those are the only finalizers on the run, clear the finalizer list:

   ```bash
   oc patch agenticrun "$RUN_NAME" -n "$RUN_NAMESPACE" \
     --type=merge \
     -p '{"metadata":{"finalizers":[]}}'
   ```

   If other non-operator finalizers are present, do not remove them unless their owning component also confirms they are stale.

8. Delete the legacy run.

   ```bash
   oc delete agenticrun "$RUN_NAME" -n "$RUN_NAMESPACE" --ignore-not-found
   ```

9. Recreate the run in the operator install namespace if it is still needed.

   Create any required Secrets in `$INSTALL_NAMESPACE`, then create a new `AgenticRun` there. Do not reuse the old object with stale status, finalizers, owner references, or resourceVersion fields.

## Short release-note text

The operator now reconciles `AgenticRun` resources only in its install namespace. Runs in other namespaces are intentionally inert.

Before upgrading, or immediately after upgrading, administrators should inspect for existing `AgenticRun` resources outside the operator install namespace. Runs that were processed by an earlier operator version may retain finalizers or run-labelled RBAC/resources. Manually delete run-labelled resources, remove stale finalizers if necessary, and delete the legacy run. Recreate the run in the operator install namespace if it is still required.
