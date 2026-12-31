// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/artifacts"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform/disks"
	"github.com/bacanoo-io/norca-deployer/internal/platform/dns"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	"github.com/bacanoo-io/norca-deployer/internal/platform/packages"
	"github.com/bacanoo-io/norca-deployer/internal/platform/scripts"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/platform/tuning"
	"github.com/bacanoo-io/norca-deployer/internal/platform/vmpool"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// portableScripts are every script and POSIX command the deployer makes for
// a Linux node: the commands prepareNode runs for the example plans (with
// the drivers, the DNS script, the firewall), the probe, the removal of the
// service and the uninstall, the command of a script of the plan, and the
// install scripts of a scaled
// machine of the machine tests.
func portableScripts(t *testing.T) map[string]string {
	t.Helper()
	res := map[string]string{}
	for _, name := range []string{"single-node", "cluster", "multi-datacenter", "local-dev", "add-node"} {
		_, cmds := recordPlan(t, filepath.Join("..", "..", "examples", "nodes", name+".yaml"))
		seen := map[string]bool{}
		for _, c := range cmds {
			if seen[c] {
				continue
			}
			seen[c] = true
			res[fmt.Sprintf("cmd-%s-%03d", name, len(seen))] = c
		}
	}
	// A RHEL node: the steps of dnf and the SELinux labels. An Alpine node:
	// apk, OpenRC and its tuning.
	for name, family := range map[string][2]string{"rhel": {rhelPlan, rhelProbe}, "alpine": {alpinePlan, alpineProbe}} {
		_, cmds := recordPlanWith(t, loadPlan(t, family[0]), family[1])
		seen := map[string]bool{}
		for _, c := range cmds {
			if !seen[c] {
				seen[c] = true
				res[fmt.Sprintf("cmd-%s-%03d", name, len(seen))] = c
			}
		}
	}
	// The OpenRC services are scripts of openrc-run, which is a POSIX sh.
	res["openrc-norca"] = service.OpenRCScript(storage.ResolveNodePaths(&config.NodeConfig{Platform: "linux"}, loadPlan(t, alpinePlan)), service.Unit{})
	res["openrc-nftables"] = firewall.NFTInitScript("/usr/sbin/nft")
	res["probe"] = host.ProbeCommand
	res["nftables-remove"] = firewall.RemoveNFTablesCommand
	res["consul-dns"] = dns.Script()
	paths := storage.ResolveNodePaths(&config.NodeConfig{Platform: "linux"}, loadPlan(t, machinePlan(officialRelease, "")))
	leaves := []disks.Entry{{Name: "vms", UUID: "1", Mount: "/srv/vms", Filesystem: "xfs", Formatted: true}}
	res["uninstall"] = linuxUninstallScript(paths, true, "", leaves)
	res["uninstall-preview"] = linuxUninstallPreview(paths, true, true, leaves)
	res["storage-probe"] = disks.ProbeCommand([]disks.Request{{Name: "vms", Device: "/dev/disk/by-id/x", Mount: "/srv/vms", Empty: true, UUID: "1"}})
	res["storage-places"] = disks.PlacesCommand([]string{"1"})
	res["storage-record"] = disks.RecordCommand("", &disks.Record{Entries: leaves})
	res["storage-format-xfs"] = disks.FormatCommand(&leaves[0])
	res["storage-format-ext4"] = disks.FormatCommand(&disks.Entry{Name: "vms", UUID: "1", Mount: "/srv/vms", Filesystem: "ext4"})
	res["storage-lock"] = disks.LockCommand("/srv/vms")
	res["storage-lock-below"] = disks.LockBelowCommand("/srv/vms")
	res["storage-mount"] = disks.MountCommand(&leaves[0], "/srv/old", true)
	res["storage-reload"] = disks.ReloadCommand
	res["vm-probe"] = vmpool.ProbeCommand([]string{"/srv/vms", "/srv/fast"}, []string{"/var/lib/norca"})
	res["vm-probe-inner"] = vmpool.ProbeScript([]string{"/srv/vms", "/srv/fast"}, []string{"/var/lib/norca"})
	res["vm-make"] = vmpool.MakeCommand("/srv/vms", "/srv")
	for i, s := range (tuning.OpenRC{}).VMSteps() {
		res[fmt.Sprintf("vm-module-%d", i)] = step.ApplyCommand(&s)
		res[fmt.Sprintf("vm-module-check-%d", i)] = step.CheckCommand(&s)
	}
	steps, err := dns.Steps(loadPlan(t, consulDNSMachinePlan()).Consul.DNSForwarding, config.InitSystemd)
	if err != nil {
		t.Fatal(err)
	}
	res["consul-dns-preview"] = step.PreviewCommand(&steps[0])
	// The removal of the service before the uninstall, on both init systems.
	for name, m := range map[string]service.Manager{"systemd": service.Systemd{}, "openrc": service.OpenRC{}} {
		for i, s := range m.RemoveSteps(paths) {
			res[fmt.Sprintf("remove-%s-%d", name, i)] = s.Apply
			res[fmt.Sprintf("remove-preview-%s-%d", name, i)] = step.PreviewCommand(&s)
		}
	}
	res["script-command"] = scripts.Command(&scripts.Prepared{Config: &config.ScriptConfig{Name: "prep", Interpreter: "sh"}}, "/var/lib/norca-deployer/scripts/prep.env")
	// The programs: placed, and deleted again.
	r, h, _ := programsRunner(t)
	r.artifacts = artifacts.NewResolver(r.plan, t.TempDir())
	for _, hosts := range [][]string{nil, {"s9"}} {
		r.plan.Programs[0].Hosts = hosts
		if err := r.prepareNode(r.targets(r.plan.Inventory.Masters, true)[0]); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range h.cmds {
		if strings.HasPrefix(c, "# apply: programs") {
			res[fmt.Sprintf("programs-%02d", i)] = c
		}
	}
	for name, yaml := range machineScriptPlans() {
		plan := loadPlan(t, yaml)
		res["machine-"+name] = generate(t, plan, MachineScriptOptions{})
		// The previews of the packages.
		for _, m := range []packages.Manager{packages.Apt{}, packages.Dnf{}, packages.Apk{}} {
			sel, _ := packages.Block(plan.HostPackages, m.Name(), &config.NodeConfig{Platform: "linux"}, false)
			if sel.Empty() {
				continue
			}
			steps, err := m.Steps(sel, packages.Context{Plan: plan, Arch: "amd64"})
			if err != nil {
				t.Fatal(err)
			}
			for i := range steps {
				if steps[i].Preview != "" {
					res[fmt.Sprintf("preview-%s-%s-%d", name, m.Name(), i)] = step.PreviewCommand(&steps[i])
				}
			}
		}
	}
	return res
}

// Every script and command is POSIX sh: dash, bash (/bin/sh of RHEL) and
// busybox sh read it (NORCA_TEST_BUSYBOX names a static busybox), and
// shellcheck -s sh finds nothing when it is installed.
// NORCA_SHELL_SCRIPTS=<dir> writes them there, for a shellcheck of its own
// (koalaman/shellcheck -s sh).
func TestShellPortability(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the scripts run on Linux")
	}
	all := portableScripts(t)
	checkers := map[string][]string{}
	for _, shell := range []string{"dash", "bash"} {
		if p, err := exec.LookPath(shell); err == nil {
			checkers[shell] = []string{p, "-n"}
		}
	}
	if bb := os.Getenv("NORCA_TEST_BUSYBOX"); bb != "" {
		checkers["busybox"] = []string{bb, "sh", "-n"}
	}
	if len(checkers) == 0 {
		t.Skip("neither dash nor busybox")
	}
	dir := os.Getenv("NORCA_SHELL_SCRIPTS")
	if dir == "" {
		dir = t.TempDir()
	}
	for name, script := range all {
		file := filepath.Join(dir, name+".sh")
		if !strings.HasPrefix(script, "#!") {
			script = "#!/bin/sh\n" + script + "\n"
		}
		if strings.HasPrefix(name, "openrc-") {
			// openrc-run reads the variables of a service (command,
			// description, ...): they are not unused.
			shebang, body, _ := strings.Cut(script, "\n")
			script = shebang + "\n# shellcheck disable=SC2034\n" + body
		}
		if err := os.WriteFile(file, []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
		for shell, argv := range checkers {
			if out, err := exec.Command(argv[0], append(argv[1:], file)...).CombinedOutput(); err != nil {
				t.Errorf("%s does not read %s: %v\n%s", shell, name, err, out)
			}
		}
	}
	if sc, err := exec.LookPath("shellcheck"); err == nil {
		files, _ := filepath.Glob(filepath.Join(dir, "*.sh"))
		if out, err := exec.Command(sc, append([]string{"-s", "sh"}, files...)...).CombinedOutput(); err != nil {
			t.Errorf("shellcheck -s sh: %v\n%s", err, out)
		}
	}
	t.Logf("%d scripts and commands checked with %d shells", len(all), len(checkers))
}
