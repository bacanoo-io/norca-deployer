// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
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

// Each example with the network of its nodes in cluster_cidrs loads to the same
// plan when the network is in a variable.
func TestExamples_Variables(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "examples", "nodes", "*"))
	if err != nil {
		t.Fatal(err)
	}
	network := regexp.MustCompile(`(?m)^ +cluster_cidrs *[:=] *\["?([0-9./]+)"?\]`)
	tested := 0
	for _, path := range files {
		if info, err := os.Stat(path); err != nil || info.IsDir() {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		cidr := network.FindSubmatch(data)
		if cidr == nil {
			continue
		}
		tested++
		t.Run(filepath.Base(path), func(t *testing.T) {
			// A plan has the network with quotes and without them.
			src := regexp.MustCompile(`"?\b`+regexp.QuoteMeta(string(cidr[1]))+`\b"?`).ReplaceAllLiteralString(string(data), `"${var.net}"`)
			block := "variables {\n  net = \"" + string(cidr[1]) + "\"\n}\n"
			if FormatOf(path) == FormatYAML {
				block = "variables: {net: " + string(cidr[1]) + "}\n"
			}
			want, err := Parse(data, FormatOf(path), filepath.Dir(path))
			if err != nil {
				t.Fatal(err)
			}
			got, err := Parse([]byte(block+src), FormatOf(path), filepath.Dir(path))
			if err != nil {
				t.Fatal(err)
			}
			samePlan(t, got, want)
			if got.Tuning.Firewall == nil || !slices.Equal(got.Tuning.Firewall.ClusterCIDRs, []string{string(cidr[1])}) {
				t.Errorf("the firewall is %+v", got.Tuning.Firewall)
			}
		})
	}
	if tested != 4 {
		t.Errorf("%d examples have the network of the nodes, want 4", tested)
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
	var data []string // the nodes of the entry data of storage
	load := func(region string) []NodeConfig {
		t.Helper()
		p, err := LoadFromFile(filepath.Join("..", "..", "examples", "inventory", region, "cluster.hcl"))
		if err != nil {
			t.Fatalf("%s: %v", region, err)
		}
		data = nodesOf(p, "storage[data]")
		return slices.Concat(p.Inventory.Masters, p.Inventory.Clients)
	}

	// What the comments of the files say.
	nodes := load("us-east")
	if len(nodes) != 6 {
		t.Fatalf("us-east has %d nodes, want 6", len(nodes))
	}
	if !slices.Equal(data, []string{"us-east-db-1"}) {
		t.Errorf("the entry of the pool storage selects %v", data)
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
