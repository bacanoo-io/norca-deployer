// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// A node that was installed without a hostname is in the list by its address. The cluster has it
// by the name of its machine, and machines that were made from one image often share that name. So
// the name in an entry of inventory.decommission proves nothing: only the agent on the machine can
// say which node of the cluster it is.

// nameless is the key of the installed node d when it has no hostname in the list, else "".
func nameless(inst *state.Installed, d *config.DecommissionNode) string {
	if keys := inst.KeysOf(&d.NodeConfig); len(keys) == 1 && inst.Nodes[keys[0]].Node.Hostname == "" {
		return keys[0]
	}
	return ""
}

const unreachableIfGone = "If the old node is gone for good, set unreachable: true on its inventory.decommission entry, which only takes it out of this cluster"

// ifGone says what the user can do when the machine of the node d is gone: named, which is about
// unreachable: true, for a node that has a hostname.
func (r *Runner) ifGone(d *config.DecommissionNode, named string) string {
	if key := nameless(r.installed, d); key != "" {
		return "If the node is gone for good, " + byHand(r.plan, key)
	}
	return named
}

// byHand is how a node without a hostname leaves when nobody can ask its agent.
func byHand(plan *config.DeploymentPlan, key string) string {
	return fmt.Sprintf("take it out by hand: find its ID with norca node status, remove it with norca operator api -X POST /v1/node/<ID>/purge "+
		"(a server with norca operator raft remove-peer), and delete %s from nodes-%s.json in the state directory", key, plan.Metadata.Region)
}

// identify asks the agent on the machine of a node without a hostname which node of the cluster it
// is, and stops when that is not the one of the entry. cluster asks the servers. n gets the ID of
// the node, because several nodes of the cluster can have its name.
func (r *Runner) identify(n *decomNode, d *config.DecommissionNode, token string, cluster func(path string, v any) error) error {
	if n == nil || nameless(r.installed, d) == "" {
		return nil
	}
	name, id, err := r.agentNode(n, d, token, cluster)
	if err != nil {
		return leftAlone("Start the agent on the machine and apply again. "+r.ifGone(d, ""),
			"the agent on the machine %s has to say whether it is the node %s of the cluster, as the node was installed without a hostname: %w", d.Host, d.Hostname, err)
	}
	if name != d.Hostname {
		return leftAlone("If this machine leaves, set hostname: "+name+" on its inventory.decommission entry. If another one leaves, correct the host",
			"the agent on the machine %s is the node %s of the cluster, and the entry has the hostname %s", d.Host, name, d.Hostname)
	}
	n.asked, n.id = true, id
	return nil
}

// agentNode is the name and the ID of the node that the agent on the machine is. A server without
// a client has no ID.
func (r *Runner) agentNode(n *decomNode, d *config.DecommissionNode, token string, cluster func(path string, v any) error) (name, id string, err error) {
	if !n.hasNorca() {
		return "", "", errors.New("there is no Norca on the machine")
	}
	own := &remoteCLI{conn: n.conn, plan: r.plan, node: &d.NodeConfig, paths: n.paths, isMaster: d.Role == config.RoleMaster, token: token}
	var self struct {
		Member struct{ Name string }
		Stats  struct {
			Client struct {
				ID string `json:"node_id"`
			}
		}
	}
	if err := own.read("/v1/agent/self", "agent:read", &self); err != nil {
		return "", "", err
	}
	id = self.Stats.Client.ID
	if own.isMaster {
		name = strings.TrimSuffix(self.Member.Name, "."+r.plan.Metadata.Region)
	} else if id != "" {
		var node clientNode
		if err := cluster("/v1/node/"+id, &node); err != nil {
			return "", "", fmt.Errorf("its node %s in the cluster: %w", id, err)
		}
		name = node.Name
	}
	if name == "" {
		return "", "", fmt.Errorf("it does not run a %s", cmp.Or(d.Role, "node"))
	}
	return name, id, nil
}

// read reads path into v. right is the right that the token needs.
func (c *remoteCLI) read(path, right string, v any) error {
	status, out, err := c.api(reads, http.MethodGet, path, nil)
	switch {
	case status == http.StatusForbidden:
		return &rightError{right}
	case err != nil || status != http.StatusOK:
		return apiError(path, status, out, err)
	}
	if err := json.Unmarshal([]byte(out), v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// keepName gives the node its name in the list when no other node of the cluster has it. An apply
// that breaks off after it stopped the agent can then go on without asking it.
func (r *Runner) keepName(cli *remoteCLI, n *decomNode, d *config.DecommissionNode) error {
	if n == nil || !n.asked {
		return nil
	}
	if d.Role == config.RoleClient || d.ClientSettings != nil {
		_, ids, err := nodeIDs(cli, d.Hostname)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(ids, func(id string) bool { return id != n.id }) {
			r.printf("    The cluster has other nodes with the name %s too: only the one of this machine leaves\n", d.Hostname)
			return nil
		}
	}
	r.installed.Rename(nameless(r.installed, d), d.Hostname)
	return r.saveInstalled()
}
