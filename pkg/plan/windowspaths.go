// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"strings"
)

// linuxSharedDirs are the directories of a Linux system that many programs use, beside
// SystemDirs. A directory in one of them can be that of one program.
var linuxSharedDirs = []string{
	"/opt", "/opt/bin", "/srv", "/mnt", "/media",
	"/etc/ssl", "/etc/ssl/certs", "/etc/ssl/private", "/etc/pki", "/etc/pki/tls", "/etc/pki/tls/certs", "/etc/pki/tls/private",
	"/etc/pki/ca-trust", "/etc/ca-certificates", "/etc/ssh", "/etc/default", "/etc/sysconfig", "/etc/init.d", "/etc/conf.d", "/etc/systemd", "/etc/systemd/system",
	"/usr/bin", "/usr/sbin", "/usr/lib", "/usr/lib64", "/usr/libexec", "/usr/share", "/usr/local", "/usr/local/bin", "/usr/local/sbin",
	"/usr/local/etc", "/usr/local/lib", "/usr/local/share", "/usr/local/share/ca-certificates",
	"/var/lib", "/var/log", "/var/cache", "/var/run", "/var/lock", "/var/spool", "/var/tmp", "/var/opt", "/var/db", "/var/lib/docker", "/var/lib/containerd",
}

// CheckOwnDir refuses a directory that Norca cannot have for itself: the root, a relative
// path, and a directory of the system. The deployer closes such a directory for all others,
// or deletes it.
func CheckOwnDir(dir string, windows bool) error {
	parts, err := pathParts(dir, windows)
	if err != nil {
		return fmt.Errorf("%q %w", dir, err)
	}
	if windows && len(parts) == 1 {
		return fmt.Errorf("%s is the root of a drive, and the directory gets rights of its own", dir)
	}
	if len(parts) == 0 {
		return fmt.Errorf("%s is the root of the system, and the directory gets rights of its own", dir)
	}
	for _, s := range slices.Concat(SystemDirs(windows), sharedDirs(windows)) {
		other, err := pathParts(s, windows)
		if err != nil {
			return err
		}
		// A directory in C:\ProgramData or /etc is the usual place. Nothing in these is.
		if rel := relation(parts, other); rel == relIs || rel == relInside && slices.Contains([]string{`C:\Windows`, "/dev", "/proc", "/sys"}, s) {
			if dir == s {
				return fmt.Errorf("%s is a directory of the system", dir)
			}
			return fmt.Errorf("%s %s %s, a directory of the system", dir, rel, s)
		}
	}
	return nil
}

// CheckPurgeDir refuses a directory that nobody can delete as one of Norca alone: one that
// CheckOwnDir refuses, and the home of a user.
func CheckPurgeDir(dir string, windows bool) error {
	if err := CheckOwnDir(dir, windows); err != nil {
		return err
	}
	homes := "/home"
	if windows {
		homes = `C:\Users`
	}
	parts, err := pathParts(dir, windows)
	if err != nil {
		return err
	}
	above, err := pathParts(homes, windows)
	if err != nil {
		return err
	}
	if relation(parts, above) == relInside && len(parts) == len(above)+1 {
		return fmt.Errorf("%s is the home of a user", dir)
	}
	return nil
}

func sharedDirs(windows bool) []string {
	if windows {
		return []string{`C:\ProgramData\ssh`} // the keys of the SSH server
	}
	return linuxSharedDirs
}

// closedLinuxDirs are directories that lose their purpose or their protection when everybody
// may read them and only root may write there, as in the directories of programs.
var closedLinuxDirs = []string{"/root", "/tmp", "/var/tmp", "/dev", "/proc", "/sys", "/boot", "/home", "/etc/ssl/private", "/etc/pki/tls/private"}

// CheckProgramsOf refuses a directory for the norca program or the CNI plugins that must keep
// the rights that it has. Others, like /usr/local/bin, have these programs beside their own.
func CheckProgramsOf(dir string) error {
	parts, err := pathParts(dir, false)
	if err != nil {
		return fmt.Errorf("%q %w", dir, err)
	}
	if len(parts) == 0 {
		return fmt.Errorf("%s is the root of the system", dir)
	}
	for _, s := range closedLinuxDirs {
		if other, err := pathParts(s, false); err != nil || relation(parts, other) == relIs {
			return cmp.Or(err, fmt.Errorf("%s is a directory of the system", dir))
		}
	}
	return nil
}

// CheckPurge refuses directories of a node that leaves, when its purge_data would delete one of
// the system, the home of a user, a host volume, whose files are those of the jobs, or the backups.
func (p *DeploymentPlan) CheckPurge(d *DecommissionNode) error {
	if !d.PurgeData || d.Unreachable {
		return nil
	}
	const help = "Take purge_data out of the entry and delete the files of Norca by hand"
	c, windows := p.PathsOf(&d.NodeConfig), strings.EqualFold(d.Platform, "windows")
	var volumes []HostVolumeConfig
	if d.ClientSettings != nil {
		volumes = d.ClientSettings.CustomHostVolumes
	}
	if len(volumes) == 0 && d.Role != RoleMaster && p.ClientDefaults != nil {
		volumes = p.ClientDefaults.CustomHostVolumes // as for the nodes of the plan
	}
	var backups []BackupDestinationConfig
	if d.Role != RoleClient { // the servers write them
		backups = slices.DeleteFunc(p.Backup.AllDestinations(), func(b BackupDestinationConfig) bool { return b.IsS3() || b.Path == "" })
	}
	for _, dir := range [][2]string{{"data_dir", c.DataDir}, {"log_dir", c.LogDir}, {"apps_dir", c.AppsDir}} {
		if err := CheckPurgeDir(dir[1], windows); err != nil {
			return fmt.Errorf("purge_data deletes %s, but %w. %s", dir[0], err, help)
		}
		for _, v := range volumes {
			if isInDir(v.Path, dir[1], windows) {
				return fmt.Errorf("purge_data deletes %s, but the host volume %s (%s) is in %s. %s", dir[0], v.Name, v.Path, dir[1], help)
			}
		}
		for _, b := range backups {
			if isInDir(b.Path, dir[1], windows) {
				return fmt.Errorf("purge_data deletes %s, but the backups of the destination %q (%s) are in %s. %s", dir[0], b.Name, b.Path, dir[1], help)
			}
		}
	}
	return nil
}

// isInDir says that a path of the plan is a directory of a node or in it, however it is written.
func isInDir(p, dir string, windows bool) bool {
	clean := func(p string) ([]string, error) {
		if windows {
			p = strings.ReplaceAll(p, `\`, "/")
		}
		return pathParts(path.Clean(p), windows)
	}
	parts, err := clean(p)
	if err != nil {
		return false // it leads to no place on the node
	}
	above, err := clean(dir)
	if err != nil {
		return false
	}
	rel := relation(parts, above)
	return rel == relIs || rel == relInside
}

// checkDirs refuses the paths of a node that get rights of their own and are of the system. The
// paths are compared as they are written. Those in apps_dir get theirs one by one, and not the
// directory itself, so CheckPurge alone looks at it.
func (p *DeploymentPlan) checkDirs(n *NodeConfig) error {
	c := p.PathsOf(n)
	windows := n.Platform == "windows"
	help := "Set another path in paths." + n.Platform + " or path_overrides"
	for _, d := range [][2]string{{"config_dir", c.ConfigDir}, {"tls_dir", c.TLSDir}, {"log_dir", c.LogDir}, {"data_dir", c.DataDir}} {
		if err := CheckOwnDir(d[1], windows); err != nil {
			if d[0] == "data_dir" {
				// A new path alone starts the agent without its state.
				return fmt.Errorf("%s: %w. %s, for example to a directory below it. If the agent of the node has its data there already, first stop the agent and move the data to the new directory. "+
					"Then set the path and apply", d[0], err, help)
			}
			return fmt.Errorf("%s: %w. %s", d[0], err, help)
		}
	}
	if windows {
		return p.checkWindowsDirs(&c, help)
	}
	for _, d := range [][2]string{{"bin_dir", c.BinDir}, {"cni_bin_dir", c.CNIBinDir}, {"cni_config_dir", c.CNIConfigDir}} {
		if err := CheckProgramsOf(d[1]); err != nil {
			return fmt.Errorf("%s: %w. %s", d[0], err, help)
		}
	}
	return nil
}

// checkWindowsDirs refuses the paths of a Windows node for which its
// directories cannot get their rights (doc/windows.md): those of config_dir,
// tls_dir and log_dir reach everything in them.
func (p *DeploymentPlan) checkWindowsDirs(c *PathConfig, help string) error {
	type dir struct {
		key, path string
		parts     []string
	}
	secret := []dir{{key: "config_dir", path: c.ConfigDir}, {key: "tls_dir", path: c.TLSDir}, {key: "log_dir", path: c.LogDir}}
	data := dir{key: "data_dir", path: c.DataDir}
	for _, d := range []*dir{&secret[0], &secret[1], &secret[2], &data} {
		var err error
		if d.parts, err = pathParts(d.path, true); err != nil {
			return fmt.Errorf("%s: %q %w", d.key, d.path, err)
		}
	}

	alloc := append(slices.Clip(data.parts), "alloc")
	for _, d := range secret {
		if rel := relation(d.parts, alloc); rel == relIs || rel == relInside {
			return fmt.Errorf(`%s: %s %s %s\alloc in data_dir, where the files of the jobs are. %s`, d.key, d.path, rel, data.path, help)
		}
	}
	for _, d := range []dir{
		{key: "apps_dir", path: c.AppsDir}, {key: "programs_dir", path: c.ProgramsDir},
		{key: "cni_bin_dir", path: c.CNIBinDir}, {key: "cni_config_dir", path: c.CNIConfigDir},
	} {
		parts, err := pathParts(d.path, true)
		if err != nil {
			continue // it is no place that the rights of another directory reach
		}
		for _, s := range secret {
			if rel := relation(parts, s.parts); rel == relIs || rel == relInside {
				return fmt.Errorf("%s: %s %s %s, the %s of the node, which only the administrators and the agent can open. %s", d.key, d.path, rel, s.path, s.key, help)
			}
		}
	}
	for _, d := range agentDataDirs(c.DataDir) {
		if isWindowsDir(c.AppsDir, d) {
			return fmt.Errorf("apps_dir: %s is a directory of Norca itself (data_dir), which only the administrators and the agent can open. %s", d, help)
		}
	}
	return nil
}

// agentDataDirs are data_dir and the directories in it that are closed for the
// jobs.
func agentDataDirs(data string) []string {
	return []string{data, data + `\server`, data + `\client`, data + `\plugins`}
}

// isWindowsDir reports whether a path that the plan has for a volume is the
// directory dir of a Windows node, however it is written.
func isWindowsDir(p, dir string) bool {
	clean := func(p string) []string {
		parts, err := pathParts(path.Clean(strings.ReplaceAll(p, `\`, "/")), true)
		if err != nil {
			return nil
		}
		return parts
	}
	parts := clean(p)
	return parts != nil && relation(parts, clean(dir)) == relIs
}

// checkWindowsVolumes refuses a host volume that is a directory of Norca
// itself: a job would write there with the rights of the agent, or could not
// write at all.
func (p *DeploymentPlan) checkWindowsVolumes(n *NodeConfig) error {
	if n.Platform != "windows" || n.ClientSettings == nil {
		return nil
	}
	c := p.PathsOf(n)
	for _, v := range n.ClientSettings.CustomHostVolumes {
		for _, d := range []struct {
			key   string
			paths []string
		}{{"config_dir", []string{c.ConfigDir}}, {"tls_dir", []string{c.TLSDir}}, {"data_dir", agentDataDirs(c.DataDir)}} {
			if slices.ContainsFunc(d.paths, func(d string) bool { return isWindowsDir(v.Path, d) }) {
				return fmt.Errorf("the path of the host volume %s: %s is a directory of Norca itself (%s), which only the administrators and the agent can open. "+
					"Give the volume a directory of its own", v.Name, v.Path, d.key)
			}
		}
	}
	return nil
}

// windowsVolumeWarnings names the host volumes that are the directory of the
// logs, which gets rights of its own too.
func (p *DeploymentPlan) windowsVolumeWarnings() []string {
	var res []string
	for _, n := range slices.Concat(p.Inventory.Masters, p.Inventory.Clients) {
		if n.Platform != "windows" || n.ClientSettings == nil {
			continue
		}
		c := p.PathsOf(&n)
		for _, v := range n.ClientSettings.CustomHostVolumes {
			if isWindowsDir(v.Path, c.LogDir) {
				res = append(res, fmt.Sprintf("%s: the host volume %s is the log_dir %s, which only the administrators and the agent can open: "+
					"a job that runs without administrator rights cannot use the volume", NodeKey(&n), v.Name, v.Path))
			}
		}
	}
	return res
}
