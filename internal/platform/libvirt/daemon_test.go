// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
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
				"systemctl enable --now 'libvirtd.socket' 'libvirtd-ro.socket' 'virtlogd.socket' 'virtlockd.socket'",
				"systemctl enable 'libvirtd.service'",
			} {
				if !strings.Contains(all, w) {
					t.Errorf("no %q in:\n%s", w, all)
				}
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
	want := "systemctl enable --now 'virtqemud.socket' 'virtqemud-ro.socket' 'virtqemud-admin.socket' 'virtstoraged.socket' " +
		"'virtsecretd.socket' 'virtnetworkd.socket' 'virtnodedevd.socket' 'virtproxyd.socket' 'virtlogd.socket' 'virtlockd.socket'"
	for _, w := range []string{want, "systemctl enable 'virtqemud.service'"} {
		if !strings.Contains(all, w) {
			t.Errorf("no %q in:\n%s", w, all)
		}
	}
	if strings.Contains(all, "libvirtd") {
		t.Errorf("the modular profile touches libvirtd:\n%s", all)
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
	// Alpine does not add libvirt-guests: nothing to disable.
	if strings.Contains(all, "libvirt-guests") || strings.Contains(all, "systemctl") {
		t.Errorf("libvirt-guests or systemctl on OpenRC:\n%s", all)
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

func TestDefaultNetworkNote(t *testing.T) {
	conn := &cmdConn{answers: map[string]string{"timeout 30 virsh -c qemu:///system net-info default": "yes\n"}}
	if got := DefaultNetworkNote(conn); got != "libvirt: the default network (virbr0) is defined and left alone" {
		t.Fatalf("note %q", got)
	}
	if got := DefaultNetworkNote(&cmdConn{}); got != "" {
		t.Fatalf("note without a network %q", got)
	}
}
