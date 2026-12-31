// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// sudoNoise is what sudo can write to standard error with each command of a node.
const sudoNoise = "sudo: unable to resolve host vm-01: Name or service not known"

// What the node writes to standard error is no part of an answer: with it an apply does and
// says the same as without it, on each family and with each way of the plan.
func TestLibvirt_NoiseOfSudo(t *testing.T) {
	for _, tt := range []struct {
		name       string
		id, ver    string
		monolithic bool
		dev        string // the mode and the group of /dev/kvm
		tls        bool   // the TLS socket of libvirt is active already
	}{
		{name: "alpine", id: "alpine", ver: "3.22", dev: "600 root"},
		{name: "debian", id: "debian", ver: "12", dev: "660 kvm"},
		{name: "debian that listens", id: "debian", ver: "12", dev: "660 kvm", tls: true},
		{name: "rocky", id: "rocky", ver: "9.6"},
		{name: "rocky with libvirtd", id: "rocky", ver: "9.6", monolithic: true, dev: "666 kvm"},
	} {
		// did is what the applies of a node did and said.
		did := func(noise string, virshDown bool) []string {
			r, tg, h := migStepTarget(t, libvirtFacts(tt.id, tt.ver, "amd64"))
			h.Files["/etc/libvirt/libvirtd.conf"] = nil
			h.Responses["timeout 20 virtqemud --version"] = "virtqemud (libvirt) 11.3.0\n"
			h.Responses["timeout 20 libvirtd --version"] = "libvirtd (libvirt) 11.3.0\n"
			h.Responses["timeout 20 /usr/"] = "QEMU emulator version 10.0.0\n"
			h.Responses["timeout 20 stat"] = tt.dev + "\n"
			h.Responses["systemctl is-active 'lib"] = "inactive\n"
			h.Responses["systemctl is-active 'virt"] = "inactive\n"
			h.Responses["rc-service 'libvirtd' status"] = "inactive\n"
			if tt.monolithic {
				h.Responses["systemctl is-enabled libvirtd.service"] = "enabled\n"
			}
			if h.tlsActive = tt.tls; tt.tls {
				h.listening = "LISTEN 0 4096 *:16514 *:*\n"
			}
			answer := h.Handler
			h.Handler = func(cmd string) (string, error, bool) {
				switch {
				case strings.Contains(cmd, "test -c /dev/kvm"):
					if tt.dev == "" {
						return "no\n", nil, true
					}
					return "yes\n", nil, true
				case strings.Contains(cmd, "/proc/cpuinfo"):
					return "yes\n", nil, true
				case strings.HasPrefix(cmd, "timeout 20 virsh ") && virshDown:
					return "", errors.New("no answer"), true
				case strings.Contains(cmd, " list --name"):
					return "vm1\n", nil, true
				case strings.HasSuffix(cmd, " domjobinfo 'vm1'"):
					return "Job type:         None\n", nil, true
				case strings.HasSuffix(cmd, " domstate --reason 'vm1'"):
					return "running (booted)\n", nil, true
				case strings.HasPrefix(cmd, "timeout 20 virsh "):
					return "", errors.New("error: failed to get domain"), true
				}
				return answer(cmd)
			}
			h.Stderr = noise
			var res []string
			for _, migration := range []bool{false, true, true, false} {
				r.plan.Libvirt.Migration.Enabled = migration
				h.Commands, h.writes = nil, nil
				out, err := applyLibvirt(t, r, tg)
				if err != nil {
					t.Errorf("%s, noise %q, migration %t: %v", tt.name, noise, migration, err)
				}
				res = append(res, "migration "+map[bool]string{false: "off", true: "on"}[migration], out)
				res = append(res, slices.Concat(h.Commands, h.writes)...)
				h.done = true
			}
			return res
		}
		for _, virshDown := range []bool{false, true} {
			quiet, noisy := did("", virshDown), did(sudoNoise, virshDown)
			if !slices.ContainsFunc(quiet, func(s string) bool {
				return strings.HasPrefix(s, "systemctl restart ") || strings.HasPrefix(s, alpineRestart)
			}) {
				t.Errorf("%s: no restart without the noise:\n%s", tt.name, strings.Join(quiet, "\n"))
			}
			for i := range max(len(quiet), len(noisy)) {
				if i >= len(quiet) || i >= len(noisy) || quiet[i] != noisy[i] {
					t.Errorf("%s, virsh down %t: the node did\n%.400s\nand with the noise of sudo\n%.400s", tt.name, virshDown,
						strings.Join(quiet[min(i, len(quiet)):], "\n"), strings.Join(noisy[min(i, len(noisy)):], "\n"))
					break
				}
			}
		}
	}
}

// The addresses, the unit of libvirtd and the port are read in the preflight.
func TestLibvirtPortInUse_NoiseOfSudo(t *testing.T) {
	for _, id := range [][2]string{{"alpine", "3.22"}, {"debian", "12"}} {
		r, tg, h := migStepTarget(t, libvirtFacts(id[0], id[1], "amd64"))
		h.Stderr = sudoNoise
		if errs := r.checkLibvirtFacts(tg); len(errs) != 0 {
			t.Errorf("%s: %v", id[0], errs)
		}
		h.listening = "LISTEN 0 4096 *:16514 *:* users:((\"other\",pid=7,fd=3))\n"
		err := errors.Join(r.checkLibvirtFacts(tg)...)
		if err == nil || !strings.Contains(err.Error(), "port 16514 is in use by another program (other)") {
			t.Errorf("%s with another program: %v", id[0], err)
		}
		tg.conn = connector.Preview(h)
		h.listening = ""
		if errs := r.checkLibvirtFacts(tg); len(errs) != 0 {
			t.Errorf("%s, a preview: %v", id[0], errs)
		}
	}
}
