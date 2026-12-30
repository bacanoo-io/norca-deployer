// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/platform/disks"
	"github.com/bacanoo-io/norca-deployer/internal/platform/libvirt"
	"github.com/bacanoo-io/norca-deployer/internal/platform/scripts"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The machine of an entry of inventory.decommission can have another owner by now: somebody set it
// up as a node of another cluster, and the entry stayed in the plan. So the machine is asked what
// it is, before anything is changed for the node.

// checkMachine stops the decommission of a node whose machine is a node of another cluster, or
// another node of this one. It notes in n that there is no Norca on the machine, which is no error:
// the cluster can still have the node.
func (r *Runner) checkMachine(n *decomNode, d *config.DecommissionNode) error {
	caPath := joinPath(n.paths, n.paths.TLSDir, "ca.pem")
	certs, err := nodeCAs(n.conn, caPath)
	if err != nil {
		return fmt.Errorf("cannot tell to which cluster the machine %s belongs (nothing was changed for it): %s: %w", d.Host, caPath, err)
	}
	const otherDirs = "If the node has other directories, set path_overrides on its inventory.decommission entry. "
	goneToo := r.ifGone(d, "If the old node is gone for good, set unreachable: true on it, which only takes it out of this cluster")
	var unsure []string
	switch ofNode := len(certs) > 0; {
	case ofNode && !r.hasCA():
		unsure = append(unsure, "the plan has no CA to compare with that of the machine ("+caPath+")")
	case !ofNode && r.hasCA():
		unsure = append(unsure, "there is no CA in "+caPath)
	case ofNode && !r.sharesCA(certs):
		own := "does not exist yet"
		if r.ca != nil {
			own = "is " + describeCA(r.ca.Certificate)
		}
		return leftAlone(r.ifGone(d, unreachableIfGone), "the machine %s belongs to another cluster: %s holds %s, and the CA of this plan %s", d.Host, caPath, describeCAs(certs), own)
	}

	// The clusters of several regions can have one CA.
	path := joinPath(n.paths, n.paths.ConfigDir, "norca.hcl")
	hcl, there, err := readNodeFile(n.conn, path)
	switch {
	case err != nil:
		unsure = append(unsure, fmt.Sprintf("%s cannot be read: %v", path, err))
	case !there:
		found, err := elsewhere(n)
		if err == nil && len(found) == 0 && len(certs) == 0 {
			err = r.lookForNorca(n, d)
		}
		if err != nil {
			return fmt.Errorf("cannot tell whether Norca is on the machine %s (nothing was changed for it): %w", d.Host, err)
		}
		if len(found) > 0 {
			return leftAlone(otherDirs+goneToo,
				"the machine %s has Norca, but not in the directories of the node %s: there is %s, and %s does not exist (the program was looked for in %s)",
				d.Host, d.Hostname, strings.Join(found, " and "), path, n.paths.BinDir)
		}
		if n.noNorca {
			return nil
		}
		unsure = append(unsure, path+" does not exist")
	default:
		region, name := textIn(hcl, agentRegionRe), textIn(hcl, agentNameRe)
		if region != "" && region != r.plan.Metadata.Region || name != "" && name != d.Hostname {
			return leftAlone(r.ifGone(d, unreachableIfGone), "the machine %s is not the node %s of the region %s: %s has the name %q and the region %q",
				d.Host, d.Hostname, r.plan.Metadata.Region, path, name, region)
		}
		// Without a hostname in the list there is none in the file, and the ID counts (identify).
		if region == "" || name == "" && !nameless(r.installed, d) {
			unsure = append(unsure, path+" does not have both its region and its name")
		}
	}
	for _, runs := range []func(*decomNode) (string, error){serviceElsewhere, agentElsewhere} {
		other, err := runs(n)
		if err != nil {
			unsure = append(unsure, err.Error())
		}
		if other != "" {
			return leftAlone(otherDirs+goneToo, "the machine %s has Norca, but not in the directories of the node %s: %s, and not with %s",
				d.Host, d.Hostname, other, path)
		}
	}
	n.unsure = unsure
	return nil
}

// warnUnsure names what could not be checked on a machine that is uninstalled all the same.
func (r *Runner) warnUnsure(n *decomNode, d *config.DecommissionNode) {
	if n != nil && len(n.unsure) > 0 {
		r.printf("    [WARN] %s: the deployer could not fully check that the machine is still the node %s of the region %s: %s. Norca is uninstalled from it all the same\n",
			d.Host, d.Hostname, r.plan.Metadata.Region, strings.Join(n.unsure, ", and "))
	}
}

// leftAlone is the error for a machine that has to be left alone, with what the user can do. The
// error that it wraps has only the reason, for a plan.
func leftAlone(todo, format string, args ...any) error {
	return fmt.Errorf("%w (nothing was changed for it)\n  %s", fmt.Errorf(format, args...), todo)
}

// serviceElsewhere says with which configuration the service of the machine runs, "" when it is that
// of the node or when there is no service: an uninstall that broke off can have removed it. The
// norca.hcl of the node can also be one that nobody uses.
func serviceElsewhere(n *decomNode) (string, error) {
	if there, err := n.drivers.Service.IsInstalled(n.conn); err != nil || !there {
		return "", err
	}
	configs, err := n.drivers.Service.Configs(n.conn)
	if err != nil {
		return "", err
	}
	switch ours, known := n.uses(configs); {
	case ours:
		return "", nil
	case !known:
		return "", errors.New("the service norca does not say where its configuration is")
	}
	return "the service norca runs with " + strings.Join(configs, ", "), nil
}

// agentElsewhere is serviceElsewhere for the agents that run. Somebody can have started one without
// a service, and it uses the program and the tasks that an uninstall removes.
func agentElsewhere(n *decomNode) (string, error) {
	agents, err := service.Agents(n.conn, strings.EqualFold(n.paths.Platform, "windows"))
	for _, configs := range agents {
		switch ours, known := n.uses(configs); {
		case ours:
		case !known:
			err = errors.New("a running agent does not say where its configuration is")
		default:
			return "an agent runs with " + strings.Join(configs, ", "), nil
		}
	}
	return "", err
}

// uses says of the configurations of an agent whether one of them is in the directory of the node.
// known is false when nobody can tell where they are.
func (n *decomNode) uses(configs []string) (ours, known bool) {
	windows := strings.EqualFold(n.paths.Platform, "windows")
	dir := onePath(n.paths.ConfigDir, windows)
	known = len(configs) > 0
	for _, c := range configs {
		c = onePath(c, windows)
		if c == dir || strings.HasPrefix(c, dir+"/") {
			return true, true
		}
		known = known && fullPathRe.MatchString(c)
	}
	return false, known
}

// fullPathRe finds a path of onePath that does not depend on a variable or on a working directory.
var fullPathRe = regexp.MustCompile(`^([a-z]:)?/[^$%]*$`)

// onePath is the one spelling of a path, for a comparison: Windows does not tell small letters from
// capital ones.
func onePath(p string, windows bool) string {
	if windows {
		p = strings.ToLower(strings.ReplaceAll(p, `\`, "/"))
	}
	return path.Clean(p)
}

// elsewhere finds the service and the running agents of a machine that has no norca.hcl where the
// node has it. They are not of this node: an installation writes the configuration before the
// service, and an uninstall removes it after all else (removeNorca).
func elsewhere(n *decomNode) ([]string, error) {
	there, err := n.drivers.Service.IsInstalled(n.conn)
	if err != nil {
		return nil, err
	}
	var found []string
	if there {
		found = append(found, "the service norca")
	}
	agents, err := service.Agents(n.conn, strings.EqualFold(n.paths.Platform, "windows"))
	for _, configs := range agents {
		agent := "a running agent"
		if len(configs) > 0 {
			agent += " with the configuration " + strings.Join(configs, ", ")
		}
		found = append(found, agent)
	}
	return found, err
}

// lookForNorca sets n.noNorca when a machine without a configuration, a CA, a service and an agent
// has no program of Norca either. When the list says that the node was never installed, the machine
// is still that of the node, and n.begun is set. Otherwise nobody can tell whose it is, and what is
// there stays: n.dataThere are the directories of the node, and the setup of a deployer is named.
func (r *Runner) lookForNorca(n *decomNode, d *config.DecommissionNode) error {
	program := "norca"
	if strings.EqualFold(n.paths.Platform, "windows") {
		program += ".exe"
	}
	there, err := n.conn.FileExists(joinPath(n.paths, n.paths.BinDir, program))
	if err != nil || there {
		return err
	}
	n.noNorca = true
	where := fmt.Sprintf("no norca.hcl in %s, no program in %s, no service", n.paths.ConfigDir, n.paths.BinDir)
	if keys := r.installed.KeysOf(&d.NodeConfig); len(keys) == 1 && !r.installed.Nodes[keys[0]].Installed() {
		n.begun = true
		r.printf("    %s: there is no Norca on the machine yet (%s). An apply began to install the node, and what it left is removed\n", d.Host, where)
		return nil
	}
	for _, dir := range dataDirs(n.paths) {
		if there, err = n.conn.FileExists(dir); err != nil {
			return err
		}
		if there {
			n.dataThere = append(n.dataThere, dir)
		}
	}
	r.printf("    %s: there is no Norca on the machine (%s), so nothing is uninstalled from it\n", d.Host, where)
	if d.PurgeData && len(n.dataThere) > 0 {
		r.printf("    [WARN] %s: purge_data deletes nothing from a machine without Norca. These directories stay: %s\n", d.Host, strings.Join(n.dataThere, ", "))
	}
	return r.nameSetup(n, d)
}

// nameSetup names what a deployer has on a machine without Norca: its directory, with the records
// of its programs, of the libvirt setup and of the file systems.
func (r *Runner) nameSetup(n *decomNode, d *config.DecommissionNode) error {
	setup := []struct{ path, what string }{
		{cliStateDir, "the directory of the deployer (" + cliStateDir + ")"},
		{libvirt.RecordPath, "the libvirt setup that " + libvirt.RecordPath + " lists"},
		{disks.RecordPath, "the mounted file systems that " + disks.RecordPath + " lists"},
	}
	if strings.EqualFold(n.paths.Platform, "windows") {
		setup = setup[:1]
		setup[0].path, setup[0].what = scripts.WindowsDeployerDir, "the directory of the deployer ("+scripts.WindowsDeployerDir+")"
	}
	var stays []string
	for _, s := range setup {
		there, err := n.conn.FileExists(s.path)
		if err != nil {
			return err
		}
		if there {
			stays = append(stays, s.what)
		}
	}
	if len(stays) > 0 {
		r.printf("    [WARN] %s: this stays, because nothing says whose machine it is: %s\n", d.Host, strings.Join(stays, " and "))
	}
	return nil
}

// agentRegionRe and agentNameRe find the region and the name of an agent at the top level of its
// norca.hcl, as leaveOnInterruptRe does.
var (
	agentRegionRe = regexp.MustCompile(`(?m)^region[ \t]*=[ \t]*("(?:[^"\\\n]|\\.)*")`)
	agentNameRe   = regexp.MustCompile(`(?m)^name[ \t]*=[ \t]*("(?:[^"\\\n]|\\.)*")`)
)

// textIn is the text that re finds in a norca.hcl, "" for none.
func textIn(hcl []byte, re *regexp.Regexp) string {
	m := re.FindSubmatch(hcl)
	if m == nil {
		return ""
	}
	text, err := strconv.Unquote(string(m[1]))
	if err != nil {
		return ""
	}
	return text
}
