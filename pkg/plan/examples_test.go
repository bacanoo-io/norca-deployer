// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

// The examples are documentation: each must be valid, and the HCL version of
// a plan must load to the same plan as its YAML version.
func TestExamples(t *testing.T) {
	for _, name := range []string{"single-node", "cluster", "multi-datacenter"} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join("..", "..", "examples", "nodes")
			fromYAML, err := LoadFromFile(filepath.Join(dir, name+".yaml"))
			if err != nil {
				t.Fatalf("yaml: %v", err)
			}
			fromHCL, err := LoadFromFile(filepath.Join(dir, name+".hcl"))
			if err != nil {
				t.Fatalf("hcl: %v", err)
			}
			if !reflect.DeepEqual(fromYAML, fromHCL) {
				for _, f := range diffFields(fromYAML, fromHCL) {
					t.Errorf("%s differs between %s.yaml and %s.hcl", f, name, name)
				}
			}
		})
	}
}

// Examples that exist in one format only.
func TestExamplesSingleFormat(t *testing.T) {
	for _, name := range []string{"local-dev.yaml", "add-node.yaml", "decommission-node.yaml"} {
		if _, err := LoadFromFile(filepath.Join("..", "..", "examples", "nodes", name)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The example of an inventory directory: two regions with one directory.
func TestExamplesInventory(t *testing.T) {
	load := func(region string) []NodeConfig {
		t.Helper()
		p, err := LoadFromFile(filepath.Join("..", "..", "examples", "inventory", region, "cluster.hcl"))
		if err != nil {
			t.Fatalf("%s: %v", region, err)
		}
		return slices.Concat(p.Inventory.Masters, p.Inventory.Clients)
	}

	// What the comments of the files say.
	nodes := load("us-east")
	if len(nodes) != 6 {
		t.Fatalf("us-east has %d nodes, want 6", len(nodes))
	}
	db := nodes[3]
	if db.Hostname != "us-east-db-1" || db.Connection.SSHUser != "deploy" || !db.Connection.Become || db.ClientSettings.NodePool != "storage" ||
		!slices.Equal(db.ClientSettings.Drivers, []string{"exec"}) || db.ClientSettings.Reserved.CPU != 500 ||
		!reflect.DeepEqual(db.ClientSettings.Meta, map[string]string{"region": "us-east", "disk": "nvme"}) {
		t.Errorf("us-east-db-1: %+v %+v", db, db.ClientSettings)
	}

	nodes = load("eu-west")
	if len(nodes) != 2 {
		t.Fatalf("eu-west has %d nodes, want 2", len(nodes))
	}
	if web := nodes[1]; web.Connection.Become || web.Connection.SSHUser != "root" || web.ClientSettings.NodePool != "" {
		t.Errorf("eu-west-web-1: %+v %+v", web, web.ClientSettings)
	}
}

// diffFields names the top-level plan fields that differ.
func diffFields(a, b *DeploymentPlan) []string {
	va, vb := reflect.ValueOf(a).Elem(), reflect.ValueOf(b).Elem()
	var res []string
	for i := range va.NumField() {
		if !va.Type().Field(i).IsExported() {
			continue
		}
		if !reflect.DeepEqual(va.Field(i).Interface(), vb.Field(i).Interface()) {
			res = append(res, va.Type().Field(i).Name)
		}
	}
	return res
}
