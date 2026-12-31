// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	"github.com/bacanoo-io/norca-deployer/internal/platform/libvirt"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// probeCounter counts the tests of the libvirt record.
type probeCounter struct {
	*connector.FakeConnector
	recordTests int
}

func (c *probeCounter) FileExists(p string) (bool, error) {
	if p == libvirt.RecordPath {
		c.recordTests++
	}
	return c.FakeConnector.FileExists(p)
}

func TestProbeRecordOnEveryLinuxNode(t *testing.T) {
	plan := loadPlan(t, `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
inventory:
  masters:
    - host: 10.0.0.1
  clients:
    - host: 10.0.0.11
    - host: 10.0.0.12
      platform: windows
`)
	r := storeRunner(plan, nil)
	var ts []*target
	for i := range plan.Inventory.Masters {
		ts = append(ts, &target{node: &plan.Inventory.Masters[i], isMaster: true, conn: &probeCounter{FakeConnector: connector.NewFakeConnector()}})
	}
	for i := range plan.Inventory.Clients {
		ts = append(ts, &target{node: &plan.Inventory.Clients[i], conn: &probeCounter{FakeConnector: connector.NewFakeConnector()}})
	}
	// The client has a record.
	ts[1].conn.(*probeCounter).Files[libvirt.RecordPath] = []byte(`{"tls": true, "files": ["/etc/pki/CA/cacert.pem"]}`)
	r.probeAll(context.Background(), ts)
	for _, tg := range ts {
		if tg.err != nil {
			t.Fatalf("%s: %v", tg.node.Host, tg.err)
		}
		n := tg.conn.(*probeCounter).recordTests
		if want := map[bool]int{true: 0, false: 1}[tg.isWindows()]; n != want {
			t.Errorf("%s: %d record tests, want %d", tg.node.Host, n, want)
		}
	}
	if ts[0].libvirtRecord != nil || ts[2].libvirtRecord != nil {
		t.Error("a record for a node without one")
	}
	if rec := ts[1].libvirtRecord; rec == nil || !rec.TLS || len(rec.Files) != 1 {
		t.Fatalf("record %+v", rec)
	}
}

// installedMigHost is a Debian 12 VM host after an apply with migration
// on: the TLS files, the keys, the listener and the record are there. The
// returned original is qemu.conf before that apply.
func installedMigHost(t *testing.T) (*Runner, *target, *migHost, string) {
	t.Helper()
	r, tg, h := migStepTarget(t, libvirtFacts("debian", "12", "amd64"))
	orig := string(h.Files["/etc/libvirt/qemu.conf"])
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	if !h.record(t).TLS {
		t.Fatal("no TLS in the record after the apply")
	}
	h.Commands, h.writes = nil, nil
	return r, tg, h, orig
}

// dropBlock is the next apply without the libvirt block: the probe reads
// the record.
func dropBlock(t *testing.T, r *Runner, ts ...*target) {
	t.Helper()
	r.plan.Libvirt = nil
	r.probeAll(context.Background(), ts)
	for _, tg := range ts {
		if tg.err != nil {
			t.Fatal(tg.err)
		}
	}
}

func TestRemoveWhenBlockDropped(t *testing.T) {
	r, tg, h, orig := installedMigHost(t)
	files := slices.Clone(h.record(t).Files)
	plain := &target{node: &config.NodeConfig{Host: "10.0.0.20", Platform: "linux"}, facts: libvirtFacts("debian", "12", "amd64"),
		conn: newMigHost(nil)}
	dropBlock(t, r, tg, plain)
	out := captureStdout(t, func() {
		for _, x := range []*target{tg, plain} {
			if err := r.libvirtStep(x); err != nil {
				t.Fatal(err)
			}
		}
	})
	for _, f := range files {
		if _, ok := h.Files[f]; ok {
			t.Errorf("%s not removed", f)
		}
	}
	if got := string(h.Files["/etc/libvirt/qemu.conf"]); got != orig {
		t.Errorf("qemu.conf not restored:\n%s\nwant:\n%s", got, orig)
	}
	if _, ok := h.Files[libvirt.RecordPath]; ok {
		t.Errorf("the record stays: %+v", h.record(t))
	}
	cmds := strings.Join(h.Commands, "\n")
	if !strings.Contains(cmds, "systemctl disable --now 'libvirtd-tls.socket'") || len(h.CommandsWithPrefix("systemctl try-restart 'libvirtd.service'")) != 1 {
		t.Errorf("commands:\n%s", cmds)
	}
	for _, bad := range []string{"apt-get remove", "purge", "rm -rf /etc/libvirt", "libvirt-guests"} {
		if strings.Contains(cmds, bad) {
			t.Errorf("the removal ran %q", bad)
		}
	}
	if !strings.Contains(out, "removed") || tg.changed {
		t.Errorf("output %q, agent restart asked %t", out, tg.changed)
	}
	if n := len(plain.conn.(*migHost).Commands); n != 0 {
		t.Errorf("a node without a record got %d commands: %q", n, plain.conn.(*migHost).Commands)
	}
	// The next apply: nothing left to do.
	tg.libvirtRecord = nil
	dropBlock(t, r, tg)
	h.Commands = nil
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	if len(h.Commands) != 0 {
		t.Errorf("second run: %q", h.Commands)
	}
}

// With migration turned off and the daemon kept, a socket of the daemon
// that the daemon steps could not start starts in the removal's restart:
// one restart, the sockets first.
func TestRemovalStartsSocketsInItsRestart(t *testing.T) {
	r, tg, h, _ := installedMigHost(t)
	r.plan.Libvirt.Migration.Enabled = false
	r.probeAll(context.Background(), []*target{tg})
	if tg.err != nil {
		t.Fatal(tg.err)
	}
	h.inactive = []string{"libvirtd.socket"}
	out := captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	cmds := strings.Join(h.Commands, "\n")
	sockets := strings.Index(cmds, "systemctl start 'libvirtd.socket'")
	off := strings.Index(cmds, "systemctl disable --now 'libvirtd-tls.socket'")
	restart := strings.Index(cmds, "systemctl try-restart 'libvirtd.service'")
	if sockets < 0 || off < sockets || restart < off || len(h.inactive) != 0 {
		t.Fatalf("sockets %d, listener off %d, restart %d, inactive %q:\n%s", sockets, off, restart, h.inactive, cmds)
	}
	if n := len(h.CommandsWithPrefix("systemctl try-restart ")); n != 1 {
		t.Errorf("%d restarts", n)
	}
	if !strings.Contains(out, "(start libvirtd.socket; migration setup removed)") {
		t.Errorf("restart reason: %q", out)
	}
}

// Review Focus 4: the removal touches only what the record names. An
// adopted CA copy stays; a file of the same kind the record does not name
// stays.
func TestRemovalOnlyRecordedPaths(t *testing.T) {
	r, tg, h := migStepTarget(t, libvirtFacts("debian", "12", "amd64"))
	keep := map[string][]byte{
		"/etc/pki/qemu/server-key.pem": []byte("the operator's key"),
		libvirt.CACertPath:             []byte("an adopted CA"),
	}
	maps.Copy(h.Files, keep)
	h.Files["/etc/pki/qemu/server-cert.pem"] = []byte("written by the deployer")
	// An adopted copy the deployer rewrote later (in Files too) is its own.
	h.Files["/etc/pki/qemu/ca-cert.pem"] = []byte("adopted, then rewritten")
	rec := &libvirt.Record{Files: []string{"/etc/pki/qemu/server-cert.pem", "/etc/pki/qemu/ca-cert.pem"},
		Adopted: []string{libvirt.CACertPath, "/etc/pki/qemu/ca-cert.pem"}}
	h.Files[libvirt.RecordPath] = rec.Step().Files[0].Content
	dropBlock(t, r, tg)
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	for _, p := range rec.Files {
		if _, ok := h.Files[p]; ok {
			t.Errorf("the recorded file %s stays", p)
		}
	}
	for p, c := range keep {
		if string(h.Files[p]) != string(c) {
			t.Errorf("%s was touched", p)
		}
	}
	for _, c := range h.Commands {
		if strings.Contains(c, "server-key.pem") || strings.Contains(c, libvirt.CACertPath) {
			t.Errorf("a command names a path the removal does not own: %q", c)
		}
	}
	if _, ok := h.Files[libvirt.RecordPath]; ok {
		t.Errorf("the record stays: %+v", h.record(t))
	}
}

// A record left with CRB only stays.
func TestRemovalKeepsCRB(t *testing.T) {
	r, tg, h := migStepTarget(t, libvirtFacts("debian", "12", "amd64"))
	rec := &libvirt.Record{CRB: true, TLS: true, Peers: map[string]string{"x": "10.0.0.1"}}
	h.Files[libvirt.RecordPath] = rec.Step().Files[0].Content
	dropBlock(t, r, tg)
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	if got := h.record(t); !got.CRB || got.Removable() {
		t.Fatalf("record %+v", got)
	}
}

// busy makes vm1 run a migration job on the host.
func busy(h *migHost, on *bool) {
	next := h.Handler
	h.Handler = func(cmd string) (string, error, bool) {
		if *on {
			switch {
			case strings.Contains(cmd, " list --name"):
				return "vm1\n", nil, true
			case strings.Contains(cmd, " domjobinfo "):
				return "Job type:         Unbounded\n", nil, true
			case strings.Contains(cmd, " domstate --reason "):
				return "running (booted)\n", nil, true
			}
		}
		return next(cmd)
	}
}

// Review Focus 3: a removal while a migration runs (migration turned off)
// writes the marker and restarts nothing, stops nothing and leaves the TLS
// unit enabled; the next apply with no migration finishes it.
func TestRemovalDefersWhileMigrating(t *testing.T) {
	r, tg, h, orig := installedMigHost(t)
	migrating := true
	busy(h, &migrating)
	r.plan.Libvirt.Migration.Enabled = false
	r.probeAll(context.Background(), []*target{tg})
	out := captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	cmds := strings.Join(h.Commands, "\n")
	// The daemon step disables libvirt-guests; the TLS unit stays.
	if strings.Contains(cmds, "restart") || strings.Contains(cmds, "disable --now 'libvirtd-tls.socket'") || strings.Contains(cmds, "systemctl stop") {
		t.Fatalf("stopped or restarted during a migration:\n%s", cmds)
	}
	if _, ok := h.Files[libvirt.RestartMarker]; !ok {
		t.Fatal("no marker")
	}
	if !strings.Contains(out, "a migration runs (vm1)") {
		t.Errorf("output %q", out)
	}
	rec := h.record(t)
	if !rec.TLS || !slices.Contains(rec.Units, "libvirtd-tls.socket") {
		t.Fatalf("the listener left the record before the restart: %+v", rec)
	}
	// The TLS files stay until the restart (a post-copy recovery reads
	// them again, a socket-started daemon needs the CA); the record still
	// names them. The configuration is restored at once.
	if len(rec.Files) != 10 || len(rec.Keys) != 0 {
		t.Fatalf("record after the deferral: %+v", rec)
	}
	for _, f := range rec.Files {
		if _, ok := h.Files[f]; !ok {
			t.Errorf("%s removed while a migration runs", f)
		}
	}
	if got := string(h.Files["/etc/libvirt/qemu.conf"]); got != orig {
		t.Errorf("qemu.conf not restored at once:\n%s", got)
	}
	// The firewall keeps the host's migration rules meanwhile.
	if extras := r.libvirtFirewallExtras(tg); len(extras) != 2 {
		t.Errorf("firewall extras during the deferral: %v", extras)
	}

	// The next apply, the migration over.
	migrating = false
	h.Commands = nil
	r.probeAll(context.Background(), []*target{tg})
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	cmds = strings.Join(h.Commands, "\n")
	if !strings.Contains(cmds, "systemctl disable --now 'libvirtd-tls.socket'") || len(h.CommandsWithPrefix("systemctl try-restart ")) != 1 {
		t.Fatalf("commands:\n%s", cmds)
	}
	if i, j := strings.Index(cmds, "systemctl disable --now"), strings.Index(cmds, "systemctl try-restart"); i > j {
		t.Errorf("the listener stops after the restart:\n%s", cmds)
	}
	for _, f := range rec.Files {
		if _, ok := h.Files[f]; ok {
			t.Errorf("%s not removed by the completing run", f)
		}
	}
	if extras := r.libvirtFirewallExtras(tg); extras != nil {
		t.Errorf("firewall extras after the removal: %v", extras)
	}
	if _, ok := h.Files[libvirt.RestartMarker]; ok {
		t.Error("the marker stays")
	}
	if _, ok := h.Files[libvirt.RecordPath]; ok {
		t.Errorf("the record stays: %+v", h.record(t))
	}
	if got := string(h.Files["/etc/libvirt/qemu.conf"]); got != orig {
		t.Errorf("qemu.conf:\n%s", got)
	}
}

// A line the operator changed after the deployer set it stays, with a
// warning.
func TestRemovalWarnsChangedLine(t *testing.T) {
	r, tg, h, _ := installedMigHost(t)
	h.Files["/etc/libvirt/qemu.conf"] = []byte(strings.Replace(string(h.Files["/etc/libvirt/qemu.conf"]), "migrate_tls_force = 1", "migrate_tls_force = 0 # mine", 1))
	dropBlock(t, r, tg)
	out := captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "[WARN] [10.0.0.11] libvirt: /etc/libvirt/qemu.conf: migrate_tls_force was changed") {
		t.Errorf("output %q", out)
	}
	if !strings.Contains(string(h.Files["/etc/libvirt/qemu.conf"]), "migrate_tls_force = 0 # mine") {
		t.Error("the operator's line was changed")
	}
	// The warning is given once: the next apply is silent.
	dropBlock(t, r, tg)
	h.Commands = nil
	out = captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	if out != "" || len(h.Commands) != 0 {
		t.Errorf("second run: output %q, commands %q", out, h.Commands)
	}
}

// A record that cannot be read fails the node in the probe and tells the
// operator what to do.
func TestCorruptRecordProbe(t *testing.T) {
	conn := connector.NewFakeConnector()
	conn.Files[libvirt.RecordPath] = []byte("{not json")
	tg := &target{node: &config.NodeConfig{Host: "10.0.0.5", Platform: "linux"}, conn: conn}
	err := probeLibvirtRecord(tg)
	if err == nil || !strings.Contains(err.Error(), "fix it, or remove "+libvirt.RecordPath+" after removing by hand what the deployer set up for libvirt") {
		t.Fatalf("error %v", err)
	}
}

// Review Focus 3, firewall: while a removal waits for a running migration
// (its record has the listener), the host keeps its migration rules from
// its recorded peers, and each peer keeps the host's address among its
// sources; once the removal is done, they go.
func TestFirewallKeptWhileRemovalDeferred(t *testing.T) {
	plan := loadPlan(t, migrationPlanStatic)
	plan.Libvirt.Hosts = []string{"vm-02", "10.0.0.13"} // vm-01 leaves
	r := storeRunner(plan, nil)
	ts := migTargets(plan, nil)
	for _, tg := range ts {
		tg.facts = libvirtFacts("debian", "12", "amd64")
	}
	vm01 := ts[1]
	pending := &libvirt.Record{TLS: true, Units: []string{"libvirtd-tls.socket"}, Address: "10.0.0.11", Ports: []int{50000, 50063},
		Peers: map[string]string{"vm-02": "10.1.0.12", "10.0.0.13": "10.0.0.13"}}
	vm01.conn.(*migHost).Files[libvirt.RecordPath] = pending.Step().Files[0].Content
	r.probeAll(context.Background(), ts)
	if err := r.resolveMigrationAddresses(ts); err != nil {
		t.Fatal(err)
	}
	want := []firewall.Extra{
		{Port: "16514", Proto: "tcp", Sources: []string{"10.0.0.13/32", "10.1.0.12/32"}},
		{Port: "50000:50063", Proto: "tcp", Sources: []string{"10.0.0.13/32", "10.1.0.12/32"}},
	}
	if got := r.libvirtFirewallExtras(vm01); !slices.EqualFunc(got, want, extraEqual) {
		t.Fatalf("the leaving host: %v", got)
	}
	// With the recorded cidrs the leaving host keeps them, not peer /32s.
	withCIDRs := *pending
	withCIDRs.CIDRs = []string{"10.30.0.0/24"}
	vm01.libvirtRecord = &withCIDRs
	if got := r.libvirtFirewallExtras(vm01); len(got) != 2 || !slices.Equal(got[0].Sources, withCIDRs.CIDRs) || !slices.Equal(got[1].Sources, withCIDRs.CIDRs) {
		t.Fatalf("the leaving host with cidrs: %v", got)
	}
	vm01.libvirtRecord = pending
	// vm-02 allows 10.0.0.13 (a VM host) and the leaving 10.0.0.11.
	if got := r.libvirtFirewallExtras(ts[2]); len(got) != 2 || !slices.Contains(got[0].Sources, "10.0.0.11/32") || !slices.Contains(got[0].Sources, "10.0.0.13/32") {
		t.Fatalf("a peer: %v", got)
	}
	// The removal done (the record gone): no rules on the host, and the
	// next apply's peers no longer allow it.
	vm01.libvirtRecord = nil
	if got := r.libvirtFirewallExtras(vm01); got != nil {
		t.Fatalf("the host after the removal: %v", got)
	}
	delete(vm01.conn.(*migHost).Files, libvirt.RecordPath)
	r.probeAll(context.Background(), ts)
	if err := r.resolveMigrationAddresses(ts); err != nil {
		t.Fatal(err)
	}
	if got := r.libvirtFirewallExtras(ts[2]); len(got) != 2 || slices.Contains(got[0].Sources, "10.0.0.11/32") {
		t.Fatalf("a peer after the removal: %v", got)
	}
}

func TestDecommissionRemovesLibvirtBeforeStateDir(t *testing.T) {
	plan := loadPlan(t, migrationPlanStatic)
	paths := storage.ResolveNodePaths(&plan.Inventory.Clients[0], plan)
	p, err := libvirt.ProfileFor(libvirtFacts("debian", "12", "amd64"))
	if err != nil {
		t.Fatal(err)
	}
	frag, _ := libvirt.UninstallScript(p, &libvirt.Record{Files: []string{"/etc/pki/qemu/server-key.pem"}, Units: []string{p.TLSUnit}, TLS: true}, nil, "vm-01")
	if frag == "" {
		t.Fatal("no fragment")
	}
	script := linuxUninstallScript(paths, false, frag, nil)
	i, j := strings.Index(script, frag), strings.Index(script, deployerDirCleanup(nil))
	if i < 0 || j < 0 || i > j {
		t.Fatalf("fragment at %d, state dir removal at %d:\n%s", i, j, script)
	}
	if s := linuxUninstallScript(paths, false, "", nil); strings.Contains(s, "libvirt") {
		t.Errorf("a script without a record has libvirt:\n%s", s)
	}
}

// The decommission reads the record and runs the fragment; without a record
// nothing of libvirt.
func TestDecommissionLibvirtFragment(t *testing.T) {
	h := newMigHost(nil)
	var err error
	if frag, err := (&Runner{}).libvirtUninstallFragment(h, libvirtFacts("debian", "12", "amd64"), "10.0.0.20"); err != nil || frag != "" {
		t.Fatalf("without a record: %q, %v", frag, err)
	}
	h.Files["/etc/libvirt/qemu.conf"] = []byte("migrate_tls_force = 1\n")
	rec := &libvirt.Record{TLS: true, Keys: []libvirt.RecordedKey{{File: "/etc/libvirt/qemu.conf", Key: "migrate_tls_force", Written: "migrate_tls_force = 1"}}}
	h.Files[libvirt.RecordPath] = rec.Step().Files[0].Content
	var frag string
	out := captureStdout(t, func() {
		frag, err = (&Runner{}).libvirtUninstallFragment(h, libvirtFacts("debian", "12", "amd64"), "10.0.0.20")
	})
	if err != nil || !strings.Contains(frag, "printf '%s' '' >'/etc/libvirt/qemu.conf'") {
		t.Fatalf("fragment %q, %v, output %q", frag, err, out)
	}
}

// On Alpine the removal takes the --listen token out, keeps the other
// options and restarts libvirtd; no systemd command.
func TestRemoveOpenRC(t *testing.T) {
	r, tg, h := migStepTarget(t, libvirtFacts("alpine", "3.22", "amd64"))
	h.Files[libvirt.ConfDLibvirtd] = []byte("LIBVIRTD_OPTS=\"--verbose\"\nrc_need=\"virtlogd\"\n")
	orig := string(h.Files[libvirt.ConfDLibvirtd])
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(string(h.Files[libvirt.ConfDLibvirtd]), "--verbose --listen") {
		t.Fatalf("conf.d after the apply:\n%s", h.Files[libvirt.ConfDLibvirtd])
	}
	h.Commands = nil
	dropBlock(t, r, tg)
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	if got := string(h.Files[libvirt.ConfDLibvirtd]); got != orig {
		t.Errorf("conf.d:\n%s\nwant:\n%s", got, orig)
	}
	cmds := strings.Join(h.Commands, "\n")
	if strings.Contains(cmds, "systemctl") || !strings.Contains(cmds, "rc-service --ifstarted 'libvirtd' restart") {
		t.Errorf("commands:\n%s", cmds)
	}
	if _, ok := h.Files[libvirt.RecordPath]; ok {
		t.Errorf("the record stays: %+v", h.record(t))
	}
}

// The removal finishes on a node whose daemon unit is gone (the package
// removed by hand): it restarts the daemon only if it runs, as the
// uninstall script does, so "Unit not found" leaves no marker and no
// record that block every later apply (doc/errors.md 6.2).
func TestRemovalFinishesWithoutTheDaemonUnit(t *testing.T) {
	r, tg, h, _ := installedMigHost(t)
	h.Failures["systemctl restart "] = errors.New("Failed to restart libvirtd.service: Unit libvirtd.service not found.")
	dropBlock(t, r, tg)
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	if _, ok := h.Files[libvirt.RecordPath]; ok {
		t.Errorf("the record stays")
	}
	if _, ok := h.Files[libvirt.RestartMarker]; ok {
		t.Errorf("the restart marker stays")
	}
	if n := len(h.CommandsWithPrefix("systemctl try-restart 'libvirtd.service'")); n != 1 {
		t.Errorf("%d try-restarts:\n%s", n, strings.Join(h.Commands, "\n"))
	}
}
