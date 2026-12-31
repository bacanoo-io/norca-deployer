// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform/libvirt"
	"github.com/bacanoo-io/norca-deployer/internal/platform/packages"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// libvirtFacts are the facts of a node of a distribution and version.
func libvirtFacts(id, version, arch string) *host.Facts {
	f := &host.Facts{Platform: "linux", OSID: id, OSVersion: version, Arch: arch, Init: host.InitSystemd}
	switch id {
	case "debian", "ubuntu":
		f.Family, f.PackageManager = host.FamilyDebian, config.PackageManagerApt
	case "alpine":
		f.Family, f.Init, f.PackageManager = host.FamilyAlpine, host.InitOpenRC, config.PackageManagerApk
	default:
		f.Family, f.PackageManager = host.FamilyRHEL, config.PackageManagerDnf
	}
	return f
}

// The table joins the selection of host_packages; a name host_packages has
// keeps its entry (version, hold).
func TestLibvirtPackagesMerge(t *testing.T) {
	pinned := config.HostPackage{Name: "qemu-system-x86", Version: "1:7.2+dfsg-7+deb12u18", Hold: true}
	plan := &config.DeploymentPlan{
		HostPackages: &config.HostPackages{Apt: &config.AptPackages{Install: []config.HostPackage{pinned}}},
		Libvirt:      &config.LibvirtConfig{},
	}
	r := NewRunner(plan, nil)
	client := &target{node: &config.NodeConfig{Host: "10.0.0.5", Platform: "linux"}, facts: libvirtFacts("debian", "12", "amd64")}
	sel, cands, added, _ := r.libvirtPackages(client, packageSelection(plan, client))
	var qemu []config.HostPackage
	for _, p := range sel.Packages {
		switch {
		case p.Name == pinned.Name:
			qemu = append(qemu, p)
		case p.Version != "" || p.Hold || p.File != "":
			t.Errorf("a table package with settings: %+v", p)
		}
	}
	if len(qemu) != 1 || qemu[0].Version != pinned.Version || !qemu[0].Hold {
		t.Fatalf("qemu-system-x86 entries: %+v", qemu)
	}
	for _, name := range []string{"libvirt0", "libvirt-daemon-system", "qemu-utils", "ovmf"} {
		if !sel.Installs(name) {
			t.Errorf("%s is not installed: %+v", name, sel.Packages)
		}
	}
	if !slices.Contains(cands, packages.Candidate{Name: "libvirt0", Repository: "main"}) || len(cands) != len(libvirt.Packages(client.facts, libvirt.OptionsOf(plan.Libvirt))) {
		t.Errorf("candidates: %+v", cands)
	}
	// The name host_packages has: its own repository, no hint; its hold is
	// host_packages'. The others are added: their hold is the operator's.
	if !slices.Contains(cands, packages.Candidate{Name: pinned.Name}) {
		t.Errorf("the candidate of %s names a repository: %+v", pinned.Name, cands)
	}
	if slices.Contains(added, pinned.Name) || !slices.Contains(added, "libvirt0") || len(added) != len(cands)-1 {
		t.Errorf("added: %v", added)
	}

	// A master without a client: the default role does not select it.
	master := &target{node: &config.NodeConfig{Host: "10.0.0.1", Platform: "linux"}, isMaster: true, facts: libvirtFacts("debian", "12", "amd64")}
	sel, cands, added, _ = r.libvirtPackages(master, packageSelection(plan, master))
	if sel.Installs("libvirt0") || len(sel.Packages) != 1 || cands != nil || added != nil {
		t.Fatalf("an unselected node: %+v, %+v, %v", sel.Packages, cands, added)
	}
}

func TestCheckLibvirtFacts(t *testing.T) {
	plan := &config.DeploymentPlan{Libvirt: &config.LibvirtConfig{}}
	r := NewRunner(plan, nil)
	node := func(f *host.Facts) *target {
		return &target{node: &config.NodeConfig{Host: "10.0.0.5", Platform: f.Platform}, facts: f}
	}
	tests := []struct {
		name  string
		facts *host.Facts
		err   string
		warn  string
	}{
		{name: "debian 11", facts: libvirtFacts("debian", "11", "amd64"), err: "Debian 11 is not supported for libvirt"},
		{name: "ubuntu 20.04", facts: libvirtFacts("ubuntu", "20.04", "amd64"), err: "Ubuntu 20.04 is not supported for libvirt"},
		{name: "rocky 9", facts: libvirtFacts("rocky", "9.6", "amd64")},
		{name: "arm64", facts: libvirtFacts("debian", "12", "arm64"), warn: "libvirt on arm64 is not tested"},
		{name: "fedora", facts: libvirtFacts("fedora", "42", "amd64"), warn: "libvirt: Fedora/CentOS Stream are not tested"},
		{name: "windows", facts: host.Windows("amd64")},
		{name: "no package manager", facts: func() *host.Facts {
			f := libvirtFacts("debian", "12", "amd64")
			f.PackageManager = config.PackageManagerNone
			return f
		}(), err: "libvirt: the node has no package manager"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var errs []error
			out := captureStdout(t, func() { errs = r.checkLibvirtFacts(node(tt.facts)) })
			switch {
			case tt.err == "" && len(errs) > 0:
				t.Fatalf("errors: %v", errs)
			case tt.err != "" && (len(errs) != 1 || !strings.Contains(errs[0].Error(), tt.err)):
				t.Fatalf("errors %v, want %q", errs, tt.err)
			}
			if tt.warn != "" && !strings.Contains(out, "[WARN] [10.0.0.5] "+tt.warn) {
				t.Errorf("output %q lacks the warning %q", out, tt.warn)
			}
			if tt.warn == "" && strings.Contains(out, "[WARN]") {
				t.Errorf("a warning: %q", out)
			}
		})
	}
	// The VM driver takes no VMs on arm64, so nothing after this could help. A node that the
	// vm block does not select stays possible.
	plan.VM = &config.VMConfig{Hosts: []string{"10.0.0.5"}}
	arm := node(libvirtFacts("debian", "12", "arm64"))
	if errs := r.checkLibvirtFacts(arm); len(errs) != 1 || !strings.Contains(errs[0].Error(), "vm: the VM driver of Norca takes VMs only on amd64, and this node is arm64") {
		t.Errorf("arm64 with the vm block: %v", errs)
	}
	plan.VM.Hosts = []string{"10.0.0.6"}
	if errs := r.checkLibvirtFacts(arm); len(errs) > 0 {
		t.Errorf("arm64 beside the vm block: %v", errs)
	}
	plan.VM = nil
	// checkNodeFacts carries the refusal, before anything is changed.
	if err := r.checkFacts([]*target{node(libvirtFacts("debian", "11", "amd64"))}); err == nil ||
		!strings.Contains(err.Error(), "node [10.0.0.5]: Debian 11 is not supported for libvirt") {
		t.Fatalf("checkFacts: %v", err)
	}
}

// With development and enable_crb on the RHEL family CRB is enabled before
// the packages, and the record says so right after; a CRB that was enabled
// already is not the deployer's and is not recorded.
func TestLibvirtCRBRecord(t *testing.T) {
	plan := &config.DeploymentPlan{Libvirt: &config.LibvirtConfig{Development: true, EnableCRB: true}}
	r := NewRunner(plan, nil)
	run := func(t *testing.T, f *host.Facts, fresh bool) *equivHost {
		t.Helper()
		h := &equivHost{files: map[string][]byte{}, modes: map[string]os.FileMode{}, fresh: fresh}
		tg := &target{node: &config.NodeConfig{Host: "10.0.0.5", Platform: "linux"}, facts: f, conn: h}
		captureStdout(t, func() {
			if err := r.libvirtCRB(tg); err != nil {
				t.Fatal(err)
			}
		})
		return h
	}

	t.Run("enabled by the apply", func(t *testing.T) {
		h := run(t, libvirtFacts("rocky", "9.6", "amd64"), true)
		apply, write := -1, -1
		for i, e := range h.events {
			switch {
			case strings.HasPrefix(e, "$ # apply: libvirt CRB"):
				apply = i
			case strings.HasPrefix(e, "> write "+libvirt.RecordPath+" 0600"):
				write = i
			}
		}
		if apply < 0 || write < apply {
			t.Fatalf("CRB at %d, record at %d:\n%s", apply, write, strings.Join(h.events, "\n"))
		}
		var rec libvirt.Record
		if err := json.Unmarshal(h.files[libvirt.RecordPath], &rec); err != nil || !rec.CRB {
			t.Fatalf("record %s: %v", h.files[libvirt.RecordPath], err)
		}
	})
	t.Run("enabled before", func(t *testing.T) {
		h := run(t, libvirtFacts("rocky", "9.6", "amd64"), false)
		if _, ok := h.files[libvirt.RecordPath]; ok {
			t.Fatalf("a CRB the deployer did not enable is recorded: %s", h.files[libvirt.RecordPath])
		}
	})
	t.Run("not the RHEL family", func(t *testing.T) {
		h := run(t, libvirtFacts("debian", "12", "amd64"), true)
		if len(h.cmds) != 0 || len(h.files) != 0 {
			t.Fatalf("CRB on Debian: %q", h.cmds)
		}
	})
	t.Run("without enable_crb", func(t *testing.T) {
		plan.Libvirt.EnableCRB = false
		defer func() { plan.Libvirt.EnableCRB = true }()
		h := run(t, libvirtFacts("rocky", "9.6", "amd64"), true)
		if len(h.cmds) != 0 || len(h.files) != 0 {
			t.Fatalf("CRB without enable_crb: %q", h.cmds)
		}
	})
	t.Run("unselected node", func(t *testing.T) {
		h := &equivHost{files: map[string][]byte{}, modes: map[string]os.FileMode{}, fresh: true}
		master := &target{node: &config.NodeConfig{Host: "10.0.0.1", Platform: "linux"}, isMaster: true, facts: libvirtFacts("rocky", "9.6", "amd64"), conn: h}
		if err := r.libvirtCRB(master); err != nil || len(h.cmds) != 0 || len(h.files) != 0 {
			t.Fatalf("CRB on a node the block does not select: %v, %q", err, h.cmds)
		}
	})
	t.Run("fedora has no CRB", func(t *testing.T) {
		h := run(t, libvirtFacts("fedora", "42", "amd64"), true)
		if len(h.cmds) != 0 || len(h.files) != 0 {
			t.Fatalf("CRB on Fedora: %q", h.cmds)
		}
	})
}

// The libvirt step enables and starts the daemon's units and never asks for
// the agent's restart.
func TestLibvirtStepNeverRestartsAgent(t *testing.T) {
	plan := &config.DeploymentPlan{Libvirt: &config.LibvirtConfig{}}
	r := NewRunner(plan, nil)
	for _, f := range []*host.Facts{libvirtFacts("debian", "12", "amd64"), libvirtFacts("rocky", "9.6", "amd64"), libvirtFacts("alpine", "3.22", "amd64")} {
		t.Run(f.OSID, func(t *testing.T) {
			h := &equivHost{files: map[string][]byte{"/etc/libvirt/qemu.conf": nil}, modes: map[string]os.FileMode{}, fresh: true}
			tg := &target{node: &config.NodeConfig{Host: "10.0.0.5", Platform: "linux"}, facts: f, conn: h}
			captureStdout(t, func() {
				if err := r.libvirtStep(tg); err != nil {
					t.Fatal(err)
				}
			})
			if tg.changed {
				t.Fatal("the libvirt step asks for the agent's restart")
			}
			if !tg.wrote {
				t.Error("the units were enabled and the node is not marked as written")
			}
			all := strings.Join(h.cmds, "\n")
			if !strings.Contains(all, "|| systemctl start '") && !strings.Contains(all, "rc-service 'libvirtd' start") {
				t.Errorf("no unit started:\n%s", all)
			}
		})
	}
	// A node the block does not select gets nothing.
	h := &equivHost{files: map[string][]byte{}, modes: map[string]os.FileMode{}, fresh: true}
	master := &target{node: &config.NodeConfig{Host: "10.0.0.1", Platform: "linux"}, isMaster: true, facts: libvirtFacts("debian", "12", "amd64"), conn: h}
	if err := r.libvirtStep(master); err != nil || len(h.cmds) != 0 {
		t.Fatalf("an unselected node: %v, %q", err, h.cmds)
	}
	// Without the daemon there are no units.
	off := false
	plan.Libvirt.Daemon = &off
	h = &equivHost{files: map[string][]byte{}, modes: map[string]os.FileMode{}, fresh: true}
	client := &target{node: &config.NodeConfig{Host: "10.0.0.5", Platform: "linux"}, facts: libvirtFacts("debian", "12", "amd64"), conn: h}
	if err := r.libvirtStep(client); err != nil || len(h.cmds) != 0 {
		t.Fatalf("daemon off: %v, %q", err, h.cmds)
	}
}

// A qemu.conf with a value that is neither the shipped default nor the
// deployer's refuses the node before any change (section 6.1).
func TestCheckLibvirtFactsConfigConflict(t *testing.T) {
	plan := &config.DeploymentPlan{Libvirt: &config.LibvirtConfig{Migration: &config.LibvirtMigration{Enabled: true}}}
	r := NewRunner(plan, nil)
	conn := connector.NewFakeConnector()
	node := &target{node: &config.NodeConfig{Host: "10.0.0.5", Platform: "linux"}, facts: libvirtFacts("debian", "12", "amd64"), conn: conn}

	conn.Files["/etc/libvirt/qemu.conf"] = []byte("#migrate_tls_force = 0\nmigration_port_min = 49152\n")
	if errs := r.checkLibvirtFacts(node); len(errs) > 0 {
		t.Fatalf("shipped values: %v", errs)
	}
	conn.Files["/etc/libvirt/qemu.conf"] = []byte("migrate_tls_force = 2\n")
	errs := r.checkLibvirtFacts(node)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "/etc/libvirt/qemu.conf") || !strings.Contains(errs[0].Error(), "migrate_tls_force") {
		t.Fatalf("errors: %v", errs)
	}
	// The deployer's own line of an earlier apply, with another value, is no
	// conflict.
	conn.Files["/etc/libvirt/qemu.conf"] = []byte("migration_port_min = 50000\n")
	rec := &libvirt.Record{Keys: []libvirt.RecordedKey{{File: "/etc/libvirt/qemu.conf", Key: "migration_port_min", Written: "migration_port_min = 50000"}}}
	conn.Files[libvirt.RecordPath], _ = json.Marshal(rec)
	if errs := r.checkLibvirtFacts(node); len(errs) > 0 {
		t.Fatalf("own line: %v", errs)
	}
	delete(conn.Files, libvirt.RecordPath)
	if errs := r.checkLibvirtFacts(node); len(errs) != 1 {
		t.Fatalf("without the record: %v", errs)
	}
	// Without migration nothing is read.
	r = NewRunner(&config.DeploymentPlan{Libvirt: &config.LibvirtConfig{}}, nil)
	if errs := r.checkLibvirtFacts(node); len(errs) > 0 {
		t.Fatalf("migration off: %v", errs)
	}
}

// versionHost answers the version probes of a node.
func versionHost(libvirtVer, qemuVer string) *connector.FakeConnector {
	c := connector.NewFakeConnector()
	c.Handler = func(cmd string) (string, error, bool) {
		switch {
		case strings.Contains(cmd, "libvirtd --version"):
			return "libvirtd (libvirt) " + libvirtVer + ".0\n", nil, true
		case strings.Contains(cmd, "qemu-system-x86_64 --version"):
			return "QEMU emulator version " + qemuVer + ".1 (Debian)\n", nil, true
		}
		return "", nil, false
	}
	return c
}

// The version warning needs migration on; then it is printed once for all
// VM hosts together.
func TestVersionWarningOnlyWithMigration(t *testing.T) {
	for _, on := range []bool{false, true} {
		plan := &config.DeploymentPlan{Libvirt: &config.LibvirtConfig{}}
		if on {
			plan.Libvirt.Migration = &config.LibvirtMigration{Enabled: true}
		}
		r := NewRunner(plan, nil)
		mk := func(host, lv, q string) *target {
			return &target{node: &config.NodeConfig{Host: host, Platform: "linux"}, facts: libvirtFacts("debian", "12", "amd64"), conn: versionHost(lv, q)}
		}
		a, b := mk("a", "9.0", "7.2"), mk("b", "11.10", "10.1")
		out := captureStdout(t, func() {
			for _, tg := range []*target{a, b} {
				if err := r.libvirtVersions(tg); err != nil {
					t.Fatal(err)
				}
			}
			r.warnLibvirtVersions([]*target{a, b})
		})
		if got := strings.Contains(out, "can fail"); got != on {
			t.Errorf("migration %t: warning printed %t:\n%s", on, got, out)
		}
		if on && strings.Count(out, "can fail") != 1 {
			t.Errorf("warning not printed once:\n%s", out)
		}
		if !on && (a.libvirtVer != [2]string{} || len(a.conn.(*connector.FakeConnector).Commands) != 0) {
			t.Errorf("migration off probed the versions: %q", a.conn.(*connector.FakeConnector).Commands)
		}
	}
}

// noKVMHost has neither /dev/kvm nor a CPU with vmx or svm.
type noKVMHost struct{ *equivHost }

func (h noKVMHost) ExecuteCommand(cmd string) (string, error) {
	if strings.Contains(cmd, "test -c /dev/kvm") || strings.Contains(cmd, "/proc/cpuinfo") {
		return "no\n", nil
	}
	return h.equivHost.ExecuteCommand(cmd)
}

// /dev/kvm is warned about in the libvirt step.
func TestLibvirtStepKVMWarning(t *testing.T) {
	r := NewRunner(&config.DeploymentPlan{Libvirt: &config.LibvirtConfig{}}, nil)
	h := &equivHost{files: map[string][]byte{}, modes: map[string]os.FileMode{}, fresh: true}
	tg := &target{node: &config.NodeConfig{Host: "10.0.0.5", Platform: "linux"}, facts: libvirtFacts("debian", "12", "amd64"), conn: noKVMHost{h}}
	out := captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "[WARN] [10.0.0.5] libvirt: no /dev/kvm: VMs run with") {
		t.Fatalf("no kvm warning in:\n%s", out)
	}
	r.plan.VM = &config.VMConfig{}
	out = captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "[WARN] [10.0.0.5] libvirt: no /dev/kvm: the VM driver of Norca takes no VMs on this node") {
		t.Fatalf("no kvm warning for the vm block in:\n%s", out)
	}
}

// On a derivative of Debian or Ubuntu the table's optional package
// (libvirt-daemon-lock, which a release of it may lack) is added as
// optional and needs no candidate; host_packages that names it makes it
// the operator's, a package as any other.
func TestLibvirtPackagesOptionalOfADerivative(t *testing.T) {
	plan := &config.DeploymentPlan{Libvirt: &config.LibvirtConfig{}}
	r := NewRunner(plan, nil)
	f := libvirtFacts("debian", "7", "amd64")
	f.OSID = "lmde"
	client := &target{node: &config.NodeConfig{Host: "10.0.0.5", Platform: "linux"}, facts: f}
	sel, cands, added, optional := r.libvirtPackages(client, packageSelection(plan, client))
	if !sel.Installs("libvirt-daemon-lock") || !slices.Contains(added, "libvirt-daemon-lock") ||
		!slices.Equal(optional, []string{"libvirt-daemon-lock"}) {
		t.Fatalf("selection %+v, added %v, optional %v", sel.Packages, added, optional)
	}
	if slices.ContainsFunc(cands, func(c packages.Candidate) bool { return c.Name == "libvirt-daemon-lock" }) {
		t.Fatalf("a candidate of an optional package: %+v", cands)
	}

	plan.HostPackages = &config.HostPackages{Apt: &config.AptPackages{Install: []config.HostPackage{{Name: "libvirt-daemon-lock"}}}}
	if _, _, _, optional := r.libvirtPackages(client, packageSelection(plan, client)); len(optional) != 0 {
		t.Fatalf("host_packages names it, optional %v", optional)
	}
}
