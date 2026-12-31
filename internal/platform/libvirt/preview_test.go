// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
)

// The questions of this package go through a preview and record nothing.
func TestQueriesOverAPreview(t *testing.T) {
	n := connector.NewFakeConnector()
	n.Handler = func(cmd string) (string, error, bool) {
		switch {
		case strings.Contains(cmd, "test -c /dev/kvm"):
			return "yes\n", nil, true
		case strings.Contains(cmd, "stat -c"):
			return "600 root\n", nil, true
		case strings.Contains(cmd, "--version"):
			return "libvirtd (libvirt) 9.0.0\n", nil, true
		case strings.Contains(cmd, "is-enabled libvirtd.service"):
			return "enabled\n", nil, true
		case strings.Contains(cmd, "list --name"):
			return "vm1\n", nil, true
		case strings.Contains(cmd, "domstate"):
			return "running (booted)\n", nil, true
		}
		return "", nil, true
	}
	c := connector.Preview(n)
	if w := KVMWarning(c, false); !strings.Contains(w, "0600 root") {
		t.Errorf("KVM warning %q", w)
	}
	p, err := ProfileFor(&host.Facts{Family: host.FamilyRHEL, OSID: "rocky", OSVersion: "9.4", Init: host.InitSystemd, PackageManager: "dnf", Arch: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	if lv, q, err := Versions(c, p); err != nil || lv != "9.0" || q != "9.0" {
		t.Errorf("versions %q %q %v", lv, q, err)
	}
	if mono, err := DetectMonolithic(c, p); err != nil || mono.Modular {
		t.Errorf("profile %+v, err %v", mono, err)
	}
	// virsh can start the daemon through its socket, so a preview does not ask
	// it: nobody knows whether a migration runs.
	if busy, unknown := MigrationsRunning(c); len(busy) > 0 || !unknown {
		t.Errorf("busy %q, unknown %v", busy, unknown)
	}
	if i := slices.IndexFunc(n.Commands, func(cmd string) bool { return strings.Contains(cmd, "virsh") }); i >= 0 {
		t.Errorf("the preview ran %q", n.Commands[i])
	}
	if ch := c.Changes(); len(ch) != 0 {
		t.Errorf("changes %+v", ch)
	}
}

// A preview did not start the sockets, so on a new node none is active. Only
// one whose service runs needs the restart: the start of the others is the step
// before.
func TestInactiveSockets_Preview(t *testing.T) {
	const systemctl = `[ "$1" = is-active ] || { echo "unexpected: $*" >&2; exit 9; }
case $3 in virtqemud.service | virtlogd.socket) exit 0 ;; esac
exit 3`
	p := &Profile{Sockets: []string{"virtqemud.socket", "virtnetworkd.socket", "virtlogd.socket"}}
	shelltest.Each(t, func(t *testing.T, shell []string) {
		bin := shelltest.Commands(t, map[string]string{"systemctl": systemctl})
		n := connector.NewFakeConnector()
		n.Handler = func(cmd string) (string, error, bool) {
			out, err := shelltest.Run(t, shell, bin, cmd)
			return out, err, true
		}
		got, err := InactiveSockets(connector.Preview(n), p)
		if want := []string{"virtqemud.socket"}; err != nil || !slices.Equal(got, want) {
			t.Errorf("a preview: %q, %v, want %q", got, err, want)
		}
		got, err = InactiveSockets(n, p)
		if want := []string{"virtqemud.socket", "virtnetworkd.socket"}; err != nil || !slices.Equal(got, want) {
			t.Errorf("an apply: %q, %v, want %q", got, err, want)
		}
	})
}
