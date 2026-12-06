// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

// nodesValue parses a values file of the nodes as Rigger does (one
// attribute per variable, each a constant) and gives var.deployer_nodes as
// JSON.
func nodesValue(t *testing.T, src string) string {
	t.Helper()
	file, diags := hclsyntax.ParseConfig([]byte(src), "deployer-nodes.vars.hcl", hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatalf("%s\n%s", diags, src)
	}
	attrs, diags := file.Body.JustAttributes()
	if diags.HasErrors() || len(attrs) != 1 || attrs["deployer_nodes"] == nil {
		t.Fatalf("attributes %v (%s), want deployer_nodes alone", attrs, diags)
	}
	v, diags := attrs["deployer_nodes"].Expr.Value(nil)
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	out, err := ctyjson.Marshal(v, cty.DynamicPseudoType)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

const nodesInventory = `  clients:
    - host: 10.0.5.20
      hostname: db-1
      client_settings: {node_class: storage, meta: {rack: r1, "zone.name": "a \"b\" ${c}"}}
`

const wantNodesJSON = `{"value":{` +
	`"db-1":{"address":"10.0.5.20","client":true,"datacenter":"dc1","host":"10.0.5.20","hostname":"db-1",` +
	`"meta":{"rack":"r1","zone.name":"a \"b\" ${c}"},"node_class":"storage","node_pool":"default","role":"","server":false},` +
	`"s1":{"address":"10.0.0.1","client":false,"datacenter":"dc1","host":"10.0.0.1","hostname":"s1",` +
	`"meta":{},"node_class":"","node_pool":"","role":"voter","server":true}},` +
	`"type":["object",{` +
	`"db-1":["object",{"address":"string","client":"bool","datacenter":"string","host":"string","hostname":"string",` +
	`"meta":["object",{"rack":"string","zone.name":"string"}],"node_class":"string","node_pool":"string","role":"string","server":"bool"}],` +
	`"s1":["object",{"address":"string","client":"bool","datacenter":"string","host":"string","hostname":"string",` +
	`"meta":["object",{}],"node_class":"string","node_pool":"string","role":"string","server":"bool"}]}]}`

func TestDeployRiggerOnServerPassesNodes(t *testing.T) {
	r, first, _ := bootstrapRunner(t, bootstrapPlan+nodesInventory+`
rigger:
  stack_dir: stacks/platform
  values: [site/prod.vars.hcl]
  pass_nodes: true
`)
	writeStack(t, r, "stacks/platform")
	writeFiles(t, r.plan.BaseDir(), map[string]string{"site/prod.vars.hcl": "count = 2"})
	server := newRiggerServer(t, first)

	if err := r.deployRigger(first, "token"); err != nil {
		t.Fatal(err)
	}

	// The file of the nodes comes last: its variable is the deployer's.
	nodesFile := testStage + "/values/1/" + riggerNodesFile
	wantRun := "stack apply " + testStage + "/stack -f " + testStage + "/values/0/prod.vars.hcl -f " + nodesFile + " -server"
	if len(server.runs) != 1 || server.runs[0] != wantRun {
		t.Fatalf("norca rigger was run as %q, want %q", server.runs, wantRun)
	}
	if got := nodesValue(t, server.staged[nodesFile]); got != wantNodesJSON {
		t.Fatalf("var.deployer_nodes =\n%s\nwant\n%s", got, wantNodesJSON)
	}
	if mode := server.conn.Modes[nodesFile]; mode != 0o600 {
		t.Errorf("%s was copied with the mode %04o, want 0600", nodesFile, mode)
	}
}

func TestDeployRiggerLocalPassesNodes(t *testing.T) {
	binary, record := fakeRigger(t)
	r, first, _ := bootstrapRunner(t, bootstrapPlan+nodesInventory+`
rigger:
  stack_dir: stacks/platform
  pass_nodes: true
  run_on: local
  mode: standalone
  binary: `+binary+"\n")
	writeStack(t, r, "stacks/platform")
	newRiggerServer(t, first)

	if err := r.deployRigger(first, "token"); err != nil {
		t.Fatal(err)
	}

	calls, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	nodesFile, err := filepath.Abs(r.store.Path(riggerNodesFile))
	if err != nil {
		t.Fatal(err)
	}
	if want := "-f " + nodesFile + " -server=false"; !strings.Contains(string(calls), want) {
		t.Fatalf("rigger was run as %q, want %q in it", calls, want)
	}
	src, err := os.ReadFile(nodesFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := nodesValue(t, string(src)); got != wantNodesJSON {
		t.Fatalf("var.deployer_nodes =\n%s\nwant\n%s", got, wantNodesJSON)
	}
}

// Without pass_nodes the stack gets no file of the nodes, and one of an
// earlier apply is removed.
func TestDeployRiggerWithoutPassNodes(t *testing.T) {
	r, first, _ := bootstrapRunner(t, bootstrapPlan+"\nrigger:\n  stack_dir: stacks/platform\n")
	writeStack(t, r, "stacks/platform")
	server := newRiggerServer(t, first)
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
	if want := "stack apply " + testStage + "/stack -server"; len(server.runs) != 1 || server.runs[0] != want {
		t.Fatalf("norca rigger was run as %q, want %q", server.runs, want)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("the file of an earlier apply is still there: %v", err)
	}
}
