// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"reflect"
	"strings"
	"testing"
)

// nodesStack is the directory of a stack, whose variables.hcl declares
// deployer_nodes.
const nodesStack = "  stack_dir: stacks/apps\n"

func TestRiggerNodes(t *testing.T) {
	yamlPlan, err := loadHostsPlan(t, "plan.yaml", `
metadata: {name: prod, region: eu, datacenter: dc1}
rigger:
  pass_nodes: true
`+nodesStack+`
inventory:
  masters:
    - {host: 203.0.113.10, hostname: server-1, cluster_address: 10.8.0.10}
    - host: 10.0.0.2
      hostname: server-2
      server_settings: {role: standby}
      client_settings: {node_pool: edge}
  clients:
    - host: 10.0.5.20
      hostname: db-1
      datacenter: dc2
      client_settings: {node_class: storage, meta: {rack: r1}}
    - {host: 10.0.5.21}
`)
	if err != nil {
		t.Fatal(err)
	}
	hclPlan, err := loadHostsPlan(t, "plan.hcl", `
metadata {
  name       = "prod"
  region     = "eu"
  datacenter = "dc1"
}

rigger {
  pass_nodes = true
  stack_dir  = "stacks/apps"
}

inventory {
  masters {
    host            = "203.0.113.10"
    hostname        = "server-1"
    cluster_address = "10.8.0.10"
  }
  masters {
    host     = "10.0.0.2"
    hostname = "server-2"
    server_settings {
      role = "standby"
    }
    client_settings {
      node_pool = "edge"
    }
  }
  clients {
    host       = "10.0.5.20"
    hostname   = "db-1"
    datacenter = "dc2"
    client_settings {
      node_class = "storage"
      meta = {
        rack = "r1"
      }
    }
  }
  clients {
    host = "10.0.5.21"
  }
}
`)
	if err != nil {
		t.Fatal(err)
	}

	want := []RiggerNode{
		{Name: "server-1", Address: "10.8.0.10", Host: "203.0.113.10", Hostname: "server-1", Datacenter: "dc1", Server: true, Role: "voter", Meta: map[string]string{}},
		{Name: "server-2", Address: "10.0.0.2", Host: "10.0.0.2", Hostname: "server-2", Datacenter: "dc1", Server: true, Client: true, Role: "standby", NodePool: "edge", Meta: map[string]string{}},
		{Name: "db-1", Address: "10.0.5.20", Host: "10.0.5.20", Hostname: "db-1", Datacenter: "dc2", Client: true, NodePool: "default", NodeClass: "storage", Meta: map[string]string{"rack": "r1"}},
		{Name: "10.0.5.21", Address: "10.0.5.21", Host: "10.0.5.21", Datacenter: "dc1", Client: true, NodePool: "default", Meta: map[string]string{}},
	}
	for name, p := range map[string]*DeploymentPlan{"yaml": yamlPlan, "hcl": hclPlan} {
		if got := p.RiggerNodes(); !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, want)
		}
	}
}

func TestRiggerPassNodesValidation(t *testing.T) {
	inventory := "inventory:\n  masters:\n    - {host: 10.0.0.1, hostname: server-1}\n"
	for name, tc := range map[string]struct{ plan, err string }{
		"without a stack": {
			plan: "rigger:\n  pass_nodes: true\n  gitops: {}\n" + inventory,
			err:  "rigger: stack or stack_dir is required",
		},
		"a stack written in the plan": {
			plan: "rigger:\n  pass_nodes: true\n  stack: |\n    rigger {\n      name = \"apps\"\n    }\n" + inventory,
			err:  "rigger.pass_nodes needs stack_dir: the stack declares deployer_nodes in its variables.hcl, and a stack written in the plan has only its stack.hcl",
		},
		"the variable in vars": {
			plan: "rigger:\n  pass_nodes: true\n  vars: {deployer_nodes: x}\n" + nodesStack + inventory,
			err:  `rigger.vars: the deployer gives deployer_nodes (pass_nodes); remove it from vars`,
		},
		"a name twice": {
			plan: "rigger:\n  pass_nodes: true\n" + nodesStack + inventory + "  clients:\n    - {host: 10.0.0.9, hostname: Server-1}\n",
			err:  `rigger.pass_nodes: two nodes have the name "Server-1" (their hostname, else their host): give them hostnames of their own`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadHostsPlan(t, "plan.yaml", tc.plan)
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("got %v, want an error containing %q", err, tc.err)
			}
		})
	}

	// Without pass_nodes the variable may be in vars.
	if _, err := loadHostsPlan(t, "plan.yaml", "rigger:\n  vars: {deployer_nodes: x}\n"+nodesStack+inventory); err != nil {
		t.Fatal(err)
	}
}
