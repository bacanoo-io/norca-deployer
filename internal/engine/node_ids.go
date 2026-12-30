// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/discovery"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// A node that was installed without a hostname is in the list by its address. The cluster has it
// by the name of its machine, and machines that were made from one image often share that name. So
// the name in an entry of inventory.decommission proves nothing. The agent keeps the ID of its node
// in its data directory, and the servers know the name of this ID.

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
		return "If the node is gone for good, " + byHand(r.installed, key)
	}
	return named
}

// byHand is how a node without a hostname leaves when nobody can find out its ID on its machine.
func byHand(inst *state.Installed, key string) string {
	list := fmt.Sprintf("delete %s from nodes-%s.json in the state directory", key, inst.Region)
	if inst.Encrypted() {
		list = fmt.Sprintf("take %s out of nodes-%s.json in the state directory. But this list is encrypted, so nobody can edit it by hand, "+
			"and the deployer has no command for it", key, inst.Region)
	}
	return "take it out by hand: find its ID with norca node status, remove it with " + purgeCommand("<ID>") +
		" (a server with norca operator raft remove-peer), and " + list
}

func purgeCommand(id string) string { return "norca operator api -X POST /v1/node/" + id + "/purge" }

// clusterNode is what the cluster has of a node that was found by the IDs on its machine.
type clusterNode struct {
	// client is the ID of its client, and server the one of its server in Raft, "" for none.
	client, server string
	// down: its client has no agent that runs.
	down bool
}

// askCluster asks the servers for path, which needs a right, and says whether it is there.
type askCluster func(path, right string, v any) (bool, error)

// identify finds out which node of the cluster the machine of a node without a hostname is, and
// stops when that is not the one of the entry. n gets the IDs of the node, because several nodes of
// the cluster can have its name.
func (r *Runner) identify(n *decomNode, d *config.DecommissionNode, ask askCluster) error {
	if n == nil || nameless(r.installed, d) == "" {
		return nil
	}
	is, names, err := r.clusterNode(n, d, ask)
	if err != nil {
		return leftAlone("If its data directory is at another place, set path_overrides on its inventory.decommission entry. "+r.ifGone(d, ""),
			"cannot tell whether the machine %s is the node %s of the cluster, as the node was installed without a hostname: %w", d.Host, d.Hostname, err)
	}
	for _, name := range names {
		if name != d.Hostname {
			return leftAlone("If this machine leaves, set hostname: "+name+" on its inventory.decommission entry. If another one leaves, correct the host",
				"the machine %s is the node %s of the cluster, and the entry has the hostname %s", d.Host, name, d.Hostname)
		}
	}
	if len(names) == 0 {
		// Only the machine itself can say now that it was this node.
		reasons := n.unsure
		if n.noNorca {
			reasons = []string{"there is no Norca on it"}
		}
		if len(reasons) > 0 {
			return leftAlone(r.ifGone(d, ""), "the cluster does not have the node of the machine %s any more, and nobody can tell whose machine it is: %s",
				d.Host, strings.Join(reasons, ", and "))
		}
		r.printf("    %s: the cluster does not have the node of this machine any more, so nothing is drained or removed there\n", d.Host)
	}
	n.is = is
	r.warnUnsure(n, d)
	return nil
}

// clusterNode reads the IDs on the machine and asks the servers for them. names are the names of
// those that the cluster has.
func (r *Runner) clusterNode(n *decomNode, d *config.DecommissionNode, ask askCluster) (is *clusterNode, names []string, err error) {
	is = &clusterNode{}
	if d.Role == config.RoleMaster {
		id, err := agentID(n, "server", "node-id")
		if err != nil {
			return nil, nil, err
		}
		var raft raftConfiguration
		if there, err := ask(raftConfigurationPath, rightOperator, &raft); err != nil || !there {
			return nil, nil, fmt.Errorf("the servers of the cluster: %w", cmp.Or(err, errors.New("no answer to "+raftConfigurationPath)))
		}
		if i := slices.IndexFunc(raft.Servers, func(s raftServer) bool { return s.ID == id }); i >= 0 {
			name := raft.Servers[i].Node
			if name == "" || name == unknownRaftNode {
				return nil, nil, fmt.Errorf("the servers have its ID %s, but not its name. Its agent has to run for that", id)
			}
			is.server, names = id, append(names, strings.TrimSuffix(name, "."+r.plan.Metadata.Region))
		}
	}
	if d.Role == config.RoleClient || d.ClientSettings != nil {
		id, err := agentID(n, "client", "client-id")
		if err != nil {
			return nil, nil, err
		}
		var node clientNode
		there, err := ask("/v1/node/"+id, rightNodes, &node)
		if err != nil {
			return nil, nil, fmt.Errorf("the node %s in the cluster: %w", id, err)
		}
		if there {
			is.client, is.down, names = id, node.Status == "down", append(names, node.Name)
		}
	}
	return is, names, nil
}

var agentIDRe = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// agentID reads an ID that the agent keeps in a directory of its data directory.
func agentID(n *decomNode, dir, file string) (string, error) {
	path := joinPath(n.paths, joinPath(n.paths, n.paths.DataDir, dir), file)
	text, there, err := readNodeFile(n.conn, path)
	id := strings.ToLower(strings.TrimSpace(string(text)))
	switch {
	case err != nil:
		return "", fmt.Errorf("%s cannot be read: %w", path, err)
	case !there:
		return "", fmt.Errorf("%s, which has its ID, does not exist", path)
	case !agentIDRe.MatchString(id):
		return "", fmt.Errorf("%s has no ID", path)
	}
	return id, nil
}

// get reads path into v, and says whether it is there. right is the right that the token needs.
func (c *remoteCLI) get(path, right string, v any) (bool, error) {
	status, out, err := c.api(reads, http.MethodGet, path, nil)
	switch {
	case status == http.StatusNotFound:
		return false, nil
	case status == http.StatusForbidden:
		return false, &rightError{right}
	case err != nil || status != http.StatusOK:
		return false, apiError(path, status, out, err)
	}
	if err := json.Unmarshal([]byte(out), v); err != nil {
		return false, fmt.Errorf("%s: %w", path, err)
	}
	return true, nil
}

// lookForOthers names what else the cluster has of a node without a hostname: an earlier
// registration of its machine that is down, and other nodes with its name. When there is none of
// the name, the node gets it in the list, so an apply that breaks off after it deleted the data
// directory can go on without the ID.
func (r *Runner) lookForOthers(cli *remoteCLI, n *decomNode, d *config.DecommissionNode) error {
	if n == nil || n.is == nil {
		return nil
	}
	nodes, err := clientNodes(cli)
	if err != nil {
		return err
	}
	address := discovery.ResolveNodeAddress(&r.plan.Network, ClusterAddress(&d.NodeConfig))
	if i := slices.IndexFunc(nodes, func(c clientNode) bool { return c.ID == n.is.client }); i >= 0 {
		address = cmp.Or(nodes[i].Address, address)
	}
	shared := false
	for _, c := range nodes {
		if c.ID == n.is.client {
			continue
		}
		shared = shared || c.Name == d.Hostname
		if c.Status == "down" && c.Address == address {
			r.printf("    [WARN] The cluster has another node with the address %s, %s (%s), which is down and stays. If it is an earlier registration of this machine, remove it with %s\n",
				address, c.Name, c.ID, purgeCommand(c.ID))
		}
	}
	if n.is.client == "" && n.is.server == "" {
		return nil // the servers did not confirm the name
	}
	if shared && (d.Role == config.RoleClient || d.ClientSettings != nil) {
		r.printf("    The cluster has other nodes with the name %s too: only the one of this machine leaves\n", d.Hostname)
		return nil
	}
	r.installed.Rename(nameless(r.installed, d), d.Hostname)
	return r.saveInstalled()
}

// agentIDPaths are the files in which the agent keeps the ID of its client and that of its server.
func agentIDPaths(p *storage.ResolvedPaths) (client, server string) {
	return joinPath(p, joinPath(p, p.DataDir, "client"), "client-id"), joinPath(p, joinPath(p, p.DataDir, "server"), "node-id")
}

// askIDs is the question for both IDs of a node. An agent has only those of what it runs.
func askIDs(p *storage.ResolvedPaths) string {
	client, server := agentIDPaths(p)
	if strings.EqualFold(p.Platform, "windows") {
		const read = " + (Get-Content -Raw -ErrorAction SilentlyContinue -LiteralPath "
		return "'client '" + read + connector.PSQuote(client) + "); 'server '" + read + connector.PSQuote(server) + ")"
	}
	return `printf 'client %s\nserver %s\n' "$(cat ` + connector.ShellQuote(client) + ` 2>/dev/null)" "$(cat ` + connector.ShellQuote(server) + ` 2>/dev/null)"`
}

var toldIDRe = regexp.MustCompile(`(?im)^(client|server)[ \t]+([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})[ \t\r]*$`)

// settle is for a node whose agent runs what this apply wrote. The agent has its IDs by now. If they
// cannot be read, the list keeps those that it has.
func (r *Runner) settle(t *target) {
	t.settled = true
	out, err := connector.QueryStdout(t.conn, askIDs(t.paths))
	if err != nil {
		return
	}
	for _, m := range toldIDRe.FindAllStringSubmatch(out, -1) {
		if id := strings.ToLower(m[2]); strings.EqualFold(m[1], "client") {
			t.clientID = id
		} else {
			t.serverID = id
		}
	}
}
