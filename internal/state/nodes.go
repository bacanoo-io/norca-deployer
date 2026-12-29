// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package state

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/host"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// InstalledNode is a node that an apply installed, or began to install. The
// node definition is kept so that a node can be decommissioned after it was
// deleted from the plan, with the connection settings it was installed with.
type InstalledNode struct {
	Role        string            `json:"role"` // master or client
	Node        config.NodeConfig `json:"node"`
	Release     string            `json:"release"`
	InstalledAt time.Time         `json:"installed_at"`
	UpdatedAt   time.Time         `json:"updated_at"`
	// Facts are what the deployer found on the node at the last apply.
	Facts *host.Facts `json:"facts,omitempty"`
	// State is StateInstalling from the first change of Norca on the node
	// until its agent was healthy, then StateInstalled (empty: installed).
	State string `json:"state,omitempty"`
	// ClusterAddress and MigrationAddress are the addresses that the last apply found for the
	// node: that of the interface which the plan names for the cluster, and the one that VMs
	// migrate over. A run that leaves the node out takes them from here. They are empty in the
	// list of an older deployer, and when no apply looked for them.
	ClusterAddress   string `json:"cluster_address,omitempty"`
	MigrationAddress string `json:"migration_address,omitempty"`
	// Moved: an apply found another address of the node than the one before, and stopped before all
	// other nodes had it. So some of them can still have the old one, and no run has said so.
	Moved bool `json:"moved,omitempty"`
	// AgentAddress is the address on its network card with which the agent of the node last
	// started, as far as an apply knows it. The agent keeps it until its next start, whatever
	// the card has by then. An apply writes that of a server when it has started it, and that of a
	// client when its agent is healthy. So it stays when an apply fails before that, which has the
	// new address in ClusterAddress already. It is empty for a node whose plan names no card, and
	// in the list of an older deployer.
	AgentAddress string `json:"agent_address,omitempty"`
}

// The states of an installed node.
const (
	// StateInstalling: the deployer began to write Norca to the node and
	// its agent was not healthy yet.
	StateInstalling = "installing"
	// StateInstalled: the agent was healthy after an apply.
	StateInstalled = "installed"
)

// Installed reports whether the agent of the node was healthy after an
// apply.
func (e *InstalledNode) Installed() bool { return e.State != StateInstalling }

// Installed is the list of installed nodes of one region, keyed by
// config.NodeKey.
type Installed struct {
	Region string                    `json:"region"`
	Nodes  map[string]*InstalledNode `json:"nodes"`

	path string
}

// LoadInstalled reads the installed nodes of a region. Plans of several
// regions may share the state directory, so each region has its own file.
// The file holds the node connection settings; it is encrypted when a master
// key is available.
func (s *Store) LoadInstalled(region string) (*Installed, error) {
	inst := &Installed{Region: region, Nodes: map[string]*InstalledNode{}, path: s.Path("nodes-" + region + ".json")}
	data, ok, err := s.ReadSecret(inst.path)
	if err != nil || !ok {
		return inst, err
	}
	if err := json.Unmarshal([]byte(data), inst); err != nil {
		return nil, fmt.Errorf("%s: %w", inst.path, err)
	}
	if inst.Nodes == nil {
		inst.Nodes = map[string]*InstalledNode{}
	}
	return inst, nil
}

// Save writes the list (0600, encrypted with the master key if any).
func (s *Store) SaveInstalled(inst *Installed) error {
	data, err := json.MarshalIndent(inst, "", "  ")
	if err != nil {
		return err
	}
	_, err = s.WriteSecret(inst.path, string(data))
	return err
}

// Record marks a node as installed with the given release and the facts
// the probe found (nil: unknown): its agent is healthy.
func (inst *Installed) Record(node *config.NodeConfig, role, release string, facts *host.Facts) {
	now := time.Now().UTC()
	key := config.NodeKey(node)
	e := inst.Nodes[key]
	if e == nil {
		e = &InstalledNode{InstalledAt: now}
		inst.Nodes[key] = e
	}
	e.Role, e.Node, e.Release, e.UpdatedAt, e.State = role, *node, release, now, StateInstalled
	if facts != nil {
		e.Facts = facts
	}
}

// RecordInstalling adds a node that is not in the list as installing, before
// the first change of Norca on it, so that the list knows it even when the
// apply fails before its agent is healthy. It reports whether it added the
// node; a node in the list is left as it is.
func (inst *Installed) RecordInstalling(node *config.NodeConfig, role, release string, facts *host.Facts) bool {
	key := config.NodeKey(node)
	if inst.Nodes[key] != nil {
		return false
	}
	now := time.Now().UTC()
	inst.Nodes[key] = &InstalledNode{Role: role, Node: *node, Release: release, InstalledAt: now, UpdatedAt: now,
		Facts: facts, State: StateInstalling}
	return true
}

// Lookup finds an installed node by its key, host or hostname.
func (inst *Installed) Lookup(hostOrName string) (string, *InstalledNode) {
	if e, ok := inst.Nodes[hostOrName]; ok {
		return hostOrName, e
	}
	for key, e := range inst.Nodes {
		if e.Node.Host == hostOrName || e.Node.Hostname == hostOrName {
			return key, e
		}
	}
	return "", nil
}

// Keys returns the node keys in order.
func (inst *Installed) Keys() []string {
	keys := make([]string, 0, len(inst.Nodes))
	for k := range inst.Nodes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
