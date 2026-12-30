// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package state

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform/disks"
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
	// ClientID and ServerID are the IDs by which the cluster has the client and the server of the
	// node: several nodes can have one name. They are empty when no apply could read them.
	ClientID string `json:"client_id,omitempty"`
	ServerID string `json:"server_id,omitempty"`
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
	// Storage are the file systems that the deployer made or adopted on the node. The node has the
	// same record, and each of the two is enough to know that a disk was formatted.
	Storage []disks.Entry `json:"storage,omitempty"`
	// Disks are the disks that the node had at the last run that looked for them. A run that does not
	// reach the node takes them from here, to find a disk that two nodes see.
	Disks []disks.Disk `json:"disks,omitempty"`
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

// HasIDs says whether the list has the ID of all that runs on the node, so that the cluster can be
// asked for it without its machine.
func (e *InstalledNode) HasIDs() bool {
	server := e.Role == config.RoleMaster
	client := !server || e.Node.ClientSettings != nil
	return (e.ServerID != "" || !server) && (e.ClientID != "" || !client)
}

// RemovedNode is a node that an apply decommissioned. Its machine can be a node of another cluster
// by now, so a later apply leaves it alone, although its entry can still be in the plan.
type RemovedNode struct {
	Name string `json:"name"`
	Host string `json:"host,omitempty"`
	// Role is empty for a node that was gone before: nobody knew its role.
	Role      string    `json:"role,omitempty"`
	RemovedAt time.Time `json:"removed_at"`
	// DataLeft are the directories of its data, its logs and its applications that stayed on the
	// machine. It is empty when they went too.
	DataLeft []string `json:"data_left,omitempty"`
}

// Installed is the list of installed nodes of one region, keyed by
// config.NodeKey.
type Installed struct {
	Region string                    `json:"region"`
	Nodes  map[string]*InstalledNode `json:"nodes"`
	// Removed are the nodes that an apply decommissioned and that an entry of the plan can still name.
	Removed []RemovedNode `json:"removed,omitempty"`
	// EndedRestore is the ID of the last restore of the region that came to its end.
	EndedRestore string `json:"ended_restore,omitempty"`

	path      string
	encrypted bool
}

// Encrypted says whether the file of the list is encrypted, so that nobody can edit it.
func (inst *Installed) Encrypted() bool { return inst.encrypted }

// LoadInstalled reads the installed nodes of a region. Plans of several
// regions may share the state directory, so each region has its own file.
// The file holds the node connection settings; it is encrypted when a master
// key is available.
func (s *Store) LoadInstalled(region string) (*Installed, error) {
	inst := &Installed{Region: region, Nodes: map[string]*InstalledNode{}, path: s.Path("nodes-" + region + ".json"), encrypted: s.vault != nil}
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
	inst.dropRemoved(key)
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

// RecordImported marks a node of a running cluster that no apply installed as installed: its
// agent runs. The IDs are those that the cluster has for it, "" for none.
func (inst *Installed) RecordImported(node *config.NodeConfig, role, release string, facts *host.Facts, serverID, clientID string) {
	inst.Record(node, role, release, facts)
	e := inst.Nodes[config.NodeKey(node)]
	e.ServerID, e.ClientID = serverID, clientID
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
	inst.dropRemoved(key)
	now := time.Now().UTC()
	inst.Nodes[key] = &InstalledNode{Role: role, Node: *node, Release: release, InstalledAt: now, UpdatedAt: now,
		Facts: facts, State: StateInstalling}
	return true
}

// RecordRemoved takes a node that was decommissioned out of the installed nodes and remembers it.
// dataLeft is for RemovedNode.DataLeft.
func (inst *Installed) RecordRemoved(node *config.NodeConfig, role string, dataLeft []string) {
	name := config.NodeKey(node)
	if keys := inst.KeysOf(node); len(keys) == 1 {
		delete(inst.Nodes, keys[0])
	}
	inst.dropRemoved(name)
	inst.Removed = append(inst.Removed, RemovedNode{Name: name, Host: node.Host, Role: role, RemovedAt: time.Now().UTC(), DataLeft: dataLeft})
}

func (inst *Installed) dropRemoved(name string) {
	inst.Removed = slices.DeleteFunc(inst.Removed, func(n RemovedNode) bool { return n.Name == name })
}

// RemovedAs is the removed node that an entry of inventory.decommission is about, nil for none. Of
// several at the address of the entry it is the last one that went.
func (inst *Installed) RemovedAs(entry *config.NodeConfig) *RemovedNode {
	for i := range slices.Backward(inst.Removed) {
		if n := &inst.Removed[i]; config.EntryMeans(entry, n.Name, n.Host) {
			return n
		}
	}
	return nil
}

// KeepRemoved forgets the removed nodes that no entry of the plan names, or the list would only
// grow. It says whether there was one.
func (inst *Installed) KeepRemoved(entries []config.DecommissionNode) bool {
	before := len(inst.Removed)
	inst.Removed = slices.DeleteFunc(inst.Removed, func(n RemovedNode) bool {
		return !slices.ContainsFunc(entries, func(d config.DecommissionNode) bool { return config.EntryMeans(&d.NodeConfig, n.Name, n.Host) })
	})
	return len(inst.Removed) != before
}

// KeysOf are the keys of the installed nodes that an entry of inventory.decommission can be about,
// in order. There is more than one when the entry has only an address that several nodes have. When
// no node has the name of the entry, it can be about one without a hostname at its address.
func (inst *Installed) KeysOf(entry *config.NodeConfig) []string {
	keys := slices.DeleteFunc(inst.Keys(), func(key string) bool { return !config.EntryMeans(entry, key, inst.Nodes[key].Node.Host) })
	if len(keys) > 0 || entry.Hostname == "" {
		return keys
	}
	return slices.DeleteFunc(inst.Keys(), func(key string) bool {
		n := inst.Nodes[key].Node
		return n.Hostname != "" || !config.EntryMeans(&config.NodeConfig{Host: entry.Host}, key, n.Host)
	})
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
