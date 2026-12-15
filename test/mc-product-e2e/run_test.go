//go:build mc_product_e2e

package mcproducte2e

import "testing"

// TestCrossClusterRun needs a prepared hub and registered spoke (including self-spoke) and a real provider
func TestCrossClusterRun(t *testing.T) {
	c := checkPrerequisites(t)
	observer := newObserver(t, c)
	// add administrator-style reader roles before the run; cleanup runs after the run's
	b := setupBaseline(t, c)
	observer.expect(b)

	f := createFixture(t, c, observer)
	// keep one provider-backed run, named subtests report its independent checks
	if !t.Run("completed_run_and_spoke_proof", f.waitForCompletion) {
		t.FailNow()
	}
	// each step also needs dedicated bindings for the stock and added reader roles
	for _, tc := range []struct{ name, step string }{
		{"analysis_spoke_identity_baseline_and_token", "anl"},
		{"execution_scoped_RBAC_baseline_and_token", "exe"},
		{"verification_spoke_identity_baseline_and_token", "ver"},
	} {
		if !t.Run(tc.name, func(t *testing.T) { observer.require(t, tc.step) }) {
			t.FailNow()
		}
	}
	if !t.Run("released_step_artifacts", observer.waitForCleanup) {
		t.FailNow()
	}
	if !t.Run("source_bindings_unchanged", b.sourcesUnchanged) {
		t.FailNow()
	}
	// fixture cleanup deletes only this run (waiting for its finalizer), then its namespace;
	// baseline cleanup then restores SpokeCluster.spec.agentRBAC and deletes the test roles
}
