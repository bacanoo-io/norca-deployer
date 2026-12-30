// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/discovery"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The name of a node does not say which one it is: machines that were made from one image often have
// one name, and a new machine can have that of an old one. The ID says it, which the agent keeps in
// its data directory. An apply writes it into the list of installed nodes, and a node leaves the
// cluster by it.

// nameless says whether the installed node d has no hostname in the list. It is there by its address,
// and the cluster has it by the name of its machine.
func nameless(inst *state.Installed, d *config.DecommissionNode) bool {
	e := installedNode(inst, d)
	return e != nil && e.Node.Hostname == ""
}

// installedNode is the node of the list that the entry d is about, nil for none.
func installedNode(inst *state.Installed, d *config.DecommissionNode) *state.InstalledNode {
	if keys := inst.KeysOf(&d.NodeConfig); len(keys) == 1 {
		return inst.Nodes[keys[0]]
	}
	return nil
}

const unreachableIfGone = "If the old node is gone for good, set unreachable: true on its inventory.decommission entry, which only takes it out of this cluster"

// ifGone says what the user can do when the machine of the node d is gone: named, which is about
// unreachable: true, unless only the machine can say which node it is.
func (r *Runner) ifGone(d *config.DecommissionNode, named string) string {
	if nameless(r.installed, d) && !installedNode(r.installed, d).HasIDs() {
		return "If the node is gone for good, " + byHand(r.installed, leavingKey(r.installed, d))
	}
	return named
}

// byHand is how a node leaves when nobody can tell its ID.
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

// clusterNode is what the cluster has of a node that leaves.
type clusterNode struct {
	// drain is the ID of its client, "" for none that runs. purge are the IDs of its client, that of
	// drain first, and of its earlier registrations.
	drain string
	purge []string
	// peers are the entries of its server in Raft.
	peers []raftServer
	// nameStays: another server has its name in Serf, or its agent never ran, so nothing is done by
	// the name.
	nameStays bool

	// clientID and serverID are the IDs that the list gets (keepIDs), "" for none.
	clientID, serverID string
}

// agentID is an ID of a node that leaves, and who says it.
type agentID struct {
	id string
	// listed: the list has it. onMachine: the machine has it.
	listed, onMachine bool
}

// proves says whether the ID shows that the machine is the one of the node.
func (a agentID) proves() bool { return a.id != "" && a.listed && a.onMachine }

// askCluster asks the servers for path, which needs a right, and says whether it is there.
type askCluster func(path, right string, v any) (bool, error)

// identify finds out which node of the cluster d is, and changes nothing. The ID on the machine
// counts first, then that of the list. A node of which nobody has an ID leaves by its hostname, if
// it has one. n is nil for a machine that is gone.
func (r *Runner) identify(n *decomNode, d *config.DecommissionNode, ask askCluster) (*clusterNode, error) {
	is := &clusterNode{}
	var server, client agentID
	found := false
	if d.Role == config.RoleMaster {
		var err error
		if server, err = r.findServer(is, n, d, ask); err != nil {
			return nil, err
		}
		found = len(is.peers) > 0
	}
	if d.Role == config.RoleClient || d.ClientSettings != nil {
		there, err := false, error(nil)
		if client, there, err = r.findClient(is, n, d, ask); err != nil {
			return nil, err
		}
		found = found || there
	}
	if id := cmp.Or(server.id, client.id); !found && id != "" {
		if err := r.checkUnknown(n, d, server, client); err != nil {
			return nil, err
		}
		r.printf("    The cluster does not have the node of the ID %s any more, so none is drained or removed for %s\n", id, d.Hostname)
	}
	r.warnUnsure(n, d)
	return is, nil
}

// checkUnknown stops at a machine whose node the cluster does not have: only the machine can say
// now that it was this node.
func (r *Runner) checkUnknown(n *decomNode, d *config.DecommissionNode, server, client agentID) error {
	if n == nil || server.proves() || client.proves() {
		return nil
	}
	reasons := n.unsure
	if n.noNorca && nameless(r.installed, d) && !server.listed && !client.listed {
		reasons = []string{"there is no Norca on it"}
	}
	if len(reasons) == 0 {
		return nil
	}
	return leftAlone(r.ifGone(d, unreachableIfGone), "the cluster does not have the node of the machine %s any more, and nobody can tell whose machine it is: %s",
		d.Host, strings.Join(reasons, ", and "))
}

// findServer looks for the server of d in Raft, and puts what it finds into is.
func (r *Runner) findServer(is *clusterNode, n *decomNode, d *config.DecommissionNode, ask askCluster) (agentID, error) {
	var listed string
	if e := installedNode(r.installed, d); e != nil {
		listed = e.ServerID
	}
	id, why, err := r.idOf(n, d, listed, func(p *storage.ResolvedPaths) string { _, path := agentIDPaths(p); return path })
	if err != nil {
		return id, err
	}
	var raft raftConfiguration
	if there, err := ask(raftConfigurationPath, rightOperator, &raft); err != nil || !there {
		return id, fmt.Errorf("the servers of the cluster: %w", cmp.Or(err, errors.New("no answer to "+raftConfigurationPath)))
	}
	is.nameStays = id.id == "" && why == nil
	member := r.member(d)
	if why != nil {
		is.peers = r.peersOf(raft, d, member)
		if len(is.peers) > 0 {
			is.serverID = is.peers[0].ID
		}
		return id, nil
	}
	is.serverID = id.id
	for _, s := range raft.Servers {
		switch {
		case s.ID == id.id && id.id != "":
			unnamed := s.Node == "" || s.Node == unknownRaftNode
			if unnamed && nameless(r.installed, d) && !id.listed {
				return id, r.cannotTell(d, fmt.Errorf("the servers have its ID %s, but not its name. Its agent has to run for that", id.id))
			}
			if name := strings.TrimSuffix(s.Node, "."+r.plan.Metadata.Region); !unnamed && name != d.Hostname {
				return id, anotherNode(d, id, name)
			}
			is.peers = append(is.peers, s)
		case s.Node == member || s.Node == d.Hostname:
			is.nameStays = true
			r.printf("    [WARN] The cluster has another server with the name %s, which stays: %s (%s)\n", d.Hostname, s.ID, s.Address)
		}
	}
	return id, nil
}

// findClient looks for the client of d, and puts what it finds into is. there says whether the cluster has
// it.
func (r *Runner) findClient(is *clusterNode, n *decomNode, d *config.DecommissionNode, ask askCluster) (id agentID, there bool, err error) {
	var listed, address string
	if e := installedNode(r.installed, d); e != nil {
		listed, address = e.ClientID, e.ClusterAddress
	}
	id, why, err := r.idOf(n, d, listed, func(p *storage.ResolvedPaths) string { path, _ := agentIDPaths(p); return path })
	if err != nil {
		return id, false, err
	}
	var node clientNode
	if id.id != "" {
		if there, err = ask("/v1/node/"+id.id, rightNodes, &node); err != nil {
			return id, false, fmt.Errorf("the node %s in the cluster: %w", id.id, err)
		}
		if there && node.Name != d.Hostname {
			return id, false, anotherNode(d, id, node.Name)
		}
	}
	var named []clientNode // all nodes of a large region would not come in time
	if ok, err := ask(nodesNamedPath(d.Hostname), rightNodes, &named); err != nil || !ok {
		return id, false, fmt.Errorf("the nodes of the cluster: %w", cmp.Or(err, errors.New("no answer to "+nodesPath)))
	}
	if why != nil {
		err := r.byName(is, n, d, named, why)
		return id, len(is.purge) > 0, err
	}

	is.clientID = id.id
	if there {
		is.purge = append(is.purge, id.id)
		if node.Status != "down" {
			is.drain = id.id
		}
	}
	address = cmp.Or(address, discovery.ResolveNodeAddress(&r.plan.Network, ClusterAddress(&d.NodeConfig)))
	if i := slices.IndexFunc(named, func(c clientNode) bool { return c.ID == id.id }); i >= 0 {
		address = cmp.Or(named[i].Address, address)
	}
	for _, c := range named {
		switch {
		case c.ID == id.id:
		case c.Status == "down" && c.Address == address:
			is.purge = append(is.purge, c.ID) // the machine registered again since
		default:
			hint := ""
			if c.Status == "down" {
				hint = ". If it is an earlier registration of this machine, remove it with " + purgeCommand(c.ID)
			}
			r.printf("    [WARN] The cluster has another node with the name %s, which stays: %s (%s, %s)%s\n", d.Hostname, c.ID, c.Address, c.Status, hint)
		}
	}
	return id, there, nil
}

// byName takes the nodes of its hostname for d, as nobody has its ID. why says that.
func (r *Runner) byName(is *clusterNode, n *decomNode, d *config.DecommissionNode, named []clientNode, why error) error {
	var run []string
	for _, c := range named {
		if c.Status != "down" {
			run = append(run, c.ID)
		}
	}
	if len(run) > 1 {
		todo := "If its machine is there, put the node into masters or clients again and apply: the list then has its ID. Otherwise "
		if n != nil {
			todo = "If its data directory is at another place, set path_overrides on its inventory.decommission entry. Otherwise "
		}
		return leftAlone(todo+byHand(r.installed, leavingKey(r.installed, d)),
			"the cluster has %d nodes with the name %s that are not down (%s), and nobody can tell which one leaves: %w", len(run), d.Hostname, strings.Join(run, " and "), why)
	}
	is.drain, is.purge = nodesNamed(named, d.Hostname)
	if len(is.purge) > 0 {
		is.clientID = is.purge[0]
	}
	return nil
}

// anotherNode is the error for an ID that belongs to the node name of the cluster.
func anotherNode(d *config.DecommissionNode, id agentID, name string) error {
	who, leaves := "the machine "+d.Host, "this machine leaves"
	if !id.onMachine {
		who, leaves = "the node of the entry", "this node leaves"
	}
	return leftAlone("If "+leaves+", set hostname: "+name+" on its inventory.decommission entry. If another one leaves, correct the host",
		"%s is the node %s of the cluster, and the entry has the hostname %s", who, name, d.Hostname)
}

// cannotTell is the error for a node without a hostname that nobody can find in the cluster.
func (r *Runner) cannotTell(d *config.DecommissionNode, why error) error {
	return leftAlone("If its data directory is at another place, set path_overrides on its inventory.decommission entry. "+r.ifGone(d, unreachableIfGone),
		"cannot tell whether the machine %s is the node %s of the cluster, as the node was installed without a hostname: %w", d.Host, d.Hostname, why)
}

// idOf is an ID of d: the one in the file on its machine, or else listed, the one of the list. why
// says that there is none, and is an error for a node without a hostname. Both are empty for a node
// whose installation broke off before its agent ran: the cluster never had it, so another node with
// its name is another machine.
func (r *Runner) idOf(n *decomNode, d *config.DecommissionNode, listed string, file func(*storage.ResolvedPaths) string) (id agentID, why, err error) {
	if n != nil && n.begun {
		return agentID{}, nil, nil
	}
	why = errors.New("the list of installed nodes does not have its ID")
	if n != nil {
		found, missing := readAgentID(n, file(n.paths))
		if missing == nil {
			return agentID{id: found, listed: found == listed, onMachine: true}, nil, nil
		}
		if e := installedNode(r.installed, d); listed == "" && errors.Is(missing, errNoID) && e != nil && !e.Installed() {
			return agentID{}, nil, nil
		}
		why = fmt.Errorf("%w, and the list of installed nodes does not have it", missing)
	}
	switch {
	case listed != "":
		return agentID{id: listed, listed: true}, nil, nil
	case nameless(r.installed, d):
		return agentID{}, nil, r.cannotTell(d, why)
	}
	return agentID{}, why, nil
}

var agentIDRe = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// errNoID: the agent never wrote its ID, or its data directory is gone.
var errNoID = errors.New("does not exist")

// readAgentID reads an ID that the agent keeps in the file path.
func readAgentID(n *decomNode, path string) (string, error) {
	text, there, err := readNodeFile(n.conn, path)
	id := strings.ToLower(strings.TrimSpace(string(text)))
	switch {
	case err != nil:
		return "", fmt.Errorf("%s cannot be read: %w", path, err)
	case !there:
		return "", fmt.Errorf("%s, which has its ID, %w", path, errNoID)
	case !agentIDRe.MatchString(id):
		return "", fmt.Errorf("%s has no ID", path)
	}
	return id, nil
}

// keepIDs writes the IDs of a node that leaves into the list before the first change. If the apply
// breaks off, the next one finds the node by them, also when the data directory is gone and another
// machine has the name by then.
func (r *Runner) keepIDs(d *config.DecommissionNode, is *clusterNode) error {
	e := installedNode(r.installed, d)
	if e == nil {
		return nil
	}
	before := [2]string{e.ClientID, e.ServerID}
	e.ClientID, e.ServerID = cmp.Or(is.clientID, e.ClientID), cmp.Or(is.serverID, e.ServerID)
	if before == [2]string{e.ClientID, e.ServerID} {
		return nil
	}
	return r.saveInstalled()
}

// nodesNamedPath asks the servers for the client nodes with this name.
func nodesNamedPath(name string) string {
	return nodesPath + "?" + url.Values{"filter": {fmt.Sprintf("Name == %q", name)}}.Encode()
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
