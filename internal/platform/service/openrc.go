// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"fmt"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
)

// InitScriptPath is the OpenRC service of the agent on a Linux node.
const InitScriptPath = "/etc/init.d/" + Name

// runlevelLink is where rc-update add links the service of the default
// runlevel.
const runlevelLink = "/etc/runlevels/default/" + Name

// OpenRCScript renders the OpenRC service of the agent. supervise-daemon
// runs it as systemd's unit does: restarted 5 seconds after it ended,
// stopped with SIGINT (SIGKILL after the stop timeout of the unit), only
// the agent signalled (its task executors keep running, as with
// KillMode=process), the limits of the unit, an OOM score of -1000, its
// output in syslog (systemd: the journal), and reload sends SIGHUP.
//
// supervise-daemon takes the signal of the stop when the service starts, so
// the restart of the deployer (NoDrainFlag) sends SIGTERM from stop(): it
// waits until the agent ended and stops the supervisor before its respawn
// (5 seconds after the end), whose stop then signals nothing.
func OpenRCScript(paths *storage.ResolvedPaths, unit Unit) string {
	stop := unit.openRCStopSeconds()
	return fmt.Sprintf(`#!/sbin/openrc-run
# Managed by norca-deployer. Do not edit.
name="norca"
description="Norca Orchestration Agent"

supervisor=supervise-daemon
command="%s/norca"
command_args="agent -config=%s/norca.hcl"
# The output goes to syslog, as systemd sends it to the journal.
output_logger="logger -t norca -p daemon.info"
error_logger="logger -t norca -p daemon.err"
# Restart the agent when it ends (systemd: Restart=on-failure, RestartSec=5s).
respawn_delay=5
respawn_max=0
# Stop with SIGINT (systemd: ExecStop), SIGKILL after the stop timeout
# (systemd: TimeoutStopSec). Only the agent is signalled: its task executors
# keep running (systemd: KillMode=process), and the cgroup of the service is
# not emptied.
retry="SIGINT/%d/SIGKILL/5"
rc_cgroup_cleanup="no"
# systemd: LimitNOFILE, LimitNPROC.
rc_ulimit="-n %d -u 524288"

extra_started_commands="reload"

depend() {
	need net
	use dns logger
	after firewall norca-nftables
}

start_pre() {
	# A stale flag of a restart without a drain (systemd: ExecStartPre).
	rm -f %s
	# systemd: OOMScoreAdjust=-1000; supervise-daemon and the agent inherit it.
	echo -1000 >/proc/self/oom_score_adj
}

# A restart of norca-deployer sets the flag: the agent gets SIGTERM, which
# does not drain the node, and the supervisor is stopped once the agent
# ended. Every other stop sends SIGINT (retry), which drains it.
stop() {
	if [ -e %s ]; then
		rm -f %s
		norca_pid="$(service_get_value child_pid)"
		if [ -n "$norca_pid" ] && kill -0 "$norca_pid" 2>/dev/null; then
			ebegin "Stopping ${name} without a drain"
			kill -TERM "$norca_pid"
			norca_waited=0
			while kill -0 "$norca_pid" 2>/dev/null && [ "$norca_waited" -lt %d ]; do
				sleep 0.2
				norca_waited=$((norca_waited + 1))
			done
			eend 0
		fi
	fi
	default_stop
}

reload() {
	ebegin "Reloading ${name}"
	supervise-daemon "${RC_SVCNAME}" --signal HUP
	eend $?
}
`, paths.BinDir, paths.ConfigDir, stop, unit.fdLimit(), NoDrainFlag, NoDrainFlag, NoDrainFlag, stop*5)
}

// OpenRC is the driver of OpenRC (Alpine).
type OpenRC struct{}

var _ Manager = OpenRC{}

// InstallSteps implements Manager: the service (a new or changed one needs
// the agent restarted) and its place in the default runlevel. Without
// rc-update (a container while an image is built) the service is added the
// way rc-update does it, with the link of the runlevel.
func (OpenRC) InstallSteps(paths *storage.ResolvedPaths, unit Unit) []step.Step {
	atBoot := step.Step{
		Name:  "norca service enabled",
		Check: "[ -e " + runlevelLink + " ]",
		Apply: "if command -v rc-update >/dev/null 2>&1; then\n  rc-update add " + Name + " default >/dev/null\n  log \"" + Name + " enabled\"\nelse\n" +
			"  mkdir -p /etc/runlevels/default\n  ln -sfn " + InitScriptPath + " " + runlevelLink + "\n" +
			"  log \"rc-update not found: " + Name + " enabled with the link " + runlevelLink + "\"\nfi",
	}
	if unit.NotAtBoot {
		atBoot = step.Step{
			Name:  "norca service not enabled",
			Check: "[ ! -L " + runlevelLink + " ]",
			Apply: "if command -v rc-update >/dev/null 2>&1; then\n  rc-update del " + Name + " default >/dev/null\nelse\n  rm -f " + runlevelLink + "\nfi\n" +
				"log \"" + Name + " does not start with the machine\"",
		}
	}
	return []step.Step{
		{
			Name:    "openrc service",
			Files:   []step.File{{Path: InitScriptPath, Mode: 0o755, Content: []byte(OpenRCScript(paths, unit))}},
			Restart: true,
		},
		atBoot,
	}
}

// serviceCgroupProcs are the process lists of the cgroup OpenRC gives the
// service: cgroup v2 (rc_cgroup_mode unified, the default), hybrid, and the
// named v1 hierarchy of OpenRC.
var serviceCgroupProcs = []string{
	"/sys/fs/cgroup/openrc." + Name + "/cgroup.procs",
	"/sys/fs/cgroup/unified/openrc." + Name + "/cgroup.procs",
	"/sys/fs/cgroup/openrc/" + Name + "/tasks",
}

// RemoveSteps implements Manager. The stop leaves the task executors and the
// log plugins of the agent running in the cgroup of the service
// (rc_cgroup_cleanup="no"): they are killed before the service goes. The
// cgroup_cleanup command of OpenRC is not used: it looks for the cgroup
// under another name than it creates in v2 (openrc.norca) and does nothing
// there.
func (OpenRC) RemoveSteps(*storage.ResolvedPaths) []step.Step {
	return []step.Step{{
		Name: "norca service removed",
		Apply: "rc-service " + Name + " stop >/dev/null 2>&1 || true\n" +
			"for norca_procs in " + strings.Join(serviceCgroupProcs, " ") + "; do\n" +
			"  [ -f \"$norca_procs\" ] || continue\n" +
			"  while read -r norca_pid; do kill -9 \"$norca_pid\" 2>/dev/null || true; done <\"$norca_procs\"\n" +
			"done\n" +
			"rc-update del " + Name + " default >/dev/null 2>&1 || true\n" +
			"rm -f " + runlevelLink + " " + InitScriptPath,
		Preview: removePreview(runlevelLink, InitScriptPath),
	}}
}

// Restart implements Manager: rc-service restart starts a stopped service
// too. The flag makes the stop send SIGTERM, which does not drain the node.
func (OpenRC) Restart(conn connector.Connector, _ *storage.ResolvedPaths) error {
	out, err := connector.Change(conn, restarts, withoutDrain(NoDrainFlag, "rc-service "+Name+" restart"))
	if err != nil {
		return fmt.Errorf("rc-service norca restart failed: %w (output: %s)", err, out)
	}
	return nil
}

// Stop implements Manager: SIGINT, SIGKILL after the stop timeout (retry of
// the script).
func (OpenRC) Stop(conn connector.Connector) error {
	out, err := connector.Change(conn, stops, OpenRC{}.StopCommand())
	if err != nil {
		return fmt.Errorf("rc-service norca stop failed: %w (output: %s)", err, out)
	}
	return nil
}

// StopCommand implements Manager.
func (OpenRC) StopCommand() string { return "rc-service " + Name + " stop" }

// IsRunning implements Manager: the status is 0 when the service is
// started (3 stopped, 32 crashed, 8 starting).
func (OpenRC) IsRunning(conn connector.Connector) bool {
	_, err := connector.Query(conn, "rc-service "+Name+" status >/dev/null 2>&1")
	return err == nil
}

// IsInstalled implements Manager.
func (OpenRC) IsInstalled(conn connector.Connector) (bool, error) {
	return conn.FileExists(InitScriptPath)
}

// Configs implements Manager.
func (OpenRC) Configs(conn connector.Connector) ([]string, error) {
	return configsOf(conn, InitScriptPath)
}
