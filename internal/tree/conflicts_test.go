// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// A plan and a tree that claim the same objects: each one is named.
func TestPlanConflicts(t *testing.T) {
	t.Parallel()

	fsys := withWrittenStack(sampleTree())
	fsys["cluster/acl/policies/ops.acl.hcl"] = &fstest.MapFile{Data: []byte("policy \"ops\" {\n  name = \"ops\"\n}\n")}
	fsys["cluster/namespaces/norca-system.namespace.hcl"] = &fstest.MapFile{Data: []byte("namespace \"norca-system\" {}\n")}

	tr, err := Load(fsys)
	if err != nil {
		t.Fatal(err)
	}

	stacks, err := Build(tr, "eu-1", nil, testResolver())
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "stack"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "stack", "stack.hcl"), []byte("rigger {\n  name = \"data\"\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	plan := "inventory:\n  masters:\n    - host: 10.0.0.1\n" +
		"security:\n  acl:\n    enabled: true\n    policies:\n      - name: ops\n        rules: 'namespace \"*\" { policy = \"read\" }'\n      - name: other\n        rules: 'namespace \"*\" { policy = \"read\" }'\n" +
		"secrets:\n  bootstrap:\n    - path: api/db\n      namespace: apps\n      items:\n        user: api\n" +
		"    - type: variable\n      path: api-config\n      namespace: apps\n      items:\n        a: b\n" +
		"    - path: elsewhere\n      items:\n        a: b\n" +
		"rigger:\n  stack_dir: stack\n" +
		"namespaces:\n  - name: team-x\n"
	path := filepath.Join(dir, "cluster-deploy.yaml")

	if err := os.WriteFile(path, []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := config.LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}

	err = PlanConflicts(tr, stacks, p)
	if err == nil {
		t.Fatal("no conflict")
	}

	for _, want := range []string{
		"the ACL policy ops is in security.acl.policies of the plan and in cluster/acl/policies/ops.acl.hcl",
		"the secret apps/api/db is in secrets.bootstrap of the plan and in namespaces/apps/secrets/api/db.hcl",
		"the Variable apps/api-config is in secrets.bootstrap of the plan and in namespaces/apps/variables/api-config.var.hcl",
		"the stack data is the stack of the plan's rigger section and a stack of the workbook",
		"the namespace norca-system is created by apply of the plan and in cluster/namespaces/norca-system.namespace.hcl",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("no %q in\n%v", want, err)
		}
	}

	if strings.Contains(err.Error(), "other") || strings.Contains(err.Error(), "elsewhere") || strings.Contains(err.Error(), "team-x") {
		t.Errorf("an object only one side has: %v", err)
	}
}

// A node pool in node_pools of the plan and in cluster/node-pools/ of the
// workbook is a conflict, as a namespace is; a pool only one side has is
// none.
func TestPlanConflicts_NodePools(t *testing.T) {
	t.Parallel()

	fsys := sampleTree()
	fsys["cluster/node-pools/gpu.pool.hcl"] = &fstest.MapFile{Data: []byte("node_pool \"gpu\" {\n  description = \"GPU nodes\"\n}\n")}
	fsys["cluster/node-pools/edge-x.pool.hcl"] = &fstest.MapFile{Data: []byte("node_pool \"edge-x\" {\n  name = \"edge\"\n}\n")}
	fsys["cluster/node-pools/batch.pool.hcl"] = &fstest.MapFile{Data: []byte("node_pool \"batch\" {}\n")}

	tr, err := Load(fsys)
	if err != nil {
		t.Fatal(err)
	}

	p := &config.DeploymentPlan{NodePools: []config.NodePoolConfig{{Name: "gpu"}, {Name: "edge"}, {Name: "spot"}}}

	err = PlanConflicts(tr, nil, p)
	if err == nil {
		t.Fatal("no conflict")
	}

	for _, want := range []string{
		"the node pool gpu is created by apply of the plan and in cluster/node-pools/gpu.pool.hcl of the workbook",
		"the node pool edge is created by apply of the plan and in cluster/node-pools/edge-x.pool.hcl of the workbook",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("no %q in\n%v", want, err)
		}
	}

	if strings.Contains(err.Error(), "spot") || strings.Contains(err.Error(), "batch") {
		t.Errorf("a node pool only one side has: %v", err)
	}
}
