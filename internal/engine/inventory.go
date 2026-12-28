// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"sort"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The list of installed nodes (.norca-deployer/nodes-<region>.json) is what
// lets apply notice a node that was deleted from the plan: comparing the
// nodes with the plan only covers the nodes the plan still names.

// loadInventory loads the installed nodes, resolves the decommission entries
// and checks the plan against the list before anything changes:
//   - a node that was installed but is neither in the plan nor in
//     decommission stops the apply (deleting it from the plan alone would
//     leave Norca running there);
//   - a node cannot change its role in place.
func (r *Runner) loadInventory() error {
	inst, err := r.store.LoadInstalled(r.plan.Metadata.Region)
	if err != nil {
		return fmt.Errorf("installed nodes: %w", err)
	}
	r.installed = inst
	r.decom, r.decomDone, err = resolveDecommission(r.plan, inst)
	if err != nil {
		return err
	}
	return checkInventory(r.plan, inst, r.decom)
}

// resolveDecommission completes the decommission entries from the installed
// list: an entry may name only the host or hostname, and the node then gets
// the role and connection settings it was installed with. An entry with only
// a name that is not in the list was decommissioned by an earlier apply; it
// is skipped, so the entry can stay in the plan.
func resolveDecommission(plan *config.DeploymentPlan, inst *state.Installed) (res []*config.DecommissionNode, done []string, err error) {
	for i := range plan.Inventory.Decommission {
		d := plan.Inventory.Decommission[i]
		name := config.NodeKey(&d.NodeConfig)
		key, e := inst.Lookup(name)
		if e == nil && d.Host != "" {
			key, e = inst.Lookup(d.Host)
		}
		if e != nil {
			source := d.Source
			if d.Connection.HasConnection() {
				d.NodeConfig = withEntry(e.Node, d.NodeConfig)
			} else {
				entry := d.Connection
				d.NodeConfig = e.Node
				setBastion(&d.Connection, e.Node.Connection, entry)
			}
			d.Source = source // the place of the entry; the list has none
			if d.Role == "" {
				d.Role = e.Role
			} else if d.Role != e.Role {
				return nil, nil, fmt.Errorf("%s: role %s, but it was installed as %s", entryName(&d, key), d.Role, e.Role)
			}
		}
		if e == nil && !d.Connection.HasConnection() {
			done = append(done, name)
			continue
		}
		switch {
		case d.Role == "":
			return nil, nil, fmt.Errorf("%s: not in the installed nodes; set role (master or client)", entryName(&d, name))
		case d.Hostname == "":
			return nil, nil, fmt.Errorf("%s: hostname is required (the cluster knows nodes by name)", entryName(&d, name))
		}
		// What neither the entry nor the installed node sets.
		d.SetNodeDefaults()
		// The plan validation compares the entries with the inventory
		// before the host of an entry is known; a node renamed on the same
		// host is found here, before anything is changed. An entry marked
		// unreachable uninstalls nothing from its host (it takes the node
		// out of the cluster by its name): a machine that is gone for good
		// may have left its address to a node of the plan.
		if n := planNodeAt(plan, d.Host, d.ClusterAddress); n != nil && !d.Unreachable {
			return nil, nil, fmt.Errorf("%s: its host %s is the host of %s in the plan, and the decommission would uninstall Norca from it; "+
				"a rename is not a removal. %s", entryName(&d, name), d.Host, config.NodeKey(n), renameHint)
		}
		if err := checkDecommissionWay(plan, &d); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", entryName(&d, name), err)
		}
		res = append(res, &d)
	}
	return res, done, nil
}

// checkDecommissionWay checks the bastion of a completed decommission entry:
// the stored one may be gone from the inventory, and its port may lead to a
// node of the plan now, from which the decommission would uninstall Norca. A
// machine that is gone is not connected to, so its way does not matter.
func checkDecommissionWay(plan *config.DeploymentPlan, d *config.DecommissionNode) error {
	if d.Unreachable {
		return nil
	}
	if err := plan.ValidateBastionOf(&d.Connection); err != nil {
		return fmt.Errorf("%w. What the entry leaves out comes from the list of installed nodes; "+
			"connection.bastion of the entry sets another way, \"\" a direct one", err)
	}
	addr := plan.ForwardedAddr(&d.Connection)
	if addr == "" {
		return nil
	}
	for _, nodes := range [][]config.NodeConfig{plan.Inventory.Masters, plan.Inventory.Clients} {
		for i := range nodes {
			if plan.ForwardedAddr(&nodes[i].Connection) == addr {
				return fmt.Errorf("the bastion forwards %s to %s in the plan, and the decommission would uninstall Norca from it; "+
					"set connection.bastion or connection.forward_port of the entry", addr, config.NodeKey(&nodes[i]))
			}
		}
	}
	return nil
}

// entryName is how an error names a decommission entry: an entry of the
// inventory directory by its file and its place there, for there may be many
// files.
func entryName(d *config.DecommissionNode, name string) string {
	if d.Source == "" {
		return "decommission " + name
	}
	return fmt.Sprintf("%s (%s)", d.Source, name)
}

// renameHint says how a node is renamed on the same host.
const renameHint = "To rename a node, take it out of masters/clients and list its old name under inventory.decommission, " +
	"apply (Norca is uninstalled from it), then add it under the new name and apply again"

// planNodeAt returns the node of masters or clients whose host or cluster
// address is one of addrs (empty ones are ignored), or nil.
func planNodeAt(plan *config.DeploymentPlan, addrs ...string) *config.NodeConfig {
	for _, nodes := range [][]config.NodeConfig{plan.Inventory.Masters, plan.Inventory.Clients} {
		for i := range nodes {
			n := &nodes[i]
			for _, a := range addrs {
				if a != "" && (a == n.Host || a == n.ClusterAddress) {
					return n
				}
			}
		}
	}
	return nil
}

// withEntry is the installed node with the connection settings of a
// decommission entry and the fields of the node that the entry sets; the
// fields the entry leaves empty (the hostname, the platform, the
// architecture, the paths) are those the node was installed with. Of the
// connection, the entry's settings are used; the SSH port and the host key
// checking (with its known_hosts file) it leaves empty belong to the machine
// and stay the installed node's. The plan gives the entry no defaults for
// them (DecommissionNode.SetNodeDefaults runs after this), so an empty field
// is one the plan file left empty. The bastion is that of setBastion.
func withEntry(installed, entry config.NodeConfig) config.NodeConfig {
	n := installed
	n.Connection = entry.Connection
	if n.Connection.SSHPort == 0 {
		n.Connection.SSHPort = installed.Connection.SSHPort
	}
	if n.Connection.HostKeyChecking == "" && n.Connection.KnownHostsFile == "" {
		n.Connection.HostKeyChecking = installed.Connection.HostKeyChecking
		n.Connection.KnownHostsFile = installed.Connection.KnownHostsFile
	}
	setBastion(&n.Connection, installed.Connection, entry.Connection)
	if entry.Host != "" {
		n.Host = entry.Host
	}
	if entry.Hostname != "" {
		n.Hostname = entry.Hostname
	}
	if entry.Platform != "" {
		n.Platform = entry.Platform
	}
	if entry.Arch != "" {
		n.Arch = entry.Arch
	}
	if entry.PathOverrides != nil {
		n.PathOverrides = entry.PathOverrides
	}
	return n
}

// setBastion sets the way to a node that leaves: that of the entry, and what
// it does not say as the node was installed. A written "" is a direct
// connection. A stored port belongs to the stored bastion, so it does not go
// with another one.
func setBastion(c *config.ConnectionConfig, installed, entry config.ConnectionConfig) {
	c.Bastion, c.ForwardPort = entry.Bastion, entry.ForwardPort
	switch {
	case strings.EqualFold(entry.Mode, "local"):
		return // no connection at all
	case entry.Bastion == nil:
		c.Bastion = installed.Bastion
	case installed.Bastion == nil || *entry.Bastion != *installed.Bastion:
		return
	}
	if c.ForwardPort == 0 {
		c.ForwardPort = installed.ForwardPort
	}
}

func checkInventory(plan *config.DeploymentPlan, inst *state.Installed, decom []*config.DecommissionNode) error {
	inPlan := map[string]string{}
	for i := range plan.Inventory.Masters {
		inPlan[config.NodeKey(&plan.Inventory.Masters[i])] = config.RoleMaster
	}
	for i := range plan.Inventory.Clients {
		inPlan[config.NodeKey(&plan.Inventory.Clients[i])] = config.RoleClient
	}
	leaving := map[string]bool{}
	for _, d := range decom {
		if key, _ := inst.Lookup(config.NodeKey(&d.NodeConfig)); key != "" {
			leaving[key] = true
		}
	}

	var orphans, renamed, roleChanges []string
	for _, key := range inst.Keys() {
		e := inst.Nodes[key]
		role, ok := inPlan[key]
		switch {
		case leaving[key]:
		case !ok:
			if n := planNodeAt(plan, e.Node.Host, e.Node.ClusterAddress); n != nil {
				renamed = append(renamed, fmt.Sprintf("%s (%s, now %s in the plan)", key, e.Node.Host, config.NodeKey(n)))
				continue
			}
			orphans = append(orphans, fmt.Sprintf("%s (%s, %s)", key, e.Node.Host, e.Role))
		case role != e.Role:
			roleChanges = append(roleChanges, fmt.Sprintf("%s (%s -> %s)", key, e.Role, role))
		}
	}
	if len(renamed) > 0 {
		return fmt.Errorf("installed nodes renamed on the same host: %s\n"+
			"  A rename is not a removal: listing the old name under inventory.decommission would uninstall the node. "+
			"Use the old name in the plan again, or: %s",
			strings.Join(renamed, ", "), renameHint)
	}
	if len(orphans) > 0 {
		return fmt.Errorf("installed nodes missing from the plan: %s\n"+
			"  Put them back into the inventory, or list them under inventory.decommission (the hostname is enough)",
			strings.Join(orphans, ", "))
	}
	if len(roleChanges) > 0 {
		return fmt.Errorf("nodes cannot change their role in place: %s\n"+
			"  Decommission the node first, then add it again with the new role", strings.Join(roleChanges, ", "))
	}
	return nil
}

// roleOf is the role of a node of masters or clients.
func roleOf(isMaster bool) string {
	if isMaster {
		return config.RoleMaster
	}
	return config.RoleClient
}

// recordInstalling adds a node that is not in the list as installing (see
// beginNorcaChanges). The nodes are prepared in parallel, so the list is
// locked. A runner without a list (the tests of prepareNode) records
// nothing.
func (r *Runner) recordInstalling(t *target) error {
	if r.installed == nil || r.store == nil {
		return nil
	}
	r.installedMu.Lock()
	defer r.installedMu.Unlock()
	if !r.installed.RecordInstalling(t.node, roleOf(t.isMaster), r.plan.Release.Version, t.facts) {
		return nil
	}
	if err := r.store.SaveInstalled(r.installed); err != nil {
		return fmt.Errorf("failed to save the installed nodes: %w", err)
	}
	return nil
}

// recordInstalled records the nodes whose agent runs what this apply wrote
// and was healthy as installed, with the release of the plan. A node that
// was not restarted (its rollout stopped before it) keeps its entry.
func (r *Runner) recordInstalled(ts []*target, role string) error {
	r.installedMu.Lock()
	defer r.installedMu.Unlock()
	changed := false
	for _, t := range ts {
		if t.settled && t.conn != nil {
			r.installed.Record(t.node, role, r.plan.Release.Version, t.facts)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if err := r.store.SaveInstalled(r.installed); err != nil {
		return fmt.Errorf("failed to save the installed nodes: %w", err)
	}
	return nil
}

// forgetInstalled removes a decommissioned node from the list.
func (r *Runner) forgetInstalled(d *config.DecommissionNode) error {
	key, e := r.installed.Lookup(config.NodeKey(&d.NodeConfig))
	if e == nil {
		return nil
	}
	delete(r.installed.Nodes, key)
	return r.store.SaveInstalled(r.installed)
}

// NodeStatus is one line of the inventory report of `plan`.
type NodeStatus struct {
	Key, Host, Role, Status string
	// Source is the file and entry of a node from inventory.dir
	// (NodeConfig.Source).
	Source string
}

// InventoryReport compares the plan with the installed nodes for `plan`:
// new, installed, decommission, or missing from the plan.
func InventoryReport(plan *config.DeploymentPlan, vault *crypto.Vault) ([]NodeStatus, error) {
	inst, err := state.OpenReadOnly(plan, vault).LoadInstalled(plan.Metadata.Region)
	if err != nil {
		return nil, err
	}
	decom, done, err := resolveDecommission(plan, inst)
	if err != nil {
		return nil, err
	}
	var res []NodeStatus
	seen := map[string]bool{}
	add := func(n *config.NodeConfig, role string) {
		key := config.NodeKey(n)
		seen[key] = true
		status := "new"
		if e := inst.Nodes[key]; e != nil {
			status = "installed " + e.Release
			if !e.Installed() {
				status = "installing " + e.Release + " (its agent was never healthy)"
			}
			if e.Facts != nil {
				status += " on " + e.Facts.String()
			}
			if e.Role != role {
				status = "role change from " + e.Role + " (not allowed)"
			}
		}
		res = append(res, NodeStatus{Key: key, Host: n.Host, Role: role, Status: status, Source: n.Source})
	}
	for i := range plan.Inventory.Masters {
		add(&plan.Inventory.Masters[i], config.RoleMaster)
	}
	for i := range plan.Inventory.Clients {
		add(&plan.Inventory.Clients[i], config.RoleClient)
	}
	for _, d := range decom {
		key, e := inst.Lookup(config.NodeKey(&d.NodeConfig))
		if key == "" {
			key = config.NodeKey(&d.NodeConfig)
		}
		seen[key] = true
		status := "decommission"
		if e == nil {
			status = "decommission (not in the installed nodes)"
		}
		res = append(res, NodeStatus{Key: key, Host: d.Host, Role: d.Role, Status: status, Source: d.Source})
	}
	entries := map[string]string{} // where the entry of a node that is gone can be removed
	for i := range plan.Inventory.Decommission {
		d := &plan.Inventory.Decommission[i].NodeConfig
		entries[config.NodeKey(d)] = d.Source
	}
	for _, key := range done {
		seen[key] = true
		res = append(res, NodeStatus{Key: key, Status: "decommissioned earlier (entry can be removed)", Source: entries[key]})
	}
	var missing []string
	for _, key := range inst.Keys() {
		if !seen[key] {
			missing = append(missing, key)
		}
	}
	sort.Strings(missing)
	for _, key := range missing {
		e := inst.Nodes[key]
		res = append(res, NodeStatus{Key: key, Host: e.Node.Host, Role: e.Role,
			Status: "MISSING from the plan (apply refuses; decommission it or add it back)"})
	}
	return res, nil
}
