// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"fmt"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// MonolithicNote is said when a node of the RHEL family keeps the
// monolithic libvirtd its operator enabled.
const MonolithicNote = "libvirt: the monolithic libvirtd is enabled; kept"

// DefaultNetworkMessage is the note of libvirt's default NAT network,
// which the deployer leaves alone.
const DefaultNetworkMessage = "libvirt: the default network (virbr0) is defined and left alone"

// quoteAll shell-quotes each name and joins them with spaces.
func quoteAll(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = connector.ShellQuote(n)
	}
	return strings.Join(q, " ")
}

// DaemonSteps are the steps that make the daemon of a profile run: its
// units enabled and started (section 4.2 of the design), and libvirt-guests
// disabled when the block turns it off. Each step checks the state first.
// None restarts the agent or a libvirt daemon.
func DaemonSteps(p *Profile, c *config.LibvirtConfig) []step.Step {
	if p.OpenRC {
		return openRCDaemonSteps(p)
	}
	var steps []step.Step
	if len(p.Sockets) > 0 {
		var check []string
		for _, s := range p.Sockets {
			q := connector.ShellQuote(s)
			check = append(check, "systemctl is-enabled --quiet "+q+" && systemctl is-active --quiet "+q)
		}
		steps = append(steps, step.Step{
			Name:  "libvirt sockets",
			Check: strings.Join(check, " && "),
			Apply: "systemctl enable --now " + quoteAll(p.Sockets) + "\n" +
				"log " + connector.ShellQuote("libvirt sockets enabled and started: "+strings.Join(p.Sockets, " ")),
		})
	}
	if len(p.Services) > 0 {
		var check []string
		for _, s := range p.Services {
			check = append(check, "systemctl is-enabled --quiet "+connector.ShellQuote(s))
		}
		// Enabled, not started: the sockets start the daemon on demand,
		// and at boot the service starts the autostarted domains.
		steps = append(steps, step.Step{
			Name:  "libvirt services",
			Check: strings.Join(check, " && "),
			Apply: "systemctl enable " + quoteAll(p.Services) + "\n" +
				"log " + connector.ShellQuote("libvirt services enabled: "+strings.Join(p.Services, " ")),
		})
	}
	if c.GuestsOff() && p.GuestsUnit != "" {
		// Disabled, never stopped: the stop of libvirt-guests suspends or
		// shuts down the running domains.
		q := connector.ShellQuote(p.GuestsUnit)
		steps = append(steps, step.Step{
			Name:  "libvirt-guests disabled",
			Check: "! systemctl is-enabled --quiet " + q,
			Apply: "systemctl disable " + q + "\n" +
				"log " + connector.ShellQuote(p.GuestsUnit+" disabled (libvirt.disable_guests_service)"),
		})
	}
	return steps
}

// openRCDaemonSteps add the services of an OpenRC profile to the default
// runlevel and start them. libvirt-guests is not added by the packages
// there, so there is nothing to disable.
func openRCDaemonSteps(p *Profile) []step.Step {
	steps := make([]step.Step, 0, len(p.Services))
	for _, s := range p.Services {
		q := connector.ShellQuote(s)
		inRunlevel := "[ -e " + connector.ShellQuote("/etc/runlevels/default/"+s) + " ]"
		started := "rc-service " + q + " status >/dev/null 2>&1"
		steps = append(steps, step.Step{
			Name:  "libvirt service " + s,
			Check: inRunlevel + " && " + started,
			Apply: inRunlevel + " || rc-update add " + q + " default >/dev/null\n" +
				started + " || rc-service " + q + " start >/dev/null\n" +
				"log " + connector.ShellQuote(s+" in the default runlevel and started"),
		})
	}
	return steps
}

// DetectMonolithic returns the profile of the daemon a node runs: on the
// RHEL family an enabled libvirtd.service (the operator chose the
// monolithic daemon) is kept, with its sockets, TLS socket and
// configuration file, instead of the modular daemons. The deployer never
// switches the daemon mode. The profile it is given is not changed. When
// the result is monolithic and p is not, the caller says MonolithicNote.
func DetectMonolithic(conn connector.Connector, p *Profile) (*Profile, error) {
	if p.Family != host.FamilyRHEL || !p.Modular {
		return p, nil
	}
	out, err := conn.ExecuteCommand("systemctl is-enabled libvirtd.service 2>/dev/null || true")
	if err != nil {
		return nil, fmt.Errorf("libvirt: the state of libvirtd.service: %w", err)
	}
	if strings.TrimSpace(out) != "enabled" {
		return p, nil
	}
	mono := *p
	mono.monolithicSystemd()
	return &mono, nil
}

// DefaultNetworkNote returns DefaultNetworkMessage when libvirt's default
// network is defined on the node, and "" otherwise (also when virsh cannot
// tell).
func DefaultNetworkNote(conn connector.Connector) string {
	out, err := conn.ExecuteCommand("timeout 30 virsh -c qemu:///system net-info default >/dev/null 2>&1 && echo yes || true")
	if err != nil || strings.TrimSpace(out) != "yes" {
		return ""
	}
	return DefaultNetworkMessage
}
