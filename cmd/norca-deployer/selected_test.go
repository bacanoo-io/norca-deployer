// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// poolsPlan writes a plan with seven Linux clients and one Windows client in the pool kvm.
func poolsPlan(t *testing.T) string {
	t.Helper()
	text := `metadata: {name: prod, region: eu}
release: {version: v0.2.0}
client_defaults: {node_pool: kvm}
libvirt: {node_pools: [kvm]}
vm: {hosts: [vm-1], pools: [{name: local, path: /srv/vms}]}
storage:
  - {name: data, node_pools: [kvm], device: /dev/disk/by-id/ata-A1, mount: /srv/vms}
inventory:
  masters: [{host: 10.0.0.1, hostname: s-1}]
  clients:
    - {host: 10.0.1.9, hostname: win-1, platform: windows}
`
	for i := range 7 {
		text += fmt.Sprintf("    - {host: 10.0.1.%d, hostname: vm-%d}\n", i+1, i+1)
	}
	path := filepath.Join(t.TempDir(), "plan.yaml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const selectedText = `Selected Nodes:
  - libvirt: 7 nodes (vm-1, vm-2, vm-3, vm-4, vm-5 and 2 more). Left out of its pools: 1 (Windows)
  - vm: 1 node (vm-1)
  - storage[data]: 7 nodes (vm-1, vm-2, vm-3, vm-4, vm-5 and 2 more). Left out of its pools: 1 (Windows)
`

func TestSelectedNodes(t *testing.T) {
	path := poolsPlan(t)
	for _, args := range [][]string{{"validate"}, {"plan", "--offline"}} {
		t.Run(args[0], func(t *testing.T) {
			code, out, stderr := execute(t, append(args, "-c", path)...)
			if code != exitOK || strings.Count(out, selectedText) != 1 {
				t.Errorf("exit code %d, stderr %q, output:\n%s", code, stderr, out)
			}
			code, out, stderr = execute(t, append(args, "-c", path, "-o", "json")...)
			var res struct {
				Selected []selectedNodes `json:"selected_nodes"`
			}
			if err := json.Unmarshal([]byte(out), &res); err != nil || code != exitOK {
				t.Fatalf("%v, exit code %d, stderr %q", err, code, stderr)
			}
			if len(res.Selected) != 3 || res.Selected[0].Block != "libvirt" || len(res.Selected[0].Nodes) != 7 ||
				res.Selected[0].LeftOut["Windows"] != 1 || res.Selected[2].Block != "storage[data]" || res.Selected[1].LeftOut != nil {
				t.Errorf("the document has %+v", res.Selected)
			}
		})
	}
}

// Without one of the blocks nothing is printed.
func TestSelectedNodes_None(t *testing.T) {
	for _, args := range [][]string{{"validate"}, {"validate", "-o", "json"}} {
		if _, out, _ := execute(t, append(args, "-c", exampleSingleNode)...); strings.Contains(strings.ToLower(out), "selected") {
			t.Errorf("%v prints:\n%s", args, out)
		}
	}
}

// The names are of the user, so they go through hide.
func TestSelectedNodes_Hidden(t *testing.T) {
	p, err := config.LoadFromFile(poolsPlan(t))
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	printSelected(&out, p, func(s string) string {
		return strings.NewReplacer("vm-1", "*", "storage[data]", "*").Replace(s)
	})
	if got := out.String(); strings.Contains(got, "vm-1") || strings.Contains(got, "[data]") || !strings.Contains(got, "vm-2") {
		t.Errorf("the text is:\n%s", got)
	}
}
