// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/libvirt"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const (
	qemuConfPath = "/etc/libvirt/qemu.conf"
	// alpineQEMUConf is qemu.conf as the package of Alpine ships the two keys.
	alpineQEMUConf = "# qemu.conf\n#user = \"root\"\n#group = \"root\"\n#migrate_tls_force = 0\n"
	// alpineRestart restarts libvirtd on Alpine.
	alpineRestart = "rc-service 'libvirtd' restart"
)

// alpineHost is an Alpine VM host with the packages of libvirt, without migration.
func alpineHost(t *testing.T) (*Runner, *target, *migHost) {
	t.Helper()
	r, tg, h := migStepTarget(t, libvirtFacts("alpine", "3.22", "amd64"))
	r.plan.Libvirt.Migration.Enabled = false
	h.Files[qemuConfPath] = []byte(alpineQEMUConf)
	h.Responses["timeout 20 libvirtd --version"] = "libvirtd (libvirt) 11.3.0\n"
	h.Responses["timeout 20 /usr/bin/qemu-system-x86_64 --version"] = "QEMU emulator version 10.0.0\n"
	return r, tg, h
}

// applyLibvirt is the libvirt part of one apply: the probe, the preflight and the step.
func applyLibvirt(t *testing.T, r *Runner, tg *target) (string, error) {
	t.Helper()
	r.probeAll(context.Background(), []*target{tg})
	if tg.err != nil {
		t.Fatal(tg.err)
	}
	var err error
	out := captureStdout(t, func() {
		if err = errors.Join(r.checkLibvirtFacts(tg)...); err == nil {
			err = r.libvirtStep(tg)
		}
	})
	return out, err
}

func mustApplyLibvirt(t *testing.T, r *Runner, tg *target) string {
	t.Helper()
	out, err := applyLibvirt(t, r, tg)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// quietApply is an apply that must write nothing and restart nothing.
func quietApply(t *testing.T, r *Runner, tg *target, h *migHost) {
	t.Helper()
	h.writes, h.Commands, h.done = nil, nil, true
	out := mustApplyLibvirt(t, r, tg)
	if n := countCommands(h, "restart"); len(h.writes) != 0 || n != 0 || out != "" {
		t.Errorf("another apply: writes %q, %d restarts, output %q", h.writes, n, out)
	}
	h.done = false
}

func countCommands(h *migHost, part string) int {
	n := 0
	for _, c := range h.Commands {
		if strings.Contains(c, part) {
			n++
		}
	}
	return n
}

// hasQEMUUser says whether QEMU has the user of the deployer in qemu.conf.
func hasQEMUUser(h *migHost) bool {
	conf := string(h.Files[qemuConfPath])
	return strings.Count(conf, "\nuser = \"qemu\"\n") == 1 && strings.Count(conf, "\ngroup = \"qemu\"\n") == 1
}

func TestAlpine_QEMUUser(t *testing.T) {
	r, tg, h := alpineHost(t)
	out := mustApplyLibvirt(t, r, tg)
	if want := alpineQEMUConf + "\n" + libvirt.Marker + "\nuser = \"qemu\"\ngroup = \"qemu\"\n"; string(h.Files[qemuConfPath]) != want {
		t.Errorf("qemu.conf:\n%s\nwant:\n%s", h.Files[qemuConfPath], want)
	}
	if h.Modes[qemuConfPath].Perm() != 0o600 {
		t.Errorf("mode %o", h.Modes[qemuConfPath])
	}
	if n := countCommands(h, alpineRestart); n != 1 || !strings.Contains(out, "libvirtd restarted (QEMU runs as the user qemu)") {
		t.Errorf("%d restarts, output %q", n, out)
	}
	if tg.changed {
		t.Error("the agent restarts for the user of QEMU")
	}
	// The record names the lines before they are written, and nothing of a migration.
	if i, j := slices.Index(h.writes, libvirt.RecordPath), slices.Index(h.writes, qemuConfPath); i < 0 || i > j {
		t.Errorf("record at %d, qemu.conf at %d: %q", i, j, h.writes)
	}
	if rec := h.record(t); len(rec.Keys) != 2 || rec.TLS || len(rec.Files)+len(rec.Tokens)+len(rec.Units) != 0 {
		t.Errorf("record %+v", rec)
	}
	if _, ok := h.Files[libvirt.RestartMarker]; ok {
		t.Error("the restart marker stays")
	}
}

func TestAlpine_QEMUUserSecondApply(t *testing.T) {
	r, tg, h := alpineHost(t)
	mustApplyLibvirt(t, r, tg)
	conf, rec := string(h.Files[qemuConfPath]), h.record(t)
	for range 2 {
		quietApply(t, r, tg, h)
	}
	if string(h.Files[qemuConfPath]) != conf || !slices.Equal(h.record(t).Keys, rec.Keys) {
		t.Errorf("qemu.conf:\n%s\nrecord %+v", h.Files[qemuConfPath], h.record(t))
	}
}

// Another value is the choice of the operator: the node is refused before any change, with
// and without migration.
func TestAlpine_QEMUUserOfTheOperator(t *testing.T) {
	for _, line := range []string{`user = "vmuser"`, `group = "kvm"`, "user = \"qemu\"\nuser = \"vmuser\""} {
		for _, migration := range []bool{false, true} {
			r, tg, h := alpineHost(t)
			r.plan.Libvirt.Migration.Enabled = migration
			h.Files[qemuConfPath] = []byte(line + "\n")
			// The preflight, which runs before the packages are installed.
			err := errors.Join(r.checkLibvirtFacts(tg)...)
			key, _, _ := strings.Cut(line, " ")
			if err == nil || !strings.Contains(err.Error(), qemuConfPath+": "+key+" is set ") || !strings.Contains(err.Error(), `to "qemu"`) {
				t.Errorf("%q, migration %t: error %v", line, migration, err)
			}
			if string(h.Files[qemuConfPath]) != line+"\n" || len(h.writes) != 0 {
				t.Errorf("%q, migration %t: writes %q, qemu.conf:\n%s", line, migration, h.writes, h.Files[qemuConfPath])
			}
		}
	}
}

// The text of a refusal says why the deployer does not go on with the value, and what to do.
// The package has the two keys only as comments, so an active root is the choice of the
// operator too.
func TestAlpine_QEMUUserSaysWhy(t *testing.T) {
	const (
		cure  = "take the active lines of user and group out of the file, and the deployer sets both to \"qemu\""
		other = "an account that is not the one of the QEMU package can lack the rights to /dev/kvm and to the keys of a live migration; "
	)
	for conf, want := range map[string]string{
		"user = \"nobody\"\n":                 `user is set to "nobody": ` + other + cure,
		"user = \"qemu\"\ngroup = \"kvm\"\n":  `group is set to "kvm": ` + other + cure,
		"user = \"root\"\ngroup = \"root\"\n": `user is set to "root": a guest that breaks out of its VM is then root on this node; ` + cure,
		"group = 'root'\n":                    `group is set to 'root': a guest that breaks out of its VM then has the rights of the group root on this node; ` + cure,
		"user = \"+0\"\n":                     `user is set to "+0": a guest that breaks out of its VM is then root on this node; ` + cure,
	} {
		for _, migration := range []bool{false, true} {
			r, tg, h := alpineHost(t)
			r.plan.Libvirt.Migration.Enabled = migration
			h.Files[qemuConfPath] = []byte(conf)
			preflight := errors.Join(r.checkLibvirtFacts(tg)...)
			// The step alone: the file can change after the preflight.
			var step error
			captureStdout(t, func() { step = r.libvirtStep(tg) })
			for _, err := range []error{preflight, step} {
				if err == nil || err.Error() != "libvirt: "+qemuConfPath+": "+want {
					t.Errorf("%q, migration %t: error %v", conf, migration, err)
				}
			}
			if string(h.Files[qemuConfPath]) != conf || len(h.writes) != 0 || countCommands(h, " restart") != 0 {
				t.Errorf("%q, migration %t: writes %q, qemu.conf:\n%s", conf, migration, h.writes, h.Files[qemuConfPath])
			}
			// Without the lines the deployer sets its own.
			h.Files[qemuConfPath] = []byte(alpineQEMUConf)
			mustApplyLibvirt(t, r, tg)
			if !hasQEMUUser(h) {
				t.Errorf("qemu.conf:\n%s", h.Files[qemuConfPath])
			}
		}
	}
}

// The value of the deployer that the operator set is the operator's: nothing is written, no
// record names it, and it stays when the block goes.
func TestAlpine_QEMUUserSetAlready(t *testing.T) {
	r, tg, h := alpineHost(t)
	const conf = "user = 'qemu' # ours\ngroup = \"qemu\"\n"
	h.Files[qemuConfPath] = []byte(conf)
	quietApply(t, r, tg, h)
	if _, ok := h.Files[libvirt.RecordPath]; ok {
		t.Errorf("record %+v", h.record(t))
	}
	r.plan.Libvirt = nil
	quietApply(t, r, tg, h)
	if string(h.Files[qemuConfPath]) != conf {
		t.Errorf("qemu.conf:\n%s", h.Files[qemuConfPath])
	}
}

func TestAlpine_QEMUUserPreview(t *testing.T) {
	r, tg, h := alpineHost(t)
	h.done = true
	preview := func() []string {
		t.Helper()
		p := connector.Preview(h)
		p.Unlist(cliStateDir, libvirt.RecordPath)
		tg.conn = p
		defer func() { tg.conn = h }()
		h.Commands, h.writes = nil, nil
		captureStdout(t, func() {
			if err := errors.Join(r.checkLibvirtFacts(tg)...); err != nil {
				t.Fatal(err)
			}
			if err := r.libvirtStep(tg); err != nil {
				t.Fatal(err)
			}
		})
		if len(h.writes) != 0 || countCommands(h, "restart") != 0 || countCommands(h, "virsh") != 0 {
			t.Errorf("the preview wrote %q and ran %q", h.writes, h.Commands)
		}
		return changesOf(p)
	}
	got := preview()
	if len(got) != 2 || got[0] != "update: "+qemuConfPath || !strings.HasPrefix(got[1], "run: libvirt: libvirtd restart (QEMU runs as the user qemu)") {
		t.Errorf("changes %q", got)
	}
	if string(h.Files[qemuConfPath]) != alpineQEMUConf {
		t.Errorf("qemu.conf:\n%s", h.Files[qemuConfPath])
	}
	mustApplyLibvirt(t, r, tg)
	h.done = true
	if got := preview(); len(got) != 0 {
		t.Errorf("after the apply: %q", got)
	}
}

// What the deployer wrote goes with the block, with the daemon and with the node.
func TestAlpine_QEMUUserRemoved(t *testing.T) {
	for name, change := range map[string]func(*config.LibvirtConfig) *config.LibvirtConfig{
		"no block":    func(*config.LibvirtConfig) *config.LibvirtConfig { return nil },
		"no daemon":   func(c *config.LibvirtConfig) *config.LibvirtConfig { c.Daemon = new(false); return c },
		"other hosts": func(c *config.LibvirtConfig) *config.LibvirtConfig { c.Hosts = []string{"vm-02"}; return c },
	} {
		t.Run(name, func(t *testing.T) {
			r, tg, h := alpineHost(t)
			mustApplyLibvirt(t, r, tg)
			if !hasQEMUUser(h) {
				t.Fatalf("qemu.conf:\n%s", h.Files[qemuConfPath])
			}
			r.plan.Libvirt = change(r.plan.Libvirt)
			h.Commands = nil
			out := mustApplyLibvirt(t, r, tg)
			if string(h.Files[qemuConfPath]) != alpineQEMUConf {
				t.Errorf("qemu.conf:\n%s\nwant:\n%s", h.Files[qemuConfPath], alpineQEMUConf)
			}
			if n := countCommands(h, "rc-service --ifstarted 'libvirtd' restart"); n != 1 || countCommands(h, "systemctl") != 0 {
				t.Errorf("%d restarts: %q", n, h.Commands)
			}
			if !strings.Contains(out, "libvirt: the user of QEMU removed") || strings.Contains(out, "migration") {
				t.Errorf("output %q", out)
			}
			if _, ok := h.Files[libvirt.RecordPath]; ok {
				t.Errorf("the record stays: %+v", h.record(t))
			}
			quietApply(t, r, tg, h)
		})
	}
}

// A removal whose restart waits for a migration, or that is cut off before it, is finished
// by the next apply. Until then QEMU has the user that the file does not name any more.
func TestAlpine_QEMUUserRemovedLater(t *testing.T) {
	for _, name := range []string{"a migration runs", "cut off after qemu.conf", "cut off after the record"} {
		t.Run(name, func(t *testing.T) {
			r, tg, h := alpineHost(t)
			mustApplyLibvirt(t, r, tg)
			r.plan.Libvirt = nil
			h.Commands = nil
			if name == "a migration runs" {
				h.busy = true
				mustApplyLibvirt(t, r, tg)
			} else {
				last := map[string]string{"cut off after qemu.conf": qemuConfPath, "cut off after the record": libvirt.RecordPath}[name]
				wrote := false
				h.fail = func(dest string, _ int) bool {
					failed := wrote
					wrote = wrote || dest == last
					return failed
				}
				if _, err := applyLibvirt(t, r, tg); err == nil {
					t.Fatal("the apply was not cut off")
				}
			}
			if string(h.Files[qemuConfPath]) != alpineQEMUConf || countCommands(h, " restart") != 0 {
				t.Fatalf("commands %q, qemu.conf:\n%s", h.Commands, h.Files[qemuConfPath])
			}
			h.busy, h.fail, h.Commands = false, nil, nil
			mustApplyLibvirt(t, r, tg)
			if n := countCommands(h, " restart"); n != 1 {
				t.Errorf("%d restarts: %q", n, h.Commands)
			}
			for _, p := range []string{libvirt.RecordPath, libvirt.RestartMarker} {
				if _, ok := h.Files[p]; ok {
					t.Errorf("%s stays", p)
				}
			}
			quietApply(t, r, tg, h)
		})
	}
}

// The uninstall script of a node takes the lines out too.
func TestAlpine_QEMUUserUninstalled(t *testing.T) {
	r, tg, h := alpineHost(t)
	mustApplyLibvirt(t, r, tg)
	script, err := r.libvirtUninstallFragment(h, tg.facts, "10.0.0.11")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(script, "printf '%s' '"+alpineQEMUConf+"' >'"+qemuConfPath+"'") ||
		!strings.Contains(script, "rc-service --ifstarted 'libvirtd' restart") || strings.Contains(script, "migration") {
		t.Errorf("script:\n%s", script)
	}
}

// forgetQEMUUser takes the user out of qemu.conf and of the record, as on a machine that an
// earlier deployer set up, and returns the record.
func forgetQEMUUser(t *testing.T, h *migHost) *libvirt.Record {
	t.Helper()
	rec := h.record(t)
	var user []libvirt.RecordedKey
	rec.Keys = slices.DeleteFunc(rec.Keys, func(k libvirt.RecordedKey) bool {
		if k.Key == "user" || k.Key == "group" {
			user = append(user, k)
			return true
		}
		return false
	})
	if len(user) != 2 {
		t.Fatalf("lines of the user in the record: %+v", user)
	}
	h.Files[qemuConfPath], _ = libvirt.RestoreKeys(h.Files[qemuConfPath], user)
	h.Files[libvirt.RecordPath] = rec.Step().Files[0].Content
	if strings.Contains(string(h.Files[qemuConfPath]), "\nuser") {
		t.Fatalf("qemu.conf:\n%s", h.Files[qemuConfPath])
	}
	return rec
}

// A machine that has migration since before the deployer set the user: the next apply adds
// the two lines and restarts once.
func TestAlpine_QEMUUserWithMigrationBefore(t *testing.T) {
	r, tg, h := alpineHost(t)
	r.plan.Libvirt.Migration.Enabled = true
	mustApplyLibvirt(t, r, tg)
	rec := forgetQEMUUser(t, h)
	h.writes, h.Commands, h.done = nil, nil, true
	mustApplyLibvirt(t, r, tg)
	if n := countCommands(h, alpineRestart); !hasQEMUUser(h) || n != 1 {
		t.Errorf("%d restarts, qemu.conf:\n%s", n, h.Files[qemuConfPath])
	}
	for _, p := range h.writes {
		if p != libvirt.RecordPath && p != libvirt.RestartMarker && p != qemuConfPath {
			t.Errorf("%s was written", p)
		}
	}
	if got := h.record(t); len(got.Keys) != len(rec.Keys)+2 || !slices.Equal(got.Files, rec.Files) || !got.TLS {
		t.Errorf("record %+v", got)
	}
	quietApply(t, r, tg, h)
}

// The same machine, and the plan turns migration off: the user comes and the migration goes
// with one restart.
func TestAlpine_QEMUUserWhenMigrationGoes(t *testing.T) {
	r, tg, h := alpineHost(t)
	r.plan.Libvirt.Migration.Enabled = true
	mustApplyLibvirt(t, r, tg)
	forgetQEMUUser(t, h)
	r.plan.Libvirt.Migration.Enabled = false
	h.Commands = nil
	mustApplyLibvirt(t, r, tg)
	if n := countCommands(h, " restart"); !hasQEMUUser(h) || n != 1 {
		t.Errorf("%d restarts, qemu.conf:\n%s", n, h.Files[qemuConfPath])
	}
	if rec := h.record(t); len(rec.Keys) != 2 || rec.TLS || len(rec.Files) != 0 {
		t.Errorf("record %+v", rec)
	}
	quietApply(t, r, tg, h)
}

// The first apply with migration sets the user and the migration up with one restart. When
// migration goes, the user stays.
func TestAlpine_QEMUUserStaysWithoutMigration(t *testing.T) {
	r, tg, h := alpineHost(t)
	r.plan.Libvirt.Migration.Enabled = true
	mustApplyLibvirt(t, r, tg)
	if n := countCommands(h, alpineRestart); !hasQEMUUser(h) || n != 1 {
		t.Errorf("first apply: %d restarts, qemu.conf:\n%s", n, h.Files[qemuConfPath])
	}

	r.plan.Libvirt.Migration.Enabled = false
	h.Commands, h.done = nil, true
	out := mustApplyLibvirt(t, r, tg)
	if conf := string(h.Files[qemuConfPath]); !hasQEMUUser(h) || strings.Contains(conf, "\nmigrat") {
		t.Errorf("qemu.conf:\n%s", conf)
	}
	if n := countCommands(h, " restart"); n != 1 || !strings.Contains(out, "libvirt: the migration setup removed") {
		t.Errorf("%d restarts, output %q", n, out)
	}
	if rec := h.record(t); len(rec.Keys) != 2 || rec.TLS || len(rec.Files)+len(rec.Tokens)+len(rec.Adopted)+len(rec.Peers) != 0 {
		t.Errorf("record %+v", rec)
	}
	quietApply(t, r, tg, h)

	r.plan.Libvirt = nil
	mustApplyLibvirt(t, r, tg)
	if string(h.Files[qemuConfPath]) != alpineQEMUConf {
		t.Errorf("qemu.conf without the block:\n%s", h.Files[qemuConfPath])
	}
}

// libvirtd does not start with a user or a group that the node does not have, so the file
// stays as it is.
func TestAlpine_QEMUUserMissing(t *testing.T) {
	for name, want := range map[string]string{"user": "the user qemu", "group": "the group qemu", "user group": "the user qemu and the group qemu"} {
		t.Run(name, func(t *testing.T) {
			r, tg, h := alpineHost(t)
			h.noAccount = strings.Fields(name)
			_, err := applyLibvirt(t, r, tg)
			if err == nil || !strings.Contains(err.Error(), "the node does not have "+want+",") {
				t.Errorf("error %v", err)
			}
			if string(h.Files[qemuConfPath]) != alpineQEMUConf || len(h.writes) != 0 || countCommands(h, alpineRestart) != 0 {
				t.Errorf("writes %q, commands %q", h.writes, h.Commands)
			}
			// They are there now.
			h.noAccount = nil
			mustApplyLibvirt(t, r, tg)
			if !hasQEMUUser(h) {
				t.Errorf("qemu.conf:\n%s", h.Files[qemuConfPath])
			}
		})
	}
	// An answer that is none is an error too.
	r, tg, h := alpineHost(t)
	h.noAccount = []string{"answer"}
	if _, err := applyLibvirt(t, r, tg); err == nil || len(h.writes) != 0 {
		t.Errorf("no answer: error %v, writes %q", err, h.writes)
	}
}

// The user comes with the packages of the run: a preview does not take it for missing.
func TestAlpine_QEMUUserPreviewBeforePackages(t *testing.T) {
	r, tg, h := alpineHost(t)
	h.noAccount = []string{"user", "group"}
	h.Responses["echo 'norca yes'"] = "norca yes\n"
	run := func(change string) ([]string, error) {
		p := connector.Preview(h)
		tg.conn = p
		if change != "" {
			p.Record(connector.NodeChange{Kind: connector.ChangeRun, What: change})
		}
		var err error
		captureStdout(t, func() { err = r.libvirtStep(tg) })
		return changesOf(p), err
	}
	if _, err := run(""); err == nil || !strings.Contains(err.Error(), "the node does not have the user qemu") {
		t.Errorf("no package comes: %v", err)
	}
	got, err := run("package qemu-system-x86_64 10.0 is installed")
	if err != nil || !slices.Contains(got, "update: "+qemuConfPath) {
		t.Errorf("with its package: %q, %v", got, err)
	}
	got, err = run("script accounts")
	if err != nil || !slices.ContainsFunc(got, func(c string) bool {
		return strings.Contains(c, "the user qemu") && strings.HasSuffix(c, "[depends on: script accounts]")
	}) {
		t.Errorf("with a script: %q, %v", got, err)
	}
}

// The restart waits for a migration that runs, and the next apply does it.
func TestAlpine_QEMUUserWaitsForMigration(t *testing.T) {
	r, tg, h := alpineHost(t)
	h.busy = true
	out := mustApplyLibvirt(t, r, tg)
	if !hasQEMUUser(h) || countCommands(h, alpineRestart) != 0 || !strings.Contains(out, "a migration runs (vm1)") {
		t.Errorf("commands %q, output %q", h.Commands, out)
	}
	h.busy, h.writes, h.Commands = false, nil, nil
	mustApplyLibvirt(t, r, tg)
	if n := countCommands(h, alpineRestart); n != 1 || slices.Contains(h.writes, qemuConfPath) {
		t.Errorf("%d restarts, writes %q", n, h.writes)
	}
	quietApply(t, r, tg, h)
}

// An apply that is cut off after it wrote the file, and before the restart, leaves the
// restart to the next one. Otherwise QEMU would go on as root, and nothing would say so.
func TestAlpine_QEMUUserCutOff(t *testing.T) {
	r, tg, h := alpineHost(t)
	wrote := false
	h.fail = func(dest string, _ int) bool {
		failed := wrote
		wrote = wrote || dest == qemuConfPath
		return failed
	}
	if _, err := applyLibvirt(t, r, tg); err == nil || !hasQEMUUser(h) || countCommands(h, alpineRestart) != 0 {
		t.Fatalf("error %v, commands %q, qemu.conf:\n%s", err, h.Commands, h.Files[qemuConfPath])
	}
	h.fail, h.Commands = nil, nil
	mustApplyLibvirt(t, r, tg)
	if n := countCommands(h, alpineRestart); n != 1 {
		t.Errorf("%d restarts: %q", n, h.Commands)
	}
	quietApply(t, r, tg, h)
}

// A VM that runs keeps the user with which it was started.
func TestAlpine_QEMUUserRunningVMs(t *testing.T) {
	r, tg, h := alpineHost(t)
	h.asRoot = []string{"vm1", "vm 2"}
	out := mustApplyLibvirt(t, r, tg)
	const want = "[WARN] [10.0.0.11] libvirt: QEMU still runs as root for vm1, vm 2: a VM keeps its user until it is stopped and started again\n"
	if !strings.Contains(out, want) {
		t.Errorf("output %q", out)
	}
	tg.conn = connector.Preview(h)
	if out = captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	}); !strings.Contains(out, want) {
		t.Errorf("preview: %q", out)
	}
}

// Without the group kvm QEMU cannot open /dev/kvm as its user. An apply and a plan say it.
func TestAlpine_QEMUUserNotInKVM(t *testing.T) {
	r, tg, h := alpineHost(t)
	h.Responses["timeout 20 id -nG 'qemu'"] = "qemu\n"
	h.Responses["timeout 20 stat -c '%a %G' /dev/kvm"] = "660 kvm\n"
	const want = "[WARN] [10.0.0.11] libvirt: the user qemu is not in the group kvm, "
	if out := mustApplyLibvirt(t, r, tg); strings.Count(out, want) != 1 || !hasQEMUUser(h) {
		t.Errorf("output %q", out)
	}
	tg.conn = connector.Preview(h)
	if out := captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	}); strings.Count(out, want) != 1 {
		t.Errorf("preview: %q", out)
	}
}

// On the other families the package sets the user, so the deployer asks nothing and leaves
// the file alone, whatever it says.
func TestDebian_NoQEMUUser(t *testing.T) {
	for _, facts := range [][2]string{{"debian", "12"}, {"ubuntu", "24.04"}, {"rocky", "9.6"}} {
		r, tg, h := migStepTarget(t, libvirtFacts(facts[0], facts[1], "amd64"))
		conf := "user = \"root\"\ngroup = \"kvm\"\n"
		h.Files[qemuConfPath] = []byte(conf)
		r.plan.Libvirt.Migration.Enabled = false
		h.noAccount, h.asRoot = []string{"user", "group"}, []string{"vm1"}
		out := mustApplyLibvirt(t, r, tg)
		if string(h.Files[qemuConfPath]) != conf || len(h.writes) != 0 || countCommands(h, "systemctl restart") != 0 || strings.Contains(out, "root") {
			t.Errorf("%s: writes %q, output %q", facts[0], h.writes, out)
		}
		r.plan.Libvirt.Migration.Enabled = true
		mustApplyLibvirt(t, r, tg)
		if got := string(h.Files[qemuConfPath]); !strings.HasPrefix(got, conf) || strings.Contains(got, `"qemu"`) {
			t.Errorf("%s with migration:\n%s", facts[0], got)
		}
	}
}
