// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"strings"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// checkedDriversWithoutExec2 are the drivers whose tasks may not run as root,
// without exec2: the default of the client option user.checked_drivers is
// these and exec2.
const checkedDriversWithoutExec2 = "exec,java,qemu"

// writeClientOptions writes the options map of a client, the only one its
// block may have: the drivers that are fingerprinted, and the users that
// exec2 may run (driver_options.exec2).
func writeClientOptions(sb *strings.Builder, cs *config.ClientSettings) {
	options := map[string]string{}
	if drivers := clientDrivers(cs); len(drivers) > 0 {
		options["driver.allowlist"] = strings.Join(drivers, ",")
	}
	if o := cs.DriverOptions; o != nil && o.Exec2 != nil && o.Exec2.AllowRoot != nil && *o.Exec2.AllowRoot && cs.RunsDriver("exec2") {
		options["user.checked_drivers"] = checkedDriversWithoutExec2
	}
	if len(options) == 0 {
		return
	}
	sb.WriteString("\n  options = {\n")
	for _, k := range sortedKeys(options) {
		fmt.Fprintf(sb, "    %q = %q\n", k, options[k])
	}
	sb.WriteString("  }\n")
}

// writePlugins writes the plugin blocks of a client: raw_exec, which is
// disabled unless it is enabled in its block, and the driver_options of the
// drivers that the client runs.
func writePlugins(sb *strings.Builder, cs *config.ClientSettings, windows bool) {
	writeRawExecPlugin(sb, cs)
	o := cs.DriverOptions
	if o == nil {
		return
	}
	if d := o.Docker; d != nil && cs.RunsDriver("docker") {
		var a, volumes attrs
		a.boolPtr("allow_privileged", d.AllowPrivileged)
		if !windows {
			// The agent on Windows refuses the paths of Linux, and does not
			// start then; validate warns.
			a.setList("allow_devices", d.AllowDevices)
		}
		a.setList("allow_caps", d.AllowCaps)
		if d.Volumes != nil {
			volumes.boolPtr("enabled", d.Volumes.Enabled)
		}
		writePlugin(sb, "docker", a, volumes)
	}
	exec := func(driver string, e *config.ExecDriverOptions) {
		if e == nil || !cs.RunsDriver(driver) {
			return
		}
		var a attrs
		a.setList("allow_caps", e.AllowCaps)
		a.boolPtr("allow_host_pid_mode", e.AllowHostPIDMode)
		a.boolPtr("allow_host_ipc_mode", e.AllowHostIPCMode)
		writePlugin(sb, driver, a, nil)
	}
	exec("exec", o.Exec)
	exec("java", o.Java)
	if q := o.QEMU; q != nil && cs.RunsDriver("qemu") {
		var a attrs
		a.setList("image_paths", q.ImagePaths)
		a.setList("args_allowlist", q.ArgsAllowlist)
		writePlugin(sb, "qemu", a, nil)
	}
}

// writePlugin writes the plugin block of a driver with the attributes of its
// config and of the volumes block in it; nothing without an attribute.
func writePlugin(sb *strings.Builder, driver string, a, volumes attrs) {
	if len(a) == 0 && len(volumes) == 0 {
		return
	}
	fmt.Fprintf(sb, "\nplugin %q {\n  config {\n", driver)
	a.write(sb, "    ")
	if len(volumes) > 0 {
		if len(a) > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString("    volumes {\n")
		volumes.write(sb, "      ")
		sb.WriteString("    }\n")
	}
	sb.WriteString("  }\n}\n")
}
