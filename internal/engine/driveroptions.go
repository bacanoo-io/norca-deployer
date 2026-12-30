// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"slices"
	"strings"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// checkedDriversWithoutExec2 are the drivers whose tasks may not run as root,
// without exec2: the default of the client option user.checked_drivers is
// these and exec2.
const checkedDriversWithoutExec2 = "exec,java,qemu"

// writeClientOptions writes the options map of a client, the only one its
// block may have: the drivers that are fingerprinted, and the users that
// exec2 may run (driver_options.exec2). vm says that the node is a VM host.
func writeClientOptions(sb *strings.Builder, cs *config.ClientSettings, vm bool) {
	options := map[string]string{}
	if drivers := clientDrivers(cs, vm); len(drivers) > 0 {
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
// drivers that the client runs. dockerAuth is where the credentials file of
// the plan is on the node, "" for a machine that has none.
func writePlugins(sb *strings.Builder, cs *config.ClientSettings, windows bool, dockerAuth string) {
	writeRawExecPlugin(sb, cs)
	o := cs.DriverOptions
	if o == nil {
		return
	}
	if d := o.Docker; d != nil && cs.RunsDriver("docker") {
		var a, auth, volumes attrs
		a.boolPtr("allow_privileged", d.AllowPrivileged)
		if windows {
			a.setList("allow_credential_specs", d.AllowCredentialSpecs)
		} else {
			// The agent on Windows refuses the paths of Linux, and does not
			// start then; validate warns.
			a.setList("allow_devices", d.AllowDevices)
			a.setList("allow_seccomp_profiles", d.AllowSeccompProfiles)
		}
		a.setList("allow_caps", d.AllowCaps)
		a.setList("allow_runtimes", d.AllowRuntimes)
		a.setList("allow_log_drivers", d.AllowLogDrivers)
		a.boolPtr("verify_image_access", d.VerifyImageAccess)
		if d.Auth != nil {
			if d.Auth.ConfigFile != "" {
				auth.str("config", dockerAuth)
			}
			auth.str("helper", d.Auth.Helper)
		}
		if d.Volumes != nil {
			volumes.boolPtr("enabled", d.Volumes.Enabled)
		}
		writePlugin(sb, "docker", a, pluginBlock{"auth", auth}, pluginBlock{"volumes", volumes})
	}
	exec := func(driver string, e *config.ExecDriverOptions) {
		if e == nil || !cs.RunsDriver(driver) {
			return
		}
		var a attrs
		a.setList("allow_caps", e.AllowCaps)
		a.boolPtr("allow_host_pid_mode", e.AllowHostPIDMode)
		a.boolPtr("allow_host_ipc_mode", e.AllowHostIPCMode)
		writePlugin(sb, driver, a)
	}
	exec("exec", o.Exec)
	exec("java", o.Java)
	if q := o.QEMU; q != nil && cs.RunsDriver("qemu") {
		var a attrs
		a.setList("image_paths", q.ImagePaths)
		a.setList("args_allowlist", q.ArgsAllowlist)
		writePlugin(sb, "qemu", a)
	}
}

// writeVMPlugin writes the plugin block of the VM driver, which is off without it.
// migration is the migration address of the node. What the plan does not set is
// left out: the driver has the default.
func writeVMPlugin(sb *strings.Builder, plan *config.DeploymentPlan, migration string) {
	var a attrs
	a.boolTrue("enabled", true)
	if plan.Libvirt.MigrationOn() {
		a.str("migration_address", migration)
	}
	var blocks []pluginBlock
	for _, p := range plan.VM.Pools {
		var pool attrs
		pool.str("path", p.Path)
		pool.str("reserved", p.Reserved)
		pool.floatPtr("overcommit", p.Overcommit)
		blocks = append(blocks, pluginBlock{fmt.Sprintf("pool %q", p.Name), pool})
	}
	if c := plan.VM.ImageCache; c != nil {
		var cache attrs
		cache.str("pool", c.Pool)
		cache.str("max_size", c.MaxSize)
		blocks = append(blocks, pluginBlock{"image_cache", cache})
	}
	writePlugin(sb, "vm", a, blocks...)
}

// pluginBlock is a block in the config of a plugin. name is with its label.
type pluginBlock struct {
	name string
	a    attrs
}

// writePlugin writes the plugin block of a driver with the attributes of its
// config and the blocks in it; nothing for what has no attribute.
func writePlugin(sb *strings.Builder, driver string, a attrs, blocks ...pluginBlock) {
	blocks = slices.DeleteFunc(blocks, func(b pluginBlock) bool { return len(b.a) == 0 })
	if len(a) == 0 && len(blocks) == 0 {
		return
	}
	fmt.Fprintf(sb, "\nplugin %q {\n  config {\n", driver)
	a.write(sb, "    ")
	for i, b := range blocks {
		if i > 0 || len(a) > 0 {
			sb.WriteString("\n")
		}
		fmt.Fprintf(sb, "    %s {\n", b.name)
		b.a.write(sb, "      ")
		sb.WriteString("    }\n")
	}
	sb.WriteString("  }\n}\n")
}
