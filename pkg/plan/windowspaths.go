// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"fmt"
	"path"
	"slices"
	"strings"
)

// checkWindowsDirs refuses the paths of a Windows node for which its
// directories cannot get their rights (doc/windows.md): those of config_dir,
// tls_dir and log_dir reach everything in them. The paths are compared as
// they are written.
func (p *DeploymentPlan) checkWindowsDirs(n *NodeConfig) error {
	if n.Platform != "windows" {
		return nil
	}
	c := p.PathsOf(n)
	type dir struct {
		key, path string
		parts     []string
	}
	secret := []dir{{key: "config_dir", path: c.ConfigDir}, {key: "tls_dir", path: c.TLSDir}, {key: "log_dir", path: c.LogDir}}
	data := dir{key: "data_dir", path: c.DataDir}
	const help = "Set another path in paths.windows or path_overrides"
	refused := func(d *dir) error {
		var err error
		if d.parts, err = pathParts(d.path, true); err != nil {
			return fmt.Errorf("%s: %q %w. %s", d.key, d.path, err, help)
		}
		if len(d.parts) == 1 {
			return fmt.Errorf("%s: %s is the root of a drive, and the directory gets rights of its own. %s", d.key, d.path, help)
		}
		for _, s := range windowsSystemDirs {
			parts, err := pathParts(s, true)
			if err != nil {
				return err
			}
			// A directory in C:\ProgramData or C:\Program Files is the usual
			// place. Nothing in C:\Windows is.
			if rel := relation(d.parts, parts); rel == relIs || rel == relInside && s == `C:\Windows` {
				return fmt.Errorf("%s: %s %s %s, a directory of the system. %s", d.key, d.path, rel, s, help)
			}
		}
		return nil
	}
	for i := range secret {
		if err := refused(&secret[i]); err != nil {
			return err
		}
	}
	if err := refused(&data); err != nil {
		return err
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
