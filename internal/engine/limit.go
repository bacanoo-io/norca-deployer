// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/discovery"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// Limit is what --limit asks for: a run on some nodes of the plan.
type Limit struct{ terms []limitTerm }

// limitTerm is one value of --limit: the name of a node, or keys that must all fit.
type limitTerm struct {
	value string // as it was given
	name  string
	keys  map[string]string
}

// The keys of a value of --limit.
const (
	limitRole       = "role"
	limitDatacenter = "datacenter"
	limitNodePool   = "node_pool"
)

// ParseLimit reads the values of --limit. It is nil without one.
func ParseLimit(values []string) (*Limit, error) {
	if len(values) == 0 {
		return nil, nil
	}
	l := &Limit{}
	for _, value := range values {
		term, err := parseLimitTerm(strings.TrimSpace(value))
		if err != nil {
			return nil, fmt.Errorf("--limit %w", err)
		}
		l.terms = append(l.terms, term)
	}
	return l, nil
}

func parseLimitTerm(value string) (limitTerm, error) {
	switch {
	case value == "":
		return limitTerm{}, errors.New(`"" names no node`)
	case !strings.Contains(value, "="):
		if strings.Contains(value, ",") {
			return limitTerm{}, fmt.Errorf("%q: give the flag once for each node", value)
		}
		return limitTerm{value: value, name: value}, nil
	}
	term := limitTerm{value: value, keys: map[string]string{}}
	for pair := range strings.SplitSeq(value, ",") {
		key, want, ok := strings.Cut(pair, "=")
		key, want = strings.TrimSpace(key), strings.TrimSpace(want)
		_, twice := term.keys[key]
		switch {
		case !ok:
			return term, fmt.Errorf("%q: %q is not key=value", value, key)
		case key != limitRole && key != limitDatacenter && key != limitNodePool:
			return term, fmt.Errorf("%q: unknown key %q; the keys are role, datacenter and node_pool", value, key)
		case want == "":
			return term, fmt.Errorf("%q: %s has no value", value, key)
		case twice:
			return term, fmt.Errorf("%q: %s is there twice", value, key)
		case key == limitRole && want != config.RoleMaster && want != config.RoleClient:
			return term, fmt.Errorf("%q: the role %q must be master or client", value, want)
		}
		term.keys[key] = want
	}
	return term, nil
}

// Selection are the nodes of a plan that a limited run is about. A nil one has every node.
type Selection struct {
	// Keys has the config.NodeKey of each selected node.
	Keys map[string]bool
	// Names are the same keys in the order of the plan.
	Names []string
}

// Has says whether the run is about a node.
func (s *Selection) Has(n *config.NodeConfig) bool { return s == nil || s.Keys[config.NodeKey(n)] }

// planNode is a node of the inventory with its role.
type planNode struct {
	*config.NodeConfig
	role string
}

func planNodes(plan *config.DeploymentPlan) []planNode {
	var res []planNode
	for i := range plan.Inventory.Masters {
		res = append(res, planNode{&plan.Inventory.Masters[i], config.RoleMaster})
	}
	for i := range plan.Inventory.Clients {
		res = append(res, planNode{&plan.Inventory.Clients[i], config.RoleClient})
	}
	return res
}

// Select finds the nodes of the plan. Each value must fit a node: one that is misspelled
// would leave its machines out without a word. A nil Limit selects nothing, which is nil.
func (l *Limit) Select(plan *config.DeploymentPlan) (*Selection, error) {
	if l == nil {
		return nil, nil
	}
	nodes := planNodes(plan)
	s := &Selection{Keys: map[string]bool{}}
	for i := range l.terms {
		found, err := l.terms[i].find(plan, nodes)
		if err != nil {
			return nil, fmt.Errorf("--limit %w", err)
		}
		for _, n := range found {
			s.Keys[config.NodeKey(n.NodeConfig)] = true
		}
	}
	for _, n := range nodes {
		if s.Has(n.NodeConfig) {
			s.Names = append(s.Names, config.NodeKey(n.NodeConfig))
		}
	}
	return s, nil
}

// find are the nodes that a value fits, at least one.
func (t *limitTerm) find(plan *config.DeploymentPlan, nodes []planNode) ([]planNode, error) {
	var found []planNode
	for _, n := range nodes {
		if t.name != "" && isNamed(n.NodeConfig, t.name) || t.name == "" && t.fits(plan, n) {
			found = append(found, n)
		}
	}
	switch {
	case t.name == "" && len(found) == 0:
		return nil, fmt.Errorf("%q fits no node of the plan", t.value)
	case t.name == "" || len(found) == 1:
		return found, nil
	case len(found) > 1:
		var names []string
		for _, n := range found {
			names = append(names, fmt.Sprintf("%s (%s)", config.NodeKey(n.NodeConfig), n.Host))
		}
		return nil, fmt.Errorf("%q can be %s; give another name of the node", t.value, strings.Join(names, " or "))
	case slices.ContainsFunc(plan.Inventory.Decommission, func(d config.DecommissionNode) bool { return isNamed(&d.NodeConfig, t.name) }):
		return nil, fmt.Errorf("%q: the node is in inventory.decommission, and an apply without --limit removes it", t.value)
	}
	return nil, fmt.Errorf("%q: the plan has no such node; a name is the hostname or the host of a node, and there are no patterns", t.value)
}

func isNamed(n *config.NodeConfig, name string) bool {
	return strings.EqualFold(n.Hostname, name) || strings.EqualFold(n.Host, name)
}

func (t *limitTerm) fits(plan *config.DeploymentPlan, n planNode) bool {
	for key, want := range t.keys {
		has := n.role
		switch key {
		case limitDatacenter:
			has = plan.NodeDatacenter(n.NodeConfig)
		case limitNodePool:
			has = "" // a server without a client is in no pool
			if n.role == config.RoleClient || n.ClientSettings != nil {
				has = config.ClientNodePool(n.NodeConfig)
			}
		}
		if has != want {
			return false
		}
	}
	return true
}

// connectLeftOut connects a node that the run is not about. The connection records changes in
// place of making them, so none is possible. A node that stops to answer holds up nobody for
// longer than the limit of a run that only reads.
func (r *Runner) connectLeftOut(node *config.NodeConfig) (connector.Connector, error) {
	conn, err := connector.Limited(r.abortCtx(), readLimit, func() (connector.Connector, error) { return r.connect(node) })
	if err != nil {
		return nil, err
	}
	conn = connector.Limit(r.abortCtx(), conn, readLimit)
	r.leftOutMu.Lock()
	defer r.leftOutMu.Unlock()
	if r.leftOutConns == nil {
		r.leftOutConns = map[*config.NodeConfig]connector.Connector{}
	}
	r.leftOutConns[node] = conn
	return connector.Preview(conn), nil
}

// closeLeftOut ends the connections of connectLeftOut, or that of one node. Those of a run
// that only reads end with closeReadOnly.
func (r *Runner) closeLeftOut(nodes ...*config.NodeConfig) {
	r.leftOutMu.Lock()
	defer r.leftOutMu.Unlock()
	for node, conn := range r.leftOutConns {
		if len(nodes) == 0 || slices.Contains(nodes, node) {
			_ = conn.Close()
			delete(r.leftOutConns, node)
		}
	}
}

// leftOutTargets are the nodes of the plan that the run is not about. The servers are those of
// all, which are connected, and the clients have no connection.
func (r *Runner) leftOutTargets(all []*target) []*target {
	connected := map[*config.NodeConfig]*target{}
	for _, t := range all {
		connected[t.node] = t
	}
	var res []*target
	for _, n := range planNodes(r.plan) {
		if r.Selection.Has(n.NodeConfig) {
			continue
		}
		t := connected[n.NodeConfig]
		if t == nil {
			t = r.target(n.NodeConfig, n.role == config.RoleMaster)
		}
		res = append(res, t)
	}
	return res
}

// recorded is the entry of a node in the list of installed nodes for a run that is limited to
// some nodes, empty without one. A run about all nodes reads what it needs from them.
func (r *Runner) recorded(n *config.NodeConfig) state.InstalledNode {
	if r.Selection != nil && r.installed != nil {
		if e := r.installed.Nodes[config.NodeKey(n)]; e != nil {
			return *e
		}
	}
	return state.InstalledNode{}
}

// leftOutNode is a node that the run is not about, and of which the files of the others need an
// address that nobody knows yet.
type leftOutNode struct {
	*target
	needsCluster, needsMigration bool
	// cluster and migration are the addresses that were read, and unread is why not.
	cluster, migration string
	unread             error
}

// resolveLeftOutAddresses finds the addresses of the nodes that a limited run leaves out, for
// the firewall rules and the certificates of the nodes that it changes: in the plan, in the list
// of installed nodes, and else on the node, which is connected for that alone. It comes after
// resolveMigrationAddresses and resolveAllocMigrateAddresses, which read the nodes of the run.
func (r *Runner) resolveLeftOutAddresses(all []*target) {
	if r.Selection == nil {
		return
	}
	datacenters, migration := r.addressesNeeded(all)
	var ask []*leftOutNode
	for _, t := range r.leftOutTargets(all) {
		key, n := config.NodeKey(t.node), &leftOutNode{target: t}
		if migration && r.plan.LibvirtSelects(t.node, t.isMaster) {
			n.needsMigration = true
			addr, ok, _ := r.plannedMigrationAddress(t.node) // an error: only another plan has one
			if !ok {
				addr = r.recorded(t.node).MigrationAddress
			}
			if addr != "" {
				r.libvirtAddrs[key], n.needsMigration = addr, false
			}
		}
		if datacenters[r.plan.NodeDatacenter(t.node)] && t.needsClient() && !t.isWindows() {
			n.needsCluster = true
			if addr := r.recorded(t.node).ClusterAddress; addr != "" {
				r.allocMigrateAddrs[key], n.needsCluster = addr, false
			}
		}
		if n.needsCluster || n.needsMigration {
			ask = append(ask, n)
		}
	}
	r.askLeftOut(ask)
	records := r.peersOfRecords(all)
	for _, n := range ask {
		key := config.NodeKey(n.node)
		if n.cluster != "" {
			r.allocMigrateAddrs[key] = n.cluster
		}
		if n.migration == "" {
			n.migration = records[key]
		}
		if n.migration != "" {
			r.libvirtAddrs[key] = n.migration
		}
		if n.unread == nil {
			continue
		}
		var lost []string
		if n.needsCluster && n.cluster == "" {
			r.allocMigrateUnreached[key] = true // so that no node warns of it again
			lost = append(lost, "allocation data")
		}
		if n.needsMigration && n.migration == "" {
			lost = append(lost, "VMs")
		}
		if len(lost) > 0 {
			r.printf("    [WARN] firewall: the address of %s is not known, as it was not read (%v): the nodes of this run get no rule for the migration of %s from it\n",
				key, n.unread, strings.Join(lost, " and "))
		}
	}
}

// addressesNeeded says of which nodes the run needs an address: those with a client of some
// datacenters, by the address of an interface, and the VM hosts.
func (r *Runner) addressesNeeded(all []*target) (datacenters map[string]bool, migration bool) {
	datacenters = map[string]bool{}
	_, _, template := discovery.InterfaceSelector(&r.plan.Network)
	for _, t := range all {
		if t.leftOut || t.err != nil {
			continue
		}
		migration = migration || r.plan.Libvirt.MigrationOn() && r.plan.LibvirtSelects(t.node, t.isMaster)
		dc := r.plan.NodeDatacenter(t.node)
		fw := r.plan.Tuning.Firewall
		if template && r.plan.Tuning.ApplyFirewallRules && t.needsClient() && !t.isWindows() && (fw == nil || len(fw.MigrateCIDRs[dc]) == 0) {
			datacenters[dc] = true
		}
	}
	return datacenters, migration
}

// askLeftOut reads the addresses that are missing from their nodes, side by side.
func (r *Runner) askLeftOut(nodes []*leftOutNode) {
	byTarget := map[*target]*leftOutNode{}
	var ts []*target
	for _, n := range nodes {
		byTarget[n.target] = n
		ts = append(ts, n.target)
	}
	r.eachForwardedLast(ts, func(t *target) {
		n := byTarget[t]
		n.unread = t.err
		if t.conn == nil && t.err == nil {
			if n.unread = r.openTarget(t); n.unread == nil {
				defer r.closeLeftOut(t.node)
			}
		}
		if n.unread == nil && n.needsCluster {
			n.cluster, n.unread = r.clusterInterfaceAddress(t)
		}
		if n.unread == nil && n.needsMigration {
			n.migration, n.unread = r.migrationAddress(t)
		}
	})
}

// clusterInterfaceAddress reads the address of the interface that the plan names for the
// cluster, "" when the node has none.
func (r *Runner) clusterInterfaceAddress(t *target) (string, error) {
	pick, ok := r.clusterInterface()
	if !ok {
		return "", nil
	}
	out, err := connector.Query(t.conn, interfaceAddresses)
	if err != nil {
		return "", err
	}
	addr, ok := pick(out)
	if !ok {
		return "", nil
	}
	return addr.String(), nil
}

// peersOfRecords are the migration addresses that the VM hosts of the run have of the others,
// from an earlier apply.
func (r *Runner) peersOfRecords(all []*target) map[string]string {
	res := map[string]string{}
	for _, t := range all {
		if t.libvirtRecord == nil {
			continue
		}
		for key, addr := range t.libvirtRecord.Peers {
			if _, ok := res[key]; !ok {
				res[key] = addr
			}
		}
	}
	return res
}
