// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"fmt"
	"slices"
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

// DefaultNetworkFile is the definition of libvirt's default network
// (virbr0); libvirt-daemon-config-network installs it.
const DefaultNetworkFile = "/etc/libvirt/qemu/networks/default.xml"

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
// None restarts the agent or a libvirt daemon, and none stops one: a socket
// starts here only while its service does not run, since systemd refuses
// to start a socket whose service is active ("Socket service
// libvirtd.service already active, refusing"). The sockets left inactive
// start inside the guarded restart (InactiveSockets, SocketsStartCommand).
func DaemonSteps(p *Profile, c *config.LibvirtConfig) []step.Step {
	if p.OpenRC {
		return openRCDaemonSteps(p, c)
	}
	var steps []step.Step
	if len(p.Sockets) > 0 {
		check := make([]string, 0, len(p.Sockets))
		apply := []string{"systemctl enable " + quoteAll(p.Sockets)}
		for _, s := range p.Sockets {
			q := connector.ShellQuote(s)
			// A socket whose service runs stays inactive (the apply does
			// not start it): that is the state the step leaves.
			check = append(check, "systemctl is-enabled --quiet "+q+" && { systemctl is-active --quiet "+q+" || systemctl is-active --quiet "+
				connector.ShellQuote(socketService(s))+"; }")
			apply = append(apply, "systemctl is-active --quiet "+q+" || systemctl is-active --quiet "+
				connector.ShellQuote(socketService(s))+" || systemctl start "+q+" || warn "+
				connector.ShellQuote("libvirt: "+s+" did not start here"))
		}
		apply = append(apply, "log "+connector.ShellQuote("libvirt sockets enabled: "+strings.Join(p.Sockets, " ")))
		steps = append(steps, step.Step{
			Name:  "libvirt sockets",
			Check: strings.Join(check, " && "),
			Apply: strings.Join(apply, "\n"),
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

// guestsFunctions name the runlevels with libvirt-guests. A link that leads nowhere
// counts, as it does for the VM driver of Norca.
const guestsFunctions = `guests_runlevels() {
  for guests_l in /etc/runlevels/*/libvirt-guests; do
    if [ -e "$guests_l" ] || [ -L "$guests_l" ]; then
      guests_l=${guests_l%/*}
      echo "${guests_l##*/}"
    fi
  done
}
`

// openRCDaemonSteps add the services of an OpenRC profile to the default
// runlevel and start them. The packages leave libvirt-guests in no runlevel. If
// somebody added it, it goes out of them, and it is never stopped, as with systemd.
func openRCDaemonSteps(p *Profile, c *config.LibvirtConfig) []step.Step {
	steps := make([]step.Step, 0, len(p.Services)+1)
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
	if c.GuestsOff() {
		steps = append(steps, step.Step{
			Name:      "libvirt-guests disabled",
			Functions: guestsFunctions,
			Check:     `[ -z "$(guests_runlevels)" ]`,
			Apply: "for guests_r in $(guests_runlevels); do\n" +
				"  rc-update del " + connector.ShellQuote(p.GuestsUnit) + " \"$guests_r\" >/dev/null\n" +
				"done\n" +
				"log " + connector.ShellQuote(p.GuestsUnit+" taken out of the runlevels (libvirt.disable_guests_service)"),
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
	out, err := connector.QueryStdout(conn, "systemctl is-enabled libvirtd.service 2>/dev/null || true")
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
// network is defined on the node, and "" otherwise (also when the file
// cannot be checked). It reads the definition: asking virsh would start
// the daemon through its socket.
func DefaultNetworkNote(conn connector.Connector) string {
	if ok, err := conn.FileExists(DefaultNetworkFile); err != nil || !ok {
		return ""
	}
	return DefaultNetworkMessage
}

// keptServices are never stopped: virtlogd holds the log pipes of the
// running QEMU processes and virtlockd their locks; libvirt re-executes
// them, it never restarts them.
var keptServices = []string{"virtlogd.service", "virtlockd.service"}

// socketService is the service a libvirt socket unit starts: the daemon its
// name begins with (libvirtd-ro.socket starts libvirtd.service).
func socketService(sock string) string {
	name, _, _ := strings.Cut(strings.TrimSuffix(sock, ".socket"), "-")
	return name + ".service"
}

// StoppableSockets splits sockets into those whose service a guarded
// start may stop and those of virtlogd and virtlockd, which are kept.
func StoppableSockets(sockets []string) (stoppable, kept []string) {
	for _, s := range sockets {
		if slices.Contains(keptServices, socketService(s)) {
			kept = append(kept, s)
		} else {
			stoppable = append(stoppable, s)
		}
	}
	return stoppable, kept
}

// InactiveSockets returns the sockets of a systemd profile that are not
// active, in the order of the profile: after the daemon steps, those whose
// service ran. A preview did not run the steps, so it leaves out those whose
// service does not run. nil on OpenRC, which has no sockets.
func InactiveSockets(conn connector.Connector, p *Profile) ([]string, error) {
	if len(p.Sockets) == 0 {
		return nil, nil
	}
	cmd := "for s in " + quoteAll(p.Sockets) + `; do systemctl is-active --quiet "$s" || echo "$s"; done`
	if _, ok := conn.(*connector.PreviewConn); ok {
		cmd = ""
		for _, s := range p.Sockets {
			q := connector.ShellQuote(s)
			cmd += "systemctl is-active --quiet " + q + " || ! systemctl is-active --quiet " + connector.ShellQuote(socketService(s)) + " || echo " + q + "\n"
		}
	}
	out, err := connector.QueryStdout(conn, cmd)
	if err != nil {
		return nil, fmt.Errorf("libvirt: the state of the sockets: %w", err)
	}
	var inactive []string
	for line := range strings.Lines(out) {
		if s := strings.TrimSpace(line); slices.Contains(p.Sockets, s) {
			inactive = append(inactive, s)
		}
	}
	return inactive, nil
}

// SocketsStartCommand starts sockets whose service runs: the services stop
// and the sockets start, then the services start again and take over the
// sockets' fds. A connection to a service's other sockets can start it
// again in between, so the pair is tried three times. The command fails
// unless every socket is active at the end; the services are started in
// either case, so the host is not left without its daemons. The sockets
// of virtlogd and virtlockd are left out (StoppableSockets). It runs only
// where a restart may run (no migration). "" when nothing is left.
func SocketsStartCommand(sockets []string) string {
	sockets, _ = StoppableSockets(sockets)
	if len(sockets) == 0 {
		return ""
	}
	var services, active []string
	for _, s := range sockets {
		if svc := socketService(s); !slices.Contains(services, svc) {
			services = append(services, svc)
		}
		active = append(active, "systemctl is-active --quiet "+connector.ShellQuote(s))
	}
	svc, socks := quoteAll(services), quoteAll(sockets)
	return "i=0; until systemctl stop " + svc + " && systemctl start " + socks + "; do " +
		"i=$((i+1)); [ \"$i\" -ge 3 ] && break; sleep 1; done; " +
		"systemctl start " + svc + "; " + strings.Join(active, " && ")
}

// KeptSocketsNote is the warning about sockets of virtlogd or virtlockd
// that are not active while their service runs: the deployer does not stop
// those services to start them.
func KeptSocketsNote(kept []string) string {
	return "libvirt: " + strings.Join(kept, " ") + " not active and not started: virtlogd and virtlockd are never stopped " +
		"(they hold the logs and locks of the running domains); start the sockets when no domain runs"
}
