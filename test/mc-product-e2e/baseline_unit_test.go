//go:build mc_product_e2e

package mcproducte2e

import (
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
)

// TestCompareSources is cluster-free: go test -tags mc_product_e2e -run TestCompareSources ./test/mc-product-e2e/
func TestCompareSources(t *testing.T) {
	seed := []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: seedName, Namespace: managedNamespace}}
	ref := func(name string) rbacv1.RoleRef {
		return rbacv1.RoleRef{APIGroup: rbacAPIGroup, Kind: clusterRoleKind, Name: name}
	}
	before := map[string]sourceBinding{
		"lightspeed-hub:cluster-reader": {uid: "a", roleRef: ref("cluster-reader"), subjects: seed},
		"admin-seed":                    {uid: "b", roleRef: ref("admin-reader"), subjects: seed},
	}
	copyOf := func() map[string]sourceBinding {
		out := map[string]sourceBinding{}
		for k, v := range before {
			out[k] = v
		}
		return out
	}
	testRole := func(name string) bool { return name == "mc-e2e-x-tuned-reader" }

	for _, tc := range []struct {
		name    string
		mutate  func(map[string]sourceBinding)
		wantErr bool
	}{
		{"unchanged", func(map[string]sourceBinding) {}, false},
		{"test role seed added", func(m map[string]sourceBinding) {
			m["lightspeed-hub:reader:1"] = sourceBinding{uid: "c", roleRef: ref("mc-e2e-x-tuned-reader"), subjects: seed}
		}, false},
		{"other seed added", func(m map[string]sourceBinding) {
			m["other"] = sourceBinding{uid: "c", roleRef: ref("other-reader"), subjects: seed}
		}, true},
		{"source removed", func(m map[string]sourceBinding) { delete(m, "admin-seed") }, true},
		{"source recreated", func(m map[string]sourceBinding) {
			s := m["admin-seed"]
			s.uid = "z"
			m["admin-seed"] = s
		}, true},
		{"source role changed", func(m map[string]sourceBinding) {
			s := m["admin-seed"]
			s.roleRef = ref("cluster-admin")
			m["admin-seed"] = s
		}, true},
		{"source subject added", func(m map[string]sourceBinding) {
			s := m["admin-seed"]
			s.subjects = append(append([]rbacv1.Subject{}, seed...), rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "ls-anl-x", Namespace: managedNamespace})
			m["admin-seed"] = s
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			after := copyOf()
			tc.mutate(after)
			if err := compareSources(before, after, testRole); (err != nil) != tc.wantErr {
				t.Fatalf("compareSources error = %v, wantErr %t", err, tc.wantErr)
			}
		})
	}
}
