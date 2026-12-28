// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// DriverOptions are what the operator allows the jobs of a client to ask of
// its task drivers. Most of it gives a job power over the node, so Norca
// refuses it by default. A block becomes the plugin block of its driver in
// norca.hcl; a key that is not set is not written, and the default of Norca
// applies.
type DriverOptions struct {
	Docker *DockerDriverOptions `yaml:"docker,omitempty" json:"docker,omitempty"`
	Exec   *ExecDriverOptions   `yaml:"exec,omitempty" json:"exec,omitempty"`
	Java   *ExecDriverOptions   `yaml:"java,omitempty" json:"java,omitempty"`
	QEMU   *QEMUDriverOptions   `yaml:"qemu,omitempty" json:"qemu,omitempty"`
	Exec2  *Exec2DriverOptions  `yaml:"exec2,omitempty" json:"exec2,omitempty"`
}

// DockerDriverOptions are the permissions and the limits of the docker
// driver, and its credentials for registries.
type DockerDriverOptions struct {
	// AllowPrivileged allows privileged containers, the namespaces of the
	// host, every device and a container without its protections.
	AllowPrivileged *bool `yaml:"allow_privileged,omitempty" json:"allow_privileged,omitempty"`
	// AllowDevices are the devices of the host that jobs may have: the
	// paths of devices, or of directories for all devices in them.
	AllowDevices []string `yaml:"allow_devices,omitempty" json:"allow_devices,omitempty"`
	// AllowSeccompProfiles are the files of the host with the seccomp
	// profiles that jobs may name.
	AllowSeccompProfiles []string `yaml:"allow_seccomp_profiles,omitempty" json:"allow_seccomp_profiles,omitempty"`
	// AllowCredentialSpecs are the credential specs of a Windows node, and
	// with them the domain accounts, that jobs may use.
	AllowCredentialSpecs []string `yaml:"allow_credential_specs,omitempty" json:"allow_credential_specs,omitempty"`
	// AllowCaps are the capabilities that a container may have.
	AllowCaps CapabilityList `yaml:"allow_caps,omitempty" json:"allow_caps,omitzero"`
	// AllowRuntimes are the runtimes of the Docker daemon that jobs may name.
	AllowRuntimes RuntimeList `yaml:"allow_runtimes,omitempty" json:"allow_runtimes,omitzero"`
	// AllowLogDrivers are the log drivers of Docker that jobs may choose.
	// Without it they may choose every one.
	AllowLogDrivers []string `yaml:"allow_log_drivers,omitempty" json:"allow_log_drivers,omitempty"`
	// VerifyImageAccess has each start of a task ask the registry whether the
	// task may have its image, also when the image is on the node already.
	VerifyImageAccess *bool `yaml:"verify_image_access,omitempty" json:"verify_image_access,omitempty"`
	// Auth is the auth block of the plugin.
	Auth *DockerAuthOptions `yaml:"auth,omitempty" json:"auth,omitempty"`
	// Volumes is the volumes block of the plugin.
	Volumes *DockerVolumeOptions `yaml:"volumes,omitempty" json:"volumes,omitempty"`
}

// DockerAuthOptions are the credentials with which the docker driver pulls
// an image whose job gives none.
type DockerAuthOptions struct {
	// ConfigFile is a local config.json of Docker with the credentials. It
	// may be encrypted with the master key, and is uploaded to the node.
	ConfigFile string `yaml:"config_file,omitempty" json:"config_file,omitempty"`
	// Helper is the name of a credential helper of Docker on the node: ecr-login
	// for the program docker-credential-ecr-login.
	Helper string `yaml:"helper,omitempty" json:"helper,omitempty"`
}

// DockerVolumeOptions are the volumes of the docker driver.
type DockerVolumeOptions struct {
	// Enabled allows jobs to mount any path of the host.
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
}

// ExecDriverOptions are the permissions of the exec and the java driver.
type ExecDriverOptions struct {
	// AllowCaps are the capabilities that a task may have.
	AllowCaps CapabilityList `yaml:"allow_caps,omitempty" json:"allow_caps,omitzero"`
	// AllowHostPIDMode and AllowHostIPCMode allow the modes "host" of a job:
	// the processes of the node, or its shared memory and semaphores.
	AllowHostPIDMode *bool `yaml:"allow_host_pid_mode,omitempty" json:"allow_host_pid_mode,omitempty"`
	AllowHostIPCMode *bool `yaml:"allow_host_ipc_mode,omitempty" json:"allow_host_ipc_mode,omitempty"`
}

// QEMUDriverOptions are the limits of the qemu driver.
type QEMUDriverOptions struct {
	// ImagePaths are the directories outside of the allocation whose images
	// jobs may start.
	ImagePaths []string `yaml:"image_paths,omitempty" json:"image_paths,omitempty"`
	// ArgsAllowlist are the options of QEMU that jobs may give. Without it
	// they may give every one.
	ArgsAllowlist []string `yaml:"args_allowlist,omitempty" json:"args_allowlist,omitempty"`
}

// Exec2DriverOptions are the permissions of the exec2 driver.
type Exec2DriverOptions struct {
	// AllowRoot allows tasks with the user root. It is no option of the
	// plugin: the client looks at the users of the drivers in its option
	// user.checked_drivers.
	AllowRoot *bool `yaml:"allow_root,omitempty" json:"allow_root,omitempty"`
}

// CapabilityList is a list of capabilities. An empty one allows none, where
// no list is the default of Norca, so an empty one is written too.
type CapabilityList []string

// IsZero reports whether there is no list, for omitempty of yaml and
// omitzero of json.
func (l CapabilityList) IsZero() bool { return l == nil }

// RuntimeList is a list of runtimes. An empty one allows a job to name none,
// where no list is the default of Norca, so an empty one is written too.
type RuntimeList []string

// IsZero reports whether there is no list, as that of CapabilityList.
func (l RuntimeList) IsZero() bool { return l == nil }

// linuxCapabilities are the capabilities that Norca knows.
var linuxCapabilities = []string{
	"audit_control", "audit_read", "audit_write", "block_suspend", "bpf", "checkpoint_restore", "chown",
	"dac_override", "dac_read_search", "fowner", "fsetid", "ipc_lock", "ipc_owner", "kill", "lease",
	"linux_immutable", "mac_admin", "mac_override", "mknod", "net_admin", "net_bind_service", "net_broadcast",
	"net_raw", "perfmon", "setfcap", "setgid", "setpcap", "setuid", "sys_admin", "sys_boot", "sys_chroot",
	"sys_module", "sys_nice", "sys_pacct", "sys_ptrace", "sys_rawio", "sys_resource", "sys_time",
	"sys_tty_config", "syslog", "wake_alarm",
}

// validate checks the names as Norca reads them: in any case, with or
// without the prefix CAP_, or all.
func (l CapabilityList) validate() error {
	for _, c := range l {
		name := strings.TrimPrefix(strings.ToLower(c), "cap_")
		if name != "all" && !slices.Contains(linuxCapabilities, name) {
			return fmt.Errorf("allow_caps: %q is not the name of a capability, such as net_bind_service, or all", c)
		}
	}
	return nil
}

// A runtime of the Docker daemon, a log driver (one of Docker, or a plugin,
// which has the name of an image), and a credential helper: the end of the name
// of its program.
var (
	runtimeNameRe   = regexp.MustCompile(`^[^\s/]+$`)
	logDriverNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:-]*$`)
	helperNameRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// DockerAuthFile returns the credentials file of the plan that the docker
// driver of the client needs, "" for none.
func (c *ClientSettings) DockerAuthFile() string {
	if c == nil || !c.RunsDriver("docker") || c.DriverOptions == nil || c.DriverOptions.Docker == nil || c.DriverOptions.Docker.Auth == nil {
		return ""
	}
	return c.DriverOptions.Docker.Auth.ConfigFile
}

// drivers returns the names of the drivers that have a block.
func (o *DriverOptions) drivers() []string {
	if o == nil {
		return nil
	}
	var res []string
	for _, d := range []struct {
		name string
		set  bool
	}{
		{"docker", o.Docker != nil}, {"exec", o.Exec != nil}, {"exec2", o.Exec2 != nil},
		{"java", o.Java != nil}, {"qemu", o.QEMU != nil},
	} {
		if d.set {
			res = append(res, d.name)
		}
	}
	return res
}

// mergeDriverOptions returns the options n with the blocks of d for the
// drivers that n has no block for. A block is taken whole, so that what a
// job may do on a node is what one block of the plan says.
func mergeDriverOptions(d, n *DriverOptions) *DriverOptions {
	if d == nil || n == nil {
		if n == nil {
			return d
		}
		return n
	}
	r := *n
	if r.Docker == nil {
		r.Docker = d.Docker
	}
	if r.Exec == nil {
		r.Exec = d.Exec
	}
	if r.Java == nil {
		r.Java = d.Java
	}
	if r.QEMU == nil {
		r.QEMU = d.QEMU
	}
	if r.Exec2 == nil {
		r.Exec2 = d.Exec2
	}
	return &r
}

// validate checks the options as the plugins do: the agent does not start
// with a plugin that refuses its configuration.
func (o *DriverOptions) validate() error {
	if o == nil {
		return nil
	}
	if d := o.Docker; d != nil {
		if err := validateAllowDevices(d.AllowDevices); err != nil {
			return fmt.Errorf("docker.%w", err)
		}
		if err := validateAllowSeccompProfiles(d.AllowSeccompProfiles); err != nil {
			return fmt.Errorf("docker.%w", err)
		}
		if err := validateAllowCredentialSpecs(d.AllowCredentialSpecs); err != nil {
			return fmt.Errorf("docker.%w", err)
		}
		if d.AllowLogDrivers != nil && len(d.AllowLogDrivers) == 0 {
			return fmt.Errorf("docker.allow_log_drivers: an empty list allows every log driver in Norca; " +
				"name the drivers that jobs may choose, or leave the key out to allow all")
		}
		for _, l := range d.AllowLogDrivers {
			if !logDriverNameRe.MatchString(l) {
				return fmt.Errorf("docker.allow_log_drivers: %q is not the name of a log driver, such as json-file; there are no patterns", l)
			}
		}
		if err := d.AllowCaps.validate(); err != nil {
			return fmt.Errorf("docker.%w", err)
		}
		for _, r := range d.AllowRuntimes {
			if !runtimeNameRe.MatchString(r) {
				return fmt.Errorf("docker.allow_runtimes: %q is not the name of a runtime of the Docker daemon, such as runc", r)
			}
		}
		if d.Auth != nil && d.Auth.Helper != "" &&
			(!helperNameRe.MatchString(d.Auth.Helper) || strings.HasPrefix(d.Auth.Helper, "docker-credential-")) {
			return fmt.Errorf("docker.auth.helper: %q is not the name of a helper: for the program docker-credential-ecr-login it is ecr-login", d.Auth.Helper)
		}
	}
	if o.Exec != nil {
		if err := o.Exec.AllowCaps.validate(); err != nil {
			return fmt.Errorf("exec.%w", err)
		}
	}
	if o.Java != nil {
		if err := o.Java.AllowCaps.validate(); err != nil {
			return fmt.Errorf("java.%w", err)
		}
	}
	if o.QEMU != nil {
		if err := o.QEMU.validate(); err != nil {
			return fmt.Errorf("qemu.%w", err)
		}
	}
	return nil
}

// validateAllowDevices refuses the forms that the docker driver refuses: it
// knows no patterns, and not the form of docker run with a path in the
// container and permissions.
func validateAllowDevices(devices []string) error {
	for _, dev := range devices {
		if !strings.HasPrefix(dev, "/") {
			return fmt.Errorf("allow_devices: %q is not an absolute path", dev)
		}
		if clean := path.Clean(dev); clean != dev && clean != strings.TrimSuffix(dev, "/") {
			return fmt.Errorf("allow_devices: %q is not a plain path, write %q", dev, clean)
		}
		colon := strings.LastIndex(dev, ":")
		permissions := colon >= 0 && strings.Trim(dev[colon+1:], "rwm") == ""
		if strings.ContainsAny(dev, "*?[]") || strings.Contains(dev, ":/") || permissions {
			return fmt.Errorf("allow_devices: %q is not the path of a device or of a directory: "+
				"there are no patterns, and no path in the container or permissions", dev)
		}
	}
	return nil
}

// validateAllowSeccompProfiles refuses the paths that the docker driver
// refuses.
func validateAllowSeccompProfiles(files []string) error {
	for _, f := range files {
		if !strings.HasPrefix(f, "/") {
			return fmt.Errorf("allow_seccomp_profiles: %q is not an absolute path", f)
		}
		if strings.ContainsAny(f, "*?[]") {
			return fmt.Errorf("allow_seccomp_profiles: %q is not the path of one file; there are no patterns", f)
		}
		if clean := path.Clean(f); clean != f {
			return fmt.Errorf("allow_seccomp_profiles: %q is not a plain path, write %q", f, clean)
		}
	}
	return nil
}

// windowsDeviceRe matches the names that Windows keeps for devices, which some
// versions of it also take with an extension.
var windowsDeviceRe = regexp.MustCompile(`(?i)^(con|prn|aux|nul|conin\$|conout\$|(com|lpt)[1-9\x{b9}\x{b2}\x{b3}]) *(\..*)?$`)

// validateAllowCredentialSpecs refuses the entries that the docker driver
// refuses. Another form than the two is not repeated: a whole spec, as raw://
// has it, can have a password.
func validateAllowCredentialSpecs(specs []string) error {
	// Of the file name, and of the name of a value.
	plain := func(name string) bool {
		return name != "" && strings.TrimSpace(name) == name && !strings.ContainsFunc(name, unicode.IsControl)
	}
	for _, spec := range specs {
		if file, ok := strings.CutPrefix(spec, "file://"); ok {
			for part := range strings.SplitSeq(strings.ReplaceAll(file, `\`, "/"), "/") {
				if !plain(part) || strings.HasSuffix(part, ".") || strings.ContainsAny(part, `<>:"|?*`) || windowsDeviceRe.MatchString(part) {
					return fmt.Errorf("allow_credential_specs: %q is not the path of one file below the CredentialSpecs directory of Docker, "+
						"such as file://web.json; there are no patterns", spec)
				}
			}
			continue
		}
		value, ok := strings.CutPrefix(spec, "registry://")
		if !ok {
			return errors.New("allow_credential_specs: an entry is a credential spec as file://web.json or registry://web; " +
				"a spec in the job itself (raw://) needs allow_privileged")
		}
		if !plain(value) {
			return fmt.Errorf("allow_credential_specs: %q is not the name of a value in the registry, such as registry://web", spec)
		}
	}
	return nil
}

// validate refuses what the qemu driver takes and that would not do what it
// says.
func (q *QEMUDriverOptions) validate() error {
	for _, p := range q.ImagePaths {
		if !strings.HasPrefix(p, "/") && !windowsAbsRe.MatchString(p) {
			return fmt.Errorf("image_paths: %q is not an absolute path", p)
		}
		if strings.ContainsAny(p, "*?") {
			return fmt.Errorf("image_paths: %q has a pattern; name the directory, everything below it is allowed", p)
		}
	}
	if q.ArgsAllowlist != nil && len(q.ArgsAllowlist) == 0 {
		return fmt.Errorf("args_allowlist: an empty list allows every argument in Norca; " +
			"name the options that jobs may give, or leave the key out to allow all")
	}
	for _, a := range q.ArgsAllowlist {
		if !strings.HasPrefix(a, "-") || strings.ContainsAny(a, " \t") {
			return fmt.Errorf("args_allowlist: %q is not an option of QEMU, such as \"-smp\": "+
				"the list has the options without their values", a)
		}
	}
	return nil
}

// RunsDriver reports whether driver is one of the drivers of the client.
// raw_exec has its own key.
func (c *ClientSettings) RunsDriver(driver string) bool {
	return slices.Contains(c.Drivers, driver)
}

// hasCredentialSpecs reports whether the docker driver of the client gets
// credential specs.
func (c *ClientSettings) hasCredentialSpecs() bool {
	return c.RunsDriver("docker") && c.DriverOptions != nil && c.DriverOptions.Docker != nil &&
		len(c.DriverOptions.Docker.AllowCredentialSpecs) > 0
}

// driverOptionWarnings are the options that have no effect: those of a
// driver that the client does not run, the paths of Linux on a Windows
// client, and the credential specs on any other.
// Options that a node has from defaults are no mistake of the node:
// they are named when no client runs the driver.
func (p *DeploymentPlan) driverOptionWarnings() []string {
	var res []string
	windows := map[string][]string{} // the Windows clients that have a key with paths of Linux
	var specs []string               // the other clients that have credential specs
	inherited := map[string]bool{}   // the drivers of the defaults that some client runs
	defaults := &DriverOptions{}
	if p.ClientDefaults != nil && p.ClientDefaults.DriverOptions != nil {
		defaults = p.ClientDefaults.DriverOptions
	}
	// A node of inventory.dir has a copy of what the defaults of its role
	// there and client_defaults say together.
	fromDir := p.Inventory.Dir != ""
	defaultsOf := func(role string) *DriverOptions {
		if !fromDir {
			return defaults
		}
		return cmp.Or(p.dirDriverOptions[role], &DriverOptions{})
	}
	inDefaults := defaults.drivers()
	for _, role := range []string{RoleMaster, RoleClient} {
		for _, d := range p.dirDriverOptions[role].drivers() {
			if !slices.Contains(inDefaults, d) {
				inDefaults = append(inDefaults, d)
			}
		}
	}
	check := func(what string, cs *ClientSettings, own []string) {
		for _, d := range inDefaults {
			inherited[d] = inherited[d] || cs.RunsDriver(d)
		}
		for _, d := range own {
			if !cs.RunsDriver(d) {
				res = append(res, fmt.Sprintf("%s: driver_options.%s has no effect: %s is not in its drivers (%s)",
					what, d, d, strings.Join(cs.Drivers, ", ")))
			}
		}
	}
	// The settings of a node have the defaults merged into them already: its
	// own blocks are those that are not the ones of the defaults.
	own := func(o, defaults *DriverOptions) []string {
		if o == nil {
			return nil
		}
		return (&DriverOptions{
			Docker: unless(o.Docker, defaults.Docker, fromDir), Exec: unless(o.Exec, defaults.Exec, fromDir),
			Java: unless(o.Java, defaults.Java, fromDir), QEMU: unless(o.QEMU, defaults.QEMU, fromDir),
			Exec2: unless(o.Exec2, defaults.Exec2, fromDir),
		}).drivers()
	}
	node := func(what string, n *NodeConfig) {
		cs := n.ClientSettings
		if cs == nil {
			return
		}
		check(what+" "+NodeKey(n), cs, own(cs.DriverOptions, defaultsOf(what)))
		if !strings.EqualFold(n.Platform, "windows") {
			if cs.hasCredentialSpecs() {
				specs = append(specs, NodeKey(n))
			}
			return
		}
		if o := cs.DriverOptions; o != nil && o.Docker != nil {
			if len(o.Docker.AllowDevices) > 0 {
				windows["allow_devices"] = append(windows["allow_devices"], NodeKey(n))
			}
			if len(o.Docker.AllowSeccompProfiles) > 0 {
				windows["allow_seccomp_profiles"] = append(windows["allow_seccomp_profiles"], NodeKey(n))
			}
		}
	}
	for i := range p.Inventory.Masters {
		node(RoleMaster, &p.Inventory.Masters[i])
	}
	for i := range p.Inventory.Clients {
		node(RoleClient, &p.Inventory.Clients[i])
	}
	if p.NodeScaling != nil {
		cs := p.NodeScaling.Client
		if cs == nil {
			cs = &ClientSettings{}
		}
		merged := cs
		if p.ClientDefaults != nil {
			merged = mergeClientSettings(p.ClientDefaults, cs)
		}
		check("node_scaling.client", merged, cs.DriverOptions.drivers())
		if p.NodeScaling.Enabled && merged.hasCredentialSpecs() {
			specs = append(specs, "node_scaling.client")
		}
		if p.NodeScaling.Enabled && merged.DockerAuthFile() != "" {
			res = append(res, "driver_options.docker.auth.config_file is not on the machines of the node scaling operator: "+
				"they get no file of the plan, so their agents have no credentials from it. Give node_scaling.client a docker block "+
				"of its own, with the helper of an image that has one")
		}
	}
	for _, d := range inDefaults {
		if !inherited[d] {
			from := "client_defaults"
			if !slices.Contains(defaults.drivers(), d) {
				from = "the defaults of " + p.Inventory.Dir
			}
			res = append(res, fmt.Sprintf("%s: driver_options.%s has no effect: no client has %s in its drivers", from, d, d))
		}
	}
	for _, key := range slices.Sorted(maps.Keys(windows)) {
		res = append(res, fmt.Sprintf("driver_options.docker.%s has no effect on the Windows clients %s: "+
			"its paths are those of Linux, and the agent on Windows refuses them, so they are not written there", key, strings.Join(windows[key], ", ")))
	}
	if len(specs) > 0 {
		res = append(res, fmt.Sprintf("driver_options.docker.allow_credential_specs has no effect on %s: "+
			"only Windows has credential specs, so they are not written there", strings.Join(specs, ", ")))
	}
	return res
}

// unless returns v, or nil when it is the block that not points to. With
// copied a block with the same content is that block too.
func unless[T any](v, not *T, copied bool) *T {
	if v == not || copied && reflect.DeepEqual(v, not) {
		return nil
	}
	return v
}
