// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"fmt"
	"net"
	"slices"
	"sort"
	"strconv"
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
	r.decom, r.unlisted, err = resolveDecommission(r.plan, inst)
	if err != nil {
		return err
	}
	return checkInventory(r.plan, inst, r.decom)
}

// resolveDecommission completes the decommission entries from the installed
// list: an entry may name only the host or hostname, and the node then gets
// the role and connection settings it was installed with. unlisted are the
// entries about no installed node that the list knows as removed, whatever
// they say, and those with only a name. An earlier apply decommissioned them,
// so that the entry can stay in the plan, unless the cluster still has one of
// them (leavesByName).
func resolveDecommission(plan *config.DeploymentPlan, inst *state.Installed) (res, unlisted []*config.DecommissionNode, err error) {
	inPlan := planNodes(plan)
	leaving := map[string]string{} // the nodes by the way to them
	listed := map[string]string{}  // the entries by the installed node
	for i := range plan.Inventory.Decommission {
		d := plan.Inventory.Decommission[i]
		name := config.NodeKey(&d.NodeConfig)
		keys := inst.KeysOf(&d.NodeConfig)
		if len(keys) > 1 {
			return nil, nil, fmt.Errorf("%s: the installed nodes %s have this address. Set the hostname of the one that leaves",
				entryName(&d, name), strings.Join(keys, " and "))
		}
		onCard := "" // the address that its last apply read
		key, e := "", (*state.InstalledNode)(nil)
		if len(keys) == 1 {
			key, e = keys[0], inst.Nodes[keys[0]]
		}
		removed := e == nil && inst.RemovedAs(&d.NodeConfig) != nil
		if e != nil {
			// The validation of the plan compares the names, but it does not know that the node had
			// this address.
			if i := slices.IndexFunc(inPlan, func(n planNode) bool { return config.NodeKey(n.NodeConfig) == key }); i >= 0 && d.Hostname != key {
				return nil, nil, fmt.Errorf("%s: the installed node %s has this address, and it is in masters or clients of the plan (%s). "+
					"If another node leaves, set its hostname", entryName(&d, name), key, inPlan[i].Host)
			}
			onCard = e.ClusterAddress
			if other, ok := listed[key]; ok {
				return nil, nil, fmt.Errorf("%s: it is the same installed node as %s (%s, %s). Remove one of the two entries",
					entryName(&d, name), other, key, e.Node.Host)
			}
			listed[key] = entryName(&d, name)
			if d.Unreachable && e.Node.Hostname == "" && !e.HasIDs() {
				return nil, nil, fmt.Errorf("%s: the node %s was installed without a hostname, and the list of installed nodes does not have its ID. So only its machine can tell which node of the cluster it is, "+
					"and unreachable: true does not work for it. If the machine is gone for good, %s", entryName(&d, name), key, byHand(inst, key))
			}
			source, hostname := d.Source, d.Hostname
			if d.Connection.HasConnection() {
				d.NodeConfig = withEntry(e.Node, d.NodeConfig)
			} else {
				c := withConnection(e.Node.Connection, d.Connection)
				paths := withPaths(e.Node.PathOverrides, d.PathOverrides)
				d.NodeConfig = e.Node
				d.Connection, d.PathOverrides = c, paths
			}
			d.Source = source // the place of the entry; the list has none
			d.Hostname = cmp.Or(d.Hostname, hostname)
			if d.Role == "" {
				d.Role = e.Role
			} else if d.Role != e.Role {
				return nil, nil, fmt.Errorf("%s: role %s, but it was installed as %s", entryName(&d, key), d.Role, e.Role)
			}
		}
		if removed || e == nil && !d.Connection.HasConnection() {
			unlisted = append(unlisted, &d)
			continue
		}
		switch {
		case d.Role == "":
			return nil, nil, fmt.Errorf("%s: not in the installed nodes; if an earlier apply removed it, remove the entry. "+
				"If it was installed from another state directory, set role (master or client)", entryName(&d, name))
		case d.Hostname == "":
			return nil, nil, fmt.Errorf("%s: hostname is required (the cluster knows nodes by name)", entryName(&d, name))
		case d.Host == "" && !d.Unreachable && !strings.EqualFold(d.Connection.Mode, "local"):
			// The address of a connection without a host is this machine.
			return nil, nil, fmt.Errorf("%s: host is required (the installed nodes do not have it)", entryName(&d, name))
		}
		// What neither the entry nor the installed node sets.
		d.SetNodeDefaults()
		// The plan validation compares the entries with the inventory
		// before the host of an entry is known; a node renamed on the same
		// host is found here, before anything is changed. An entry marked
		// unreachable uninstalls nothing from its host (it takes the node
		// out of the cluster by its name): a machine that is gone for good
		// may have left its address to a node of the plan.
		if n := planNodeAt(plan, d.Host, d.ClusterAddress, onCard); n != nil && !d.Unreachable {
			return nil, nil, fmt.Errorf("%s: its host %s is the host of %s in the plan, and the decommission would uninstall Norca from it; "+
				"a rename is not a removal. %s", entryName(&d, name), d.Host, config.NodeKey(n), renameHint)
		}
		if err := checkDecommissionWay(plan, &d); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", entryName(&d, name), err)
		}
		if err := plan.CheckPurge(&d); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", entryName(&d, name), err)
		}
		if way := wayTo(plan, &d); way != "" {
			if other, ok := leaving[way]; ok {
				return nil, nil, fmt.Errorf("%s: the deployer reaches it at %s, as it does %s. One of them would be uninstalled twice and "+
					"the other one not at all: correct the connection of one entry, or set unreachable: true on it if its machine is gone",
					entryName(&d, name), way, other)
			}
			leaving[way] = entryName(&d, name)
		}
		res = append(res, &d)
	}
	return res, unlisted, nil
}

// wayTo says how the deployer reaches a node that leaves: two entries with
// the same way lead to one machine. "" for one that it does not connect to.
func wayTo(plan *config.DeploymentPlan, d *config.DecommissionNode) string {
	c := &d.Connection
	if d.Unreachable || d.Host == "" || strings.EqualFold(c.Mode, "local") {
		return ""
	}
	if addr := plan.ReachedAt(&d.NodeConfig); addr != "" {
		return addr
	}
	return net.JoinHostPort(d.Host, strconv.Itoa(c.SSHPort)) + " through the bastion " + *c.Bastion
}

// checkDecommissionWay checks the login and the bastion of a completed decommission entry:
// the stored one may be gone from the inventory, and its port may lead to a
// node of the plan now, from which the decommission would uninstall Norca. A
// machine that is gone is not connected to, so its way does not matter.
func checkDecommissionWay(plan *config.DeploymentPlan, d *config.DecommissionNode) error {
	if d.Unreachable {
		return nil
	}
	if err := d.Connection.ValidateLogin(); err != nil {
		return err
	}
	if err := plan.ValidateBastionOf(&d.Connection); err != nil {
		return fmt.Errorf("%w. What the entry leaves out comes from the list of installed nodes; "+
			"connection.bastion of the entry sets another way, \"\" a direct one", err)
	}
	const wouldUninstall = "in the plan, and the decommission would uninstall Norca from it"
	forwarded := plan.ForwardedAddr(&d.Connection) != ""
	addr := plan.ReachedAt(&d.NodeConfig)
	if addr == "" {
		return nil
	}
	if forwarded {
		if err := plan.CheckForwardedAddr(addr); err != nil {
			return err
		}
	}
	for _, nodes := range [][]config.NodeConfig{plan.Inventory.Masters, plan.Inventory.Clients} {
		for i := range nodes {
			n := &nodes[i]
			if plan.ReachedAt(n) != addr {
				continue
			}
			switch {
			case !forwarded:
				// The hosts of two direct nodes were compared before.
				return fmt.Errorf("its SSH address %s is the port that a bastion forwards to %s %s; "+
					"set connection.ssh_port or connection.bastion of the entry", addr, config.NodeKey(n), wouldUninstall)
			case plan.ForwardedAddr(&n.Connection) != "":
				return fmt.Errorf("the bastion forwards %s to %s %s; "+
					"set connection.bastion or connection.forward_port of the entry", addr, config.NodeKey(n), wouldUninstall)
			default:
				return fmt.Errorf("%s is the SSH address of %s %s; "+
					"set connection.bastion or connection.forward_port of the entry", addr, config.NodeKey(n), wouldUninstall)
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
// architecture, the paths) are those the node was installed with. The
// connection is that of withConnection.
func withEntry(installed, entry config.NodeConfig) config.NodeConfig {
	n := installed
	n.Connection = withConnection(installed.Connection, entry.Connection)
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
	n.PathOverrides = withPaths(installed.PathOverrides, entry.PathOverrides)
	return n
}

// withPaths are the paths of an installed node with those that a decommission entry sets.
func withPaths(installed, entry *config.PathConfig) *config.PathConfig {
	if installed == nil || entry == nil {
		return cmp.Or(entry, installed)
	}
	p := *installed
	set(&p.BinDir, entry.BinDir)
	set(&p.ConfigDir, entry.ConfigDir)
	set(&p.DataDir, entry.DataDir)
	set(&p.LogDir, entry.LogDir)
	set(&p.TLSDir, entry.TLSDir)
	set(&p.CNIBinDir, entry.CNIBinDir)
	set(&p.CNIConfigDir, entry.CNIConfigDir)
	set(&p.AppsDir, entry.AppsDir)
	set(&p.ProgramsDir, entry.ProgramsDir)
	return &p
}

// withConnection is the connection of an installed node with every key that a
// decommission entry writes. The plan gives the entry no defaults
// (DecommissionNode.SetNodeDefaults runs after this), so an empty field is
// one that the plan file left empty, and a stored strict does not become tofu
// because the entry says nothing. Only become: false and ssh_agent: false
// cannot be told from a key that is not there.
//
// The keys of one thing go together: a credential of the entry replaces all
// stored ones, and another user does not take the escalation of the stored
// one. A certificate alone is a new one for the stored key.
func withConnection(installed, entry config.ConnectionConfig) config.ConnectionConfig {
	if strings.EqualFold(entry.Mode, "local") {
		return entry // no connection at all
	}
	c := installed
	if entry.Mode != "" || strings.EqualFold(c.Mode, "local") && entry.HasConnection() {
		c.Mode = entry.Mode
	}

	if entry.SSHUser != "" && entry.SSHUser != c.SSHUser {
		c.SSHUser = entry.SSHUser
		c.Become, c.BecomeMethod, c.BecomePassword = false, "", ""
	}
	c.Become = c.Become || entry.Become
	set(&c.BecomeMethod, entry.BecomeMethod)
	set(&c.BecomePassword, entry.BecomePassword)

	if entry.HasLogin() {
		c.SSHPassword, c.SSHKeyPath, c.SSHPrivateKey = entry.SSHPassword, entry.SSHKeyPath, entry.SSHPrivateKey
		c.SSHKeyPassphrase, c.SSHAgent, c.SSHCertificatePath = "", entry.SSHAgent, ""
	}
	set(&c.SSHKeyPassphrase, entry.SSHKeyPassphrase)
	set(&c.SSHCertificatePath, entry.SSHCertificatePath)

	set(&c.SSHPort, entry.SSHPort)
	set(&c.HostKeyChecking, entry.HostKeyChecking)
	set(&c.KnownHostsFile, entry.KnownHostsFile)
	setBastion(&c, installed, entry)
	return c
}

// set writes a value that is there.
func set[T comparable](field *T, written T) {
	var none T
	if written != none {
		*field = written
	}
}

// setBastion sets the way to a node that leaves: that of the entry, and what
// it does not say as the node was installed. A written "" is a direct
// connection. A stored port belongs to the stored bastion, so it does not go
// with another one.
func setBastion(c *config.ConnectionConfig, installed, entry config.ConnectionConfig) {
	c.Bastion, c.ForwardPort = entry.Bastion, entry.ForwardPort
	switch {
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
		leaving[leavingKey(inst, d)] = true
	}

	var orphans, renamed, roleChanges []string
	for _, key := range inst.Keys() {
		e := inst.Nodes[key]
		role, ok := inPlan[key]
		switch {
		case leaving[key]:
		case !ok:
			if n := planNodeAt(plan, e.Node.Host, e.Node.ClusterAddress, e.ClusterAddress); n != nil {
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
	if r.installed == nil || r.store == nil || t.preview() != nil {
		return nil
	}
	r.installedMu.Lock()
	defer r.installedMu.Unlock()
	if !r.installed.RecordInstalling(t.node, roleOf(t.isMaster), r.plan.Release.Version, t.facts) {
		return nil
	}
	r.keepAddresses(t)
	r.keepDisks(t)
	return r.saveInstalled()
}

func (r *Runner) saveInstalled() error {
	if err := r.store.SaveInstalled(r.installed); err != nil {
		return fmt.Errorf("failed to save the installed nodes: %w", err)
	}
	return nil
}

// recordAddresses keeps the addresses that an apply of the whole plan found on its nodes, before
// the first change: the other nodes get firewall rules for them, also when the run then fails at
// the node itself. A node with another address than before gets a mark (addressesKnown).
func (r *Runner) recordAddresses(ts []*target) error {
	r.installedMu.Lock()
	defer r.installedMu.Unlock()
	changed := false
	for _, key := range r.movedNodes(ts) {
		if e := r.installed.Nodes[key]; !e.Moved {
			e.Moved, changed = true, true
		}
	}
	for _, t := range ts {
		if t.err == nil && t.conn != nil && r.keepAddresses(t) {
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return r.saveInstalled()
}

// addressesKnown is the end of an apply that came to its clients: a node with another address than
// before is no longer marked in the list when all other nodes have the new one, or when the run
// told the user of it.
func (r *Runner) addressesKnown(all []*target, told []string) error {
	ts := slices.Concat(all, r.leftOutTargets(all))
	r.installedMu.Lock()
	defer r.installedMu.Unlock()
	changed := false
	for key, e := range r.installed.Nodes {
		misses := func(t *target) bool { return !t.settled && config.NodeKey(t.node) != key }
		if e.Moved && (slices.Contains(told, key) || !slices.ContainsFunc(ts, misses)) {
			e.Moved, changed = false, true
		}
	}
	if !changed {
		return nil
	}
	return r.saveInstalled()
}

// addressOnCard is the address that the other nodes get for a node that was read and whose plan
// names a network card, "" for another node. It is host while the card is not there.
func (r *Runner) addressOnCard(n *config.NodeConfig) string {
	if _, ok := r.plan.AddressCard(n); !ok {
		return ""
	}
	return n.Address()
}

// keepAddresses writes the addresses that the run found on a node into its entry of the list,
// and says whether that changed it. One that the run did not look for stays: the agent can
// still run with the plan of the last apply.
func (r *Runner) keepAddresses(t *target) bool {
	key := config.NodeKey(t.node)
	e := r.installed.Nodes[key]
	if e == nil {
		return false
	}
	before := [2]string{e.ClusterAddress, e.MigrationAddress}
	e.ClusterAddress = cmp.Or(r.addressOnCard(t.node), e.ClusterAddress)
	e.MigrationAddress = cmp.Or(r.libvirtAddrs[key], e.MigrationAddress)
	return before != [2]string{e.ClusterAddress, e.MigrationAddress}
}

// recordInstalled records the nodes whose agent runs what this apply wrote
// and was healthy as installed, with the release of the plan. A node that
// was not restarted (its rollout stopped before it) keeps its entry.
func (r *Runner) recordInstalled(ts []*target, role string) error {
	r.installedMu.Lock()
	defer r.installedMu.Unlock()
	changed := false
	before := map[string]state.InstalledNode{}
	for key, e := range r.installed.Nodes {
		before[key] = *e
	}
	for _, t := range ts {
		if t.settled && t.conn != nil {
			moved := len(r.movedNodes([]*target{t})) > 0
			r.installed.Record(t.node, role, r.plan.Release.Version, t.facts)
			// A later run that leaves this node out needs its addresses. One that this apply
			// did not look for goes: it can be another one when a plan needs it again. While
			// the libvirt removal of the node waits, its peers still have a rule for it.
			key := config.NodeKey(t.node)
			e := r.installed.Nodes[key]
			e.ClientID, e.ServerID = cmp.Or(t.clientID, e.ClientID), cmp.Or(t.serverID, e.ServerID)
			e.MigrationAddress = r.libvirtAddrs[key]
			if rec := t.libvirtRecord; e.MigrationAddress == "" && rec != nil && rec.ListenerPending() {
				e.MigrationAddress = rec.Address
			}
			e.ClusterAddress = r.addressOnCard(t.node)
			r.keepAgentAddress(t, e)
			e.Moved = e.Moved || moved // until addressesKnown
			changed = true
		}
	}
	if !changed {
		return nil
	}
	r.warnSameID(before)
	return r.saveInstalled()
}

// recordRemoved moves a node that is out of the cluster from the installed to the removed nodes,
// so that no later apply works on its machine again. dataLeft are the directories that stayed.
func (r *Runner) recordRemoved(d *config.DecommissionNode, dataLeft []string) error {
	r.installed.RecordRemoved(&d.NodeConfig, d.Role, dataLeft)
	return r.saveInstalled()
}

// keepAgentAddress writes the address with which the agent of a node started into its entry of the
// list, and says whether that changed it. A plan without a network card tells the address itself.
func (r *Runner) keepAgentAddress(t *target, e *state.InstalledNode) (changed bool) {
	before := e.AgentAddress
	if _, card := r.plan.AddressCard(t.node); !card {
		e.AgentAddress = ""
	} else if addr := r.addrs.found[config.NodeKey(t.node)]; addr != "" {
		e.AgentAddress = addr
	}
	return e.AgentAddress != before
}

// recordAgentAddress writes the address of a server whose agent has just started into the list.
func (r *Runner) recordAgentAddress(t *target) error {
	r.installedMu.Lock()
	defer r.installedMu.Unlock()
	if r.installed == nil {
		return nil
	}
	if e := r.installed.Nodes[config.NodeKey(t.node)]; e == nil || !r.keepAgentAddress(t, e) {
		return nil
	}
	return r.saveInstalled()
}

// NodeStatus is one line of the inventory report of `plan`.
type NodeStatus struct {
	Key, Host, Role, Status string
	// Source is the file and entry of a node from inventory.dir
	// (NodeConfig.Source).
	Source string
	// Remove: the plan decommissions the node.
	Remove bool
}

// leavingKey is the key of a node that the plan decommissions: that of the installed
// node, or else of the entry.
func leavingKey(inst *state.Installed, d *config.DecommissionNode) string {
	if keys := inst.KeysOf(&d.NodeConfig); len(keys) == 1 {
		return keys[0]
	}
	return config.NodeKey(&d.NodeConfig)
}

// InventoryReport compares the plan with the installed nodes for `plan`:
// new, installed, decommission, or missing from the plan.
func InventoryReport(plan *config.DeploymentPlan, vault *crypto.Vault) ([]NodeStatus, error) {
	inst, err := state.OpenReadOnly(plan, vault).LoadInstalled(plan.Metadata.Region)
	if err != nil {
		return nil, err
	}
	decom, unlisted, err := resolveDecommission(plan, inst)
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
		key := leavingKey(inst, d)
		seen[key] = true
		status := "decommission"
		if inst.Nodes[key] == nil {
			status = "decommission (not in the installed nodes)"
		}
		res = append(res, NodeStatus{Key: key, Host: d.Host, Role: d.Role, Status: status, Source: d.Source, Remove: true})
	}
	for _, d := range unlisted {
		s := NodeStatus{Key: config.NodeKey(&d.NodeConfig), Status: "decommissioned earlier (entry can be removed)", Source: d.Source}
		if dataStays(inst, d) != "" {
			s.Status = "decommissioned earlier, and its data stayed on the machine (entry can be removed)"
		}
		if leavesByName(inst, d) {
			s.Host, s.Role, s.Remove = d.Host, d.Role, true
			s.Status = "decommission, if the cluster has it (not in the installed nodes)"
		}
		seen[s.Key] = true
		res = append(res, s)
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
