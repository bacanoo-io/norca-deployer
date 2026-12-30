// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package service installs, restarts and removes the Norca agent as a
// service of the init system of a node: systemd on Linux, the service
// manager of Windows. Install and removal are steps; the restart and the
// status stay calls, because the rolling restart waits on them.
package service

import (
	"fmt"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
)

// UnitPath is the systemd unit of the agent on a Linux node.
const UnitPath = "/etc/systemd/system/norca.service"

// Name is the service of the agent.
const Name = "norca"

// Manager is the driver of an init system.
type Manager interface {
	// InstallSteps register and enable the service; the agent is not
	// started (the rolling restart starts it). A change of the service
	// definition needs the agent restarted.
	InstallSteps(paths *storage.ResolvedPaths, unit Unit) []step.Step
	// RemoveSteps stop and remove the service (decommission).
	RemoveSteps(paths *storage.ResolvedPaths) []step.Step
	// Restart restarts the agent without a drain on shutdown: on Linux
	// the agent is stopped with SIGTERM (see NoDrainFlag).
	Restart(conn connector.Connector, paths *storage.ResolvedPaths) error
	// IsRunning reports whether the agent runs.
	IsRunning(conn connector.Connector) bool
	// IsInstalled reports whether the node has the service, running or not.
	IsInstalled(conn connector.Connector) (bool, error)
	// Configs are the paths of the configuration that the service gives the agent (-config).
	Configs(conn connector.Connector) ([]string, error)
	// Stop stops the agent with the stop signal of the init system
	// (SIGINT), and leaves the service installed.
	Stop(conn connector.Connector) error
	// StopCommand is what a person types on the node to stop the agent.
	StopCommand() string
}

// What Restart and Stop do, for a preview.
const (
	restarts = "the norca service restarts"
	stops    = "the norca service stops"
)

// Unit is what the service of the agent of one node is rendered with.
type Unit struct {
	// FDLimit is the limit of open files of the agent; 0 is 65536.
	FDLimit int
	// StopTimeout is how long a stop of the agent may take before the
	// init system kills it; 0 is DefaultStopTimeout.
	StopTimeout time.Duration
	// NoStopTimeout lets a stop take any time: a drain on shutdown
	// without a deadline.
	NoStopTimeout bool
	// NotAtBoot: the agent runs only when somebody starts it, and not after a restart of the
	// machine.
	NotAtBoot bool
}

// DefaultStopTimeout is the stop timeout of an agent that does not drain its
// node on shutdown (the default of systemd).
const DefaultStopTimeout = 90 * time.Second

// openRCNoTimeout is the stop timeout of OpenRC for a stop that may take any
// time: OpenRC has no "infinity", so a year.
const openRCNoTimeout = 365 * 24 * time.Hour

func (u Unit) fdLimit() int {
	if u.FDLimit <= 0 {
		return 65536
	}
	return u.FDLimit
}

// stopTimeout is the stop timeout, DefaultStopTimeout for none, rounded up
// to whole seconds.
func (u Unit) stopTimeout() time.Duration {
	t := u.StopTimeout
	if t <= 0 {
		t = DefaultStopTimeout
	}
	return (t + time.Second - 1).Truncate(time.Second)
}

// systemdStopTimeout is the value of TimeoutStopSec.
func (u Unit) systemdStopTimeout() string {
	if u.NoStopTimeout {
		return "infinity"
	}
	return fmt.Sprintf("%ds", int64(u.stopTimeout()/time.Second))
}

// openRCStopSeconds is the time of SIGINT in the retry schedule of OpenRC.
func (u Unit) openRCStopSeconds() int64 {
	if u.NoStopTimeout {
		return int64(openRCNoTimeout / time.Second)
	}
	return int64(u.stopTimeout() / time.Second)
}

// NoDrainFlag is the flag of a restart by the deployer. A client with
// drain_on_shutdown has leave_on_interrupt only, so SIGINT drains the node
// and SIGTERM does not. The stop of the service sends SIGTERM when it finds
// the flag, and removes it; every other stop (a reboot, systemctl stop,
// rc-service norca stop) sends SIGINT. The start removes a stale flag. It
// lives in /run, which a reboot empties.
const NoDrainFlag = "/run/norca/restart-without-drain"

// withoutDrain runs restart, the restart command of the init system, with
// the flag set first. When the command fails, the flag is removed, so that
// it cannot make a later stop skip the drain.
func withoutDrain(flag, restart string) string {
	dir := flag[:strings.LastIndex(flag, "/")]
	return "mkdir -p " + dir + " && : >" + flag + " && " + restart +
		" || { norca_rc=$?; rm -f " + flag + "; exit $norca_rc; }"
}

// systemdStop is the ExecStop of the unit: SIGTERM with the flag (which it
// removes), SIGINT without, then the wait until the agent ended, so that
// systemd sends no second signal (KillSignal) while it drains: a second
// signal ends the drain. "$$" is a "$" for the shell.
const systemdStop = `/bin/sh -c 'norca_sig=INT; ` +
	`if [ -e ` + NoDrainFlag + ` ]; then rm -f ` + NoDrainFlag + `; norca_sig=TERM; fi; ` +
	`[ -n "$${MAINPID}" ] || exit 0; ` +
	`kill -s "$$norca_sig" "$${MAINPID}"; ` +
	`while kill -0 "$${MAINPID}" 2>/dev/null; do sleep 0.2; done'`

// LinuxUnit renders the systemd unit. The agent runs as root: clients need
// it for the exec driver, CNI and network policies. The stop sends SIGINT,
// or SIGTERM for a restart of the deployer (NoDrainFlag), and may take the
// stop timeout of the unit; after it systemd sends SIGINT (a second signal
// ends a drain) and, after the timeout again, SIGKILL.
func LinuxUnit(paths *storage.ResolvedPaths, unit Unit) string {
	return fmt.Sprintf(`[Unit]
Description=Norca Orchestration Agent
Documentation=https://github.com/bacanoo-io/norca
After=network-online.target
Wants=network-online.target

[Service]
ExecStartPre=-/bin/rm -f %s
ExecReload=/bin/kill -HUP $MAINPID
ExecStart=%s/norca agent -config=%s/norca.hcl
ExecStop=%s
KillMode=process
KillSignal=SIGINT
TimeoutStopSec=%s
LimitNOFILE=%d
LimitNPROC=524288
Restart=on-failure
RestartSec=5s
TasksMax=infinity
OOMScoreAdjust=-1000

[Install]
WantedBy=multi-user.target
`, NoDrainFlag, paths.BinDir, paths.ConfigDir, systemdStop, unit.systemdStopTimeout(), unit.fdLimit())
}

// Systemd is the driver of systemd.
type Systemd struct{}

var _ Manager = Systemd{}

// wantsDir and wantsLink are where systemctl enable links the unit
// (WantedBy).
const (
	wantsDir  = "/etc/systemd/system/multi-user.target.wants"
	wantsLink = wantsDir + "/" + Name + ".service"
)

// InstallSteps implements Manager: the unit (systemd reloads it when it
// changed) and its enable. Without systemctl (a container while an image
// is built) the unit is enabled the way systemctl does it, with the link
// of its WantedBy target.
func (Systemd) InstallSteps(paths *storage.ResolvedPaths, unit Unit) []step.Step {
	atBoot := step.Step{
		Name: "norca service enabled",
		Check: "if command -v systemctl >/dev/null 2>&1; then\n  systemctl is-enabled --quiet " + Name + " 2>/dev/null\nelse\n" +
			"  [ \"$(readlink " + wantsLink + " 2>/dev/null || true)\" = " + UnitPath + " ]\nfi",
		Apply: "if command -v systemctl >/dev/null 2>&1; then\n  systemctl enable --quiet " + Name + "\n  log \"" + Name + " enabled\"\nelse\n" +
			"  mkdir -p " + wantsDir + "\n  ln -sfn " + UnitPath + " " + wantsLink + "\n" +
			"  log \"systemctl not found: " + Name + " enabled with the link " + wantsLink + "\"\nfi",
	}
	if unit.NotAtBoot {
		atBoot = step.Step{
			Name:  "norca service not enabled",
			Check: "[ ! -L " + wantsLink + " ]",
			Apply: "if command -v systemctl >/dev/null 2>&1; then\n  systemctl disable --quiet " + Name + "\nelse\n  rm -f " + wantsLink + "\nfi\n" +
				"log \"" + Name + " does not start with the machine\"",
		}
	}
	return []step.Step{
		{
			Name:  "systemd unit",
			Files: []step.File{{Path: UnitPath, Mode: 0o644, Content: []byte(LinuxUnit(paths, unit))}},
			// Nothing to do unless the unit changed.
			Check:   "true",
			Apply:   "if [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; then\n  systemctl daemon-reload\nfi",
			Restart: true,
		},
		atBoot,
	}
}

// RemoveSteps implements Manager. The unit has KillMode=process, so the stop
// leaves the task executors and the log plugins of the agent (norca
// executor, logmon, docker_logger) running in its cgroup: they are killed
// while the unit still exists, so that nothing of the agent outlives it.
// The kill names no --kill-whom: systemd before 252 calls that option
// --kill-who and refuses the other name, and "all" is the default of both.
func (Systemd) RemoveSteps(*storage.ResolvedPaths) []step.Step {
	return []step.Step{{
		Name: "norca service removed",
		Apply: "systemctl disable --now " + Name + " >/dev/null 2>&1 || true\n" +
			"systemctl kill --signal=SIGKILL " + Name + " >/dev/null 2>&1 || true\n" +
			"rm -f " + UnitPath + "\n" +
			"systemctl daemon-reload >/dev/null 2>&1 || true\n" +
			"systemctl reset-failed " + Name + " >/dev/null 2>&1 || true",
		Preview: removePreview(UnitPath),
	}}
}

// removePreview tells what RemoveSteps does on a Linux node that has a file of
// the service: the agent stops, and the files go.
func removePreview(files ...string) string {
	var b strings.Builder
	for _, f := range files {
		fmt.Fprintf(&b, "if [ -e %[1]s ] || [ -L %[1]s ]; then printf 'removed %%s\\n' %[1]s; norca_there=1; fi\n", f)
	}
	return b.String() + "if [ -n \"${norca_there:-}\" ]; then log \"the norca service stops\"; fi"
}

// Restart implements Manager: the flag makes the stop send SIGTERM, which
// does not drain the node.
func (Systemd) Restart(conn connector.Connector, _ *storage.ResolvedPaths) error {
	out, err := connector.Change(conn, restarts, withoutDrain(NoDrainFlag, "systemctl restart "+Name))
	if err != nil {
		return fmt.Errorf("systemctl restart norca failed: %w (output: %s)", err, out)
	}
	return nil
}

// Stop implements Manager: the unit stops the agent with SIGINT (ExecStop)
// and waits until it exited.
func (Systemd) Stop(conn connector.Connector) error {
	out, err := connector.Change(conn, stops, Systemd{}.StopCommand())
	if err != nil {
		return fmt.Errorf("systemctl stop norca failed: %w (output: %s)", err, out)
	}
	return nil
}

// StopCommand implements Manager.
func (Systemd) StopCommand() string { return "systemctl stop " + Name }

// IsRunning implements Manager.
func (Systemd) IsRunning(conn connector.Connector) bool {
	// The exit status, not the output: a warning of sudo on standard
	// error would make "active" another text.
	_, err := connector.Query(conn, "systemctl is-active --quiet "+Name)
	return err == nil
}

// IsInstalled implements Manager.
func (Systemd) IsInstalled(conn connector.Connector) (bool, error) { return conn.FileExists(UnitPath) }

// Configs implements Manager.
func (Systemd) Configs(conn connector.Connector) ([]string, error) { return configsOf(conn, UnitPath) }

// WindowsImagePath is the quoted service command line; the quotes keep paths
// with spaces (C:\Program Files) working and avoid the unquoted service path
// problem.
func WindowsImagePath(paths *storage.ResolvedPaths) string {
	return fmt.Sprintf(`"%s\norca.exe" agent -config="%s\norca.hcl"`, paths.BinDir, paths.ConfigDir)
}

// Windows is the driver of the service manager of Windows.
type Windows struct{}

var _ Manager = Windows{}

// InstallSteps implements Manager: the service with its command line and
// its restart on failure; a new or changed command line is a change.
func (Windows) InstallSteps(paths *storage.ResolvedPaths, unit Unit) []step.Step {
	startup := "Automatic"
	if unit.NotAtBoot {
		startup = "Manual"
	}
	image := connector.PSQuote(WindowsImagePath(paths))
	return []step.Step{{
		Name:       "windows service",
		PowerShell: true,
		Lines:      true,
		Restart:    true,
		Apply: windowsServiceScript(image, `
  New-Service -Name norca -DisplayName 'Norca Orchestration Agent' -BinaryPathName `+image+` -StartupType `+startup+` | Out-Null`, `
    Set-ItemProperty -Path $key -Name ImagePath -Value `+image, `
  Set-Service -Name norca -StartupType `+startup) + `
sc.exe failure norca reset= 86400 actions= restart/5000/restart/10000// | Out-Null`,
		Preview: windowsServiceScript(image, "", "", ""),
	}}
}

// windowsServiceScript tells whether the service is missing or has another
// command line. create, set and always are the changes, each with the line end
// before it; Preview has none.
func windowsServiceScript(image, create, set, always string) string {
	return `$svc = Get-Service -Name norca -ErrorAction SilentlyContinue
if (-not $svc) {` + create + `
  'changed norca service'
} else {
  $key = 'HKLM:\SYSTEM\CurrentControlSet\Services\norca'
  if ((Get-ItemProperty -Path $key).ImagePath -ne ` + image + `) {` + set + `
    'changed norca service'
  }` + always + `
}`
}

// RemoveSteps implements Manager.
func (Windows) RemoveSteps(*storage.ResolvedPaths) []step.Step {
	return []step.Step{{
		Name:       "windows service removed",
		PowerShell: true,
		Apply: "Stop-Service -Name norca -ErrorAction SilentlyContinue; " +
			"if (Get-Service -Name norca -ErrorAction SilentlyContinue) { sc.exe delete norca | Out-Null }",
		Preview: "if (Get-Service -Name norca -ErrorAction SilentlyContinue) { 'log the norca service stops and is deleted' }",
	}}
}

// Restart implements Manager: a staged binary (norca.exe.new) is swapped in
// while the service is stopped. A Windows service has one stop, which
// reaches the agent as an interrupt: the generator writes no
// leave_on_interrupt for a Windows node, so the restart does not drain.
func (Windows) Restart(conn connector.Connector, paths *storage.ResolvedPaths) error {
	exe := paths.BinDir + `\norca.exe`
	staged := exe + connector.PendingSuffix
	script := `Stop-Service -Name norca -ErrorAction SilentlyContinue
(Get-Service -Name norca).WaitForStatus('Stopped', '00:01:00')
if (Test-Path -LiteralPath ` + connector.PSQuote(staged) + `) { Move-Item -Force -LiteralPath ` + connector.PSQuote(staged) + ` -Destination ` + connector.PSQuote(exe) + ` }
Start-Service -Name norca`
	if out, err := connector.Change(conn, restarts, script); err != nil {
		return fmt.Errorf("failed to restart the Windows service: %w (output: %s)", err, out)
	}
	return nil
}

// Stop implements Manager: the service stop reaches the agent as an
// interrupt.
func (Windows) Stop(conn connector.Connector) error {
	script := `Stop-Service -Name norca -ErrorAction Stop
(Get-Service -Name norca).WaitForStatus('Stopped', '00:01:00')`
	if out, err := connector.Change(conn, stops, script); err != nil {
		return fmt.Errorf("failed to stop the Windows service: %w (output: %s)", err, out)
	}
	return nil
}

// StopCommand implements Manager.
func (Windows) StopCommand() string { return "Stop-Service -Name " + Name }

// IsRunning implements Manager.
func (Windows) IsRunning(conn connector.Connector) bool {
	out, err := connector.Query(conn, "(Get-Service -Name norca -ErrorAction SilentlyContinue).Status")
	return err == nil && strings.TrimSpace(out) == "Running"
}

// IsInstalled implements Manager. The answer is a word, because an empty one
// can be that of a node which does not answer.
func (Windows) IsInstalled(conn connector.Connector) (bool, error) {
	out, err := connector.Query(conn, "if (Get-Service -Name norca -ErrorAction SilentlyContinue) { 'present' } else { 'absent' }")
	switch out = strings.TrimSpace(out); {
	case err != nil:
		return false, fmt.Errorf("the norca service: %w (output: %s)", err, out)
	case out != "present" && out != "absent":
		return false, fmt.Errorf("the norca service: unexpected output %q", out)
	}
	return out == "present", nil
}

const askImagePath = `(Get-ItemProperty -LiteralPath 'HKLM:\SYSTEM\CurrentControlSet\Services\norca' -Name ImagePath -ErrorAction Stop).ImagePath`

// Configs implements Manager.
func (Windows) Configs(conn connector.Connector) ([]string, error) {
	out, err := connector.Query(conn, askImagePath)
	if err != nil {
		return nil, fmt.Errorf("the command line of the service %s cannot be read: %w", Name, err)
	}
	return configsIn(out), nil
}

// For returns the driver of a node the apply did not probe: Windows or
// systemd by the platform of the plan.
func For(windows bool) Manager {
	if windows {
		return Windows{}
	}
	return Systemd{}
}
