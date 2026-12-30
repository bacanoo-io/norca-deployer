// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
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
	conn, err := connector.Limited(r.abortCtx(), r.connecting.add(node, readLimit), func() (connector.Connector, error) { return r.connect(node) })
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
	// needsRule: the rule for the migration of allocation data misses the address on its network
	// card. needsMigration: that for the migration of VMs misses one, and overCard says that it is
	// the same address.
	needsRule, needsMigration, overCard bool
	// cards and migration are what was read, and unread is why not.
	cards     []cardAddress
	migration string
	unread    error
}

// resolveLeftOutAddresses finds the addresses of the nodes that a limited run leaves out, for
// the firewall rules and the certificates of the nodes that it changes: in the plan, in the list
// of installed nodes, and else on the node, which is connected for that alone, if a rule needs
// the address. It comes after resolveAddresses and resolveMigrationAddresses, which read the
// nodes of the run.
func (r *Runner) resolveLeftOutAddresses(all []*target) error {
	if r.Selection == nil {
		return nil
	}
	r.libvirtLeaving = map[string]string{}
	datacenters, vmHosts, vmRules := r.addressesNeeded(all)
	records := r.peersOfRecords(all)
	var ask []*leftOutNode
	for _, t := range r.leftOutTargets(all) {
		key, n := config.NodeKey(t.node), &leftOutNode{target: t}
		if vmHosts && r.plan.LibvirtSelects(t.node, t.isMaster) {
			addr, ok, _ := r.plannedMigrationAddress(t.node) // an error: no address in the plan
			if !ok {
				addr = r.recorded(t.node).MigrationAddress
			}
			if addr == "" && !vmRules {
				addr = records[key] // no rule has it, and the records of the VM hosts keep it
			}
			if addr != "" {
				r.libvirtAddrs[key] = addr
			}
			n.needsMigration = addr == "" && vmRules
		} else if vmRules {
			// The list keeps the address of a node that is no VM host any more until its
			// removal is done. The record of a server that answers tells it at once.
			_, pending := r.libvirtPending[key]
			addr := r.recorded(t.node).MigrationAddress
			if read := t.err == nil && t.conn != nil; pending || !read && addr != "" {
				r.libvirtLeaving[key] = addr
			}
		}
		if r.addrs.unknown[key] {
			n.needsRule = datacenters[r.plan.NodeDatacenter(t.node)] && r.ruleHasAddress(t)
			n.overCard = n.needsMigration && r.migrationInterface(t.node) == ""
		}
		if n.needsRule || n.needsMigration {
			ask = append(ask, n)
		}
	}
	r.askLeftOut(ask)
	for _, n := range ask {
		if n.unread == nil && (n.needsRule || n.overCard) {
			if why := r.takeAddress(n.target, n.cards); why != "" {
				n.unread = errors.New(why)
				delete(r.addrs.absent, config.NodeKey(n.node)) // not known, and no reason to stop
			}
		}
	}
	if problems := r.fillAddresses(); len(problems) > 0 {
		return addressesRefused(problems)
	}
	for _, n := range ask {
		key := config.NodeKey(n.node)
		if n.overCard {
			n.migration, _, _ = r.plannedMigrationAddress(n.node) // "" while its address is not known
		}
		if n.needsMigration && n.migration == "" && records[key] != "" {
			n.migration = records[key]
			r.printf("    [WARN] libvirt: %s not reached; its migration rules on the peers are kept\n", n.node.Host)
		}
		if n.migration != "" {
			r.libvirtAddrs[key] = n.migration
		}
		if n.unread == nil {
			continue
		}
		var lost []string
		if n.needsRule && r.addrs.unknown[key] {
			// The node that gets the allocation opens the connection.
			lost = append(lost, "allocation data to it")
		}
		if n.needsMigration && n.migration == "" {
			// Here the node that gives the VM away opens it.
			lost = append(lost, "VMs from it")
		}
		if len(lost) > 0 {
			r.printf("    [WARN] firewall: the address of %s is not known, as it was not read (%v): the nodes of this run get no rule for the migration of %s\n",
				key, n.unread, strings.Join(lost, " and of "))
		}
	}
	return nil
}

// addressesNeeded says of which nodes the run needs an address: those with a client of some
// datacenters, by their address in the cluster, and the VM hosts, if the run has a VM host. With
// vmRules a firewall rule needs the addresses of the VM hosts, and not only their records.
func (r *Runner) addressesNeeded(all []*target) (datacenters map[string]bool, vmHosts, vmRules bool) {
	datacenters = map[string]bool{}
	for _, t := range all {
		if t.leftOut || t.err != nil {
			continue
		}
		vmHosts = vmHosts || r.plan.Libvirt.MigrationOn() && r.plan.LibvirtSelects(t.node, t.isMaster)
		if r.ruleHasAddress(t) {
			datacenters[r.plan.NodeDatacenter(t.node)] = true
		}
	}
	return datacenters, vmHosts, vmHosts && r.plan.Tuning.ApplyFirewallRules && len(r.plan.Libvirt.Migration.CIDRs) == 0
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
		if n.unread == nil && (n.needsRule || n.overCard) {
			n.cards, n.unread = readCards(t.conn, t.isWindows())
		}
		if n.unread == nil && n.needsMigration && !n.overCard {
			n.migration, n.unread = r.migrationAddress(t)
		}
	})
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

// movedNodes are the names of the nodes that have another address than at their last apply, by
// the list of installed nodes: in the plan, or on a network card that the run read.
func (r *Runner) movedNodes(ts []*target) []string {
	var names []string
	for _, t := range ts {
		key := config.NodeKey(t.node)
		e := r.installed.Nodes[key]
		if e == nil || !e.Installed() {
			continue
		}
		_, moved := r.moved(t.node)
		if now := r.libvirtAddrs[key]; moved || now != "" && e.MigrationAddress != "" && now != e.MigrationAddress {
			names = append(names, key)
		}
	}
	return names
}

// othersNews are the nodes of a limited run that the nodes which it leaves out do not know as they
// are now.
type othersNews struct {
	added  []string // no apply had installed them
	moved  []string // the run found another address
	unsure []string // an earlier apply found another address, and it did not come to all nodes
}

func (r *Runner) newToOthers(ts []*target) othersNews {
	news := othersNews{added: r.notInstalled(ts)}
	for _, t := range ts {
		if r.recorded(t.node).Moved {
			news.unsure = append(news.unsure, config.NodeKey(t.node))
		}
	}
	for _, key := range r.movedNodes(ts) {
		if !slices.Contains(news.unsure, key) {
			news.moved = append(news.moved, key)
		}
	}
	return news
}

// takingPart are the nodes that the run is about.
func takingPart(ts []*target) []*target {
	return slices.DeleteFunc(slices.Clone(ts), func(t *target) bool { return t.leftOut })
}

// notInstalled are the names of the nodes whose agent was never healthy after an apply, by the
// list of installed nodes.
func (r *Runner) notInstalled(ts []*target) []string {
	var names []string
	for _, t := range ts {
		if !r.isInstalled(t.node) {
			names = append(names, config.NodeKey(t.node))
		}
	}
	return names
}

// The first words of a stop of a run that would start a new cluster in place of one that exists.
const (
	noServerRuns = "no server of the plan runs"
	noVoterRuns  = "no voter of the plan runs"
)

// errNoServerRuns stops a limited run, which never starts a cluster. until is what the run did
// not do until now.
func errNoServerRuns(until string) error {
	return errors.New(noServerRuns + ", and a run with --limit never starts a cluster (" + until + ").\n" +
		"  Run apply without --limit. With --start-stopped-cluster it starts the servers of a cluster that all stopped")
}

// isVoter says whether a server of the plan starts a cluster, by itself or with the other
// voters. Only a voter gets bootstrap_expect (generator.go).
func isVoter(n *config.NodeConfig) bool {
	return n.ServerSettings == nil || n.ServerSettings.Role == "" || n.ServerSettings.Role == config.ServerRoleVoter
}

// startsVoterAlone says whether the run would start a voter while no voter of the plan runs. A
// voter with an empty disk makes a new cluster then, with bootstrap_expect = 1 at once and
// without a look at the standbys and observers that run.
func startsVoterAlone(masters []*target) bool {
	starts := false
	for _, t := range masters {
		if isVoter(t.node) && t.wasRunning {
			return false
		}
		starts = starts || isVoter(t.node) && !t.leftOut
	}
	return starts
}

// noVoteText is for a stop that finds only servers running which are no voters in the plan.
const noVoteText = "  A voter with an empty disk makes a new cluster beside the server that still has the state.\n"

// withoutVote names the servers that run, for a run that found no voter running. One whose role
// changes in the plan can still be a voter of the cluster.
func (r *Runner) withoutVote(masters []*target) string {
	var names, voters []string
	for _, t := range masters {
		if !t.wasRunning {
			continue
		}
		key := config.NodeKey(t.node)
		names = append(names, key)
		if e := r.installed.Nodes[key]; e != nil && e.Installed() && isVoter(&e.Node) {
			voters = append(voters, key)
		}
	}
	text := "The servers that run are no voters in the plan: " + strings.Join(names, ", ") + ".\n"
	if len(voters) == 0 {
		return text
	}
	return text + "  The last apply installed these as voters, and they vote until they start again with their new role: " + strings.Join(voters, ", ") + ".\n" +
		"  To replace a voter, add the new one to the plan first, and change the role of the old one in a later apply.\n"
}

// checkLimited decides whether a run that is limited to some nodes may start: with a cluster that
// is installed and runs, and with no client newer than its servers. all has every server.
func (r *Runner) checkLimited(all []*target) error {
	if r.Selection == nil {
		return nil
	}
	var servers []*target
	for _, t := range all {
		if t.isMaster && t.err == nil { // a run about a server does not come here without an answer of all
			servers = append(servers, t)
		}
	}
	if err := r.askRunning(servers); err != nil {
		return err
	}
	if err := r.checkServersInstalled(all, servers); err != nil {
		return err
	}
	if len(servers) > 0 && !slices.ContainsFunc(servers, func(t *target) bool { return t.wasRunning }) {
		if len(silentServers(all)) > 0 { // nobody knows whether these run
			return r.silentRefusal(slices.DeleteFunc(slices.Clone(all), func(t *target) bool { return !t.isMaster }), "no server that answers runs")
		}
		return errNoServerRuns("nothing was changed")
	}
	if startsVoterAlone(servers) {
		return r.refuseNewCluster(servers, "nothing was changed")
	}
	if err := r.checkClientRelease(all); err != nil {
		return err
	}
	r.warnStoppedServers(all)
	return nil
}

// askRunning asks servers whether their agents run, before the first change.
func (r *Runner) askRunning(servers []*target) error {
	unknown := make([]error, len(servers))
	r.eachNode(servers, func(t *target) {
		if t.wasRunning = t.serviceManager().IsRunning(t.conn); !t.wasRunning {
			unknown[slices.Index(servers, t)] = connector.Answers(t.conn)
		}
	})
	for i, err := range unknown {
		if err != nil {
			return fmt.Errorf("cannot tell whether the server %s runs (nothing was changed): %w", config.NodeKey(servers[i].node), err)
		}
	}
	return nil
}

// checkFullStart stops an apply of the whole plan before its first change when it would start a
// new cluster in place of one that exists. restartMasters checks it again before the start. all
// has every server.
func (r *Runner) checkFullStart(all []*target) error {
	servers := slices.DeleteFunc(slices.Clone(all), func(t *target) bool { return !t.isMaster })
	if r.Selection != nil || slices.ContainsFunc(servers, func(t *target) bool { return t.err != nil }) {
		return nil // checkLimited does it, and a plan has said the errors of the servers
	}
	const until = "nothing was changed"
	onlyVoters := !slices.ContainsFunc(servers, func(t *target) bool { return !isVoter(t.node) })
	if onlyVoters && r.refuseNewCluster(servers, until) == nil {
		return nil // whether they run or not
	}
	if err := r.askRunning(servers); err != nil {
		return err
	}
	if !startsVoterAlone(servers) {
		return nil
	}
	if err := r.refuseNewCluster(servers, until); err != nil {
		return err
	}
	return r.checkEmptyVoters(servers, until)
}

// checkEmptyVoters stops a full apply that found no voter running when it would start one without
// the state of a server beside a standby or an observer that already belongs to a cluster: the
// voter would make a second one. A first installation that was interrupted goes on, as its
// servers know no cluster before a voter has made one. until is what the run did not do until now.
func (r *Runner) checkEmptyVoters(masters []*target, until string) error {
	running := slices.DeleteFunc(slices.Clone(masters), func(t *target) bool { return !t.wasRunning })
	if len(running) == 0 {
		return nil
	}
	var empty []string
	for _, t := range masters {
		if !isVoter(t.node) {
			continue
		}
		// A server makes the directory at its first start.
		dir := joinPath(t.paths, joinPath(t.paths, t.paths.DataDir, "server"), "raft")
		there, err := t.conn.FileExists(dir)
		if err != nil {
			return fmt.Errorf("cannot tell whether %s has the state of a cluster (%s): %w", config.NodeKey(t.node), until, err)
		}
		if !there {
			empty = append(empty, config.NodeKey(t.node)+" has no "+dir)
		}
	}
	if len(empty) == 0 {
		return nil
	}

	belong, errs := make([]bool, len(running)), make([]error, len(running))
	r.eachNode(running, func(t *target) {
		i := slices.Index(running, t)
		belong[i], errs[i] = r.belongsToCluster(t)
	})
	var names []string
	for i, t := range running {
		if errs[i] != nil {
			return fmt.Errorf("cannot tell whether %s belongs to a cluster (%s): %w\n"+
				"  If it belongs to none that you keep, stop its agent and apply again", config.NodeKey(t.node), until, errs[i])
		}
		if belong[i] {
			names = append(names, config.NodeKey(t.node))
		}
	}
	if len(names) == 0 {
		return nil
	}
	those := strings.Join(names, ", ")
	belongs, stop := " already belongs to a cluster", "stop the agent on "+those+", remove its data directory"
	if len(names) > 1 {
		belongs, stop = " already belong to a cluster", "stop the agents on "+those+", remove their data directories"
	}
	return errors.New(noVoterRuns + ", " + those + belongs + ", and " + strings.Join(empty, ", ") + " (" + until + ").\n" + noVoteText +
		"  If a voter of that cluster still has its state, start its agent by hand and apply again: the other servers join it.\n" +
		"  If only a backup has the state of a voter, put the directory back and apply again.\n" +
		"  If that cluster is given up, " + stop + " and apply again")
}

// belongsToCluster asks a server that runs whether its Raft configuration has servers or it knows
// a leader. The server answers from what it has itself (stale), as the cluster can have no leader.
func (r *Runner) belongsToCluster(t *target) (bool, error) {
	ask := func(path string, res any) error {
		status, out, err := t.cli(r, "").api(reads, http.MethodGet, path+"?stale", nil)
		if err != nil || status != http.StatusOK {
			return apiError("GET "+path, status, out, err)
		}
		return json.Unmarshal([]byte(out), res)
	}
	var peers []string
	if err := ask(peersPath, &peers); err != nil || len(peers) > 0 {
		return len(peers) > 0, err
	}
	var leader string
	err := ask(leaderPath, &leader)
	return leader != "", err
}

// refuseNewCluster says why no voter may start, for servers of which no voter runs. nil is for a
// cluster that is new, or that the operator knows to be only stopped. until is what the run did
// not do until now.
func (r *Runner) refuseNewCluster(masters []*target, until string) error {
	none := noServerRuns
	if slices.ContainsFunc(masters, func(t *target) bool { return t.wasRunning }) {
		none = noVoterRuns
	}
	if r.Selection != nil {
		if none == noServerRuns {
			return errNoServerRuns(until)
		}
		return errors.New(none + ", and a run with --limit never starts a cluster (" + until + "). " + r.withoutVote(masters) + noVoteText +
			"  Run apply without --limit. If the voters still have their state, start them with --start-stopped-cluster")
	}
	return cmp.Or(r.checkNoServerReplacement(none, until), r.checkStoppedCluster(masters, none, until))
}

// checkServersInstalled refuses a plan with a server that no apply has installed, except one that
// the run is about while another server runs, which it joins.
func (r *Runner) checkServersInstalled(all, servers []*target) error {
	var missing, alone []string
	for _, t := range all {
		switch {
		case !t.isMaster || r.isInstalled(t.node):
		case t.leftOut:
			missing = append(missing, config.NodeKey(t.node))
		case !slices.ContainsFunc(servers, func(o *target) bool { return o != t && o.wasRunning }):
			alone = append(alone, config.NodeKey(t.node))
		}
	}
	const hint = "\n  Run apply without --limit, which installs all servers of the plan"
	isAre := func(names []string) string {
		if len(names) == 1 {
			return names[0] + " is"
		}
		return strings.Join(names, ", ") + " are"
	}
	switch {
	case len(missing) > 0:
		return fmt.Errorf("--limit leaves out a server that no apply has installed: %s not installed yet (nothing was changed)."+hint, isAre(missing))
	case len(alone) > 0:
		return fmt.Errorf("%s not installed yet, and no other server runs that could be joined (nothing was changed)."+hint, isAre(alone))
	}
	return nil
}

// checkClientRelease refuses a run that gives a client a newer Norca than a server runs. Norca
// wants the servers upgraded first, and does not enforce it. A full apply does it in that order,
// and so does a run about the servers and clients.
func (r *Runner) checkClientRelease(all []*target) error {
	var servers []*target
	silent := silentServers(all)
	clients := false
	for _, t := range all {
		clients = clients || !t.isMaster && !t.leftOut
		t.unknownRelease = t.silent
		if t.leftOut && t.err == nil && t.wasRunning {
			servers = append(servers, t)
		}
	}
	if !clients || len(servers) == 0 {
		return nil
	}
	var older, unknown, unasked []string
	release := r.plan.Release.Version
	if source := r.plan.Release.Source; source == config.ReleaseHostPackage || source == config.ReleaseLocalPath {
		unknown = []string{"release.source " + source + " has no version to compare"}
	} else {
		versions, errs := r.serverVersions(servers)
		for i, t := range servers {
			t.saysRelease = versions[i]
			newer, ok := newerRelease(release, versions[i])
			key := config.NodeKey(t.node)
			switch {
			case isRightError(errs[i]): // an apply does not ask with this token
				unasked = append(unasked, key)
			case errs[i] != nil:
				unknown = append(unknown, fmt.Sprintf("%s: %v", key, errs[i]))
			case !ok:
				unknown = append(unknown, fmt.Sprintf("%s: %q is no version to compare with %s", key, versions[i], release))
			case newer:
				older = append(older, fmt.Sprintf("%s (v%s)", key, strings.TrimPrefix(versions[i], "v")))
			}
		}
	}
	if r.reading != nil {
		r.reading.unasked = unasked
	}
	for _, key := range silent {
		unknown = append(unknown, "the server "+key+" does not answer")
	}
	const order = "Servers are upgraded before clients"
	switch {
	case len(older) > 0:
		return fmt.Errorf("the clients of this run would get Norca %s, which is newer than what these servers run: %s (nothing was changed).\n"+
			"  "+order+": run apply with --limit role=master first", release, strings.Join(older, ", "))
	case len(unknown) == 0:
		return nil
	case !r.AcceptRelease:
		return fmt.Errorf("cannot tell whether the clients of this run get a newer Norca than the servers run (nothing was changed): %s.\n"+
			"  "+order+". If the servers have this release already, add --yes to the apply", strings.Join(unknown, "; "))
	}
	r.printf("    [WARN] cannot tell whether the clients of this run get a newer Norca than the servers run: %s\n", strings.Join(unknown, "; "))
	return nil
}

// warnStoppedServers names the servers that do not run and that the clients of the run overtake.
// Such a server cannot be asked, so the list of installed nodes tells its release. It stops no
// run, as the client works with the servers that run.
func (r *Runner) warnStoppedServers(all []*target) {
	source, release := r.plan.Release.Source, r.plan.Release.Version
	if source == config.ReleaseHostPackage || source == config.ReleaseLocalPath ||
		!slices.ContainsFunc(all, func(t *target) bool { return !t.isMaster && !t.leftOut }) {
		return
	}
	for _, t := range all {
		if !t.leftOut || t.err != nil || t.wasRunning {
			continue
		}
		key, has := config.NodeKey(t.node), r.recorded(t.node).Release
		// The checks can run a second time, after a server stopped answering.
		if newer, _ := newerRelease(release, has); newer && r.firstWarning("stopped server "+key) {
			r.printf("    [WARN] the server %s does not run, and by the list of installed nodes it has Norca %s, which is older than the %s of the clients of this run: upgrade it before it starts again\n",
				key, has, release)
		}
	}
}

// serverVersions asks the agents of the servers for the version of the program that runs. An
// apply asks with the management token that is stored. A plan asks with the token that it was
// given, if there is one. But without a stored token that the servers take it has the error of
// the apply, for each server.
func (r *Runner) serverVersions(servers []*target) ([]string, []error) {
	versions, errs := make([]string, len(servers)), make([]error, len(servers))
	all := func(err error) ([]string, []error) {
		for i := range errs {
			errs[i] = err
		}
		return versions, errs
	}
	token, given := "", false
	if acl := r.plan.Security.ACL; acl != nil && acl.Enabled {
		stored, _, err := r.store.ReadSecret(r.plan.ResolveLocalPath(acl.ManagementTokenOutput))
		switch {
		case err != nil:
			return all(err)
		case stored == "" && r.givenToken != "": // no file, or an empty one
			return all(errors.New("the deployer has no management token of this cluster, and an apply does not use the token of this plan"))
		case stored == "":
			return all(errNoManagementToken)
		}
		token = cmp.Or(r.givenToken, stored)
		given = token != stored
		if r.reading != nil {
			r.reading.keepSecret(stored, token)
		}
		if given {
			if _, status, err := r.serverVersion(servers[0], stored); status == http.StatusForbidden {
				return all(err)
			}
		}
	}
	r.eachNode(servers, func(t *target) {
		i := slices.Index(servers, t)
		version, status, err := r.serverVersion(t, token)
		if status == http.StatusForbidden && given {
			err = &rightError{"agent:read"}
		}
		versions[i], errs[i] = version, err
	})
	return versions, errs
}

// serverVersion is what one server answers to a token. status is 0 without an answer.
func (r *Runner) serverVersion(t *target, token string) (version string, status int, err error) {
	status, out, err := t.cli(r, token).api(reads, http.MethodGet, "/v1/agent/self", nil)
	if err != nil || status != http.StatusOK {
		return "", status, apiError("the version of its agent", status, out, err)
	}
	var self struct {
		Version string `json:"norca_version"`
	}
	if json.Unmarshal([]byte(out), &self) != nil || self.Version == "" {
		return "", status, errors.New("its agent does not say its version")
	}
	return self.Version, status, nil
}

// warnServerReleases says that the servers have different releases after a run about some of them.
// The program of a server of the run can be the new one already, from an apply that failed before
// the restarts. So the releases are compared, if they have a version.
func (r *Runner) warnServerReleases(masters []*target) {
	if r.Selection == nil {
		return
	}
	source := r.plan.Release.Source
	noVersion := source == config.ReleaseHostPackage || source == config.ReleaseLocalPath
	var gets, others []string
	for _, t := range masters {
		key := config.NodeKey(t.node)
		switch {
		case t.leftOut && (noVersion || !sameRelease(cmp.Or(t.saysRelease, r.recorded(t.node).Release), r.plan.Release.Version)):
			others = append(others, key)
		case !t.leftOut && (!noVersion || slices.Contains(t.reasons, reasonProgram)):
			gets = append(gets, key)
		}
	}
	if len(gets) == 0 || len(others) == 0 {
		return
	}
	have := "has"
	if noVersion {
		have = "may have"
	} else if len(others) > 1 {
		have = "have"
	}
	verb := "gets"
	if len(gets) > 1 {
		verb = "get"
	}
	r.printf("    [WARN] %s %s another release than %s %s: servers should not have different releases for long, so finish the upgrade soon\n",
		strings.Join(gets, ", "), verb, strings.Join(others, ", "), have)
}

// checkStoppedCluster refuses to start the voters of a full apply when none runs and an earlier
// apply installed servers. They can be a cluster that was shut down, or rebuilt machines, on
// which a new and empty one would start. none says whether a standby or an observer runs.
func (r *Runner) checkStoppedCluster(masters []*target, none, until string) error {
	stopped := r.stoppedServers(masters)
	if len(stopped) == 0 || r.StartStoppedCluster {
		return nil
	}
	if none == noVoterRuns {
		return fmt.Errorf("%s, and an earlier apply installed %s (%s). %s%s"+
			"  If the voters still have their state, run apply with --start-stopped-cluster: it starts them and keeps the records of the cluster",
			none, strings.Join(stopped, ", "), until, r.withoutVote(masters), noVoteText)
	}
	return fmt.Errorf("%s, and an earlier apply installed %s (%s).\n"+
		"  If the cluster was only stopped, run apply with --start-stopped-cluster: it starts the servers and keeps the records of the cluster.\n"+
		"  If the machines were set up anew and the state of the cluster is lost, move %s away and apply again: that starts a new, empty cluster",
		none, strings.Join(stopped, ", "), until, r.store.Path("nodes-"+r.plan.Metadata.Region+".json"))
}

// stoppedServers are the servers that an earlier apply installed, for a run that found no voter
// running.
func (r *Runner) stoppedServers(masters []*target) []string {
	var names []string
	for _, t := range masters {
		if r.installed != nil && r.isInstalled(t.node) {
			names = append(names, config.NodeKey(t.node))
		}
	}
	return names
}

// shownNames is how many names the end of a limited run has at most.
const shownNames = 20

func fewNames(names []string) string { return someNames(names, shownNames) }

func someNames(names []string, shown int) string {
	if more := len(names) - shown; more > 0 {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:shown], ", "), more)
	}
	return strings.Join(names, ", ")
}

// endLimited says what a limited run did not do. told are the nodes of which it said that others
// can have an old address.
func (r *Runner) endLimited(all []*target, news othersNews) (told []string) {
	var out []string
	for _, t := range r.leftOutTargets(all) {
		out = append(out, config.NodeKey(t.node))
	}
	r.printf("==> [5/5] The last stage is left out with --limit (ACL, decommission, secrets, Rigger stack & GitOps).\n")
	if len(out) > 0 {
		r.printf("    Left out: %s\n", fewNames(out))
	}
	if silent := silentServers(all); len(silent) > 0 {
		r.printf("    Without an answer: %s. The cluster can lose fewer servers until that is repaired.\n", fewNames(silent))
	}
	for _, t := range r.leftOutTargets(all) {
		if t.closed != nil {
			r.printf("    [WARN] The server %s keeps its closed RPC port, as this run leaves it out: %s, closed it. An apply without --limit opens it.\n",
				config.NodeKey(t.node), t.closed.Restore)
		}
	}
	for _, line := range []struct {
		text string
		keys []string
	}{{"do not know %s yet", news.added}, {"still have the old address of %s", news.moved}, {"can still have the old address of %s", news.unsure}} {
		var names []string
		where := "in their firewall rules"
		for _, t := range all {
			if key := config.NodeKey(t.node); t.settled && slices.Contains(line.keys, key) {
				names = append(names, key)
				if t.isMaster {
					where = "in their server lists (retry_join), in /etc/hosts and in their firewall rules"
				}
			}
		}
		if len(names) > 0 && len(out) > 0 {
			told = append(told, names...)
			r.printf("    The nodes that were left out "+line.text+", for example %s.\n", fewNames(names), where)
		}
	}
	if leaving := slices.Sorted(maps.Keys(r.libvirtLeaving)); len(leaving) > 0 {
		what := "It is no VM host in the plan any more, but the removal of its migration setup can still be open"
		if len(leaving) > 1 {
			what = "They are no VM hosts in the plan any more, but the removal of their migration setup can still be open"
		}
		r.printf("    The selected nodes keep their firewall rules for the migration of VMs from %s. %s.\n", fewNames(leaving), what)
	}
	var leaving []string
	for _, d := range r.decom {
		leaving = append(leaving, cmp.Or(d.Hostname, d.Host))
	}
	for _, d := range r.unlisted {
		if leavesByName(r.installed, d) {
			leaving = append(leaving, d.Hostname+" (if the cluster still has it)")
		}
	}
	if len(leaving) > 0 {
		r.printf("    Still to do: the decommission of %s\n", fewNames(leaving))
	}
	if ns := r.plan.NodeScaling; ns != nil && ns.Enabled {
		r.printf("    New machines of the node scaling start with the release of the last apply without --limit until the next one.\n")
	}
	r.printf("    Run `norca-deployer plan` to see what is left, and apply without --limit to do it.\n")
	return told
}

// newerRelease says whether release a is newer than b, by the rules of semantic versions. ok is
// false when one of them is no version.
func newerRelease(a, b string) (newer, ok bool) {
	va, okA := parseRelease(a)
	vb, okB := parseRelease(b)
	if !okA || !okB {
		return false, false
	}
	if c := slices.Compare(va.numbers, vb.numbers); c != 0 {
		return c > 0, true
	}
	return comparePrerelease(va.pre, vb.pre) > 0, true
}

// NewerRelease is newerRelease for the plan of a running cluster. A text that is no version is
// not newer.
func NewerRelease(a, b string) bool {
	newer, _ := newerRelease(a, b)
	return newer
}

func sameRelease(a, b string) bool {
	newer, ok := newerRelease(a, b)
	older, _ := newerRelease(b, a)
	return a == b || ok && !newer && !older
}

type releaseVersion struct {
	numbers []int
	pre     []string // the parts of what comes after "-"
}

func parseRelease(s string) (v releaseVersion, ok bool) {
	s, _, _ = strings.Cut(strings.TrimPrefix(s, "v"), "+")
	s, pre, _ := strings.Cut(s, "-")
	for part := range strings.SplitSeq(s, ".") {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return v, false
		}
		v.numbers = append(v.numbers, n)
	}
	if pre != "" {
		v.pre = strings.Split(pre, ".")
	}
	return v, len(v.numbers) == 3
}

// comparePrerelease compares what comes after "-": nothing is newer than something, numbers are
// compared as such and are older than words, and more parts are newer.
func comparePrerelease(a, b []string) int {
	if len(a) == 0 || len(b) == 0 {
		return cmp.Compare(len(b), len(a))
	}
	return slices.CompareFunc(a, b, func(x, y string) int {
		nx, errX := strconv.Atoi(x)
		ny, errY := strconv.Atoi(y)
		switch {
		case errX == nil && errY == nil:
			return cmp.Compare(nx, ny)
		case errX == nil:
			return -1
		case errY == nil:
			return 1
		}
		return strings.Compare(x, y)
	})
}
