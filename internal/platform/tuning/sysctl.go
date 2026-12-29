// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package tuning tunes the host for the agent: the kernel modules and the
// sysctl settings of a Linux node, long paths on Windows. Its drivers
// return steps.
package tuning

import (
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
)

// The files of the Linux tuning.
const (
	SysctlConfigPath = "/etc/sysctl.d/99-norca-production.conf"
	// ModulesConfigPath persists the kernel modules: systemd-modules-load,
	// or the modules service of OpenRC (Alpine), loads them at boot.
	ModulesConfigPath = "/etc/modules-load.d/norca-bridge.conf"
)

// RecommendedSysctl are the sysctl settings of a Linux node.
const RecommendedSysctl = `# Norca Production Tuning & CNI Bridge Netfilter
net.ipv4.ip_forward = 1
net.ipv6.conf.all.forwarding = 1
net.bridge.bridge-nf-call-iptables = 1
net.bridge.bridge-nf-call-ip6tables = 1
net.bridge.bridge-nf-call-arptables = 1
fs.file-max = 2097152
fs.inotify.max_user_watches = 524288
fs.inotify.max_user_instances = 8192
vm.max_map_count = 262144
vm.overcommit_memory = 1
vm.swappiness = 1
net.core.somaxconn = 32768
net.ipv4.tcp_max_syn_backlog = 16384
net.ipv4.neigh.default.gc_thresh1 = 1024
net.ipv4.neigh.default.gc_thresh2 = 2048
net.ipv4.neigh.default.gc_thresh3 = 4096
`

// RecommendedModules are the kernel modules of the CNI bridge.
const RecommendedModules = `# Norca required kernel modules
bridge
br_netfilter
`

// Tuner is the driver of the tuning of a node.
type Tuner interface {
	// Steps tune the host (tuning.apply_sysctl, tuning.windows_long_paths).
	Steps() []step.Step
	// InitSteps make the init system able to start the services of the
	// host packages. They run on every apply, after the host packages and
	// before the post_packages scripts, which may start such a service.
	InitSteps() []step.Step
}

// Linux tunes a Linux node with systemd-modules-load and sysctl.
type Linux struct{}

var _ Tuner = Linux{}

// Steps implements Tuner: the kernel modules are persisted and loaded (a
// module that cannot be loaded now is a warning: it is loaded at boot); the
// sysctl settings are written and applied. A failed sysctl --system is an
// error where /proc/sys can be written, and a warning where it cannot (a
// container that builds an image): the settings apply at the next boot.
func (Linux) Steps() []step.Step {
	return []step.Step{
		{
			Name:  "kernel modules",
			Dirs:  []step.Dir{{Path: "/etc/modules-load.d", Mode: 0o755}},
			Files: []step.File{{Path: ModulesConfigPath, Mode: 0o644, Content: []byte(RecommendedModules)}},
			// The files are what is compared. Loading them again changes nothing.
			EveryTime: true,
			Apply: "if ! { modprobe bridge && modprobe br_netfilter; } >/dev/null 2>&1; then\n" +
				"  warn \"the modules bridge and br_netfilter could not be loaded now (they are loaded at boot)\"\nfi",
		},
		{
			Name:      "sysctl",
			Dirs:      []step.Dir{{Path: "/etc/sysctl.d", Mode: 0o755}},
			Files:     []step.File{{Path: SysctlConfigPath, Mode: 0o644, Content: []byte(RecommendedSysctl)}},
			EveryTime: true,
			Apply: "if ! sysctl_out=$(sysctl --system 2>&1); then\n" +
				"  if [ -w /proc/sys/net/ipv4/ip_forward ]; then\n" +
				"    die \"sysctl --system failed: $(printf '%s\\n' \"$sysctl_out\" | tail -n 3 | tr '\\n' ' ')\"\n" +
				"  fi\n" +
				"  warn \"sysctl --system failed: the settings apply at the next boot\"\nfi",
		},
	}
}

// InitSteps implements Tuner: systemd needs none (the packages reload its
// units, and it mounts the cgroups itself).
func (Linux) InitSteps() []step.Step { return nil }

// OpenRC tunes a Linux node whose init system is OpenRC (Alpine). The
// files are those of Linux: the modules and sysctl services of OpenRC read
// /etc/modules-load.d and /etc/sysctl.d at boot. The settings are applied
// now with sysctl -p (busybox has no sysctl --system, and its sysctl ends
// with 0 after an error, so its output is read). The modules and sysctl
// services are put into the boot runlevel when they are in none. The
// cgroups are the init steps' (InitSteps), which do not depend on the
// tuning.
type OpenRC struct{}

var _ Tuner = OpenRC{}

// openrcFunctions are the shell functions of the OpenRC tuning.
const openrcFunctions = `# openrc_enabled SERVICE is true when a runlevel of OpenRC has the service.
openrc_enabled() {
  for openrc_l in /etc/runlevels/*/"$1"; do
    [ -e "$openrc_l" ] && return 0
  done
  return 1
}

# openrc_cgroups is true when a cgroup file system is mounted on
# /sys/fs/cgroup (cgroup2: v2; tmpfs: the hierarchies of v1). It reads
# /proc/mounts: the stat of busybox names no cgroup2 (UNKNOWN).
openrc_cgroups() {
  awk '$2 == "/sys/fs/cgroup" && ($3 == "cgroup2" || $3 == "tmpfs") { f = 1 } END { exit !f }' /proc/mounts 2>/dev/null
}
`

// Steps implements Tuner.
func (OpenRC) Steps() []step.Step {
	linux := Linux{}.Steps()
	modules, sysctl := linux[0], linux[1]
	// A key the host does not have (the neighbour table outside the first
	// network namespace, net.bridge before br_netfilter is loaded) is a
	// warning, as sysctl --system leaves it; busybox calls it an unknown
	// key, procps cannot stat it. A key that is read-only here (a
	// container) is the warning of a read-only /proc/sys.
	sysctl.Apply = "sysctl_rc=0\n" +
		"sysctl_out=$(sysctl -p " + SysctlConfigPath + " 2>&1) || sysctl_rc=$?\n" +
		"sysctl_unknown=$(printf '%s\\n' \"$sysctl_out\" | sed -n -e \"s/.*error: '\\(.*\\)' is an unknown key.*/\\1/p\" -e 's|.*cannot stat /proc/sys/\\([^:]*\\):.*|\\1|p' | tr '\\n' ' ')\n" +
		"sysctl_ro=$(printf '%s\\n' \"$sysctl_out\" | sed -n \"s/.*setting key [\\\"']\\(.*\\)[\\\"']: Read-only file system.*/\\1/p\" | tr '\\n' ' ')\n" +
		"sysctl_bad=$(printf '%s\\n' \"$sysctl_out\" | grep -i -e error -e cannot | grep -v -e 'is an unknown key' -e 'cannot stat /proc/sys/' -e 'Read-only file system' || true)\n" +
		"if [ -n \"$sysctl_unknown\" ]; then\n" +
		"  warn \"the sysctl keys this host does not have were skipped: ${sysctl_unknown% }\"\n" +
		"fi\n" +
		"if [ -n \"$sysctl_ro\" ]; then\n" +
		"  warn \"the sysctl keys that are read-only on this host were not set (a container?); they apply at the next boot: ${sysctl_ro% }\"\n" +
		"fi\n" +
		"if [ -n \"$sysctl_bad\" ] || { [ \"$sysctl_rc\" != 0 ] && [ -z \"$sysctl_unknown$sysctl_ro\" ]; }; then\n" +
		"  if [ -w /proc/sys/net/ipv4/ip_forward ]; then\n" +
		"    die \"sysctl -p " + SysctlConfigPath + " failed: $(printf '%s\\n' \"${sysctl_bad:-$sysctl_out}\" | tail -n 3 | tr '\\n' ' ')\"\n" +
		"  fi\n" +
		"  warn \"sysctl -p failed: the settings apply at the next boot\"\nfi"
	services := step.Step{
		Name:      "openrc services",
		Functions: openrcFunctions,
		Check: "{ [ ! -e /etc/init.d/modules ] || openrc_enabled modules; } &&\n" +
			"  { [ ! -e /etc/init.d/sysctl ] || openrc_enabled sysctl; }",
		Apply: "for openrc_svc in modules sysctl; do\n" +
			"  if [ -e \"/etc/init.d/$openrc_svc\" ] && ! openrc_enabled \"$openrc_svc\"; then\n" +
			"    rc-update add \"$openrc_svc\" boot >/dev/null\n" +
			"    log \"$openrc_svc added to the boot runlevel\"\n" +
			"  fi\n" +
			"done",
	}
	return []step.Step{modules, sysctl, services}
}

// InitSteps implements Tuner. First the dependencies of the services are
// read again (rc-update -u). OpenRC reads them anew only when /etc/init.d,
// /etc/conf.d or a file in them is newer than its cache. A cache written
// while the clock was ahead (a virtual machine whose clock starts on local
// time, which NTP then steps back by an hour) stays newer than what apk
// installs after boot: rc-service docker start then finds no dependencies
// for docker and starts dockerd without the cgroups ("Devices cgroup isn't
// mounted"). The cache is a file of /run: reading it again changes nothing
// else and restarts nothing, so it is done on every apply while OpenRC
// runs. Then the cgroups: the cgroups service goes into the sysinit
// runlevel when no cgroup file system is mounted (the task drivers of the
// agent and Docker need one; cgroup v1 and v2 both serve), and is started
// while OpenRC runs. Both hold whatever tuning.apply_sysctl says.
func (OpenRC) InitSteps() []step.Step {
	return []step.Step{
		{
			Name:      "openrc dependencies",
			EveryTime: true,
			Apply: "if [ -d /run/openrc ] && command -v rc-update >/dev/null 2>&1; then\n" +
				"  if ! openrc_out=$(rc-update -u 2>&1); then\n" +
				"    openrc_out=$(printf '%s\\n' \"$openrc_out\" | tail -n 3 | tr '\\n' ' ')\n" +
				"    warn \"rc-update -u failed, so OpenRC may start a service of the host packages without the services it needs: ${openrc_out% }\"\n" +
				"  fi\n" +
				"fi",
		},
		{
			Name:      "cgroups",
			Functions: openrcFunctions,
			// Nothing to do without the service, with a cgroup file system
			// mounted (by the service, or by others: a container), or with
			// the service in a runlevel while OpenRC does not run (an image
			// built in a container: it mounts them at boot).
			Check: "[ ! -e /etc/init.d/cgroups ] || openrc_cgroups || { openrc_enabled cgroups && [ ! -d /run/openrc ]; }",
			Apply: "if ! openrc_enabled cgroups; then\n" +
				"  rc-update add cgroups sysinit >/dev/null\n" +
				"  log \"cgroups added to the sysinit runlevel\"\n" +
				"fi\n" +
				"if [ ! -d /run/openrc ]; then\n" +
				"  warn \"the cgroups are mounted at the next boot: the task drivers of the agent and Docker need them\"\n" +
				"elif rc-service cgroups start >/dev/null 2>&1 && openrc_cgroups; then\n" +
				"  log \"cgroups mounted\"\n" +
				"else\n" +
				"  warn \"the cgroups could not be mounted now (rc-service cgroups start): a service that needs them (Docker) fails to start until they are; they are mounted at the next boot\"\n" +
				"fi",
		},
	}
}

// Windows tunes a Windows node: long paths and the execution policy of
// PowerShell.
type Windows struct{}

var _ Tuner = Windows{}

// Steps implements Tuner. A failure whose message says that the change was
// completed (an execution policy that a policy of a wider scope overrides)
// is no failure.
func (Windows) Steps() []step.Step {
	return []step.Step{{
		Name:       "windows tuning",
		PowerShell: true,
		Apply: `try { ` +
			`Set-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Control\FileSystem' -Name 'LongPathsEnabled' -Value 1 -ErrorAction SilentlyContinue; ` +
			`Set-ExecutionPolicy -ExecutionPolicy RemoteSigned -Scope LocalMachine -Force -ErrorAction SilentlyContinue ` +
			`} catch { if ("$_" -notlike '*completed*') { throw } }`,
		Preview: `if ((Get-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Control\FileSystem' -Name 'LongPathsEnabled' -ErrorAction SilentlyContinue).LongPathsEnabled -ne 1) ` +
			`{ 'log long paths are switched on' }; ` +
			`if ((Get-ExecutionPolicy -Scope LocalMachine) -ne 'RemoteSigned') { 'log the execution policy of the machine becomes RemoteSigned' }`,
	}}
}

// InitSteps implements Tuner: a Windows node takes no host packages.
func (Windows) InitSteps() []step.Step { return nil }
