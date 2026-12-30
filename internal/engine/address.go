// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// A plan can tell the network card of a node in place of its address, by the name of the card or by the
// range of the cluster network (DeploymentPlan.AddressCard).
// Each run reads the cards of its nodes once, after the login and before the checks that need an
// address, and writes the addresses into NodeConfig.FoundAddress. All places that need the address
// of a node take NodeConfig.Address then. Only the configuration of the agent itself has a
// template (discovery.ResolveNodeAddress).

const (
	// linuxCards is the question for the IPv4 addresses of all network cards of a Linux machine.
	linuxCards = "ip -4 -o addr show"
	// windowsCards is that for Windows: each address with the name of its card in base64, as a name
	// can have any letter. The .NET classes have the cards in the order in which the agent sees
	// them. Get-NetIPAddress has another one.
	windowsCards = `$ErrorActionPreference='Stop'; foreach ($c in [System.Net.NetworkInformation.NetworkInterface]::GetAllNetworkInterfaces()) { ` +
		`foreach ($a in $c.GetIPProperties().UnicastAddresses) { if ($a.Address.AddressFamily -eq 'InterNetwork') { ` +
		`"$($a.Address) $([Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($c.Name)))" } } }`
)

// cardAddress is an address of a network card.
type cardAddress struct {
	card string
	addr netip.Addr
}

// readCards reads the IPv4 addresses of a machine, in the order of its system.
func readCards(conn connector.Connector, windows bool) ([]cardAddress, error) {
	question, parse := linuxCards, parseCards
	if windows {
		question, parse = windowsCards, parseWindowsCards
	}
	out, err := connector.Query(conn, question)
	if err != nil {
		err = fmt.Errorf("the addresses of its network cards cannot be read: %w", err)
		if out = strings.TrimSpace(out); out != "" {
			err = fmt.Errorf("%w (output: %s)", err, printable(cut(out, maxText), ""))
		}
		return nil, err
	}
	return parse(out), nil
}

// parseCards reads the output of `ip -o addr show`. Each line has the number of the card, its
// name, the family and the address: "7: eth0@if5    inet 172.17.0.2/16 ...". The address of a
// tunnel to one machine has no network: "inet 10.8.0.6 peer 10.8.0.5/32". ip writes no zone, and
// the text of one can be anything.
func parseCards(out string) []cardAddress {
	var res []cardAddress
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) < 4 || f[2] != "inet" && f[2] != "inet6" {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimSuffix(f[1], ":"), "@")
		text, _, _ := strings.Cut(f[3], "/")
		if addr, err := netip.ParseAddr(text); err == nil && addr.Zone() == "" {
			res = append(res, cardAddress{name, addr.Unmap()})
		}
	}
	return res
}

func parseWindowsCards(out string) []cardAddress {
	var res []cardAddress
	for line := range strings.Lines(out) {
		text, encoded, _ := strings.Cut(strings.TrimSpace(line), " ")
		addr, err := netip.ParseAddr(text)
		if err != nil {
			continue
		}
		if name, err := base64.StdEncoding.DecodeString(encoded); err == nil && len(name) > 0 {
			res = append(res, cardAddress{string(name), addr})
		}
	}
	return res
}

// isMachine says whether an address is the IPv4 address of one machine. The others mean none, all of
// them, a group, or the machine itself. The text comes from another machine, and the address goes
// into the files of all nodes.
func isMachine(a netip.Addr) bool {
	return a.Is4() && !a.IsUnspecified() && !a.IsLoopback() && !a.IsMulticast() && a != netip.AddrFrom4([4]byte{255, 255, 255, 255})
}

// fitting are the addresses of a machine that fit a card and that other machines can use. The template of
// the agent takes the first one (discovery.cardTemplate).
func fitting(card config.Card, have []cardAddress) []cardAddress {
	return slices.DeleteFunc(slices.Clone(have), func(a cardAddress) bool {
		return !card.Matches(a.card, a.addr) || !isMachine(a.addr) || a.addr.IsLinkLocalUnicast()
	})
}

// several says whether a range fits addresses of more than one card. Nobody knows then which of them the
// other machines reach.
func several(card config.Card, fits []cardAddress) bool {
	return card.Network.IsValid() && slices.ContainsFunc(fits, func(a cardAddress) bool { return a.card != fits[0].card })
}

// addressOf is the address of a node on its card, "" when there is none or when it is not clear.
func addressOf(card config.Card, have []cardAddress) string {
	if fits := fitting(card, have); len(fits) > 0 && !several(card, fits) {
		return fits[0].addr.String()
	}
	return ""
}

// How many cards of a machine an error names, and how many addresses of each. A card for the
// services of containers can have hundreds.
const (
	shownCards     = 10
	shownAddresses = 3
)

// noAddress says what a machine has in place of the address that addressOf did not find.
func noAddress(card config.Card, have []cardAddress) string {
	if fits := fitting(card, have); several(card, fits) {
		return fmt.Sprintf("it has addresses in %s on more than one network card: %s", card, shownList(fits))
	}
	others := slices.DeleteFunc(slices.Clone(have), func(a cardAddress) bool { return a.addr.IsLoopback() })
	if card.Network.IsValid() {
		bridges := ""
		if slices.ContainsFunc(have, func(a cardAddress) bool { return card.LeavesOut(a.card, a.addr) }) {
			bridges = ", where the bridges for containers do not count"
		}
		return fmt.Sprintf("it has no address in %s%s. It has %s", card, bridges, cmp.Or(shownList(others), "no other one either"))
	}
	var useless []string
	for _, a := range have {
		if card.Matches(a.card, a.addr) {
			useless = append(useless, a.addr.String())
		}
	}
	if len(useless) > 0 {
		return fmt.Sprintf("its network card %s has only %s, which other machines cannot use", card, few(useless, shownAddresses))
	}
	return fmt.Sprintf("it has no network card %s with an IPv4 address. It has %s", card, cmp.Or(shownList(others), "no other one either"))
}

// shownList has the first cards of a machine with their first addresses: "eth0 (10.0.0.1), eth1 (10.8.0.1)".
func shownList(have []cardAddress) string {
	var names []string
	addrs := map[string][]string{}
	for _, a := range have {
		if addrs[a.card] == nil {
			names = append(names, a.card)
		}
		addrs[a.card] = append(addrs[a.card], a.addr.String())
	}
	for i, name := range names {
		names[i] = fmt.Sprintf("%s (%s)", printable(name, ""), few(addrs[name], shownAddresses))
	}
	return few(names, shownCards)
}

// foundAddresses is what a run knows of the addresses of the nodes whose plan names a card, by
// config.NodeKey. It is written before the nodes are prepared in parallel, and only read then.
type foundAddresses struct {
	// found are the addresses that the run read.
	found map[string]string
	// cards are the names of the cards with the addresses that were found by a range.
	cards map[string]string
	// absent are the nodes that were read and do not have the address, true for those that stop the
	// run. The others use host.
	absent map[string]bool
	// unknown are the nodes whose address nobody knows: they were not read, and no earlier run knows
	// it.
	unknown map[string]bool
}

func newFoundAddresses() foundAddresses {
	return foundAddresses{found: map[string]string{}, cards: map[string]string{}, absent: map[string]bool{}}
}

// take notes the address of a node that was read, and says whether there is one.
func (f *foundAddresses) take(key string, card config.Card, have []cardAddress) bool {
	addr := addressOf(card, have)
	if addr == "" {
		return false
	}
	f.found[key] = addr
	if card.Network.IsValid() {
		f.cards[key] = printable(fitting(card, have)[0].card, "")
	}
	return true
}

// cardOf is the card of a node for a message: the one that has its address, or what the plan tells.
func (f *foundAddresses) cardOf(key string, card config.Card) string {
	return cmp.Or(f.cards[key], card.String())
}

// stopsWithoutCard says whether a run needs the card of a node: the plan names it for this node, or
// a file needs an IP address and host is a name. Another card of the keys of network can come
// during the first apply, for example a tunnel that a script of the plan makes.
func stopsWithoutCard(plan *config.DeploymentPlan, n *config.NodeConfig, isMaster bool, card config.Card) bool {
	if card.Required {
		return true
	}
	_, err := netip.ParseAddr(n.Host)
	return err != nil && isMaster && plan.Hosts != nil && plan.Hosts.Servers
}

// resolveAddresses gives each node whose address is on a network card its address: the one that
// the card has now, else that of an earlier run (fillAddresses). masters are the servers that must
// answer. It can run again, after a server was found that does not answer.
//
// The nodes that a limited run leaves out and does not connect have their address from the list of
// installed nodes. resolveLeftOutAddresses asks for one that is missing.
func (r *Runner) resolveAddresses(masters, all []*target) error {
	r.addrs = newFoundAddresses()
	have := map[*target]*[]cardAddress{}
	var ts, unread []*target
	for _, t := range all {
		if _, ok := r.plan.AddressCard(t.node); ok && t.err == nil && t.conn != nil {
			ts, have[t] = append(ts, t), new([]cardAddress)
		}
	}
	r.eachNode(ts, func(t *target) { *have[t], t.err = readCards(t.conn, t.isWindows()) })

	var problems []string
	for _, t := range ts {
		if t.err != nil {
			if slices.Contains(masters, t) {
				unread = append(unread, t)
			}
			continue
		}
		if why := r.takeAddress(t, *have[t]); why != "" {
			problems = append(problems, config.NodeKey(t.node)+": "+why)
		}
	}
	problems = append(problems, r.fillAddresses()...)
	for _, t := range all {
		if card, _ := r.plan.AddressCard(t.node); t.silent && r.addrs.unknown[config.NodeKey(t.node)] {
			problems = append(problems, fmt.Sprintf("%s: it does not answer, and no apply kept its address %s. "+
				"The files of the selected nodes have the addresses of all servers. Set cluster_address", config.NodeKey(t.node), card.Place()))
		}
	}
	r.warnNoRule(all)
	r.warnMovedServers()
	r.warnOutsideRanges()
	var err error
	if unread != nil {
		err = r.unreadServers(collect(unread))
	}
	return errors.Join(err, addressesRefused(problems))
}

func addressesRefused(problems []string) error {
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("the addresses of these nodes in the cluster cannot be used (nothing was changed):\n - %s", strings.Join(problems, "\n - "))
}

// takeAddress notes the address of a node that was read. Without one it returns the reason, if
// that stops the run, and else it warns.
func (r *Runner) takeAddress(t *target, have []cardAddress) (problem string) {
	key := config.NodeKey(t.node)
	card, _ := r.plan.AddressCard(t.node)
	if r.addrs.take(key, card, have) {
		return ""
	}
	why := noAddress(card, have)
	if r.addrs.absent[key] = stopsWithoutCard(r.plan, t.node, t.isMaster, card); r.addrs.absent[key] {
		switch {
		case several(card, fitting(card, have)):
			return why + ". Set cluster_network to a smaller range, cluster_interface to the right card, or cluster_address"
		case card.Network.IsValid():
			return why + ". Set cluster_network to the range of the cluster network, or cluster_address"
		case slices.ContainsFunc(have, func(a cardAddress) bool { return card.Matches(a.card, a.addr) }):
			return why + ". Set cluster_address"
		}
		return why + ". Set cluster_interface to the right card, cluster_network to the range of the cluster network, or cluster_address"
	}
	if r.firstWarning("no card\x00" + key) {
		r.printf("    [WARN] [%s] %s. The other nodes get its host %s for now. If a script of the plan makes the card, "+
			"the next apply changes their files again; cluster_address avoids that\n", t.node.Host, why, t.node.Host)
	}
	return ""
}

// fillAddresses writes the addresses into the nodes of the plan. A node that was not read gets the
// one that an earlier run knew, as long as no other node has it now. problems are the nodes that
// were read with the address of another one, which finds a wrong name such as docker0.
func (r *Runner) fillAddresses() (problems []string) {
	r.addrs.unknown = map[string]bool{}
	owners := map[string][]string{} // the nodes by their address, with the source
	read := map[string]bool{}
	var order []string // of the addresses, as the plan has the nodes
	own := func(addr, name string) {
		if owners[addr] == nil {
			order = append(order, addr)
		}
		owners[addr] = append(owners[addr], name)
	}
	nodes := planNodes(r.plan)
	for _, n := range nodes {
		n.FoundAddress = ""
		key := config.NodeKey(n.NodeConfig)
		if card, ok := r.plan.AddressCard(n.NodeConfig); !ok {
			source := "host"
			if n.ClusterAddress != "" {
				source = "cluster_address"
			}
			if addr, err := netip.ParseAddr(n.Address()); err == nil {
				own(addr.Unmap().String(), fmt.Sprintf("%s (%s)", key, source))
			}
		} else if n.FoundAddress = r.addrs.found[key]; n.FoundAddress != "" {
			own(n.FoundAddress, fmt.Sprintf("%s (%s)", key, r.addrs.cardOf(key, card)))
			read[n.FoundAddress] = true
		}
	}
	before := map[string][]planNode{} // the nodes that had an address
	for _, n := range nodes {
		key := config.NodeKey(n.NodeConfig)
		stops, absent := r.addrs.absent[key]
		if _, ok := r.plan.AddressCard(n.NodeConfig); !ok || n.FoundAddress != "" || absent && !stops {
			continue
		}
		if addr := r.lastAddress(key); addr != "" && owners[addr] == nil {
			before[addr] = append(before[addr], n)
		} else if !absent {
			r.addrs.unknown[key] = true
		}
	}
	for addr, ns := range before {
		for _, n := range ns {
			if len(ns) == 1 {
				n.FoundAddress = addr
			} else {
				r.addrs.unknown[config.NodeKey(n.NodeConfig)] = true
			}
		}
	}
	for _, addr := range order {
		if names := owners[addr]; read[addr] && len(names) > 1 {
			problems = append(problems, fmt.Sprintf("%s have the same address %s. Set cluster_interface to the card of the cluster, cluster_network to its range, or cluster_address",
				listNodes(names), addr))
		}
	}
	return append(problems, r.leavingWithAddress(owners, read)...)
}

// listNodes joins the names of nodes, the first ones of many.
func listNodes(names []string) string {
	const most = 5
	if n := len(names) - most; n > 1 {
		names = append(slices.Clone(names[:most]), fmt.Sprintf("%d more", n))
	}
	last := len(names) - 1
	return strings.Join(names[:last], ", ") + " and " + names[last]
}

// leavingWithAddress finds the nodes that the run decommissions and whose address a node of the
// plan was read with. Both can be one machine. For an address that the plan tells
// resolveDecommission does it.
func (r *Runner) leavingWithAddress(owners map[string][]string, read map[string]bool) (problems []string) {
	if r.Selection != nil { // it decommissions no node
		return nil
	}
	for _, d := range r.decom {
		if addr := r.leavingAddress(d); !d.Unreachable && read[addr] {
			problems = append(problems, fmt.Sprintf("%s: inventory.decommission removes it, and it had the address %s, which %s has now. "+
				"If that is the same machine, the decommission would uninstall Norca from it. %s. If its machine is gone, set unreachable: true",
				config.NodeKey(&d.NodeConfig), addr, owners[addr][0], renameHint))
		}
	}
	return problems
}

// lastAddress is the address that a node had when it was read before: by an earlier check of the
// daemon, or at its last apply. "" when nobody kept one.
func (r *Runner) lastAddress(key string) string {
	if r.check != nil && r.check.addresses[key] != "" {
		return r.check.addresses[key]
	}
	if r.installed == nil || r.installed.Nodes[key] == nil {
		return ""
	}
	return cardAddressBefore(r.installed.Nodes[key])
}

// cardAddressBefore is the address of the cluster that the entry of a node has beside its host. An
// apply of a plan that told the address leaves it in the node.
func cardAddressBefore(e *state.InstalledNode) string {
	addr, err := netip.ParseAddr(cmp.Or(e.ClusterAddress, e.Node.ClusterAddress))
	if err != nil {
		return ""
	}
	return addr.Unmap().String()
}

// leavingAddress is the address that a node had in the cluster before it leaves: the one that its
// last apply read, else that of the plan.
func (r *Runner) leavingAddress(d *config.DecommissionNode) string {
	if r.installed != nil {
		if _, e := r.installed.Lookup(config.NodeKey(&d.NodeConfig)); e != nil && e.ClusterAddress != "" {
			return e.ClusterAddress
		}
	}
	return d.Address()
}

// addressBefore is the address that the other nodes got for a node by its last apply.
func addressBefore(e *state.InstalledNode) string {
	return cmp.Or(e.ClusterAddress, e.Node.ClusterAddress, e.Node.Host)
}

// reasonAddress is the reason for the restart of an agent that has an old address.
const reasonAddress = "the address on its network card changed"

// agentAddress is the address on its network card with which the agent of a node last started, ""
// when no apply knows it.
func (r *Runner) agentAddress(n *config.NodeConfig) string {
	r.installedMu.Lock()
	defer r.installedMu.Unlock()
	if r.installed == nil || r.installed.Nodes[config.NodeKey(n)] == nil {
		return ""
	}
	return r.installed.Nodes[config.NodeKey(n)].AgentAddress
}

// agentMoved says whether the card of a node has another address now than the one with which its
// agent started. The agent reads its card only at the start, and tells that address to all others
// until the next one. Nothing in the files of a client shows it.
func (r *Runner) agentMoved(n *config.NodeConfig) (before string, moved bool) {
	before = r.agentAddress(n)
	now := r.addrs.found[config.NodeKey(n)]
	return before, before != "" && now != "" && before != now
}

// moved says whether a node has another address than at its last apply, and which one that was.
func (r *Runner) moved(n *config.NodeConfig) (before string, moved bool) {
	key := config.NodeKey(n)
	if r.installed == nil {
		return "", false
	}
	e := r.installed.Nodes[key]
	if e == nil || !e.Installed() || r.addrs.unknown[key] {
		return "", false
	}
	before = addressBefore(e)
	return before, before != n.Address()
}

// addressChanged is moved for the user: an apply that failed keeps the new address for the other
// nodes, and the agent still has the one before.
func (r *Runner) addressChanged(n *config.NodeConfig) (before string, changed bool) {
	if before, moved := r.agentMoved(n); moved {
		return before, true
	}
	return r.moved(n)
}

// addressTold is what a plan tells of the address of a node (NodePlan): empty for one whose plan
// names no network card.
func (r *Runner) addressTold(n *config.NodeConfig) (addr, from, before string) {
	card, ok := r.plan.AddressCard(n)
	if !ok {
		return "", "", ""
	}
	key := config.NodeKey(n)
	if stops, absent := r.addrs.absent[key]; stops {
		if card.Network.IsValid() {
			return "", card.String() + ", but no single card has an address there", ""
		}
		return "", card.String() + ", but it has no address there", ""
	} else if absent {
		addr, from = n.Host, "host, as it has no address on "+card.String()
	} else if r.addrs.found[key] != "" {
		addr, from = n.FoundAddress, r.addrs.cardOf(key, card)
	} else if n.FoundAddress != "" {
		return n.FoundAddress, card.String() + " at its last apply, as it was not read now", ""
	} else {
		return "", card.String() + ", but it was not read", ""
	}
	if old, changed := r.addressChanged(n); changed {
		before = old
	}
	return addr, from, before
}

// warnMovedServers names the servers whose card has another address than before. The card has it
// already, so the run does not stop: an apply is what brings it to the other nodes.
func (r *Runner) warnMovedServers() {
	for i := range r.plan.Inventory.Masters {
		n := &r.plan.Inventory.Masters[i]
		card, ok := r.plan.AddressCard(n)
		if before, changed := r.addressChanged(n); ok && changed && n.FoundAddress != "" && r.firstWarning("moved\x00"+config.NodeKey(n)) {
			what := "the lists of the servers change on all nodes, and their agents restart"
			if r.Selection != nil {
				what = "only the selected nodes get the new address in their lists of the servers, and the others need an apply without --limit"
			}
			r.printf("    [WARN] the server %s had the address %s before and has %s (%s) now: %s\n", config.NodeKey(n), before, n.FoundAddress, r.addrs.cardOf(config.NodeKey(n), card), what)
		}
	}
}

// warnOutsideRanges names the nodes that the firewall of the servers would shut out. The address
// on a card is no part of the plan, so nobody sees that in it.
func (r *Runner) warnOutsideRanges() {
	fw := r.plan.Tuning.Firewall
	if fw == nil || !fw.DefaultDeny || len(fw.ClusterCIDRs) == 0 {
		return
	}
	inside := func(addr netip.Addr) bool {
		return slices.ContainsFunc(fw.ClusterCIDRs, func(c string) bool {
			network, err := netip.ParsePrefix(c)
			if one, errOne := netip.ParseAddr(c); errOne == nil {
				return one.Unmap() == addr
			}
			return err == nil && network.Contains(addr)
		})
	}
	var outside []string
	for _, n := range planNodes(r.plan) {
		if addr, err := netip.ParseAddr(n.FoundAddress); err == nil && !inside(addr) {
			outside = append(outside, fmt.Sprintf("%s (%s)", config.NodeKey(n.NodeConfig), addr))
		}
	}
	if len(outside) > 0 && r.firstWarning("outside\x00"+strings.Join(outside, ",")) {
		r.printf("    [WARN] firewall: with tuning.firewall.default_deny the servers refuse nodes whose address is in none of the cluster_cidrs: %s. "+
			"Add the network of the addresses, or take another network for the nodes\n", fewNames(outside))
	}
}

// warnNoRule names the clients of the run whose address nobody knows, so that the others get no
// rule for the direct migration from them. A check of the daemon notes them for its comparison.
func (r *Runner) warnNoRule(all []*target) {
	var missed []string
	for _, t := range all {
		if t.leftOut || !r.addrs.unknown[config.NodeKey(t.node)] || !r.ruleHasAddress(t) {
			continue
		}
		missed = append(missed, t.node.Host)
		if r.check != nil && !errors.Is(t.err, errNotInstalled) {
			r.check.notRead[r.plan.NodeDatacenter(t.node)] = config.NodeKey(t.node)
		}
	}
	if len(missed) > 0 && r.firstWarning("no rule\x00"+strings.Join(missed, ",")) {
		r.printf("    [WARN] firewall: %s not reached or not read: their peers get no direct-migration rule for them, "+
			"and a migration from them uses the relay (mode auto); set tuning.firewall.migrate_cidrs to name their addresses\n",
			strings.Join(missed, ", "))
	}
}

// ruleHasAddress says whether a rule for the direct migration has the address of a node: the plan
// has firewall rules and no ranges for the datacenter of the node, and it runs a client on Linux.
func (r *Runner) ruleHasAddress(t *target) bool {
	fw := r.plan.Tuning.Firewall
	return r.plan.Tuning.ApplyFirewallRules && !t.isWindows() && t.needsClient() && (fw == nil || len(fw.MigrateCIDRs[r.plan.NodeDatacenter(t.node)]) == 0)
}

// LoadAddresses gives the servers of a plan the addresses of the list of installed nodes, for a
// command that connects to no node and writes their names (hosts.servers). A server whose address
// nobody read has host there, as in an apply that does not find the card, and warn gets a line.
func LoadAddresses(plan *config.DeploymentPlan, vault *crypto.Vault, warn io.Writer) error {
	if plan.Hosts == nil || !plan.Hosts.Servers {
		return nil
	}
	inst, err := state.OpenReadOnly(plan, vault).LoadInstalled(plan.Metadata.Region)
	if err != nil {
		return fmt.Errorf("installed nodes: %w", err)
	}
	for i := range plan.Inventory.Masters {
		n := &plan.Inventory.Masters[i]
		card, ok := plan.AddressCard(n)
		if !ok {
			continue
		}
		if e := inst.Nodes[config.NodeKey(n)]; e != nil {
			n.FoundAddress = cardAddressBefore(e)
		}
		switch {
		case n.FoundAddress != "":
		case stopsWithoutCard(plan, n, true, card):
			return fmt.Errorf("hosts.servers: the address of the server %s is %s, and no apply has read it on this machine: "+
				"run apply first, or set cluster_address", config.NodeKey(n), card.Place())
		default:
			fmt.Fprintf(warn, "[WARN] hosts.servers: no apply has read the address of the server %s %s on this machine, "+
				"so its name gets the address %s of host. Run apply first, or set cluster_address\n", config.NodeKey(n), card.Place(), n.Host)
		}
	}
	return nil
}
