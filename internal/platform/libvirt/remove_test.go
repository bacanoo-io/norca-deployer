// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
)

// stepsText is every path, check and script of the steps, for a search.
func stepsText(steps []step.Step) string {
	var b strings.Builder
	for _, s := range steps {
		b.WriteString(s.Name + "\n" + s.Check + "\n" + s.Apply + "\n" + strings.Join(s.Remove, "\n") + "\n")
		for _, f := range s.Files {
			b.WriteString(f.Path + "\n" + string(f.Content) + "\n")
		}
	}
	return b.String()
}

// removedPaths are the paths the steps remove.
func removedPaths(steps []step.Step) []string {
	var res []string
	for _, s := range steps {
		res = append(res, s.Remove...)
	}
	return res
}

func TestRemovalStepsSystemd(t *testing.T) {
	p, err := ProfileFor(&host.Facts{Platform: "linux", OSID: "debian", OSVersion: "12", Arch: "amd64", Family: host.FamilyDebian, Init: host.InitSystemd})
	if err != nil {
		t.Fatal(err)
	}
	const qemu = "/etc/libvirt/qemu.conf"
	orig := "# qemu.conf\n#migrate_tls_force = 0\nmigration_port_min = 49152\n"
	out, keys, err := EditKeys([]byte(orig), qemu, []Key{{"migrate_tls_force", "1"}, {"migration_port_min", "50000"}}, ShippedDefaults(p), nil)
	if err != nil {
		t.Fatal(err)
	}
	rec := &Record{
		// The CA copy is in Files and Adopted: the deployer rewrote an
		// adopted copy, so it is the deployer's and goes.
		Files:   []string{CACertPath, QEMUTLSDir + "/server-key.pem"},
		Adopted: []string{qemuCACertPath, CACertPath},
		Keys:    keys,
		Units:   []string{p.TLSUnit},
		TLS:     true,
	}
	restore, withRestart, notes := RemovalSteps(rec, map[string]ConfFile{qemu: {Content: out, Mode: 0o600}})
	if len(notes) != 0 {
		t.Fatalf("notes: %q", notes)
	}
	// The restore runs at once (the daemons read it only at start); the
	// TLS files and the listener go with the restart.
	if got := removedPaths(restore); len(got) != 0 || strings.Contains(stepsText(restore), "systemctl") {
		t.Fatalf("the restore removes %q or stops a unit:\n%s", got, stepsText(restore))
	}
	if got := removedPaths(withRestart); !slices.Equal(got, rec.Files) {
		t.Fatalf("removed %q, want %q", got, rec.Files)
	}
	if len(withRestart) != 2 || len(withRestart[0].Remove) == 0 || withRestart[1].Name != ListenerOffStep(rec).Name {
		t.Fatalf("with the restart: %s", stepsText(withRestart))
	}
	steps := slices.Concat(restore, withRestart)
	var restored []byte
	for _, s := range steps {
		for _, f := range s.Files {
			if f.Path == qemu {
				restored = f.Content
				if f.Mode != 0o600 {
					t.Errorf("mode %v", f.Mode)
				}
			}
		}
	}
	if string(restored) != orig {
		t.Fatalf("qemu.conf restored to:\n%s\nwant:\n%s", restored, orig)
	}
	text := stepsText(steps)
	if !strings.Contains(text, "systemctl disable --now 'libvirtd-tls.socket'") {
		t.Errorf("no listener stop:\n%s", text)
	}
	for _, bad := range []string{"apt-get remove", "purge", "rm -rf /etc/libvirt", "libvirt-guests", qemuCACertPath} {
		if strings.Contains(text, bad) {
			t.Errorf("the removal has %q:\n%s", bad, text)
		}
	}
}

func TestRestartUnits(t *testing.T) {
	rocky, err := ProfileFor(&host.Facts{Platform: "linux", OSID: "rocky", OSVersion: "9.6", Arch: "amd64", Family: host.FamilyRHEL, Init: host.InitSystemd})
	if err != nil {
		t.Fatal(err)
	}
	if got := RestartUnits(rocky, true); !slices.Equal(got, []string{"virtqemud.service", "virtproxyd.service"}) {
		t.Errorf("modular with qemu: %q", got)
	}
	if got := RestartUnits(rocky, false); !slices.Equal(got, []string{"virtproxyd.service"}) {
		t.Errorf("modular without qemu: %q", got)
	}
}

func TestRemovalStepsOpenRC(t *testing.T) {
	orig := "LIBVIRTD_OPTS=\"--verbose\"\nrc_need=\"virtlogd\"\n"
	out, tok := AddToken([]byte(orig), ConfDLibvirtd, "LIBVIRTD_OPTS", ListenToken)
	if tok == nil {
		t.Fatal("no token added")
	}
	rec := &Record{Tokens: []RecordedToken{*tok}, TLS: true}
	restore, withRestart, notes := RemovalSteps(rec, map[string]ConfFile{ConfDLibvirtd: {Content: out, Mode: 0o644}})
	if len(notes) != 0 || len(withRestart) != 0 {
		t.Fatalf("notes %q, with the restart %s", notes, stepsText(withRestart))
	}
	var got string
	for _, s := range restore {
		for _, f := range s.Files {
			if f.Path == ConfDLibvirtd {
				got = string(f.Content)
			}
		}
	}
	if got != orig || !strings.Contains(got, "--verbose") || strings.Contains(got, "--listen") {
		t.Fatalf("conf.d:\n%s", got)
	}
	if text := stepsText(restore); strings.Contains(text, "systemctl") {
		t.Errorf("a systemd command on OpenRC:\n%s", text)
	}
}

// A line the operator changed since stays, with a note; a file the node
// lost is a note too; the steps write only files that change.
func TestRemovalStepsChangedLine(t *testing.T) {
	const qemu = "/etc/libvirt/qemu.conf"
	rec := &Record{Keys: []RecordedKey{
		{File: qemu, Key: "migrate_tls_force", Written: "migrate_tls_force = 1"},
		{File: "/etc/libvirt/libvirtd.conf", Key: "listen_tls", Written: "listen_tls = 1"},
	}}
	restore, withRestart, notes := RemovalSteps(rec, map[string]ConfFile{qemu: {Content: []byte("migrate_tls_force = 0\n")}})
	if len(restore)+len(withRestart) != 0 {
		t.Fatalf("steps for an unchanged file: %s", stepsText(slices.Concat(restore, withRestart)))
	}
	joined := strings.Join(notes, "|")
	if len(notes) != 2 || !strings.Contains(joined, "migrate_tls_force was changed") || !strings.Contains(joined, "libvirtd.conf is missing") {
		t.Fatalf("notes: %q", notes)
	}
}

func TestRecordConfPathsAndRest(t *testing.T) {
	rec := &Record{
		Files: []string{"a"}, Adopted: []string{"b"}, Units: []string{"u"}, TLS: true, CRB: true,
		Peers:   map[string]string{"n": "10.0.0.1"},
		Address: "10.0.0.2", Ports: []int{49152, 49215},
		Keys:   []RecordedKey{{File: "/x"}, {File: "/a"}, {File: "/x"}},
		Tokens: []RecordedToken{{File: "/c"}},
	}
	if got := rec.ConfPaths(); !slices.Equal(got, []string{"/a", "/c", "/x"}) {
		t.Fatalf("ConfPaths %q", got)
	}
	if !rec.ListenerPending() {
		t.Fatal("TLS and units: the listener is pending")
	}
	rec.DropRestored()
	if rec.Adopted != nil || rec.Keys != nil || rec.Tokens != nil || len(rec.Files) != 1 || !rec.TLS || len(rec.Units) != 1 {
		t.Fatalf("after DropRestored: %+v", rec)
	}
	rec.DropFiles()
	if rec.Files != nil || !rec.TLS {
		t.Fatalf("after DropFiles: %+v", rec)
	}
	rec.DropTLS()
	if rec.Empty() || rec.Removable() || rec.ListenerPending() || rec.Address != "" || rec.Ports != nil {
		t.Fatalf("after DropTLS: %+v", rec)
	}
	if !(&Record{}).Empty() || (&Record{Adopted: []string{"b"}}).Empty() || (&Record{}).Removable() || !(&Record{Adopted: []string{"b"}}).Removable() {
		t.Fatal("empty or adopted-only record")
	}
}

func TestUninstallScript(t *testing.T) {
	p, err := ProfileFor(&host.Facts{Platform: "linux", OSID: "rocky", OSVersion: "9.6", Arch: "amd64", Family: host.FamilyRHEL, Init: host.InitSystemd})
	if err != nil {
		t.Fatal(err)
	}
	const qemu = "/etc/libvirt/qemu.conf"
	rec := &Record{
		Files:   []string{QEMUTLSDir + "/server-key.pem", QEMUTLSDir + "/server-cert.pem"},
		Adopted: []string{CACertPath},
		Keys:    []RecordedKey{{File: qemu, Key: "migrate_tls_force", Written: "migrate_tls_force = 1"}},
		Units:   []string{p.TLSUnit},
		TLS:     true,
	}
	script, notes := UninstallScript(p, rec, map[string]ConfFile{qemu: {Content: []byte("# it's\nmigrate_tls_force = 1\n")}}, "vm-01")
	if len(notes) != 0 {
		t.Fatalf("notes %q", notes)
	}
	head, branches, ok := strings.Cut(script, "if out=$(")
	idle, busy, ok2 := strings.Cut(branches, "\nelse\n")
	if !ok || !ok2 {
		t.Fatalf("no branches:\n%s", script)
	}
	// The configuration is restored in both cases: the daemons read it only
	// at start.
	if !strings.Contains(head, `printf '%s' '# it'\''s`+"\n' >'/etc/libvirt/qemu.conf'") {
		t.Errorf("no restore before the branches:\n%s", script)
	}
	for _, want := range []string{
		"virsh -c qemu:///system list --name",
		"systemctl disable --now 'virtproxyd-tls.socket'",
		"rm -f '/etc/pki/qemu/server-key.pem' '/etc/pki/qemu/server-cert.pem'",
		"systemctl try-restart 'virtqemud.service' 'virtproxyd.service'",
	} {
		if !strings.Contains(idle, want) {
			t.Errorf("the idle branch lacks %q:\n%s", want, idle)
		}
	}
	// Domains running: the TLS files stay, nothing stops, the warning names
	// every file (the record directory goes right after).
	if strings.Contains(busy, "rm -f") || strings.Contains(busy, "--now") || strings.Contains(busy, "restart '") {
		t.Errorf("the busy branch removes or stops something:\n%s", busy)
	}
	for _, want := range []string{
		"systemctl disable 'virtproxyd-tls.socket'",
		"warn 'libvirt: domains are running on vm-01",
		// The TLS socket stops first: a socket activation after the restart
		// would fail on the removed CA.
		"after they are stopped or migrated, stop virtproxyd-tls.socket, restart virtqemud.service virtproxyd.service, " +
			"then remove these files: /etc/pki/qemu/server-key.pem /etc/pki/qemu/server-cert.pem",
	} {
		if !strings.Contains(busy, want) {
			t.Errorf("the busy branch lacks %q:\n%s", want, busy)
		}
	}
	if strings.Contains(script, CACertPath) || strings.Contains(script, "rm -rf") {
		t.Errorf("script touches an adopted path or removes a tree:\n%s", script)
	}
	if s, _ := UninstallScript(p, &Record{CRB: true}, nil, "vm-01"); s != "" {
		t.Errorf("a CRB-only record gives %q", s)
	}
	alpine, err := ProfileFor(&host.Facts{Platform: "linux", OSID: "alpine", OSVersion: "3.22", Arch: "amd64", Family: host.FamilyAlpine, Init: host.InitOpenRC})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := UninstallScript(alpine, &Record{TLS: true}, nil, "vm-02")
	if !strings.Contains(s, "rc-service --ifstarted 'libvirtd' restart") || strings.Contains(s, "systemctl") || strings.Contains(s, "remove these files") {
		t.Errorf("alpine script:\n%s", s)
	}
}
