// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform"
	"github.com/bacanoo-io/norca-deployer/internal/platform/disks"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	"github.com/bacanoo-io/norca-deployer/internal/platform/programs"
	"github.com/bacanoo-io/norca-deployer/internal/platform/scripts"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/platform/tuning"
	"github.com/bacanoo-io/norca-deployer/internal/platform/vmpool"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// decommission takes the nodes of inventory.decommission out of the cluster
// and uninstalls Norca from them. Clients go first, each drained so that its
// allocations move to the remaining clients; then the servers, one at a time.
// It runs after the rollout, so the remaining servers already run without the
// leaving ones in their join lists and bootstrap_expect.
//
// Every step checks the current state first, so an apply after one that failed
// goes on where that one stopped. A node that is done is remembered, and a
// later apply only says so.
func (r *Runner) decommission(first *target, token string) error {
	byName := r.leavingByName()
	if len(r.decom)+len(byName) > 0 {
		if err := r.takeOut(first, token, byName); err != nil {
			return err
		}
	}
	if !r.installed.KeepRemoved(r.plan.Inventory.Decommission) {
		return nil
	}
	return r.saveInstalled()
}

// leavingByName are the entries of leavesByName. It says of the other ones that the installed
// list does not have that there is nothing to do.
func (r *Runner) leavingByName() []*config.DecommissionNode {
	var res []*config.DecommissionNode
	for _, d := range r.unlisted {
		if leavesByName(r.installed, d) {
			res = append(res, d)
			continue
		}
		r.printf("    %s was decommissioned earlier (the entry can be removed from the plan)\n", config.NodeKey(&d.NodeConfig))
		if stays := dataStays(r.installed, d); stays != "" {
			r.printf("    [WARN] %s\n", stays)
		}
	}
	return res
}

// dataStays says that purge_data comes too late for a node that was decommissioned earlier, "" if
// it does not. The machine can have another owner by now, so nothing is deleted from it.
func dataStays(inst *state.Installed, d *config.DecommissionNode) string {
	n := inst.RemovedAs(&d.NodeConfig)
	if !d.PurgeData || n == nil || len(n.DataLeft) == 0 {
		return ""
	}
	return fmt.Sprintf("%s: purge_data deletes nothing, as the node was decommissioned earlier. These directories stayed on its machine then: %s",
		config.NodeKey(&d.NodeConfig), strings.Join(n.DataLeft, ", "))
}

// takeOut decommissions byName and the nodes of the installed list.
func (r *Runner) takeOut(first *target, token string, byName []*config.DecommissionNode) error {
	if acl := r.plan.Security.ACL; acl != nil && acl.Enabled && token == "" {
		return needsToken(acl)
	}
	cli := first.cli(r, token)

	// All of them are looked up before the first node goes.
	var gone []*config.DecommissionNode
	for _, d := range byName {
		found, err := r.findByName(cli, d)
		switch {
		case err != nil:
			return fmt.Errorf("decommission %s: %w", withHost(d), err)
		case found == nil:
			r.printf("    The cluster has no node %s, so nothing is changed for it, and it counts as decommissioned (the entry can be removed from the plan)\n", d.Hostname)
			if err := r.recordRemoved(d, r.dataLeft(nil, d)); err != nil {
				return err
			}
		default:
			gone = append(gone, found)
		}
	}
	for _, d := range leavingOrder(gone, r.decom) {
		r.printf("    Decommissioning %s %s...\n", d.Role, withHost(d))
		if err := r.takeOutNode(cli, d); err != nil {
			return fmt.Errorf("decommission %s: %w", withHost(d), err)
		}
	}
	return nil
}

func (r *Runner) takeOutNode(cli *remoteCLI, d *config.DecommissionNode) error {
	// Connected first: a node that cannot be reached stops here, before it
	// is drained.
	n, err := r.openDecommissioned(d)
	if err != nil {
		return err
	}
	defer n.close()
	is, err := r.identify(n, d, cli.get)
	if err != nil {
		return err
	}
	if err := r.keepIDs(d, is); err != nil {
		return err
	}
	if d.Role == config.RoleClient {
		err = r.decommissionClient(cli, n, d, is)
	} else {
		err = r.decommissionServer(cli, n, d, is)
	}
	if err != nil {
		return err
	}
	return r.recordRemoved(d, r.dataLeft(n, d))
}

// dataLeft are the directories of purge_data that stay on the machine of a node that is
// decommissioned. n is nil for a machine that is gone.
func (r *Runner) dataLeft(n *decomNode, d *config.DecommissionNode) []string {
	switch {
	case n != nil && !n.uninstalls():
		return n.dataThere
	case n != nil && d.PurgeData:
		return nil
	}
	return dataDirs(storage.ResolveNodePaths(&d.NodeConfig, r.plan))
}

func needsToken(acl *config.ACLConfig) error {
	return fmt.Errorf("decommission needs the ACL management token (%s)", acl.ManagementTokenOutput)
}

// withHost is the name of a node that leaves, with its address when the plan or the installed
// list has it.
func withHost(d *config.DecommissionNode) string {
	if d.Host == "" {
		return d.Hostname
	}
	return d.Hostname + " (" + d.Host + ")"
}

// leavesByName says whether a node that the installed list does not have leaves all the same.
// Its machine is gone, so nothing but its name is needed: the name says whether the cluster
// still has it. Without this mark Norca may still run on the machine, and nobody knows how to
// connect to it. The cluster is asked once: a node that it has under this name after the
// removal is another one.
func leavesByName(inst *state.Installed, d *config.DecommissionNode) bool {
	return d.Unreachable && d.Hostname != "" && inst.RemovedAs(&d.NodeConfig) == nil
}

// findByName asks the cluster for a node of leavesByName. It is nil when the cluster does not
// have it.
func (r *Runner) findByName(cli *remoteCLI, d *config.DecommissionNode) (*config.DecommissionNode, error) {
	raft, err := r.raftConfig(cli)
	if err != nil {
		return nil, err
	}
	peers := r.peersOf(raft, d, r.member(d))
	_, ids, err := nodeIDs(cli, d.Hostname)
	if err != nil {
		return nil, err
	}
	return inCluster(d, len(peers) > 0, len(ids) > 0)
}

// inCluster is the entry d with the role that the cluster has the node in, and nil when the
// cluster has none of that name.
func inCluster(d *config.DecommissionNode, server, client bool) (*config.DecommissionNode, error) {
	res := *d
	res.SetNodeDefaults()
	switch {
	case server && d.Role == config.RoleClient:
		return nil, errors.New("role client, but the cluster has a server of this name (nothing was changed for it). " +
			"If that server is gone for good, set role: master")
	case server:
		res.Role = config.RoleMaster
		if client {
			res.ClientSettings = &config.ClientSettings{} // its client leaves with it
		}
	case client:
		res.Role = config.RoleClient
	default:
		return nil, nil
	}
	return &res, nil
}

// member is the name of a server in Serf.
func (r *Runner) member(d *config.DecommissionNode) string {
	return d.Hostname + "." + r.plan.Metadata.Region
}

// leavingOrder are the nodes in the order in which they are decommissioned: the clients
// first, and of each role those that are gone before those that the installed list has. A
// server that is gone still counts for the quorum that a server needs to leave.
func leavingOrder(gone, listed []*config.DecommissionNode) []*config.DecommissionNode {
	var res []*config.DecommissionNode
	for _, role := range []string{config.RoleClient, config.RoleMaster} {
		for _, d := range slices.Concat(gone, listed) {
			if d.Role == role {
				res = append(res, d)
			}
		}
	}
	return res
}

func (r *Runner) decommissionClient(cli *remoteCLI, n *decomNode, d *config.DecommissionNode, is *clusterNode) error {
	if err := r.drainClient(cli, d, is.drain); err != nil {
		return err
	}
	// The agent is stopped before the purge, or it would register again.
	if err := r.uninstall(n, d); err != nil {
		return err
	}
	return r.purgeClient(cli, d, is.purge)
}

// drainClient drains the client id of node d and collects its allocations
// before its agent is stopped. There is nothing to do when id is "".
func (r *Runner) drainClient(cli *remoteCLI, d *config.DecommissionNode, id string) error {
	if id == "" {
		return nil
	}
	if err := r.drain(cli, id, d); err != nil {
		return err
	}
	// Drained allocations keep their network (the pause container of
	// bridge mode) until the client garbage-collects them; collect them
	// now, before the agent is stopped.
	if status, out, err := cli.api(writes, "GET", "/v1/client/gc?node_id="+id, nil); err != nil || status != 200 {
		r.printf("    [WARN] %v\n", apiError(d.Hostname+": client GC", status, out, err))
	}
	return nil
}

// purgeClient removes the client nodes ids from the cluster, after the
// agent was stopped; none is a node that was not registered.
func (r *Runner) purgeClient(cli *remoteCLI, d *config.DecommissionNode, ids []string) error {
	if len(ids) == 0 {
		r.printf("    %s is not registered in the cluster\n", d.Hostname)
		return nil
	}
	for _, id := range ids {
		if status, out, err := cli.api(writes, "POST", "/v1/node/"+id+"/purge", nil); err != nil || status != 200 {
			return apiError(fmt.Sprintf("purge node %s", id), status, out, err)
		}
	}
	r.printf("    [OK] %s purged from the cluster\n", d.Hostname)
	return nil
}

// nodeIDs returns the IDs of the client nodes with the given name, the
// one that is not down first, and that one, "" when every one is down or
// there is none. A node that registered again (a new node ID) leaves its
// earlier registration down under the same name.
func nodeIDs(cli *remoteCLI, name string) (live string, ids []string, err error) {
	status, out, err := cli.api(reads, "GET", nodesPath, nil)
	if err != nil || status != 200 {
		return "", nil, apiError("list nodes", status, out, err)
	}
	var nodes []clientNode
	if err := json.Unmarshal([]byte(out), &nodes); err != nil {
		return "", nil, fmt.Errorf("list nodes: %w", err)
	}
	live, ids = nodesNamed(nodes, name)
	return live, ids, nil
}

// clientNode is a node of the list of the cluster.
type clientNode struct{ ID, Name, Status, Address string }

// nodesNamed is nodeIDs in a list of nodes.
func nodesNamed(nodes []clientNode, name string) (live string, ids []string) {
	for _, n := range nodes {
		if n.Name != name {
			continue
		}
		if live == "" && n.Status != "down" {
			live = n.ID
			ids = append([]string{n.ID}, ids...)
			continue
		}
		ids = append(ids, n.ID)
	}
	return live, ids
}

// drain drains a client and waits until the drain is complete: the node then
// has no drain strategy any more and stays ineligible.
func (r *Runner) drain(cli *remoteCLI, id string, d *config.DecommissionNode) error {
	deadline := time.Duration(d.DrainDeadline) * time.Second
	body, _ := json.Marshal(map[string]any{
		"DrainSpec":    map[string]any{"Deadline": int64(deadline), "IgnoreSystemJobs": false},
		"MarkEligible": false,
	})
	if status, out, err := cli.api(writes, "POST", "/v1/node/"+id+"/drain", body); err != nil || status != 200 {
		return apiError("drain", status, out, err)
	}
	r.printf("    Draining %s (deadline %s)...\n", d.Hostname, deadline)

	// Allocations still running at the deadline are stopped by the drainer;
	// allow it some time to finish after that.
	wait := time.Now().Add(deadline + 2*time.Minute)
	for {
		status, out, err := cli.api(reads, "GET", "/v1/node/"+id, nil)
		var node struct {
			DrainStrategy *json.RawMessage
			Status        string
		}
		if err == nil && status == 200 && json.Unmarshal([]byte(out), &node) == nil {
			if node.DrainStrategy == nil || string(*node.DrainStrategy) == "null" {
				r.printf("    [OK] %s drained\n", d.Hostname)
				return nil
			}
		}
		if time.Now().After(wait) {
			return fmt.Errorf("drain of %s did not finish", d.Hostname)
		}
		if err := sleep(r.abortCtx(), healthPollInterval); err != nil {
			return fmt.Errorf("drain of %s aborted: %w", d.Hostname, err)
		}
	}
}

// decommissionServer takes a server out of Raft while it still runs, so
// that the remaining servers keep their quorum: from two servers to one
// the one left alone in a configuration of two would have none, and a peer
// removal through the leader could not be committed. The server is
// restarted with leave_on_interrupt and stopped with SIGINT, which makes
// Norca leave gracefully (as leader it removes itself, else it waits until
// the leader removed it); stopping it first and removing the peer then, as
// the leader re-adds every alive server, is no option either. Only after
// the Raft configuration no longer lists it is Norca uninstalled. A server
// still listed then (it did not leave by itself, or it is marked
// unreachable) is removed through the leader.
//
// The other servers are checked first (waitLeaveQuorum): the restart and the
// leave must not cost a quorum that a server that is down left. From two
// servers to one the restart has no leader for its duration, which cannot be
// avoided. A server that did not leave is stopped only while the healthy
// others are a majority without it; otherwise it stays, and the error says
// how to get the leader back.
func (r *Runner) decommissionServer(cli *remoteCLI, n *decomNode, d *config.DecommissionNode, is *clusterNode) error {
	// A server that runs a client too is drained first, as a client is:
	// the uninstall would otherwise kill its allocations, and it would stay
	// listed as a down node.
	if err := r.drainClient(cli, d, is.drain); err != nil {
		return err
	}

	wasPeer := len(is.peers) > 0
	if wasPeer && n.hasNorca() {
		q, err := r.waitLeaveQuorum(cli, d, is.peers)
		if err != nil {
			return err
		}
		if err := r.leaveRaft(cli, n, d, is.peers); err != nil {
			if !q.stopKeepsQuorum() {
				return fmt.Errorf("%s did not leave Raft: %w\n"+
					"  It was not stopped: without it the remaining servers have no quorum (%s). "+
					"If its agent is not running, start it again so that the cluster has its leader back; "+
					"then find out from its log why it did not leave, and apply again", d.Hostname, err, q)
			}
			// The leader re-adds a server that still runs: it is stopped
			// before its peer is removed (which needs the quorum of the
			// others, which the check above found).
			r.printf("    [WARN] %s did not leave Raft by itself: %v; stopping it and removing it through the leader\n", d.Hostname, err)
			if err := n.drivers.Service.Stop(n.conn); err != nil {
				return fmt.Errorf("%s: %w", d.Host, err)
			}
		}
	}
	if err := r.removeRaftPeers(cli, d, is.peers); err != nil {
		return err
	}
	if err := r.uninstall(n, d); err != nil {
		return err
	}
	if d.ClientSettings != nil {
		if err := r.purgeClient(cli, d, is.purge); err != nil {
			return err
		}
	}
	// Serf would otherwise list the server as failed (or left) for a long
	// time. It knows a server only by its name.
	member := r.member(d)
	if is.nameStays {
		return nil
	}
	if status, out, err := cli.api(writes, "POST", "/v1/agent/force-leave?node="+url.QueryEscape(member), nil); err != nil || status != 200 {
		r.printf("    [WARN] %v\n", apiError("force-leave "+member, status, out, err))
	}
	if wasPeer {
		r.printf("    [OK] %s removed from Raft and Serf\n", d.Hostname)
	} else {
		r.printf("    %s is not a Raft peer\n", d.Hostname)
	}
	return nil
}

const raftConfigurationPath = "/v1/operator/raft/configuration"

// raftServer is a server of the Raft configuration.
type raftServer struct {
	ID, Node, Address string
	Voter             bool
	// down: autopilot does not say that it is healthy (markDown).
	down bool
}

// unnamed says that Serf does not know the server any more.
func (s raftServer) unnamed() bool { return s.Node == "" || s.Node == unknownRaftNode }

// leaveQuorum is what the leader reports about the voting servers other than
// the one that leaves: how many there are, how many are healthy, and which
// are not. voter is false when the leaving server has no vote (a standby or
// observer), so that its leave does not touch the quorum.
type leaveQuorum struct {
	voter            bool
	others, healthy  int
	unhealthyServers []string
}

func (q leaveQuorum) String() string {
	s := fmt.Sprintf("%d of the %d other voting servers are healthy", q.healthy, q.others)
	if len(q.unhealthyServers) > 0 {
		s += "; not healthy: " + strings.Join(q.unhealthyServers, ", ")
	}
	return s
}

// stopKeepsQuorum reports whether the cluster keeps its leader while the
// leaving server is down and still in the Raft configuration: the healthy
// others are a majority of the whole configuration. Then its peer can also
// be removed through the leader.
func (q leaveQuorum) stopKeepsQuorum() bool {
	return !q.voter || q.healthy*2 > q.others+1
}

// leaveAllowed reports whether the leaving server may be restarted and leave
// Raft. The restart keeps the quorum (stopKeepsQuorum), or every other voter
// is healthy: then only a configuration of two loses its leader while the
// leaving server restarts with leave_on_interrupt (Norca does not reload
// that setting), and the leave commits with the one that remains. A server
// that is down among the others while the restart would cost the quorum
// stops the decommission before the leaving server is touched: its leave
// could not commit, or the restart would leave no leader that is avoidable.
func (q leaveQuorum) leaveAllowed() bool {
	if !q.voter {
		return true
	}
	return q.others > 0 && (q.stopKeepsQuorum() || q.healthy == q.others)
}

// autopilotServer is a server in what the leader knows of the health.
type autopilotServer struct {
	ID, Name       string
	Healthy, Voter bool
}

// autopilotHealth reads the health of the servers, which the leader knows.
func autopilotHealth(cli *remoteCLI) ([]autopilotServer, error) {
	status, out, err := cli.api(reads, "GET", healthPath, nil)
	// 429: a server is not healthy; the answer still lists them all.
	if err != nil || (status != 200 && status != 429) {
		return nil, apiError("autopilot health", status, out, err)
	}
	var reply struct{ Servers []autopilotServer }
	if err := json.Unmarshal([]byte(out), &reply); err != nil {
		return nil, fmt.Errorf("autopilot health: %w", err)
	}
	return reply.Servers, nil
}

// quorumWithout asks the leader (/v1/operator/autopilot/health, through the
// first server) about the voting servers other than the leaving one, whose
// Raft entries are leaving.
func quorumWithout(cli *remoteCLI, leaving []raftServer) (leaveQuorum, error) {
	servers, err := autopilotHealth(cli)
	if err != nil {
		return leaveQuorum{}, err
	}
	ids := map[string]bool{}
	for _, s := range leaving {
		ids[s.ID] = true
	}
	// A leaving server the answer does not list counts as a voter.
	q := leaveQuorum{voter: true}
	for _, s := range servers {
		switch {
		case ids[s.ID]:
			q.voter = s.Voter
		case !s.Voter:
		case s.Healthy:
			q.others++
			q.healthy++
		default:
			q.others++
			q.unhealthyServers = append(q.unhealthyServers, s.Name)
		}
	}
	return q, nil
}

// waitLeaveQuorum waits, up to upgrade.health_timeout, until the other
// servers are healthy enough for the leaving server to leave (leaveAllowed),
// as the rolling restart waits for the other servers before it restarts one.
// It returns what it found, for the decision whether the leaving server may
// be stopped when it does not leave by itself.
func (r *Runner) waitLeaveQuorum(cli *remoteCLI, d *config.DecommissionNode, leaving []raftServer) (leaveQuorum, error) {
	var q leaveQuorum
	err := r.waitFor("enough healthy servers to keep the quorum without "+d.Hostname, func() (bool, string) {
		var err error
		if q, err = quorumWithout(cli, leaving); err != nil {
			return false, err.Error()
		}
		return q.leaveAllowed(), q.String()
	})
	if err != nil {
		return q, fmt.Errorf("%w\n  %s was not touched: restarting it and taking it out of Raft now would leave the remaining servers without a quorum. "+
			"Bring the servers that are down back first; a server that is gone for good is listed with unreachable: true before it", err, d.Hostname)
	}
	return q, nil
}

// raftConfig is the Raft configuration, asked through the first server, which
// forwards to the leader.
func (r *Runner) raftConfig(cli *remoteCLI) (raftConfiguration, error) {
	cfg, _, err := askRaftConfig(cli)
	return cfg, err
}

// askRaftConfig returns the Raft configuration, as the leader has it. status is
// that of the answer, 0 without one: only a management token may read it.
func askRaftConfig(cli *remoteCLI) (cfg raftConfiguration, status int, err error) {
	status, out, err := cli.api(reads, "GET", raftConfigurationPath, nil)
	if err != nil || status != 200 {
		return cfg, status, apiError("raft configuration", status, out, err)
	}
	if err := json.Unmarshal([]byte(out), &cfg); err != nil {
		return cfg, status, fmt.Errorf("raft configuration: %w", err)
	}
	return cfg, status, nil
}

type raftConfiguration struct{ Servers []raftServer }

// peersOf are the entries of a configuration that are the server d: by its Serf
// name, or by its RPC address, as the configuration lists a server Serf no
// longer knows ("(unknown)").
func (r *Runner) peersOf(cfg raftConfiguration, d *config.DecommissionNode, member string) []raftServer {
	// The address it advertised, when somebody knows it.
	var rpc string
	if addr := r.leavingAddress(d); addr != "" {
		rpc = net.JoinHostPort(addr, strconv.Itoa(r.plan.Network.Ports.RPC))
	}
	var res []raftServer
	for _, s := range cfg.Servers {
		// By its address only an entry Serf no longer names: a server
		// Serf names is another one, though it took the address (the
		// replacement on the same machine).
		if s.Node == member || s.Node == d.Hostname || (s.unnamed() && rpc != "" && s.Address == rpc) {
			res = append(res, s)
		}
	}
	return res
}

// unknownRaftNode is the node name of a Raft entry whose server Serf no
// longer knows.
const unknownRaftNode = "(unknown)"

// leaveOnInterrupt is what decommission adds to the norca.hcl of a leaving
// server.
const leaveOnInterrupt = "\n# Added by norca-deployer for the decommission: the stop leaves Raft.\n" + leaveOnInterruptLine + "\n"

// leaveRaft makes the leaving server leave Raft by itself: leave_on_interrupt
// into its norca.hcl, a restart so that the agent reads it (a reload does
// not), a wait until it is back with a leader, then the stop (SIGINT), and a
// wait until the Raft configuration no longer lists it.
func (r *Runner) leaveRaft(cli *remoteCLI, n *decomNode, d *config.DecommissionNode, peers []raftServer) error {
	path := joinPath(n.paths, n.paths.ConfigDir, "norca.hcl")
	hcl, err := n.conn.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if !hasLeaveOnInterrupt(hcl) {
		if _, err := connector.SyncFile(n.conn, path, append(hcl, leaveOnInterrupt...), 0o640); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
	}
	r.printf("    [%s] restarting with leave_on_interrupt, to leave Raft...\n", d.Host)
	if err := n.drivers.Service.Restart(n.conn, n.paths); err != nil {
		return err
	}
	own := &remoteCLI{conn: n.conn, plan: r.plan, node: &d.NodeConfig, paths: n.paths, isMaster: true}
	if err := r.waitFor(d.Hostname+" healthy with a leader", func() (bool, string) { return own.healthy(0) }); err != nil {
		return err
	}
	if err := n.drivers.Service.Stop(n.conn); err != nil {
		return err
	}
	if err := r.waitRaftGone(cli, d, peers); err != nil {
		return err
	}
	r.printf("    [OK] %s left Raft\n", d.Hostname)
	return nil
}

// removeRaftPeers removes the entries of the server d that the Raft
// configuration still has through the leader, and waits until they are gone.
// Other servers of the same apply may still be peers, so the count of the
// plan is no measure here.
func (r *Runner) removeRaftPeers(cli *remoteCLI, d *config.DecommissionNode, peers []raftServer) error {
	cfg, err := r.raftConfig(cli)
	if err != nil {
		return err
	}
	for _, s := range cfg.still(peers) {
		if status, out, err := cli.api(writes, "DELETE", "/v1/operator/raft/peer?id="+url.QueryEscape(s.ID), nil); err != nil || status != 200 {
			return apiError(fmt.Sprintf("remove raft peer %s", s.ID), status, out, err)
		}
	}
	return r.waitRaftGone(cli, d, peers)
}

// still are the entries of the configuration with the IDs of peers.
func (cfg raftConfiguration) still(peers []raftServer) []raftServer {
	return slices.DeleteFunc(slices.Clone(cfg.Servers), func(s raftServer) bool {
		return !slices.ContainsFunc(peers, func(p raftServer) bool { return p.ID == s.ID })
	})
}

// waitRaftGone waits until the Raft configuration no longer lists peers, the
// entries of d.
func (r *Runner) waitRaftGone(cli *remoteCLI, d *config.DecommissionNode, peers []raftServer) error {
	return r.waitFor(d.Hostname+" gone from the raft configuration", func() (bool, string) {
		cfg, err := r.raftConfig(cli)
		if err != nil {
			return false, err.Error()
		}
		if left := cfg.still(peers); len(left) > 0 {
			return false, fmt.Sprintf("still listed as %s (%s)", left[0].ID, left[0].Address)
		}
		return true, ""
	})
}

// timeout is upgrade.health_timeout, or least for something that can need longer.
func (r *Runner) timeout(least time.Duration) time.Duration {
	return max(least, time.Duration(r.plan.Upgrade.HealthTimeout)*time.Second)
}

// waitFor polls check until it is true, for up to upgrade.health_timeout.
func (r *Runner) waitFor(what string, check func() (bool, string)) error {
	return r.waitAtLeast(0, what, check)
}

// waitAtLeast is waitFor for something that can need longer than upgrade.health_timeout.
func (r *Runner) waitAtLeast(least time.Duration, what string, check func() (bool, string)) error {
	return r.waitUntil(r.abortCtx(), least, what, check)
}

// waitUntil is waitAtLeast that ends with ctx. A step that has begun waits until abortCtx is done,
// which is the second interrupt. Before a step there is nothing to finish, and the first one is
// enough.
func (r *Runner) waitUntil(ctx context.Context, least time.Duration, what string, check func() (bool, string)) error {
	limit := r.timeout(least)
	deadline := time.Now().Add(limit)
	for {
		ok, reason := check()
		if ok {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("not %s after %.0fs: %s", what, limit.Seconds(), reason)
		}
		if err := sleep(ctx, healthPollInterval); err != nil {
			return fmt.Errorf("waiting for %s aborted: %w", what, err)
		}
	}
}

// decomNode is the connection to a node that is decommissioned; nil for a
// node marked unreachable.
type decomNode struct {
	conn    connector.Connector
	facts   *host.Facts
	drivers *platform.Drivers
	paths   *storage.ResolvedPaths
	// noNorca: Norca is not on the machine, for example because it was set up anew. dataThere are
	// the directories of dataDirs that it has then.
	noNorca   bool
	dataThere []string
	// begun: Norca is not on the machine because the apply that began to install it broke off.
	begun bool
	// unsure are the reasons why the machine is not surely the one of the node.
	unsure []string
}

// hasNorca says whether there can be an agent to stop.
func (n *decomNode) hasNorca() bool { return n != nil && !n.noNorca }

// uninstalls says whether the deployer removes what the machine has of the node.
func (n *decomNode) uninstalls() bool { return n.hasNorca() || n != nil && n.begun }

func (n *decomNode) close() {
	if n != nil {
		_ = n.conn.Close()
	}
}

// openDecommissioned connects to a node to decommission. A node marked
// unreachable (a machine that is gone for good) is not connected to: it
// gets nil. Any other node that cannot be reached or driven is an error,
// before anything is changed for it: its agent may still run. A machine that has
// another owner by now is one too (checkMachine).
func (r *Runner) openDecommissioned(d *config.DecommissionNode) (*decomNode, error) {
	if d.Unreachable {
		r.printf("    %s is marked unreachable: it is taken out of the cluster, and Norca is not uninstalled from it\n", d.Hostname)
		return nil, nil
	}
	conn, facts, err := r.openNode(&d.NodeConfig)
	if err != nil {
		return nil, fmt.Errorf("%s cannot be reached, so Norca cannot be uninstalled from it (nothing was changed for it): %w\n"+
			"  %s", d.Host, err,
			r.ifGone(d, "If the machine is gone for good, set unreachable: true on its inventory.decommission entry"))
	}
	drivers, err := platform.For(facts)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("%s: Norca cannot be uninstalled: %w", d.Host, err)
	}
	n := &decomNode{conn: conn, facts: facts, drivers: drivers, paths: storage.ResolveNodePaths(&d.NodeConfig, r.plan)}
	if err := r.checkMachine(n, d); err != nil {
		n.close()
		return nil, err
	}
	if err := checkPurgedPools(n, d); err != nil {
		n.close()
		return nil, fmt.Errorf("%s: %w (nothing was changed for it)", d.Host, err)
	}
	switch c, ours, err := r.askClosedPort(conn, strings.EqualFold(d.Platform, "windows")); {
	case err != nil:
		n.close()
		return nil, fmt.Errorf("%s: %w", d.Host, err)
	case !ours:
		n.close()
		return nil, fmt.Errorf("%s: %w", d.Host, restoreRuns(c, conn, drivers.Service, n.paths))
	}
	return n, nil
}

// uninstall removes the programs of the deployer, stops the agent on the node
// and removes the service, the configuration, the certificates and the binary;
// with purge_data also the data, log and application directories. Host
// packages, CNI plugins, sysctl and firewall settings stay. A failed step is
// an error: the node is kept in the installed list. A node marked unreachable
// (n nil) is skipped, and so is a machine that lost its Norca.
func (r *Runner) uninstall(n *decomNode, d *config.DecommissionNode) error {
	if !n.uninstalls() {
		return nil
	}
	if err := r.removeNorca(n, d); err != nil {
		var hint string
		if strings.EqualFold(d.Platform, "windows") && strings.Contains(err.Error(), "still there") {
			hint = "\n  On Windows, a task or a program that still runs can hold a file. The next apply tries again"
		}
		return fmt.Errorf("uninstall from %s failed (the node stays in the installed list; fix the cause and apply again): %w%s", d.Host, err, hint)
	}
	what := "service, configuration, certificates and binary"
	if d.PurgeData {
		what += ", data, logs and applications"
	}
	r.printf("    [OK] %s: Norca stopped; %s removed\n", d.Host, what)
	return nil
}

// removeNorca is uninstall on the machine. A run that only reads records what goes.
func (r *Runner) removeNorca(n *decomNode, d *config.DecommissionNode) error {
	conn, paths := n.conn, n.paths
	// The programs go first: their record is in the directory of the deployer,
	// which the script removes.
	if err := programs.Remove(r.abortCtx(), conn, strings.EqualFold(d.Platform, "windows")); err != nil {
		return err
	}
	ex := &step.Executor{Conn: conn, Host: d.Host, Windows: strings.EqualFold(d.Platform, "windows"), Out: r.out()}
	if _, _, err := ex.RunAll(r.abortCtx(), n.drivers.Service.RemoveSteps(paths)); err != nil {
		return err
	}
	// A service without a configuration is that of another node for the next apply (elsewhere),
	// so the files stay until the service is gone.
	if r.reading == nil {
		if there, err := n.drivers.Service.IsInstalled(conn); err != nil || there {
			return cmp.Or(err, errors.New("the service norca is still there"))
		}
	}
	// The next step removes the file that tells of the rule.
	if _, err := firewall.OpenPort(conn, strings.EqualFold(d.Platform, "windows")); err != nil {
		return err
	}
	var steps []step.Step
	if strings.EqualFold(d.Platform, "windows") {
		steps = append(steps, step.Step{Name: "norca files removed", PowerShell: true,
			Apply: windowsUninstallScript(paths, d.PurgeData), Preview: windowsUninstallPreview(paths, d.PurgeData)})
	} else {
		// What the deployer added for libvirt goes first: its record is
		// under /var/lib/norca-deployer, which the script removes.
		frag, err := r.libvirtUninstallFragment(conn, n.facts, d.Host)
		if err != nil {
			return err
		}
		mounted, err := r.leavingStorage(conn, d)
		if err != nil {
			return err
		}
		pools, err := vmpool.ReadRecord(conn)
		if err != nil {
			return err
		}
		if r.reading == nil {
			r.nameVMs(conn, d.Host, pools)
			for _, e := range pools.Pools {
				r.printf("    -> [%s] %s\n", d.Host, poolStays(&e))
			}
		}
		steps = append(steps, step.Step{Name: "norca files removed", Apply: linuxUninstallScript(paths, d.PurgeData, frag, mounted),
			Preview: linuxUninstallPreview(paths, d.PurgeData, frag != "", mounted, pools.Pools...)})
	}
	_, _, err := ex.RunAll(r.abortCtx(), steps)
	return err
}

// taskCgroups is the cgroup (v2) under which the agent makes one cgroup per
// task: <alloc>.<task>.scope, docker-<id>.scope.
const taskCgroups = "/sys/fs/cgroup/nomad.slice"

// taskCgroupsCleanup kills what runs in the task cgroups (cgroup.kill), waits
// up to 5 seconds until they are empty and removes them.
const taskCgroupsCleanup = "if [ -d " + taskCgroups + " ]; then\n" +
	"  for d in " + taskCgroups + "/*/; do if [ -f \"${d}cgroup.kill\" ]; then echo 1 >\"${d}cgroup.kill\"; fi; done\n" +
	"  for _ in 1 2 3 4 5 6 7 8 9 10; do grep -q '^populated 1' " + taskCgroups + "/cgroup.events 2>/dev/null || break; sleep 0.5; done\n" +
	"  find " + taskCgroups + " -mindepth 1 -depth -type d -exec rmdir {} \\; 2>/dev/null\n" +
	"fi\n"

// deployerDirCleanup removes the directory of the deployer, but not the record of the
// ports that it opened in firewalld. These rules stay on the node, and firewalld has no
// comments: without the record, a deployer that gets the node again takes them for those
// of somebody else and never closes them. The rules of ufw, iptables and nftables name
// the deployer themselves.
func deployerDirCleanup(mounted []disks.Entry) string {
	return disks.DeleteLine(mounted, config.DeployerDir, firewall.FirewalldRecord)
}

// dataDirs are the directories that purge_data deletes.
func dataDirs(p *storage.ResolvedPaths) []string { return []string{p.DataDir, p.LogDir, p.AppsDir} }

// linuxUninstallScript removes only the files the deployer wrote; the
// directories are removed when they are empty afterwards. The firewall rules stay, with
// their record. purge removes the
// Norca data, log and application directories completely. The service is
// gone before (the RemoveSteps of the init system). Every part is tried:
// the script does not stop at a failed one. At the end it names what is still
// there and fails, and the next apply tries again. libvirt is the libvirt removal
// of the node (libvirtUninstallFragment, "" for none): it runs before the
// record under /var/lib/norca-deployer goes. The CA and the configuration go
// last: they tell the next apply that there is still something to remove, and
// that the machine is the one of the node (checkMachine). The file systems of the
// storage block are unmounted once no task uses them, and before anything is
// deleted: so purge does not reach the data on them. One that is in use, or that is
// mounted elsewhere in the way, ends the script.
func linuxUninstallScript(p *storage.ResolvedPaths, purge bool, libvirt string, mounted []disks.Entry) string {
	q := connector.ShellQuote
	var sb strings.Builder
	sb.WriteString("set +e\n")
	// Containers the agent did not clean up (e.g. the GC could not reach it)
	// would keep running without an agent.
	sb.WriteString(`if command -v docker >/dev/null 2>&1; then ` + agentContainers + `; ` +
		`if [ -n "$ids" ]; then printf '%s\n' "$ids" | xargs docker rm -f >/dev/null; fi; fi` + "\n")
	// So would the tasks and executors in the cgroups the agent made for
	// its tasks: they are killed, and the empty cgroups go.
	sb.WriteString(taskCgroupsCleanup)
	deletes := []string{config.DeployerDir}
	if purge {
		deletes = append(deletes, dataDirs(p)...)
	}
	sb.WriteString(disks.RemoveFragment(mounted, p.DataDir, deletes))
	sb.WriteString("rm -f " + linuxAgentFiles(p) + "\n")
	sb.WriteString(linuxBackupFiles(p) + `rm -f "$f"; done` + "\n")
	sb.WriteString(libvirt)
	sb.WriteString(deployerDirCleanup(mounted))
	gone := []string{linuxAgentFiles(p), "/var/lib/norca-deployer/* /var/lib/norca-deployer/.[!.]*"}
	if purge {
		for _, dir := range dataDirs(p) {
			gone = append(gone, q(dir))
			sb.WriteString(disks.DeleteLine(mounted, dir, ""))
		}
	}
	sb.WriteString(failIfLeft(strings.Join(gone, " ")))
	sb.WriteString(linuxBackupFiles(p) + `echo "still there: $f"; exit 1; done` + "\n")
	last := q(p.TLSDir+"/"+caFileName) + " " + q(p.ConfigDir+"/norca.hcl")
	sb.WriteString("rm -f " + last + "\n")
	sb.WriteString(failIfLeft(last))
	sb.WriteString("rmdir " + q(p.TLSDir) + " " + q(p.ConfigDir) + " 2>/dev/null\n")
	sb.WriteString("true")
	return disks.UninstallScript(sb.String())
}

// failIfLeft names what is still there of paths, words of the shell, and ends the script. The
// place of a mount cannot be removed: such a directory is gone when it is empty. The dot is there
// because the shell takes line breaks from the end of an answer, and a file can have such a name.
func failIfLeft(paths string) string {
	return "left=\n" +
		"for f in " + paths + "; do\n" +
		"  if [ ! -e \"$f\" ] && [ ! -L \"$f\" ] || [ \"$f\" = " + firewall.FirewalldRecord + " ]; then continue; fi\n" +
		"  if [ -d \"$f\" ] && [ ! -L \"$f\" ] && rest=$(ls -A \"$f\" 2>/dev/null && echo .) && [ \"$rest\" = . ]; then continue; fi\n" +
		"  left=\"$left, $f\"\n" +
		"done\n" +
		"if [ -n \"$left\" ]; then printf 'still there: %s\\n' \"${left#, }\"; exit 1; fi\n"
}

// agentContainers sets ids to the containers that the agent started.
const agentContainers = `ids=$(docker ps -aq --filter label=com.hashicorp.nomad.alloc_id)`

// caFileName is the CA of the cluster in the TLS directory of a node, and tlsFiles
// are the other files of the deployer there.
const caFileName = "ca.pem"

var tlsFiles = []string{"server.pem", "server-key.pem", "client.pem", "client-key.pem", distrustedCAFile, backupSigningKeyFile, dockerAuthFile}

// TLSFiles are the names of the files that the deployer writes into the TLS directory of a node, but
// for those with a name of the plan in them.
func TLSFiles() []string { return append(slices.Clone(tlsFiles), caFileName, backupCredentialsFile) }

// BackupCAFile is the name of the CA of a backup destination there.
func BackupCAFile(destination string) string { return backupCAFileName(destination) }

// linuxAgentFiles are the files of the agent that the uninstall removes, as
// words of the shell, without its CA and its configuration.
func linuxAgentFiles(p *storage.ResolvedPaths) string {
	q := connector.ShellQuote
	words := []string{q(p.BinDir + "/norca"), tuning.VMModulesConfigPath}
	for _, f := range tlsFiles {
		words = append(words, q(p.TLSDir+"/"+f))
	}
	return strings.Join(append(words, q(p.TLSDir)+"/"+admissionFiles), " ")
}

// linuxUninstallPreview tells what linuxUninstallScript removes: the files and
// the directories that the node has, and the containers and tasks of the agent. pools
// are the pools of VMs, which stay.
func linuxUninstallPreview(p *storage.ResolvedPaths, purge, libvirt bool, mounted []disks.Entry, pools ...vmpool.Entry) string {
	q := connector.ShellQuote
	words := []string{linuxAgentFiles(p), "$own"}
	if purge {
		for _, dir := range dataDirs(p) {
			if !onStorage(dir, mounted) {
				words = append(words, q(dir))
			}
		}
	}
	paths := strings.Join(append(words, q(p.TLSDir+"/"+caFileName), q(p.ConfigDir+"/norca.hcl")), " ")
	res := "set +e\n" +
		"if command -v docker >/dev/null 2>&1; then " + agentContainers + `; if [ -n "$ids" ]; then log "the containers that the agent started are removed"; fi; fi` + "\n" +
		"if grep -qs '^populated 1' " + taskCgroups + `/cgroup.events; then log "the tasks of the agent that still run are killed"; fi` + "\n" +
		leavingStorageLines(mounted) +
		// The directory stays with the record in it (deployerDirCleanup).
		"own=/var/lib/norca-deployer\n" +
		"if [ -e " + firewall.FirewalldRecord + " ]; then own='/var/lib/norca-deployer/* /var/lib/norca-deployer/.[!.]*'; fi\n" +
		linuxBackupFiles(p) + "printf 'removed %s\\n' \"$f\"; done\n" +
		"for f in " + paths + "; do\n" +
		"  if [ \"$f\" = " + firewall.FirewalldRecord + " ]; then continue; fi\n" +
		"  if [ -e \"$f\" ] || [ -L \"$f\" ]; then printf 'removed %s\\n' \"$f\"; fi\n" +
		"done\n"
	if libvirt {
		res += "log 'what the deployer added for libvirt is removed'\n"
	}
	res += poolLogs(pools)
	return res + "true"
}

// poolStays says that a decommission leaves a pool of VMs alone, also with purge_data.
func poolStays(e *vmpool.Entry) string {
	return fmt.Sprintf("the directory %s stays, with the images and the disks of VMs in it", e.Path)
}

// poolLogs are lines of a preview, one for each pool.
func poolLogs(pools []vmpool.Entry) string {
	var sb strings.Builder
	for i := range pools {
		sb.WriteString("log " + connector.ShellQuote(poolStays(&pools[i])) + "\n")
	}
	return sb.String()
}

// windowsAgentFiles are the files of the agent that the uninstall removes,
// without its CA and its configuration.
func windowsAgentFiles(p *storage.ResolvedPaths) []string {
	files := []string{p.BinDir + `\norca.exe`, p.BinDir + `\norca.exe` + connector.PendingSuffix}
	for _, f := range tlsFiles {
		files = append(files, p.TLSDir+`\`+f)
	}
	return files
}

// windowsNamedFiles gives the files of the TLS directory that have names of the plan, in PowerShell.
func windowsNamedFiles(p *storage.ResolvedPaths) string {
	return "@(Get-Item -Force -ErrorAction SilentlyContinue -Path " + connector.PSQuote(p.TLSDir+`\`+admissionFiles) + ") + @(" + windowsBackupFiles(p) + ")"
}

// windowsUninstallPreview tells what windowsUninstallScript removes.
func windowsUninstallPreview(p *storage.ResolvedPaths, purge bool) string {
	paths := append(windowsAgentFiles(p), scripts.WindowsDeployerDir)
	if purge {
		paths = append(paths, dataDirs(p)...)
	}
	paths = append(paths, p.TLSDir+`\`+caFileName, p.ConfigDir+`\norca.hcl`)
	quoted := make([]string, 0, len(paths))
	for _, f := range paths {
		quoted = append(quoted, connector.PSQuote(f))
	}
	return "foreach ($p in " + strings.Join(quoted, ", ") + ") { if (Test-Path -LiteralPath $p) { \"removed $p\" } }; " +
		"if (Test-Path -LiteralPath " + connector.PSQuote(p.TLSDir) + ") { " + windowsNamedFiles(p) +
		" | ForEach-Object { \"removed $($_.FullName)\" } }"
}

// windowsUninstallScript removes what the deployer wrote on a Windows node, with
// purge also the data, log and application directories. Remove-Item fails for a
// path that is not there, so the script asks what is still there, names it and
// fails: an open file stays, and a program for a moment after it ended. The CA
// and the configuration go after all else, as on Linux.
func windowsUninstallScript(p *storage.ResolvedPaths, purge bool) string {
	q := connector.PSQuote
	// The scripts of the plan and their markers, as /var/lib/norca-deployer
	// on Linux.
	paths := append(windowsAgentFiles(p), scripts.WindowsDeployerDir)
	if purge {
		paths = append(paths, dataDirs(p)...)
	}
	for i, path := range paths {
		paths[i] = q(path)
	}
	// Each path is written once: a command of Windows has at most 8191 characters.
	return "function Remove-All($paths) { for ($i = 0; $i -lt 5; $i++) { if ($i) { Start-Sleep -Milliseconds 500 }; " +
		"$paths | ForEach-Object { Remove-Item -Recurse -Force -ErrorAction SilentlyContinue -LiteralPath $_ }; " +
		"$left = @($paths | Where-Object { [IO.File]::Exists($_) -or [IO.Directory]::Exists($_) }); if (-not $left) { return } }; " +
		"'still there: ' + ($left -join ', '); exit 1 }; " +
		"Remove-All (@(" + strings.Join(paths, ", ") + ") + " +
		"@(" + windowsNamedFiles(p) + " | ForEach-Object { $_.FullName })); " +
		"Remove-All @(" + q(p.TLSDir+`\`+caFileName) + ", " + q(p.ConfigDir+`\norca.hcl`) + "); exit 0"
}
