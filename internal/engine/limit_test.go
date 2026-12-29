// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"slices"
	"strings"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

func TestParseLimit(t *testing.T) {
	for _, tt := range []struct {
		name   string
		values []string
		err    string // "" is no error
	}{
		{"nothing", nil, ""},
		{"a name", []string{"client-7"}, ""},
		{"an address of IPv6", []string{"fd00::7"}, ""},
		{"each key", []string{"role=client,datacenter=dc2,node_pool=gpu"}, ""},
		{"spaces", []string{" client-7 ", "role = client , datacenter = dc2"}, ""},
		{"an empty value", []string{"client-7", " "}, `"" names no node`},
		{"an unknown key", []string{"role=client,pool=gpu"}, `"role=client,pool=gpu": unknown key "pool"; the keys are role, datacenter and node_pool`},
		{"a key without its value", []string{"role=client,datacenter="}, `"role=client,datacenter=": datacenter has no value`},
		{"a key without =", []string{"role=client,dc2"}, `"role=client,dc2": "dc2" is not key=value`},
		{"a key twice", []string{"datacenter=dc1,datacenter=dc2"}, "datacenter is there twice"},
		{"an unknown role", []string{"role=server"}, `the role "server" must be master or client`},
		{"two names", []string{"client-7,client-8"}, `"client-7,client-8": give the flag once for each node`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l, err := ParseLimit(tt.values)
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("err %v, want %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if (l == nil) != (len(tt.values) == 0) {
				t.Fatalf("limit %+v for %q", l, tt.values)
			}
		})
	}
}

const limitPlan = `
metadata: {name: prod, region: eu, datacenter: dc1}
release: {version: v0.2.0}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1}
    - {host: 10.0.0.2, hostname: s2, datacenter: dc2}
    - {host: 10.0.0.3, hostname: s3, datacenter: dc2, client_settings: {node_pool: gpu}}
  clients:
    - {host: 10.0.0.4, hostname: Client-7}
    - {host: 10.0.0.5, hostname: c2, datacenter: dc2}
    - {host: 10.0.0.6, datacenter: dc2, client_settings: {node_pool: gpu}}
  decommission:
    - {host: 10.0.0.9, hostname: old, role: client}
`

func TestLimit_Select(t *testing.T) {
	for _, tt := range []struct {
		name   string
		values []string
		want   []string
		err    string
	}{
		{"no limit", nil, nil, ""},
		{"a hostname", []string{"c2"}, []string{"c2"}, ""},
		{"a host", []string{"10.0.0.5"}, []string{"c2"}, ""},
		{"a node without a hostname", []string{"10.0.0.6"}, []string{"10.0.0.6"}, ""},
		{"in other letters", []string{"client-7"}, []string{"Client-7"}, ""},
		{"a role", []string{"role=client"}, []string{"Client-7", "c2", "10.0.0.6"}, ""},
		{"the other role", []string{"role=master"}, []string{"s1", "s2", "s3"}, ""},
		{"the datacenter of the plan", []string{"datacenter=dc1"}, []string{"s1", "Client-7"}, ""},
		{"a datacenter of the nodes", []string{"datacenter=dc2"}, []string{"s2", "s3", "c2", "10.0.0.6"}, ""},
		{"a pool, also of a server with a client", []string{"node_pool=gpu"}, []string{"s3", "10.0.0.6"}, ""},
		{"the pool of a client that names none", []string{"node_pool=default"}, []string{"Client-7", "c2"}, ""},
		{"two keys", []string{"role=client,datacenter=dc2"}, []string{"c2", "10.0.0.6"}, ""},
		{"three keys", []string{"node_pool=gpu,role=master,datacenter=dc2"}, []string{"s3"}, ""},
		{"several values add up, in the order of the plan", []string{"c2", "role=master,datacenter=dc1", "10.0.0.5"}, []string{"s1", "c2"}, ""},
		{"no such name", []string{"c2", "c9"}, nil, `"c9": the plan has no such node`},
		{"no pattern", []string{"c*"}, nil, `"c*": the plan has no such node`},
		{"keys that fit nothing", []string{"c2", "role=client,datacenter=dc3"}, nil, `"role=client,datacenter=dc3" fits no node of the plan`},
		{"a role is no pool of a server without a client", []string{"node_pool=master"}, nil, `"node_pool=master" fits no node of the plan`},
		{"a node that leaves", []string{"OLD"}, nil, `"OLD": the node is in inventory.decommission`},
		{"the host of a node that leaves", []string{"10.0.0.9"}, nil, `"10.0.0.9": the node is in inventory.decommission`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l, err := ParseLimit(tt.values)
			if err != nil {
				t.Fatal(err)
			}
			plan := loadPlan(t, limitPlan)
			s, err := l.Select(plan)
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) || s != nil {
					t.Fatalf("%+v, err %v, want %q", s, err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if (s == nil) != (tt.values == nil) {
				t.Fatalf("selection %+v", s)
			}
			if s != nil && !slices.Equal(s.Names, tt.want) {
				t.Errorf("selected %q, want %q", s.Names, tt.want)
			}
			// Without a limit each node is selected.
			for _, nodes := range [][]config.NodeConfig{plan.Inventory.Masters, plan.Inventory.Clients} {
				for i := range nodes {
					key := config.NodeKey(&nodes[i])
					if got := s.Has(&nodes[i]); got != (s == nil || slices.Contains(tt.want, key)) {
						t.Errorf("Has(%s) = %t", key, got)
					}
				}
			}
		})
	}
}

// A name that two nodes have, one as its hostname and the other as its host, could be
// either of them. The validation of a plan refuses it too.
func TestLimit_SelectAmbiguous(t *testing.T) {
	plan := planWith([]string{"s1"}, []string{"c1", "c2"})
	plan.Inventory.Clients[1].Host = "C1"
	l, err := ParseLimit([]string{"c1"})
	if err != nil {
		t.Fatal(err)
	}
	if s, err := l.Select(plan); err == nil || !strings.Contains(err.Error(), `"c1" can be c1 (h-c1) or c2 (C1)`) {
		t.Fatalf("%+v, err %v, want the name refused as ambiguous", s, err)
	}
	// Its other name is its own.
	if l, err = ParseLimit([]string{"c2"}); err != nil {
		t.Fatal(err)
	}
	if s, err := l.Select(plan); err != nil || !slices.Equal(s.Names, []string{"c2"}) {
		t.Fatalf("%+v, err %v", s, err)
	}
}

// The nodes of an inventory directory are nodes of the plan.
func TestLimit_SelectInventoryDirectory(t *testing.T) {
	plan := writeInventoryFiles(t, map[string]string{
		"us-east/cluster.hcl":           inventoryDirPlan,
		"inventory/us-east/servers.hcl": inventoryServer,
		"inventory/us-east/clients.hcl": inventoryClient,
	})
	for value, want := range map[string]string{"w2": "w2", "10.9.0.1": "s1", "role=client": "w2"} {
		l, err := ParseLimit([]string{value})
		if err != nil {
			t.Fatal(err)
		}
		if s, err := l.Select(plan); err != nil || !slices.Equal(s.Names, []string{want}) {
			t.Errorf("%s: %+v, err %v, want %s", value, s, err, want)
		}
	}
}
