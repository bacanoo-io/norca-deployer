// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform/dns"
	"github.com/bacanoo-io/norca-deployer/internal/platform/hosts"
	"github.com/bacanoo-io/norca-deployer/internal/platform/libvirt"
	"github.com/bacanoo-io/norca-deployer/internal/platform/packages"
	"github.com/bacanoo-io/norca-deployer/internal/platform/selinux"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/platform/tuning"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// Every step of every driver, on all families of nodes, says what a plan does
// with it: Check, Preview or EveryTime. Executor and Render refuse one that
// does not, but only on the node.
func TestSteps_EveryStepDecides(t *testing.T) {
	all := map[string][]step.Step{}
	add := func(name string, steps []step.Step, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		all[name] = append(all[name], steps...)
	}

	// The packages of all plans of the install scripts: over SSH and in the
	// script, with and without update_cache, with those of the libvirt block.
	for name, yaml := range machineScriptPlans() {
		for _, m := range []packages.Manager{packages.Apt{}, packages.Dnf{}, packages.Apk{}} {
			for _, updates := range []bool{true, false} {
				for _, script := range []bool{true, false} {
					plan := loadPlan(t, yaml)
					if plan.HostPackages == nil {
						continue
					}
					plan.HostPackages.UpdateCache = &updates
					sel, ok := packages.Block(plan.HostPackages, m.Name(), &config.NodeConfig{Platform: "linux"}, false)
					if !ok {
						continue
					}
					sel.Packages = append(sel.Packages, config.HostPackage{Name: "held", Hold: true}, config.HostPackage{Name: "added"})
					steps, err := m.Steps(sel, packages.Context{Plan: plan, Arch: "amd64", Script: script, Added: []string{"added"}})
					add(m.Name()+" "+name, steps, err)
				}
			}
			steps, err := m.Steps(&packages.Selection{}, packages.Context{Plan: &config.DeploymentPlan{}, Arch: "amd64"})
			add(m.Name()+" of an empty selection", steps, err)
		}
	}

	linux := storage.ResolveNodePaths(&config.NodeConfig{Platform: "linux"}, loadPlan(t, alpinePlan))
	windows := storage.ResolveNodePaths(&config.NodeConfig{Platform: "windows"}, loadPlan(t, alpinePlan))
	for name, d := range map[string]struct {
		m     service.Manager
		paths *storage.ResolvedPaths
	}{"systemd": {service.Systemd{}, linux}, "openrc": {service.OpenRC{}, linux}, "windows service": {service.Windows{}, windows}} {
		add(name, d.m.InstallSteps(d.paths, service.Unit{}), nil)
		add(name, d.m.RemoveSteps(d.paths), nil)
	}
	for name, steps := range map[string][]step.Step{
		"tuning linux":     append(tuning.Linux{}.Steps(), tuning.Linux{}.InitSteps()...),
		"tuning openrc":    append(tuning.OpenRC{}.Steps(), tuning.OpenRC{}.InitSteps()...),
		"tuning vm linux":  append(tuning.Linux{}.VMSteps(), tuning.VMOffStep()),
		"tuning vm openrc": tuning.OpenRC{}.VMSteps(),
		"tuning windows":   append(tuning.Windows{}.Steps(), tuning.Windows{}.InitSteps()...),
		"selinux": {selinux.RestoreStep(selinux.Paths{Recursive: []string{"/a"}, Self: []string{"/b"}}, true),
			selinux.RestoreStep(selinux.Paths{Recursive: []string{"/a"}}, false)},
		"hosts":        {hosts.Step(nil), hosts.Step([]string{"10.0.0.1 a"})},
		"host package": {hostPackageBinaryStep("/usr/local/bin/norca", "norca")},
	} {
		add(name, steps, nil)
	}
	for _, f := range []*config.ConsulDNSForwarding{nil, {Enabled: true}} {
		for _, init := range []string{config.InitSystemd, config.InitOpenRC} {
			steps, err := dns.Steps(f, init)
			add("dns", steps, err)
		}
	}
	for name, f := range map[string]*host.Facts{
		"debian": {OSID: "debian", OSVersion: "13", Family: host.FamilyDebian, Init: host.InitSystemd},
		"ubuntu": {OSID: "ubuntu", OSVersion: "24.04", Family: host.FamilyDebian, Init: host.InitSystemd},
		"rhel":   {OSID: "rhel", OSVersion: "9.6", Family: host.FamilyRHEL, Init: host.InitSystemd},
		"rocky":  {OSID: "rocky", OSVersion: "9.6", Family: host.FamilyRHEL, Init: host.InitSystemd},
		"alpine": {OSID: "alpine", OSVersion: "3.22.1", Family: host.FamilyAlpine, Init: host.InitOpenRC},
	} {
		f.Arch = "amd64"
		p, err := libvirt.ProfileFor(f)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		add("libvirt "+name, libvirt.DaemonSteps(p, &config.LibvirtConfig{}), nil)
		add("libvirt "+name, libvirt.TLSSteps(p, libvirt.TLSFiles{CA: []byte("a"), Cert: []byte("b"), Key: []byte("c")}), nil)
		add("libvirt "+name, []step.Step{libvirt.CRBStep(f), libvirt.ListenerStep(p)}, nil)
	}
	rec := &libvirt.Record{Files: []string{"/a"}, Units: []string{"virtproxyd-tls.socket"}}
	restore, withRestart, _ := libvirt.RemovalSteps(rec, nil)
	add("libvirt removal", append(append(restore, withRestart...), rec.Step()), nil)

	for name, steps := range all {
		if len(steps) == 0 {
			t.Errorf("%s has no step", name)
		}
		for _, s := range steps {
			if s.Apply != "" && s.Check == "" && s.Preview == "" && !s.EveryTime {
				t.Errorf("%s: the step %q has neither Check nor Preview nor EveryTime", name, s.Name)
			}
		}
	}
}
