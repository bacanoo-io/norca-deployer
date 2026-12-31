// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// probe is the prefix of every read-only probe of this file: a hung probe
// must not hold the apply (sections 6.4 and 7 of the design).
const probe = "timeout 20 "

// KVMWarning says what is wrong with hardware acceleration on the node, or
// "" (section 6.4 of the design): neither /dev/kvm nor a CPU with vmx or
// svm means the VMs run with QEMU's emulation (TCG); a missing /dev/kvm on
// a CPU with them asks to load the kvm module; a /dev/kvm that is not 0660
// or 0666 of the group kvm is reported with its mode and group. A probe
// that does not run (the connection, a timeout) tells nothing and warns
// about nothing. The VM driver of Norca takes no VMs without /dev/kvm, so vmDriver,
// a node with it, gets another text.
func KVMWarning(conn connector.Connector, vmDriver bool) string {
	dev, ok := probeTrue(conn, "test -c /dev/kvm")
	if !ok {
		return ""
	}
	if !dev {
		cpu, ok := probeTrue(conn, "grep -Eq 'vmx|svm' /proc/cpuinfo")
		switch {
		case !ok:
			return ""
		case !cpu && vmDriver:
			return "no /dev/kvm: the VM driver of Norca takes no VMs on this node. Turn on virtualization in the firmware of the host. " +
				"If the host is a VM itself, turn on nested virtualization for it"
		case !cpu:
			return "no /dev/kvm: VMs run with QEMU's emulation (TCG), much slower"
		}
		until := "VMs run with QEMU's emulation (TCG), much slower"
		if vmDriver {
			until = "the VM driver of Norca takes no VMs on this node"
		}
		return "no /dev/kvm although the CPU has virtualization extensions: load the kvm module (kvm_intel or kvm_amd); until then " + until
	}
	mode, group, ok := kvmDevice(conn)
	// 0666 root:kvm is what the udev rules of RHEL ship.
	if ok && ((mode != "660" && mode != "666") || group != "kvm") {
		return fmt.Sprintf("/dev/kvm is 0%s %s, expected 0660 kvm", mode, group)
	}
	return ""
}

// kvmDevice returns the mode and the group of /dev/kvm. ok is false without a clear answer.
func kvmDevice(conn connector.Connector) (mode, group string, ok bool) {
	out, err := connector.QueryStdout(conn, probe+"stat -c '%a %G' /dev/kvm")
	f := strings.Fields(out)
	if err != nil || len(f) != 2 {
		return "", "", false
	}
	return f[0], f[1], true
}

// probeTrue runs test, a shell condition, on the node: answered reports
// that it ran and gave an answer, which the exit status of the command
// alone cannot tell apart from a lost connection.
func probeTrue(conn connector.Connector, test string) (yes, answered bool) {
	out, err := connector.QueryStdout(conn, probe+"sh -c "+connector.ShellQuote(test+" && echo yes || echo no"))
	if err != nil {
		return false, false
	}
	switch strings.TrimSpace(out) {
	case "yes":
		return true, true
	case "no":
		return false, true
	}
	return false, false
}

var majorMinor = regexp.MustCompile(`(\d+)\.(\d+)`)

// Versions reads the libvirt and QEMU versions of the node as major.minor
// from the profile's daemon and QEMU binary.
func Versions(conn connector.Connector, p *Profile) (libvirt, qemu string, err error) {
	if libvirt, err = versionOf(conn, p.DaemonVersionCmd); err != nil {
		return "", "", err
	}
	if qemu, err = versionOf(conn, p.QEMUBinary+" --version"); err != nil {
		return "", "", err
	}
	return libvirt, qemu, nil
}

func versionOf(conn connector.Connector, cmd string) (string, error) {
	out, err := connector.QueryStdout(conn, probe+cmd)
	if err != nil {
		return "", fmt.Errorf("%s: %w", cmd, err)
	}
	m := majorMinor.FindStringSubmatch(out)
	if m == nil {
		return "", fmt.Errorf("%s: no version in %q", cmd, strings.TrimSpace(out))
	}
	return m[1] + "." + m[2], nil
}

// VersionWarning warns when the VM hosts (host to {libvirt, QEMU}) do not
// all run the same major.minor versions: a live migration from a newer
// QEMU to an older one can fail (section 7 of the design).
func VersionWarning(v map[string][2]string) string {
	distinct := map[[2]string]bool{}
	for _, ver := range v {
		distinct[ver] = true
	}
	if len(distinct) < 2 {
		return ""
	}
	hosts := make([]string, 0, len(v))
	for h := range v {
		hosts = append(hosts, h)
	}
	slices.Sort(hosts)
	parts := make([]string, len(hosts))
	for i, h := range hosts {
		parts[i] = fmt.Sprintf("%s: libvirt %s, QEMU %s", h, v[h][0], v[h][1])
	}
	return "libvirt/QEMU versions differ between the VM hosts (" + strings.Join(parts, "; ") +
		"): live migration from a newer QEMU to an older one can fail"
}
