// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// vmGenPlan is genPlan with a VM host and a client that is none.
func vmGenPlan() *config.DeploymentPlan {
	plan := &config.DeploymentPlan{
		Metadata: config.MetadataConfig{Name: "prod", Region: "us"},
		Inventory: config.InventoryConfig{
			Masters: []config.NodeConfig{{Host: "10.0.0.1", Hostname: "m1"}},
			Clients: []config.NodeConfig{{Host: "10.0.0.3", Hostname: "c1"}, {Host: "10.0.0.4", Hostname: "vm1"}},
		},
		Libvirt: &config.LibvirtConfig{Hosts: []string{"vm1"}, Migration: &config.LibvirtMigration{Enabled: true}},
		VM: &config.VMConfig{
			Pools: []config.VMPool{
				{Name: "local", Path: "/var/lib/norca-vms", Reserved: "10%", Overcommit: new(1.5)},
				{Name: "fast", Path: "/srv/fast"},
			},
			ImageCache: &config.VMImageCache{Pool: "local", MaxSize: "100GiB"},
		},
	}
	plan.SetDefaults()
	return plan
}

// The names of the settings are those that the driver of Norca reads.
func TestGenerateVMGolden(t *testing.T) {
	plan := vmGenPlan()
	for i, file := range []string{"vm-other.hcl", "vm-host.hcl"} {
		node := &plan.Inventory.Clients[i]
		got := GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), false, GenOptions{MigrationAddress: "10.9.0.4"})
		path := filepath.Join("testdata", "generator", file)
		if goldenUpdate {
			if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if got != string(want) {
			t.Errorf("%s changed:\n--- got\n%s\n--- want\n%s", file, got, want)
		}
	}
}

func TestGenerateVM(t *testing.T) {
	const address = "migration_address"
	for name, tc := range map[string]struct {
		change  func(*config.DeploymentPlan, *config.ClientSettings)
		want    []string
		without []string
	}{
		"no migration": {func(p *config.DeploymentPlan, _ *config.ClientSettings) { p.Libvirt.Migration.Enabled = false },
			[]string{`plugin "vm" {`, "enabled = true"}, []string{address, "driver.allowlist"}},
		"a list of drivers": {func(_ *config.DeploymentPlan, cs *config.ClientSettings) { cs.Drivers = []string{"docker", "exec"} },
			[]string{`"driver.allowlist" = "docker,exec,vm"`, address}, nil},
		"vm is in the list": {func(_ *config.DeploymentPlan, cs *config.ClientSettings) { cs.Drivers = []string{"vm", "docker"} },
			[]string{`"driver.allowlist" = "vm,docker"`}, nil},
		"raw_exec alone": {func(_ *config.DeploymentPlan, cs *config.ClientSettings) { cs.EnableRawExec = true },
			[]string{`"driver.allowlist" = "raw_exec,vm"`}, nil},
		"defaults of the driver": {func(p *config.DeploymentPlan, _ *config.ClientSettings) {
			p.VM.Pools, p.VM.ImageCache = p.VM.Pools[1:], nil
		}, []string{"    pool \"fast\" {\n      path = \"/srv/fast\"\n    }\n"}, []string{"reserved", "overcommit", "image_cache"}},
		"no kill timeout in the plan": {func(*config.DeploymentPlan, *config.ClientSettings) {},
			[]string{"\n  max_kill_timeout = \"5m\"\n"}, nil},
		"a kill timeout": {func(_ *config.DeploymentPlan, cs *config.ClientSettings) { cs.MaxKillTimeout = "40s" },
			[]string{"\n  max_kill_timeout = \"40s\"\n"}, []string{`"5m"`}},
		// The agent refuses a client block that has the key twice.
		"a kill timeout in extra": {func(_ *config.DeploymentPlan, cs *config.ClientSettings) { cs.Extra = "max_kill_timeout = \"2m\"\n" },
			[]string{`max_kill_timeout = "2m"`}, []string{`"5m"`}},
		"a kill timeout in an extra of HCL 1": {func(_ *config.DeploymentPlan, cs *config.ClientSettings) {
			cs.Extra = "\"max_kill_timeout\" = \"2m\"\n"
		}, []string{`"max_kill_timeout" = "2m"`}, []string{`"5m"`}},
		"a comment in extra": {func(_ *config.DeploymentPlan, cs *config.ClientSettings) { cs.Extra = "# max_kill_timeout = \"2m\"\n" },
			[]string{`max_kill_timeout = "5m"`}, nil},
		"another host": {func(p *config.DeploymentPlan, cs *config.ClientSettings) {
			p.Libvirt.Hosts, cs.Drivers = []string{"c1"}, []string{"docker"}
		}, []string{`"driver.allowlist" = "docker"`}, []string{`plugin "vm"`, "max_kill_timeout"}},
	} {
		t.Run(name, func(t *testing.T) {
			plan := vmGenPlan()
			node := &plan.Inventory.Clients[1]
			node.ClientSettings.Drivers = nil
			tc.change(plan, node.ClientSettings)
			got := GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), false, GenOptions{MigrationAddress: "10.9.0.4"})
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("no %q in:\n%s", w, got)
				}
			}
			for _, w := range tc.without {
				if strings.Contains(got, w) {
					t.Errorf("%q in:\n%s", w, got)
				}
			}
		})
	}
}
