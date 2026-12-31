// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// applies joins the Apply of the steps, each after its name.
func applies(steps []step.Step) string {
	var b strings.Builder
	for _, s := range steps {
		b.WriteString("# " + s.Name + "\n" + s.Apply + "\n")
	}
	return b.String()
}

// checkSteps fails on a step that would restart the agent or that acts
// without checking first.
func checkSteps(t *testing.T, steps []step.Step) {
	t.Helper()
	if len(steps) == 0 {
		t.Fatal("no steps")
	}
	for _, s := range steps {
		if s.Restart {
			t.Errorf("step %q restarts the agent", s.Name)
		}
		if s.Check == "" {
			t.Errorf("step %q has no check", s.Name)
		}
	}
}

func profile(t *testing.T, id, ver string) *Profile {
	t.Helper()
	p, err := ProfileFor(facts(id, ver))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDaemonStepsSystemd(t *testing.T) {
	p := profile(t, "debian", "12")
	off := false
	tests := []struct {
		name   string
		cfg    *config.LibvirtConfig
		guests bool
	}{
		{name: "default", cfg: &config.LibvirtConfig{}, guests: true},
		{name: "guests service kept", cfg: &config.LibvirtConfig{DisableGuestsService: &off}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			steps := DaemonSteps(p, tt.cfg)
			checkSteps(t, steps)
			all := applies(steps)
			for _, w := range []string{
				"systemctl enable 'libvirtd.socket' 'libvirtd-ro.socket' 'virtlogd.socket' 'virtlockd.socket'",
				// A socket starts here only while its service does not
				// run: systemd refuses it otherwise.
				"systemctl is-active --quiet 'libvirtd-ro.socket' || systemctl is-active --quiet 'libvirtd.service' || systemctl start 'libvirtd-ro.socket'",
				"systemctl is-active --quiet 'virtlockd.socket' || systemctl is-active --quiet 'virtlockd.service' || systemctl start 'virtlockd.socket'",
				"systemctl enable 'libvirtd.service'",
			} {
				if !strings.Contains(all, w) {
					t.Errorf("no %q in:\n%s", w, all)
				}
			}
			// The steps stop nothing and start no socket with --now: a
			// service that runs is stopped only in the guarded restart.
			if strings.Contains(all, "--now") || strings.Contains(all, "systemctl stop") {
				t.Errorf("a unit started with --now or stopped:\n%s", all)
			}
			const disable = "systemctl disable 'libvirt-guests.service'"
			if got := strings.Contains(all, disable); got != tt.guests {
				t.Errorf("%q present %t, want %t:\n%s", disable, got, tt.guests, all)
			}
			// libvirt-guests is never stopped: its stop suspends or shuts
			// down the running domains.
			if strings.Contains(all, "stop 'libvirt-guests") || strings.Contains(all, "disable --now 'libvirt-guests") {
				t.Errorf("libvirt-guests stopped:\n%s", all)
			}
		})
	}
}

func TestDaemonStepsModular(t *testing.T) {
	p := profile(t, "rocky", "9.6")
	steps := DaemonSteps(p, &config.LibvirtConfig{})
	checkSteps(t, steps)
	all := applies(steps)
	want := "systemctl enable 'virtqemud.socket' 'virtqemud-ro.socket' 'virtqemud-admin.socket' 'virtstoraged.socket' " +
		"'virtsecretd.socket' 'virtnetworkd.socket' 'virtnodedevd.socket' 'virtproxyd.socket' 'virtlogd.socket' 'virtlockd.socket'"
	admin := "systemctl is-active --quiet 'virtqemud-admin.socket' || systemctl is-active --quiet 'virtqemud.service' || " +
		"systemctl start 'virtqemud-admin.socket'"
	for _, w := range []string{want, admin, "systemctl enable 'virtqemud.service'"} {
		if !strings.Contains(all, w) {
			t.Errorf("no %q in:\n%s", w, all)
		}
	}
	if strings.Contains(all, "libvirtd") {
		t.Errorf("the modular profile touches libvirtd:\n%s", all)
	}
	if strings.Contains(all, "--now") || strings.Contains(all, "systemctl stop") {
		t.Errorf("a unit started with --now or stopped:\n%s", all)
	}
}

func TestSocketService(t *testing.T) {
	for sock, want := range map[string]string{
		"libvirtd.socket":        "libvirtd.service",
		"libvirtd-ro.socket":     "libvirtd.service",
		"libvirtd-tls.socket":    "libvirtd.service",
		"virtqemud-admin.socket": "virtqemud.service",
		"virtnetworkd.socket":    "virtnetworkd.service",
		"virtlogd.socket":        "virtlogd.service",
	} {
		if got := socketService(sock); got != want {
			t.Errorf("socketService(%q) = %q, want %q", sock, got, want)
		}
	}
}

// virtlogd and virtlockd are never stopped: their sockets are kept apart.
func TestStoppableSockets(t *testing.T) {
	stoppable, kept := StoppableSockets([]string{"libvirtd.socket", "virtlogd.socket", "libvirtd-ro.socket", "virtlockd.socket"})
	if !slices.Equal(stoppable, []string{"libvirtd.socket", "libvirtd-ro.socket"}) || !slices.Equal(kept, []string{"virtlogd.socket", "virtlockd.socket"}) {
		t.Fatalf("stoppable %q, kept %q", stoppable, kept)
	}
}

func TestSocketsStartCommand(t *testing.T) {
	tests := []struct {
		name    string
		sockets []string
		want    []string
	}{
		{
			name:    "debian",
			sockets: []string{"libvirtd.socket", "libvirtd-ro.socket"},
			want: []string{
				"until systemctl stop 'libvirtd.service' && systemctl start 'libvirtd.socket' 'libvirtd-ro.socket'; do",
				"; systemctl start 'libvirtd.service'; systemctl is-active --quiet 'libvirtd.socket' && systemctl is-active --quiet 'libvirtd-ro.socket'",
			},
		},
		{
			name:    "modular",
			sockets: []string{"virtqemud-admin.socket", "virtnetworkd.socket", "virtqemud.socket"},
			want: []string{
				"until systemctl stop 'virtqemud.service' 'virtnetworkd.service' && systemctl start 'virtqemud-admin.socket' 'virtnetworkd.socket' 'virtqemud.socket'; do",
				"; systemctl start 'virtqemud.service' 'virtnetworkd.service'; ",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := SocketsStartCommand(tt.sockets)
			for _, w := range tt.want {
				if !strings.Contains(cmd, w) {
					t.Errorf("no %q in:\n%s", w, cmd)
				}
			}
		})
	}
	// virtlogd and virtlockd are left out, and nothing is left: "".
	if cmd := SocketsStartCommand([]string{"virtlogd.socket", "libvirtd.socket"}); strings.Contains(cmd, "virtlog") || !strings.Contains(cmd, "'libvirtd.socket'") {
		t.Errorf("virtlogd in:\n%s", cmd)
	}
	if cmd := SocketsStartCommand([]string{"virtlockd.socket"}); cmd != "" {
		t.Errorf("only virtlockd: %q", cmd)
	}
}

func TestInactiveSockets(t *testing.T) {
	conn := &cmdConn{answers: map[string]string{"for s in ": "libvirtd-ro.socket\nnot-ours.socket\n\n"}}
	got, err := InactiveSockets(conn, profile(t, "debian", "12"))
	if err != nil || !slices.Equal(got, []string{"libvirtd-ro.socket"}) {
		t.Fatalf("inactive %q, %v", got, err)
	}
	if len(conn.cmds) != 1 || !strings.Contains(conn.cmds[0], "'libvirtd.socket' 'libvirtd-ro.socket' 'virtlogd.socket' 'virtlockd.socket'") {
		t.Errorf("command %q", conn.cmds)
	}
	// OpenRC has no sockets: nothing is asked.
	conn = &cmdConn{}
	if got, err := InactiveSockets(conn, profile(t, "alpine", "3.22")); err != nil || got != nil || len(conn.cmds) != 0 {
		t.Fatalf("alpine: %q, %v, %q", got, err, conn.cmds)
	}
}

func TestKeptSocketsNote(t *testing.T) {
	note := KeptSocketsNote([]string{"virtlogd.socket"})
	if !strings.Contains(note, "virtlogd.socket") || !strings.Contains(note, "never stopped") {
		t.Fatalf("note %q", note)
	}
}

func TestDaemonStepsOpenRC(t *testing.T) {
	p := profile(t, "alpine", "3.22.1")
	steps := DaemonSteps(p, &config.LibvirtConfig{})
	checkSteps(t, steps)
	all := applies(steps)
	for _, w := range []string{
		"rc-update add 'libvirtd' default", "rc-service 'libvirtd' start",
		"rc-update add 'virtlogd' default", "rc-service 'virtlogd' start",
	} {
		if !strings.Contains(all, w) {
			t.Errorf("no %q in:\n%s", w, all)
		}
	}
	// The packages do not add libvirt-guests, but somebody can. Its stop shuts down the VMs.
	if !strings.Contains(all, "rc-update del 'libvirt-guests'") || strings.Contains(all, "libvirt-guests' stop") || strings.Contains(all, "systemctl") {
		t.Errorf("libvirt-guests or systemctl on OpenRC:\n%s", all)
	}
	off := false
	if all := applies(DaemonSteps(p, &config.LibvirtConfig{DisableGuestsService: &off})); strings.Contains(all, "libvirt-guests") {
		t.Errorf("libvirt-guests has to stay:\n%s", all)
	}
}

// The script finds the service in each runlevel, also as a link that leads nowhere: the VM
// driver counts that too.
func TestDaemonStepsOpenRC_GuestsScript(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the steps run in a POSIX shell")
	}
	steps := DaemonSteps(profile(t, "alpine", "3.22.1"), &config.LibvirtConfig{})
	s := &steps[len(steps)-1]
	root := t.TempDir()
	for _, d := range []string{"boot", "default", "sysinit"} {
		if err := os.MkdirAll(filepath.Join(root, "etc/runlevels", d), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	stub := "#!/bin/sh\necho \"rc-update $*\" >&2\nrm " + root + "/etc/runlevels/\"$3/$2\"\n"
	if err := os.WriteFile(filepath.Join(root, "rc-update"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(cmd string) string {
		t.Helper()
		c := exec.Command("sh", "-c", strings.ReplaceAll(cmd, "/etc/", root+"/etc/"))
		c.Env = []string{"PATH=" + root + ":/usr/bin:/bin"}
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("%v:\n%s", err, out)
		}
		return string(out)
	}
	if out := run(step.CheckCommand(s)); out != "norca-step yes\n" {
		t.Errorf("without the service: %q", out)
	}
	for _, d := range []string{"boot", "default"} {
		if err := os.Symlink("/nowhere/libvirt-guests", filepath.Join(root, "etc/runlevels", d, "libvirt-guests")); err != nil {
			t.Fatal(err)
		}
	}
	if out := run(step.CheckCommand(s)); out != "norca-step no\n" {
		t.Errorf("with the service: %q", out)
	}
	want := "rc-update del libvirt-guests boot\nrc-update del libvirt-guests default\nlog libvirt-guests taken out of the runlevels (libvirt.disable_guests_service)\n"
	if out := run(step.ApplyCommand(s)); out != want {
		t.Errorf("got:\n%s\nwant:\n%s", out, want)
	}
	if out := run(step.CheckCommand(s)); out != "norca-step yes\n" {
		t.Errorf("after the step: %q", out)
	}
}

// cmdConn is a node that answers the commands by their prefix.
type cmdConn struct {
	fakeConn
	answers map[string]string
	cmds    []string
}

func (c *cmdConn) ExecuteCommand(cmd string) (string, error) {
	c.cmds = append(c.cmds, cmd)
	for prefix, out := range c.answers {
		if strings.HasPrefix(cmd, prefix) {
			return out, nil
		}
	}
	return "", nil
}

func TestDetectMonolithicRHEL(t *testing.T) {
	tests := []struct {
		name       string
		id, ver    string
		answer     string
		monolithic bool
	}{
		{name: "rocky monolithic", id: "rocky", ver: "9.6", answer: "enabled\n", monolithic: true},
		{name: "rocky modular", id: "rocky", ver: "9.6", answer: "disabled\n"},
		{name: "rocky not installed", id: "rocky", ver: "9.6", answer: ""},
		{name: "debian is monolithic anyway", id: "debian", ver: "12", answer: "enabled\n", monolithic: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := profile(t, tt.id, tt.ver)
			conn := &cmdConn{answers: map[string]string{"systemctl is-enabled libvirtd.service": tt.answer}}
			got, err := DetectMonolithic(conn, p)
			if err != nil {
				t.Fatal(err)
			}
			if got.Modular == tt.monolithic {
				t.Fatalf("modular %t, want %t", got.Modular, !tt.monolithic)
			}
			if !tt.monolithic {
				if got.TLSUnit != "virtproxyd-tls.socket" || got.ServerConf != "/etc/libvirt/virtproxyd.conf" {
					t.Errorf("modular profile changed: %+v", got)
				}
				return
			}
			if got.TLSUnit != "libvirtd-tls.socket" || got.ServerConf != "/etc/libvirt/libvirtd.conf" ||
				got.ServerService != "libvirtd.service" || got.DaemonVersionCmd != "libvirtd --version" {
				t.Errorf("monolithic profile: %+v", got)
			}
			all := applies(DaemonSteps(got, &config.LibvirtConfig{}))
			if strings.Contains(all, "virtqemud") || strings.Contains(all, "virtproxyd") ||
				!strings.Contains(all, "systemctl enable 'libvirtd.service'") {
				t.Errorf("monolithic steps:\n%s", all)
			}
		})
	}
	// The detection leaves the profile it was given unchanged.
	p := profile(t, "rocky", "9.6")
	conn := &cmdConn{answers: map[string]string{"systemctl is-enabled libvirtd.service": "enabled\n"}}
	if _, err := DetectMonolithic(conn, p); err != nil || !p.Modular {
		t.Fatalf("the input profile changed: %v, %+v", err, p)
	}
	// Alpine is not asked: it has no systemctl.
	conn = &cmdConn{}
	if got, err := DetectMonolithic(conn, profile(t, "alpine", "3.22")); err != nil || got.Modular || len(conn.cmds) != 0 {
		t.Fatalf("alpine: %v, %q", err, conn.cmds)
	}
}

// The note reads the network's definition and runs nothing: virsh would
// start the daemon through its socket.
func TestDefaultNetworkNote(t *testing.T) {
	conn := &cmdConn{files: map[string][]byte{DefaultNetworkFile: []byte("<network/>\n")}}
	if got := DefaultNetworkNote(conn); got != "libvirt: the default network (virbr0) is defined and left alone" {
		t.Fatalf("note %q", got)
	}
	if got := DefaultNetworkNote(&cmdConn{files: map[string][]byte{}}); got != "" {
		t.Fatalf("note without a network %q", got)
	}
	if len(conn.cmds) != 0 {
		t.Fatalf("commands %q", conn.cmds)
	}
}

// The check of the sockets holds when a socket is inactive while its
// service runs: the apply leaves such a socket (systemd refuses to start
// it), so a check that wanted it active failed on every apply, and the
// step reported a change each time (doc/errors.md 6.3).
func TestDaemonSocketsCheckConverges(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	// systemctl as the node answers: every unit enabled, those of ACTIVE
	// active.
	const stub = `systemctl() {
  case "$1" in
  is-enabled) return 0 ;;
  is-active) for u in $ACTIVE; do [ "$u" = "$3" ] && return 0; done; return 3 ;;
  esac
  return 1
}
`
	check := DaemonSteps(profile(t, "debian", "12"), &config.LibvirtConfig{})[0].Check
	run := func(active string) error {
		cmd := exec.Command(sh, "-c", stub+check)
		cmd.Env = append(os.Environ(), "ACTIVE="+active)
		return cmd.Run()
	}
	if err := run("libvirtd.service libvirtd.socket virtlogd.socket virtlockd.socket"); err != nil {
		t.Errorf("libvirtd.service runs, libvirtd-ro.socket inactive: the check fails (%v)", err)
	}
	if err := run("libvirtd.socket libvirtd-ro.socket virtlogd.socket"); err == nil {
		t.Error("virtlockd.socket and its service inactive: the check holds")
	}
}
