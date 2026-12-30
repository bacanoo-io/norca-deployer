// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"fmt"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// RestartMarker records a deferred restart of a libvirt daemon: the
// restart waited for a running migration (section 6.4 of the design).
const RestartMarker = "/var/lib/norca-deployer/libvirt-restart-pending"

// virshSystem is the virsh call on the local system socket. The timeout
// keeps a daemon that does not answer from hanging the apply (busybox
// timeout takes the same form; a timeout is a failed call).
const virshSystem = "timeout 20 virsh -c qemu:///system "

// CheckDeadline bounds the whole check of MigrationsRunning: when it runs
// out the answer is "unknown".
var CheckDeadline = 60 * time.Second

// Running returns the names of the domains that run or are paused.
func Running(conn connector.Connector) ([]string, error) {
	out, err := connector.QueryStdout(conn, virshSystem+"list --name")
	if err != nil {
		return nil, err
	}
	return strings.Fields(out), nil
}

// MigrationsRunning returns the domains that take part in a migration or
// run another job, and whether the answer is unknown.
//
// Only active domains are asked (virsh list without --all: running and
// paused). A defined domain that does not run, such as a template or the
// copy a migration leaves on its source, takes part in no migration, and
// domjobinfo fails on it ("domain is not running"). The destination of an
// incoming migration is active (paused), so it is still asked.
//
// A domain is busy when domjobinfo reports a job type other than None
// (an outgoing migration, also an incoming one on the destination), when
// domstate --reason reports a migration state (stateBusy), or when
// either call fails: what cannot be asked is not known to be idle. The one
// exception is a domain that stopped between the list and the query:
// domjobinfo fails on it, and domstate, asked after it, answers shut off.
//
// The answer is unknown when virsh list fails or the deadline runs out
// before every domain was asked. The caller then decides from the state of
// the daemon: an unknown answer never allows a restart on its own.
//
// Over a preview it is unknown without a question: virsh can start a daemon
// through its socket, and a preview changes nothing.
func MigrationsRunning(conn connector.Connector) (busy []string, unknown bool) {
	if _, ok := conn.(*connector.PreviewConn); ok {
		return nil, true
	}
	deadline := time.Now().Add(CheckDeadline)
	out, err := connector.QueryStdout(conn, virshSystem+"list --name")
	if err != nil {
		return nil, true
	}
	for d := range strings.FieldsSeq(out) {
		if !time.Now().Before(deadline) {
			unknown = true
			break
		}
		q := connector.ShellQuote(d)
		job, jerr := connector.QueryStdout(conn, virshSystem+"domjobinfo "+q)
		st, serr := connector.QueryStdout(conn, virshSystem+"domstate --reason "+q)
		jt := parseJobType(job)
		state, reason := parseStateReason(st)
		if jerr != nil && serr == nil && state == stateShutOff {
			continue
		}
		if jerr != nil || serr != nil || (jt != "" && jt != "None") || stateBusy(state, reason) {
			busy = append(busy, d)
		}
	}
	return busy, unknown
}

// stateShutOff is the state virsh domstate gives an inactive domain.
const stateShutOff = "shut off"

// stateBusy reports whether a state and reason of domstate --reason mean a
// migration in flight. The reason names are those of virsh (libvirt's
// VIR_DOMAIN_PAUSED_MIGRATION, VIR_DOMAIN_PAUSED_POSTCOPY,
// VIR_DOMAIN_RUNNING_POSTCOPY): "paused (migrating)" is the source or the
// destination before the switch, "paused (post-copy)" and
// "running (post-copy)" the post-copy phase. "running (migrated)" is not
// busy: it stays on a destination domain after the migration ended.
// "post-copy failed" waits for the operator and is not matched.
func stateBusy(state, reason string) bool {
	switch state {
	case "paused":
		return reason == "migrating" || reason == "post-copy"
	case "running":
		return reason == "post-copy"
	}
	return false
}

// parseJobType returns the value of the "Job type:" line of domjobinfo.
func parseJobType(out string) string {
	for line := range strings.SplitSeq(out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "Job type:"); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// parseStateReason splits the output of domstate --reason ("paused
// (migrating)") into the state and the reason.
func parseStateReason(out string) (state, reason string) {
	s := strings.TrimSpace(out)
	if i := strings.Index(s, "("); i >= 0 && strings.HasSuffix(s, ")") {
		return strings.TrimSpace(s[:i]), s[i+1 : len(s)-1]
	}
	return s, ""
}

// RestartMarkerNote is the warning of a deferred restart.
func RestartMarkerNote(domains []string, services string) string {
	return fmt.Sprintf("libvirt: a migration runs (%s): the restart of %s is deferred to the next apply",
		strings.Join(domains, ", "), services)
}

// RestartUnknownNote is the warning of a restart deferred because the
// check could not tell.
func RestartUnknownNote(services string) string {
	return fmt.Sprintf("libvirt: cannot determine whether a migration runs: the restart of %s is deferred to the next apply", services)
}
