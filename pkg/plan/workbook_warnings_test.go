// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"slices"
	"strings"
	"testing"
)

// The ACL policies, namespaces and node pools of a plan belong in the
// workbook: each one is a warning that names the file of the workbook to
// write instead, and that moving it needs --adopt once. The objects Norca
// makes itself are none.
func TestPlanWarnings_Workbook(t *testing.T) {
	t.Parallel()

	p := &DeploymentPlan{
		Security: SecurityConfig{ACL: &ACLConfig{Policies: []ACLPolicyConfig{{Name: "dev"}}}},
		Namespaces: []NamespaceConfig{
			{Name: "apps"}, {Name: SystemNamespace}, {Name: "default"},
		},
		NodePools: []NodePoolConfig{{Name: "gpu"}, {Name: "all"}, {Name: "default"}},
	}

	const adopt = " (moving it there needs --adopt once: the first apply of the workbook takes over what the plan made)"
	want := []string{
		"security.acl.policies: dev is written in the plan; write it as cluster/acl/policies/dev.acl.hcl of the workbook instead" + adopt,
		"namespaces: apps is written in the plan; write it as cluster/namespaces/apps.namespace.hcl of the workbook instead" + adopt,
		"node_pools: gpu is written in the plan; write it as cluster/node-pools/gpu.pool.hcl of the workbook instead" + adopt,
	}

	if got := p.workbookWarnings(); !slices.Equal(got, want) {
		t.Fatalf("workbookWarnings =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	all := p.Warnings()
	for _, w := range want {
		if !slices.Contains(all, w) {
			t.Errorf("Warnings() lacks %q: %q", w, all)
		}
	}

	for _, w := range all {
		for _, builtIn := range []string{SystemNamespace, "default.namespace", "all.pool", "default.pool"} {
			if strings.Contains(w, builtIn) {
				t.Errorf("a warning for %s: %s", builtIn, w)
			}
		}
	}

	if w := (&DeploymentPlan{}).workbookWarnings(); len(w) != 0 {
		t.Errorf("a plan without such objects warns: %q", w)
	}
}
