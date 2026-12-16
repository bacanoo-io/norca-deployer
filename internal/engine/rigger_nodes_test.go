// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

const nodesInventory = `  clients:
    - host: 10.0.5.20
      hostname: db-1
      client_settings: {node_class: storage, meta: {rack: r1, "zone.name": "a \"b\" ${c}"}}
`

// wantNodesJSON is deployer_nodes of nodesInventory: a text is sent as it
// is, ${ and quotes included.
const wantNodesJSON = `{` +
	`"db-1":{"address":"10.0.5.20","client":true,"datacenter":"dc1","host":"10.0.5.20","hostname":"db-1",` +
	`"meta":{"rack":"r1","zone.name":"a \"b\" ${c}"},"node_class":"storage","node_pool":"default","role":"","server":false},` +
	`"s1":{"address":"10.0.0.1","client":false,"datacenter":"dc1","host":"10.0.0.1","hostname":"s1",` +
	`"meta":{},"node_class":"","node_pool":"","role":"voter","server":true}}`

// riggerNodesStack is a stack that declares deployer_nodes.
func riggerNodesStack(t *testing.T, r *Runner) {
	t.Helper()

	dir := writeStack(t, r, "stacks/platform")
	writeFiles(t, dir, map[string]string{"variables.hcl": "variable \"deployer_nodes\" {\n  type = any\n}\n\nvariable \"count\" {\n  default = 1\n}\n"})
}

// The nodes of the inventory go with the values, after those of the
// values files: the variable is the deployer's.
func TestDeployRiggerPassesNodes(t *testing.T) {
	r, first, api := bootstrapRunner(t, bootstrapPlan+nodesInventory+`
rigger:
  stack_dir: stacks/platform
  values: [site/prod.vars.hcl]
  pass_nodes: true
`)
	riggerNodesStack(t, r)
	writeFiles(t, r.plan.BaseDir(), map[string]string{"site/prod.vars.hcl": "count = 2"})
	riggerAnswers(api)

	if err := r.deployRigger(first, "token"); err != nil {
		t.Fatal(err)
	}

	sent := sentTo(t, api, "PUT /v1/rigger/stack/plan?namespace=platform")

	got, err := json.Marshal(sent.ValuesJSON["deployer_nodes"])
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != wantNodesJSON {
		t.Fatalf("var.deployer_nodes =\n%s\nwant\n%s", got, wantNodesJSON)
	}

	if sent.ValuesJSON["count"] != float64(2) {
		t.Errorf("values %v: the values file is not sent with the nodes", sent.ValuesJSON)
	}
}

// Without pass_nodes the stack gets no nodes, and the values file of the
// nodes an earlier deployer wrote into the state is removed.
func TestDeployRiggerWithoutPassNodes(t *testing.T) {
	r, first, api := bootstrapRunner(t, bootstrapPlan+"\nrigger:\n  stack_dir: stacks/platform\n")
	riggerNodesStack(t, r)
	riggerAnswers(api)

	stale := r.store.Path(riggerNodesFile)
	if err := os.MkdirAll(filepath.Dir(stale), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(stale, []byte("deployer_nodes = {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := r.deployRigger(first, "token"); err != nil {
		t.Fatal(err)
	}

	if sent := sentTo(t, api, "PUT /v1/rigger/stack/plan?namespace=platform"); sent.ValuesJSON != nil {
		t.Fatalf("values %v, want none", sent.ValuesJSON)
	}

	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("the file of an earlier apply is still there: %v", err)
	}
}
