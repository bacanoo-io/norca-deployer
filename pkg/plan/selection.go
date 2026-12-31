// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// selection is which nodes a block of the plan takes: those in its hosts, and those in one
// of its node_pools. With neither of them it takes each node. For libvirt, vm and storage
// nothing else decides by the two lists.
type selection struct {
	block string // as an error names it
	hosts []string
	pools []string
	// unfit says in some words why the block cannot take a node, "" if it can. Such a node
	// of a pool is left out. One in hosts is selected: the checks of the block refuse it.
	unfit func(n *NodeConfig, isMaster bool) string
	// all: a node that is unfit is never selected, also not one in hosts.
	all bool
}

func (s *selection) selects(n *NodeConfig, isMaster bool) bool {
	switch {
	case s.all && s.unfit(n, isMaster) != "":
		return false
	case len(s.hosts) == 0 && len(s.pools) == 0 || s.names(n):
		return true
	}
	return s.poolHas(n, isMaster) && s.unfit(n, isMaster) == ""
}

// names reports whether hosts has the node.
func (s *selection) names(n *NodeConfig) bool {
	return len(s.hosts) > 0 && AppliesTo(nil, s.hosts, n, false)
}

// poolHas reports whether the node is in one of the pools, also if the block cannot take it.
func (s *selection) poolHas(n *NodeConfig, isMaster bool) bool {
	pool := inventoryPool(n, isMaster)
	return pool != "" && slices.Contains(s.pools, pool)
}

// inventoryPool is the node pool of a node of the inventory, "" for a server that runs no
// client. A machine of node scaling has no host here, and it is in no pool of the inventory.
func inventoryPool(n *NodeConfig, isMaster bool) string {
	if isMaster && n.ClientSettings == nil || n.Host == "" {
		return ""
	}
	return ClientNodePool(n)
}

// nodesByName are the nodes of the inventory by what a list of hosts can have: the host and
// the hostname.
func (p *DeploymentPlan) nodesByName() map[string][]*NodeConfig {
	res := map[string][]*NodeConfig{}
	for _, n := range p.libvirtInventory() {
		res[n.Node.Host] = append(res[n.Node.Host], n.Node)
		if n.Node.Hostname != "" && n.Node.Hostname != n.Node.Host {
			res[n.Node.Hostname] = append(res[n.Node.Hostname], n.Node)
		}
	}
	return res
}

const isWindows = "Windows"

// linuxOnly is the unfit of a block that takes each Linux node.
func linuxOnly(n *NodeConfig, _ bool) string {
	if n.Platform == "windows" {
		return isWindows
	}
	return ""
}

// mostNames is how many nodes or pools a text names before it only counts them.
const mostNames = 5

// FewNames names the first of many, and says how many more there are.
func FewNames(names []string) string {
	if len(names) <= mostNames {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:mostNames], ", "), len(names)-mostNames)
}

// validatePools refuses a pool that gives the block no node: it would select nothing without
// a word.
func (p *DeploymentPlan) validatePools(s *selection) error {
	if len(s.pools) == 0 {
		return nil
	}
	inventory := p.libvirtInventory()
	byPool := map[string][]LibvirtNode{}
	for _, n := range inventory {
		if pool := inventoryPool(n.Node, n.IsMaster); pool != "" {
			byPool[pool] = append(byPool[pool], n)
		}
	}
	for i, pool := range s.pools {
		nodes := byPool[pool]
		if len(nodes) == 0 {
			scaling := ""
			if p.NodeScaling != nil && p.NodeScaling.Enabled {
				scaling = ". The machines of node scaling are not in the inventory, so they do not count"
			}
			var names []string
			for _, name := range slices.Sorted(maps.Keys(byPool)) {
				names = append(names, shownName(name))
			}
			return fmt.Errorf("%s: node_pools[%d]: no node of the inventory is in the pool %s. The pools with nodes are: %s%s",
				s.block, i, shownName(pool), FewNames(names), scaling)
		}
		if out := s.leftOut(nodes); out.count() == len(nodes) {
			return fmt.Errorf("%s: node_pools[%d]: the block can take no node of the pool %s: %s", s.block, i, shownName(pool), out)
		}
	}
	return nil
}

// LeftOut is how many nodes of its pools a block cannot take, by the reason.
type LeftOut map[string]int

func (l LeftOut) String() string {
	var parts []string
	for _, why := range slices.Sorted(maps.Keys(l)) {
		parts = append(parts, fmt.Sprintf("%d (%s)", l[why], why))
	}
	return strings.Join(parts, ", ")
}

func (l LeftOut) count() int {
	res := 0
	for _, n := range l {
		res += n
	}
	return res
}

func (s *selection) leftOut(nodes []LibvirtNode) LeftOut {
	res := LeftOut{}
	for _, n := range nodes {
		if s.poolHas(n.Node, n.IsMaster) && !s.selects(n.Node, n.IsMaster) {
			res[s.unfit(n.Node, n.IsMaster)]++
		}
	}
	return res
}

// SelectedNodes is what a block of the plan selects.
type SelectedNodes struct {
	// Block is the block, or an entry of it: libvirt, vm, storage[data].
	Block string
	// Nodes are the keys of the nodes, servers first, in the order of the inventory.
	Nodes []string
	// LeftOut are the nodes of its pools that it cannot take.
	LeftOut LeftOut
}

// SelectedNodes says for libvirt, vm and each entry of storage which nodes it selects.
func (p *DeploymentPlan) SelectedNodes() []SelectedNodes {
	var res []SelectedNodes
	inventory := p.libvirtInventory()
	add := func(s *selection, selects func(n *NodeConfig, isMaster bool) bool) {
		b := SelectedNodes{Block: s.block, LeftOut: s.leftOut(inventory)}
		for _, n := range inventory {
			if selects(n.Node, n.IsMaster) {
				b.Nodes = append(b.Nodes, NodeKey(n.Node))
			}
		}
		res = append(res, b)
	}
	if p.Libvirt != nil {
		add(p.Libvirt.selection(), p.LibvirtSelects)
	}
	if p.VM != nil {
		add(p.VM.selection(), p.VMSelects)
	}
	for i := range p.Storage {
		s := p.Storage[i].selection()
		add(s, s.selects)
	}
	return res
}
