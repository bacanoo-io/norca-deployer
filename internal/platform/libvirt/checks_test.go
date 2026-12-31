// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"errors"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// kvmConn answers the probes of KVMWarning: node says what exists.
func kvmConn(dev, cpu bool, stat string) *connector.FakeConnector {
	yes := func(b bool) string {
		if b {
			return "yes\n"
		}
		return "no\n"
	}
	c := connector.NewFakeConnector()
	c.Handler = func(cmd string) (string, error, bool) {
		switch {
		case strings.Contains(cmd, "test -c /dev/kvm"):
			return yes(dev), nil, true
		case strings.Contains(cmd, "/proc/cpuinfo"):
			return yes(cpu), nil, true
		case strings.Contains(cmd, "stat -c"):
			return stat, nil, true
		}
		return "", nil, false
	}
	return c
}

// A probe that does not run (the connection fails, the probe times out)
// tells nothing: no warning that /dev/kvm is missing.
func TestKVMWarningProbeFails(t *testing.T) {
	for _, probe := range []string{"test -c /dev/kvm", "/proc/cpuinfo"} {
		c := kvmConn(false, false, "")
		answer := c.Handler
		c.Handler = func(cmd string) (string, error, bool) {
			if strings.Contains(cmd, probe) {
				return "", errors.New("ssh: connection lost"), true
			}
			return answer(cmd)
		}
		if got := KVMWarning(c, false); got != "" {
			t.Errorf("%s fails: %q", probe, got)
		}
	}
}

func TestKVMWarningMissing(t *testing.T) {
	got := KVMWarning(kvmConn(false, false, ""), false)
	if want := "no /dev/kvm: VMs run with QEMU's emulation (TCG), much slower"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	// A CPU with the extension but no device: the module is not loaded.
	got = KVMWarning(kvmConn(false, true, ""), false)
	if want := "no /dev/kvm although the CPU has virtualization extensions: load the kvm module (kvm_intel or kvm_amd); until then VMs run with QEMU's emulation (TCG), much slower"; got != want {
		t.Fatalf("cpu has vmx: got %q, want %q", got, want)
	}
	// The VM driver takes no VMs with emulation.
	for cpu, want := range map[bool]string{
		false: "no /dev/kvm: the VM driver of Norca takes no VMs on this node. Turn on virtualization in the firmware of the host. If the host is a VM itself, turn on nested virtualization for it",
		true:  "no /dev/kvm although the CPU has virtualization extensions: load the kvm module (kvm_intel or kvm_amd); until then the VM driver of Norca takes no VMs on this node",
	} {
		if got := KVMWarning(kvmConn(false, cpu, ""), true); got != want {
			t.Errorf("a node of the vm block, extensions %t: got %q, want %q", cpu, got, want)
		}
	}
}

func TestKVMWarningWrongMode(t *testing.T) {
	for stat, want := range map[string]string{
		"666 root\n": "/dev/kvm is 0666 root, expected 0660 kvm",
		"660 root\n": "/dev/kvm is 0660 root, expected 0660 kvm",
		"664 kvm\n":  "/dev/kvm is 0664 kvm, expected 0660 kvm",
		"600 kvm\n":  "/dev/kvm is 0600 kvm, expected 0660 kvm",
	} {
		if got := KVMWarning(kvmConn(true, true, stat), false); got != want {
			t.Errorf("stat %q: got %q, want %q", stat, got, want)
		}
	}
}

func TestKVMWarningOK(t *testing.T) {
	// 0666 root:kvm is what the udev rules of RHEL ship.
	for _, stat := range []string{"660 kvm\n", "666 kvm\n"} {
		if got := KVMWarning(kvmConn(true, true, stat), false); got != "" {
			t.Fatalf("stat %q: %q", stat, got)
		}
	}
	// An unreadable stat is no warning.
	if got := KVMWarning(kvmConn(true, true, "garbage"), false); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestVersionsParse(t *testing.T) {
	tests := []struct {
		name, daemon, qemu, wantLv, wantQ string
	}{
		{"debian", "libvirtd (libvirt) 9.0.0\n", "QEMU emulator version 7.2.18 (Debian 1:7.2+dfsg-7)\n", "9.0", "7.2"},
		{"rocky", "virtqemud (libvirt) 11.10.0\n", "QEMU emulator version 10.1.0 (qemu-kvm-10.1.0-24.el9_9.1)\n", "11.10", "10.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := connector.NewFakeConnector()
			c.Responses["timeout 20 virtqemud"] = tt.daemon
			c.Responses["timeout 20 libvirtd"] = tt.daemon
			c.Responses["timeout 20 /usr/"] = tt.qemu
			p := &Profile{DaemonVersionCmd: "virtqemud --version", QEMUBinary: "/usr/libexec/qemu-kvm"}
			lv, q, err := Versions(c, p)
			if err != nil || lv != tt.wantLv || q != tt.wantQ {
				t.Fatalf("got %q %q %v, want %q %q", lv, q, err, tt.wantLv, tt.wantQ)
			}
			if !strings.Contains(strings.Join(c.Commands, "\n"), "/usr/libexec/qemu-kvm --version") {
				t.Errorf("commands: %q", c.Commands)
			}
		})
	}
	c := connector.NewFakeConnector()
	if _, _, err := Versions(c, &Profile{DaemonVersionCmd: "libvirtd --version", QEMUBinary: "/q"}); err == nil {
		t.Error("an empty output parsed")
	}
	c.Failures["timeout 20 libvirtd"] = errors.New("boom")
	if _, _, err := Versions(c, &Profile{DaemonVersionCmd: "libvirtd --version", QEMUBinary: "/q"}); err == nil {
		t.Error("a failed probe parsed")
	}
}

// What the node writes to standard error is no part of an answer.
func TestProbes_NoiseOfSudo(t *testing.T) {
	const noise = "sudo: unable to resolve host vm-1.2: Name or service not known"
	c := kvmConn(true, true, "600 root\n")
	c.Stderr = noise
	if got := KVMWarning(c, false); !strings.HasPrefix(got, "/dev/kvm is 0600 root") {
		t.Errorf("the mode: %q", got)
	}
	c = kvmConn(false, false, "")
	c.Stderr = noise
	if got := KVMWarning(c, false); !strings.HasPrefix(got, "no /dev/kvm") {
		t.Errorf("no device: %q", got)
	}
	c = connector.NewFakeConnector()
	c.Stderr = noise
	if lv, _, err := Versions(c, &Profile{DaemonVersionCmd: "libvirtd --version", QEMUBinary: "/q"}); err == nil {
		t.Errorf("a version from the noise: %s", lv)
	}
	rocky, err := ProfileFor(facts("rocky", "9.9"))
	if err != nil {
		t.Fatal(err)
	}
	c.Responses["systemctl is-enabled libvirtd.service"] = "enabled\n"
	if p, err := DetectMonolithic(c, rocky); err != nil || p.Modular {
		t.Errorf("libvirtd is enabled: %+v, %v", p, err)
	}
	c = connector.NewFakeConnector()
	c.Stderr = noise
	c.Handler = func(cmd string) (string, error, bool) {
		switch {
		case strings.HasSuffix(cmd, "list --name"):
			return "vm1\n", nil, true
		case strings.HasSuffix(cmd, "domjobinfo 'vm1'"):
			return "", errNotRunning, true
		case strings.HasSuffix(cmd, "domstate --reason 'vm1'"):
			return "shut off\n", nil, true
		}
		return "", errors.New("no such domain"), true
	}
	if busy, unknown := MigrationsRunning(c); len(busy) != 0 || unknown {
		t.Errorf("busy %q, unknown %t", busy, unknown)
	}
}

func TestVersionWarning(t *testing.T) {
	same := map[string][2]string{"a": {"9.0", "7.2"}, "b": {"9.0", "7.2"}}
	if got := VersionWarning(same); got != "" {
		t.Fatalf("equal versions: %q", got)
	}
	if got := VersionWarning(nil); got != "" {
		t.Fatalf("no hosts: %q", got)
	}
	got := VersionWarning(map[string][2]string{"b": {"11.10", "10.1"}, "a": {"9.0", "7.2"}})
	want := "libvirt/QEMU versions differ between the VM hosts (a: libvirt 9.0, QEMU 7.2; b: libvirt 11.10, QEMU 10.1): " +
		"live migration from a newer QEMU to an older one can fail"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
