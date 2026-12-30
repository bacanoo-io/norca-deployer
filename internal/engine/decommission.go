// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	"github.com/bacanoo-io/norca-deployer/internal/platform/programs"
	"github.com/bacanoo-io/norca-deployer/internal/platform/scripts"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// decommission takes the nodes of inventory.decommission out of the cluster
// and uninstalls Norca from them. Clients go first, each drained so that its
// allocations move to the remaining clients; then the servers, one at a time.
// It runs after the rollout, so the remaining servers already run without the
// leaving ones in their join lists and bootstrap_expect.
//
// Every step checks the current state first, so a second apply (or an apply
// after the machine was deleted) only reports the node as removed.
func (r *Runner) decommission(first *target, token string) error {
	for _, name := range r.decomDone {
		r.printf("    %s was decommissioned earlier (the entry can be removed from the plan)\n", name)
	}
	nodes := r.decom
	if len(nodes) == 0 {
		return nil
	}
	if acl := r.plan.Security.ACL; acl != nil && acl.Enabled && token == "" {
		return needsToken(acl)
	}
	cli := first.cli(r, token)

	for _, d := range leavingOrder(nodes) {
		r.printf("    Decommissioning %s %s (%s)...\n", d.Role, d.Hostname, d.Host)
		var err error
		if d.Role == config.RoleClient {
			err = r.decommissionClient(cli, d)
		} else {
			err = r.decommissionServer(cli, d)
		}
		if err != nil {
			return fmt.Errorf("decommission %s (%s): %w", d.Hostname, d.Host, err)
		}
		if err := r.forgetInstalled(d); err != nil {
			return fmt.Errorf("failed to save the installed nodes: %w", err)
		}
	}
	return nil
}

func needsToken(acl *config.ACLConfig) error {
	return fmt.Errorf("decommission needs the ACL management token (%s)", acl.ManagementTokenOutput)
}

// leavingOrder are the nodes in the order in which they are decommissioned.
func leavingOrder(nodes []*config.DecommissionNode) []*config.DecommissionNode {
	var res []*config.DecommissionNode
	for _, role := range []string{config.RoleClient, config.RoleMaster} {
		for _, d := range nodes {
			if d.Role == role {
				res = append(res, d)
			}
		}
	}
	return res
}

func (r *Runner) decommissionClient(cli *remoteCLI, d *config.DecommissionNode) error {
	// Connected first: a node that cannot be reached stops here, before it
	// is drained.
	n, err := r.openDecommissioned(d)
	if err != nil {
		return err
	}
	defer n.close()
	ids, err := r.drainClient(cli, d)
	if err != nil {
		return err
	}
	// The agent is stopped before the purge, or it would register again.
	if err := r.uninstall(n, d); err != nil {
		return err
	}
	return r.purgeClient(cli, d, ids)
}

// drainClient drains the client of node d and collects its allocations
// before its agent is stopped. It returns the IDs of the nodes of its name
// (an earlier registration too), none when it is not registered; the one
// that is not down is drained.
func (r *Runner) drainClient(cli *remoteCLI, d *config.DecommissionNode) ([]string, error) {
	id, ids, err := nodeIDs(cli, d.Hostname)
	if err != nil || id == "" {
		return ids, err
	}
	if err := r.drain(cli, id, d); err != nil {
		return nil, err
	}
	// Drained allocations keep their network (the pause container of
	// bridge mode) until the client garbage-collects them; collect them
	// now, before the agent is stopped.
	if status, out, err := cli.api(writes, "GET", "/v1/client/gc?node_id="+id, nil); err != nil || status != 200 {
		r.printf("    [WARN] %v\n", apiError(d.Hostname+": client GC", status, out, err))
	}
	return ids, nil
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
	status, out, err := cli.api(reads, "GET", "/v1/nodes", nil)
	if err != nil || status != 200 {
		return "", nil, apiError("list nodes", status, out, err)
	}
	var nodes []struct{ ID, Name, Status string }
	if err := json.Unmarshal([]byte(out), &nodes); err != nil {
		return "", nil, fmt.Errorf("list nodes: %w", err)
	}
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
	return live, ids, nil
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
func (r *Runner) decommissionServer(cli *remoteCLI, d *config.DecommissionNode) error {
	n, err := r.openDecommissioned(d)
	if err != nil {
		return err
	}
	defer n.close()

	// A server that runs a client too is drained first, as a client is:
	// the uninstall would otherwise kill its allocations, and it would stay
	// listed as a down node.
	var clientIDs []string
	if d.ClientSettings != nil {
		if clientIDs, err = r.drainClient(cli, d); err != nil {
			return err
		}
	}

	member := d.Hostname + "." + r.plan.Metadata.Region
	peers, err := r.raftPeers(cli, d, member)
	if err != nil {
		return err
	}
	wasPeer := len(peers) > 0
	if wasPeer && n != nil {
		q, err := r.waitLeaveQuorum(cli, d, peers)
		if err != nil {
			return err
		}
		if err := r.leaveRaft(cli, n, d, member); err != nil {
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
	if err := r.removeRaftPeers(cli, d, member); err != nil {
		return err
	}
	if err := r.uninstall(n, d); err != nil {
		return err
	}
	if d.ClientSettings != nil {
		if err := r.purgeClient(cli, d, clientIDs); err != nil {
			return err
		}
	}
	// Serf would otherwise list the server as failed (or left) for a long
	// time.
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

// raftServer is a server of the Raft configuration.
type raftServer struct {
	ID, Node, Address string
	Voter             bool
	// down: autopilot does not say that it is healthy (markDown).
	down bool
}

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

// raftConfiguration returns the servers of the Raft configuration, as the leader has it. status is
// that of the answer, 0 without one: only a management token may read it.
func raftConfiguration(cli *remoteCLI) (servers []raftServer, status int, err error) {
	status, out, err := cli.api(reads, "GET", "/v1/operator/raft/configuration", nil)
	if err != nil || status != 200 {
		return nil, status, apiError("raft configuration", status, out, err)
	}
	var cfg struct{ Servers []raftServer }
	if err := json.Unmarshal([]byte(out), &cfg); err != nil {
		return nil, status, fmt.Errorf("raft configuration: %w", err)
	}
	return cfg.Servers, status, nil
}

// raftPeers returns the entries of the Raft configuration (asked through
// the first server, which forwards to the leader) that are the server d:
// by its Serf name, or by its RPC address, as the configuration lists a
// server Serf no longer knows ("(unknown)").
func (r *Runner) raftPeers(cli *remoteCLI, d *config.DecommissionNode, member string) ([]raftServer, error) {
	servers, _, err := raftConfiguration(cli)
	if err != nil {
		return nil, err
	}
	rpc := net.JoinHostPort(r.leavingAddress(d), strconv.Itoa(r.plan.Network.Ports.RPC))
	var res []raftServer
	for _, s := range servers {
		// By its address only an entry Serf no longer names: a server
		// Serf names is another one, though it took the address (the
		// replacement on the same machine).
		if s.Node == member || s.Node == d.Hostname || (!s.named() && s.Address == rpc) {
			res = append(res, s)
		}
	}
	return res, nil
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
func (r *Runner) leaveRaft(cli *remoteCLI, n *decomNode, d *config.DecommissionNode, member string) error {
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
	if err := r.waitRaftGone(cli, d, member); err != nil {
		return err
	}
	r.printf("    [OK] %s left Raft\n", d.Hostname)
	return nil
}

// removeRaftPeers removes the entries of the server d that the Raft
// configuration still has through the leader, and waits until they are gone.
// Other servers of the same apply may still be peers, so the count of the
// plan is no measure here.
func (r *Runner) removeRaftPeers(cli *remoteCLI, d *config.DecommissionNode, member string) error {
	peers, err := r.raftPeers(cli, d, member)
	if err != nil || len(peers) == 0 {
		return err
	}
	for _, s := range peers {
		if status, out, err := cli.api(writes, "DELETE", "/v1/operator/raft/peer?id="+url.QueryEscape(s.ID), nil); err != nil || status != 200 {
			return apiError(fmt.Sprintf("remove raft peer %s", s.ID), status, out, err)
		}
	}
	return r.waitRaftGone(cli, d, member)
}

// waitRaftGone waits until the Raft configuration no longer lists d.
func (r *Runner) waitRaftGone(cli *remoteCLI, d *config.DecommissionNode, member string) error {
	return r.waitFor(d.Hostname+" gone from the raft configuration", func() (bool, string) {
		peers, err := r.raftPeers(cli, d, member)
		switch {
		case err != nil:
			return false, err.Error()
		case len(peers) > 0:
			return false, fmt.Sprintf("still listed as %s (%s)", peers[0].ID, peers[0].Address)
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
}

func (n *decomNode) close() {
	if n != nil {
		_ = n.conn.Close()
	}
}

// openDecommissioned connects to a node to decommission. A node marked
// unreachable (a machine that is gone for good) is not connected to: it
// gets nil. Any other node that cannot be reached or driven is an error,
// before anything is changed for it: its agent may still run.
func (r *Runner) openDecommissioned(d *config.DecommissionNode) (*decomNode, error) {
	if d.Unreachable {
		r.printf("    %s is marked unreachable: it is taken out of the cluster, and Norca is not uninstalled from it\n", d.Hostname)
		return nil, nil
	}
	conn, facts, err := r.openNode(&d.NodeConfig)
	if err != nil {
		return nil, fmt.Errorf("%s cannot be reached, so Norca cannot be uninstalled from it (nothing was changed for it): %w\n"+
			"  If the machine is gone for good, set unreachable: true on its inventory.decommission entry", d.Host, err)
	}
	drivers, err := platform.For(facts)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("%s: Norca cannot be uninstalled: %w", d.Host, err)
	}
	return &decomNode{conn: conn, facts: facts, drivers: drivers, paths: storage.ResolveNodePaths(&d.NodeConfig, r.plan)}, nil
}

// uninstall removes the programs of the deployer, stops the agent on the node
// and removes the service, the configuration, the certificates and the binary;
// with purge_data also the data, log and application directories. Host
// packages, CNI plugins, sysctl and firewall settings stay. A failed step is
// an error: the node is kept in the installed list. A node marked unreachable
// (n nil) is skipped.
func (r *Runner) uninstall(n *decomNode, d *config.DecommissionNode) error {
	if n == nil {
		return nil
	}
	if err := r.removeNorca(n, d); err != nil {
		return fmt.Errorf("uninstall from %s failed (the node stays in the installed list; fix the cause and apply again): %w", d.Host, err)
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
	steps := n.drivers.Service.RemoveSteps(paths)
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
		steps = append(steps, step.Step{Name: "norca files removed", Apply: linuxUninstallScript(paths, d.PurgeData, frag),
			Preview: linuxUninstallPreview(paths, d.PurgeData, frag != "")})
	}
	ex := &step.Executor{Conn: conn, Host: d.Host, Windows: strings.EqualFold(d.Platform, "windows"), Out: r.out()}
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
const deployerDirCleanup = "if [ -d /var/lib/norca-deployer ]; then\n" +
	"  find /var/lib/norca-deployer/ -mindepth 1 -maxdepth 1 ! -path " + firewall.FirewalldRecord + " -exec rm -rf {} +\n" +
	"  rmdir /var/lib/norca-deployer 2>/dev/null\n" +
	"fi\n"

// linuxUninstallScript removes only the files the deployer wrote; the
// directories are removed when they are empty afterwards. The firewall rules stay, with
// their record. purge removes the
// Norca data, log and application directories completely. The service is
// gone before (the RemoveSteps of the init system). Every part is tried:
// the script does not stop at a failed one. libvirt is the libvirt removal
// of the node (libvirtUninstallFragment, "" for none): it runs before the
// record under /var/lib/norca-deployer goes.
func linuxUninstallScript(p *storage.ResolvedPaths, purge bool, libvirt string) string {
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
	sb.WriteString("rm -f " + linuxAgentFiles(p))
	sb.WriteString("\nrmdir " + q(p.TLSDir) + " " + q(p.ConfigDir) + " 2>/dev/null\n")
	sb.WriteString(libvirt)
	sb.WriteString(deployerDirCleanup)
	if purge {
		// Allocation directories can hold mounts (secrets, volumes).
		sb.WriteString("awk -v d=" + q(p.DataDir+"/") + " 'index($2, d) == 1 {print $2}' /proc/mounts | sort -r | xargs -r -n1 umount -l 2>/dev/null\n")
		sb.WriteString("rm -rf " + q(p.DataDir) + " " + q(p.LogDir) + " " + q(p.AppsDir) + "\n")
	}
	sb.WriteString("true")
	return sb.String()
}

// agentContainers sets ids to the containers that the agent started.
const agentContainers = `ids=$(docker ps -aq --filter label=com.hashicorp.nomad.alloc_id)`

// tlsFiles are the files of the deployer in the TLS directory of a node.
var tlsFiles = []string{"ca.pem", "server.pem", "server-key.pem", "client.pem", "client-key.pem", distrustedCAFile, backupSigningKeyFile, dockerAuthFile}

// linuxAgentFiles are the files of the agent that the uninstall removes, as
// words of the shell.
func linuxAgentFiles(p *storage.ResolvedPaths) string {
	q := connector.ShellQuote
	words := []string{q(p.BinDir + "/norca"), q(p.ConfigDir + "/norca.hcl")}
	for _, f := range tlsFiles {
		words = append(words, q(p.TLSDir+"/"+f))
	}
	// The files of the admission webhooks (syncAdmissionFiles).
	return strings.Join(append(words, q(p.TLSDir)+"/admission-*.pem"), " ")
}

// linuxUninstallPreview tells what linuxUninstallScript removes: the files and
// the directories that the node has, and the containers and tasks of the agent.
func linuxUninstallPreview(p *storage.ResolvedPaths, purge, libvirt bool) string {
	q := connector.ShellQuote
	paths := linuxAgentFiles(p) + " $own"
	if purge {
		paths += " " + q(p.DataDir) + " " + q(p.LogDir) + " " + q(p.AppsDir)
	}
	res := "set +e\n" +
		"if command -v docker >/dev/null 2>&1; then " + agentContainers + `; if [ -n "$ids" ]; then log "the containers that the agent started are removed"; fi; fi` + "\n" +
		"if grep -qs '^populated 1' " + taskCgroups + `/cgroup.events; then log "the tasks of the agent that still run are killed"; fi` + "\n" +
		// The directory stays with the record in it (deployerDirCleanup).
		"own=/var/lib/norca-deployer\n" +
		"if [ -e " + firewall.FirewalldRecord + " ]; then own='/var/lib/norca-deployer/* /var/lib/norca-deployer/.[!.]*'; fi\n" +
		"for f in " + paths + "; do\n" +
		"  if [ \"$f\" = " + firewall.FirewalldRecord + " ]; then continue; fi\n" +
		"  if [ -e \"$f\" ] || [ -L \"$f\" ]; then printf 'removed %s\\n' \"$f\"; fi\n" +
		"done\n"
	if libvirt {
		res += "log 'what the deployer added for libvirt is removed'\n"
	}
	return res + "true"
}

// windowsAgentFiles are the files of the agent that the uninstall removes.
func windowsAgentFiles(p *storage.ResolvedPaths) []string {
	files := []string{p.BinDir + `\norca.exe`, p.BinDir + `\norca.exe` + connector.PendingSuffix, p.ConfigDir + `\norca.hcl`}
	for _, f := range tlsFiles {
		files = append(files, p.TLSDir+`\`+f)
	}
	return files
}

// windowsUninstallPreview tells what windowsUninstallScript removes.
func windowsUninstallPreview(p *storage.ResolvedPaths, purge bool) string {
	paths := append(windowsAgentFiles(p), scripts.WindowsDeployerDir)
	if purge {
		paths = append(paths, p.DataDir, p.LogDir, p.AppsDir)
	}
	quoted := make([]string, 0, len(paths))
	for _, f := range paths {
		quoted = append(quoted, connector.PSQuote(f))
	}
	return "foreach ($p in " + strings.Join(quoted, ", ") + ") { if (Test-Path -LiteralPath $p) { \"removed $p\" } }; " +
		"if (Test-Path -LiteralPath " + connector.PSQuote(p.TLSDir) + ") { Get-Item -Force -Path " + connector.PSQuote(p.TLSDir+`\admission-*.pem`) +
		" | ForEach-Object { \"removed $($_.FullName)\" } }"
}

// windowsUninstallScript removes what the deployer wrote on a Windows node, with
// purge also the data, log and application directories. The status of the script
// is that of its last command, and Remove-Item fails for a path that is not
// there. So the script asks at the end which of its directories are still there,
// names them and fails: an open file can keep any of them.
func windowsUninstallScript(p *storage.ResolvedPaths, purge bool) string {
	q := connector.PSQuote
	var sb strings.Builder
	for _, f := range windowsAgentFiles(p) {
		sb.WriteString("Remove-Item -Force -ErrorAction SilentlyContinue -LiteralPath " + q(f) + "; ")
	}
	sb.WriteString("Remove-Item -Force -ErrorAction SilentlyContinue -Path " + q(p.TLSDir+`\admission-*.pem`) + "; ")
	// The scripts of the plan and their markers, as /var/lib/norca-deployer
	// on Linux.
	dirs := []string{scripts.WindowsDeployerDir}
	if purge {
		dirs = append(dirs, p.DataDir, p.LogDir, p.AppsDir)
	}
	for i, dir := range dirs {
		dirs[i] = q(dir)
	}
	// Each path is written once: a command of Windows has at most 8191 characters.
	sb.WriteString("$dirs = " + strings.Join(dirs, ", ") + "; " +
		"$dirs | ForEach-Object { Remove-Item -Recurse -Force -ErrorAction SilentlyContinue -LiteralPath $_ }; " +
		"$left = @($dirs | Where-Object { [IO.Directory]::Exists($_) }); " +
		"if ($left) { 'still there: ' + ($left -join ', '); exit 1 }; exit 0")
	return sb.String()
}
