// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"fmt"
	"maps"
	"strings"
)

// RiggerNodesVar is the variable of the stack that rigger.pass_nodes gives
// the nodes of the inventory as.
const RiggerNodesVar = "deployer_nodes"

// defaultNodePool is the node pool of a client whose plan names none.
const defaultNodePool = "default"

// RiggerNode is a node of the inventory as the stack sees it in
// var.deployer_nodes: every attribute is set, so that a stack may declare
// the variable as a map of objects of a type.
type RiggerNode struct {
	// Name is the key of the node in the map: its hostname, else its host.
	Name string
	// Address is the address the other nodes reach it on: cluster_address,
	// else host.
	Address string
	// Host is the address the deployer reaches it on (SSH).
	Host string
	// Hostname is the hostname of the plan; "" when it has none.
	Hostname   string
	Datacenter string
	// Server and Client say which agents the node runs: a master runs a
	// server, and a client too with client_settings.
	Server bool
	Client bool
	// Role is the role of the server (voter, standby, observer); "" on a
	// node without a server.
	Role string
	// NodePool and NodeClass are those of the client; NodePool is
	// "default" when the plan names none, both are "" on a node without a
	// client.
	NodePool  string
	NodeClass string
	// Meta is the meta of the client; empty, not nil, when it has none.
	Meta map[string]string
}

// RiggerNodes are the nodes of the inventory, the masters first, in the
// order of the plan.
func (p *DeploymentPlan) RiggerNodes() []RiggerNode {
	nodes := make([]RiggerNode, 0, len(p.Inventory.Masters)+len(p.Inventory.Clients))
	for i := range p.Inventory.Masters {
		nodes = append(nodes, p.riggerNode(&p.Inventory.Masters[i], true))
	}
	for i := range p.Inventory.Clients {
		nodes = append(nodes, p.riggerNode(&p.Inventory.Clients[i], false))
	}
	return nodes
}

func (p *DeploymentPlan) riggerNode(n *NodeConfig, master bool) RiggerNode {
	rn := RiggerNode{
		Name:       riggerNodeName(n),
		Address:    serverAddress(n),
		Host:       n.Host,
		Hostname:   n.Hostname,
		Datacenter: p.NodeDatacenter(n),
		Server:     master,
		Client:     !master || n.ClientSettings != nil,
		Meta:       map[string]string{},
	}
	if master {
		rn.Role = ServerRoleVoter
		if n.ServerSettings != nil && n.ServerSettings.Role != "" {
			rn.Role = n.ServerSettings.Role
		}
	}
	if rn.Client {
		rn.NodePool = ClientNodePool(n)
		if cs := n.ClientSettings; cs != nil {
			rn.NodeClass = cs.NodeClass
			maps.Copy(rn.Meta, cs.Meta)
		}
	}
	return rn
}

// ClientNodePool is the node pool of a node that runs a client.
func ClientNodePool(n *NodeConfig) string {
	if cs := n.ClientSettings; cs != nil && cs.NodePool != "" {
		return cs.NodePool
	}
	return defaultNodePool
}

// riggerNodeName is the key of a node in var.deployer_nodes.
func riggerNodeName(n *NodeConfig) string {
	if n.Hostname != "" {
		return n.Hostname
	}
	return n.Host
}

// validateRiggerNodes checks rigger.pass_nodes: a stack of a directory,
// whose variables.hcl declares the variable (Rigger refuses a value of a
// variable a stack does not declare, and has no variable in stack.hcl),
// the deployer alone gives it, and every node has a name of its own (case
// does not matter, as in DNS).
func (p *DeploymentPlan) validateRiggerNodes() error {
	r := p.Rigger
	if r == nil || !r.PassNodes {
		return nil
	}
	if r.StackDir == "" {
		return errors.New("rigger.pass_nodes needs stack_dir: the stack declares " + RiggerNodesVar +
			" in its variables.hcl, and a stack written in the plan has only its stack.hcl")
	}
	if _, ok := r.Vars[RiggerNodesVar]; ok {
		return errors.New("rigger.vars: the deployer gives " + RiggerNodesVar + " (pass_nodes); remove it from vars")
	}
	seen := map[string]bool{}
	for _, n := range p.RiggerNodes() {
		key := strings.ToLower(n.Name)
		if seen[key] {
			return fmt.Errorf("rigger.pass_nodes: two nodes have the name %q (their hostname, else their host): give them hostnames of their own", n.Name)
		}
		seen[key] = true
	}
	return nil
}
