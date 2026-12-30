// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The votes of the servers in Raft. A server without a vote is healthy and sees a leader all the
// same, so its health does not tell whether the cluster can do without another one.

// voteTimeout is how long a run waits at least before it stops a server while another one has no
// vote. health_timeout can be shorter than autopilot needs (voteUnread).
var voteTimeout = time.Minute

// voteUnread is how long a run waits for a vote that it cannot read: server_stabilization_time of
// autopilot (10s by default), one round in which autopilot gives votes (10s), and the time until it
// has seen that the server is healthy.
var voteUnread = 25 * time.Second

// errNoManagementToken says that no apply stored the management token.
var errNoManagementToken = errors.New("the deployer has no management token of this cluster")

// voteToken is the token for the question who votes: the management token that an earlier apply
// stored, "" for a cluster without ACLs. unread is why there is none.
func (r *Runner) voteToken() (token, unread string) {
	acl := r.plan.Security.ACL
	if acl == nil || !acl.Enabled {
		return "", ""
	}
	token, _, err := r.store.ReadSecret(r.plan.ResolveLocalPath(acl.ManagementTokenOutput))
	switch {
	case err != nil:
		return "", err.Error()
	case token == "":
		return "", errNoManagementToken.Error()
	}
	return token, ""
}

// tokenRefused is why a run cannot read the votes with a token that the servers refuse.
func tokenRefused(token string) string {
	if token == "" {
		return "the servers want a token, and the plan has no ACLs"
	}
	return "the servers refuse the stored token"
}

// plainAddr is an IP address without its zone, and an IPv4 address in its own form. Norca writes
// addresses so. ok is false for a name.
func plainAddr(text string) (addr netip.Addr, ok bool) {
	addr, err := netip.ParseAddr(text)
	return addr.Unmap().WithZone(""), err == nil
}

// named says whether Serf knows a server with the address of the entry.
func (s raftServer) named() bool { return s.Node != "" && s.Node != unknownRaftNode }

// address is the IP address of a server in the Raft configuration.
func (s raftServer) address() (addr netip.Addr, ok bool) {
	host, _, err := net.SplitHostPort(s.Address)
	if err != nil {
		return netip.Addr{}, false
	}
	return plainAddr(host)
}

// isRaftServer says whether an entry of the Raft configuration is the server n of the plan. Its name
// tells it. Norca has no name for an entry whose address no server has any more, and the plan can
// leave out the hostname: then one of the addresses that the server has or had tells it.
func (r *Runner) isRaftServer(s raftServer, n *config.NodeConfig) bool {
	if n.Hostname != "" && s.named() {
		return s.Node == n.Hostname+"."+r.plan.Metadata.Region || s.Node == n.Hostname
	}
	addr, ok := s.address()
	known := []string{n.Address()}
	if r.installed != nil {
		if e := r.installed.Nodes[config.NodeKey(n)]; e != nil {
			known = append(known, e.AgentAddress, e.ClusterAddress, e.Node.ClusterAddress, e.Node.Host)
		}
	}
	return ok && slices.ContainsFunc(known, func(text string) bool {
		a, ok := plainAddr(text)
		return ok && a == addr
	})
}

// isOldAddress says whether an entry has an address of n that its agent no longer has. The others
// take such an entry out soon, so its vote does not count.
func (r *Runner) isOldAddress(s raftServer, n *config.NodeConfig) bool {
	addr, _ := s.address()
	agent, known := plainAddr(r.agentAddress(n))
	now, _ := plainAddr(n.Address())
	return known && addr != agent && addr != now
}

// planVoters is the number of the voters of the plan.
func planVoters(masters []*target) int {
	voters := 0
	for _, m := range masters {
		if isVoter(m.node) {
			voters++
		}
	}
	return voters
}

// votersWithoutVote are the voters of the plan that have no vote in Raft. The stop of one costs the
// cluster nothing, and it can need its restart to get the vote: Norca gives a vote by the role that
// the agent tells the others, and the agent of a server that was a standby tells its new role only
// then. The others wait for that vote before they stop (waitVoters). It is empty when nobody waits
// for votes, when no two servers restart, and when the run cannot read the votes.
func (r *Runner) votersWithoutVote(masters []*target, lost map[*target]string) map[*target]bool {
	restarts := 0
	for _, t := range masters {
		if t.wasRunning && !t.leftOut && r.needsRestart(t) {
			restarts++
		}
	}
	token, unread := r.voteToken()
	if planVoters(masters) < 3 || restarts < 2 || unread != "" {
		return nil
	}
	voteless := map[*target]bool{}
	for _, o := range masters {
		if _, away := lost[o]; away {
			continue
		}
		servers, status, _ := raftConfiguration(o.cli(r, token))
		if status == http.StatusForbidden {
			return nil
		}
		if len(servers) == 0 {
			continue // this one can be broken
		}
		for _, t := range masters {
			voteless[t] = isVoter(t.node) && !slices.ContainsFunc(servers, func(s raftServer) bool { return s.Voter && r.isRaftServer(s, t.node) })
		}
		return voteless
	}
	return nil
}

// markDown notes which voters are not in the plan and not healthy. The run looks at the health of the
// servers of the plan itself. Serf keeps the name of a server that failed, so its name does not tell.
func (r *Runner) markDown(cli *remoteCLI, servers []raftServer, masters []*target) error {
	var healthy map[string]bool
	for i, s := range servers {
		if !s.Voter || slices.ContainsFunc(masters, func(o *target) bool { return r.isRaftServer(s, o.node) }) {
			continue
		}
		if healthy == nil {
			known, err := autopilotHealth(cli)
			if err != nil {
				return err
			}
			healthy = map[string]bool{}
			for _, a := range known {
				healthy[a.ID] = a.Healthy
			}
		}
		servers[i].down = !healthy[s.ID]
	}
	return nil
}

// votersMissing says why t cannot stop, "" when it can: the voters that are left have to be more than
// half of all voters of Raft. A voter that the plan does not have counts while it is healthy, as one
// that leaves the cluster after the restarts. A server that nobody reaches (lost) does not, and
// neither does an entry whose address no server has any more. gone are the entries of servers that
// may never come back.
func (r *Runner) votersMissing(servers []raftServer, t *target, masters []*target, lost map[*target]string) (why string, gone []raftServer) {
	voters, left := 0, 0
	counts, old := map[*target]bool{}, map[*target]bool{}
	var own []raftServer
	var missing []string
	nobodyThere := func(s raftServer) {
		missing, gone = append(missing, s.Address+" (no server is there any more)"), append(gone, s)
	}
	for _, s := range servers {
		if !s.Voter {
			if r.isRaftServer(s, t.node) {
				return "", nil // its stop costs no vote
			}
			continue
		}
		voters++
		var m *target
		if i := slices.IndexFunc(masters, func(o *target) bool { return r.isRaftServer(s, o.node) }); i >= 0 {
			m = masters[i]
		}
		_, away := lost[m]
		switch {
		case m == t:
			own = append(own, s)
		case away:
		case m != nil && r.isOldAddress(s, m.node):
			old[m] = true
		case !s.named(): // also one of m, which has another entry when its machine was replaced
			nobodyThere(s)
		case s.down:
			missing, gone = append(missing, s.Node+" (it is not healthy)"), append(gone, s)
		default:
			left++
			counts[m] = true
		}
	}
	if len(own) > 1 { // its machine was replaced, and one of the entries is that of the old one
		for _, s := range own {
			if !s.named() {
				nobodyThere(s)
			}
		}
	}
	if len(own) == 0 {
		if t.node.Hostname != "" {
			return "", nil // Raft does not know it, so its stop costs no vote either
		}
		left-- // one of the others can be this server, as the plan has no name for it
	}
	if left*2 > voters {
		return "", nil
	}
	for _, m := range masters {
		if m == t || counts[m] || !isVoter(m.node) {
			continue
		}
		why := "it has no vote"
		if _, away := lost[m]; away {
			why = "the others do not reach it"
		} else if old[m] {
			why = "the others still have its old address"
		} else if m.leftOut {
			why += ", and this run leaves it out: an apply that selects it can give it the vote"
		}
		missing = append(missing, fmt.Sprintf("%s (%s)", config.NodeKey(m.node), why))
	}
	why = fmt.Sprintf("only %d of the %d voters of Raft would be left", left, voters)
	if len(missing) > 0 {
		why += ". Not among them: " + strings.Join(missing, ", ")
	}
	return why, gone
}

// removePeers says how the voters leave Raft whose servers never come back: "" for none. Autopilot
// does it by itself, unless cleanup_dead_servers is off or too few servers are left.
func removePeers(gone []raftServer) string {
	var calls []string
	for _, s := range gone {
		name := s.Address
		if s.named() {
			name = s.Node
		}
		calls = append(calls, fmt.Sprintf("`norca operator raft remove-peer -peer-id=%s` (%s)", s.ID, name))
	}
	if len(calls) == 0 {
		return ""
	}
	return ".\n  If the machine is gone for good, take it out of Raft first: " + strings.Join(calls, ", ")
}

// noServerSeesLeader is what a run saw when servers answered, and none of them has a leader.
const noServerSeesLeader = "no server sees a leader"

// seesLeader is another server than t that can be asked for the votes, nil when no one sees a leader.
// Then seen says whether the servers answered that, or why they could not be asked.
// It looks at the lost servers again: during an election none sees a leader, so one of them can count
// as lost only by that. One that sees a leader now is no longer lost, but it can miss its vote.
func (r *Runner) seesLeader(t *target, masters []*target, lost map[*target]string, unsure map[*target]bool) (_ *target, seen string) {
	for _, o := range masters {
		if _, away := lost[o]; !away {
			continue
		}
		switch ok, reason := o.cli(r, "").healthy(0); {
		case ok:
			delete(lost, o)
			if isVoter(o.node) {
				unsure[o] = true
			}
		case reason == seesNoLeader:
			seen = noServerSeesLeader
		case seen == "":
			seen = fmt.Sprintf("no server says whether it sees a leader (%s: %s)", config.NodeKey(o.node), strings.TrimSpace(reason))
		}
	}
	for _, o := range masters {
		if _, away := lost[o]; o != t && !away {
			return o, ""
		}
	}
	return nil, seen
}

// waitVoters waits before the stop of t until enough voters are left without it. With one or two
// voters in the plan each restart costs the leader for its time, so nobody is asked then. The
// question goes to another server: t can be broken, and its restart be the repair.
//
// unsure are the voters that can miss their vote (unsureVoters). If the run cannot read the votes,
// they get the time in which autopilot gives them back, once.
//
// No server stands still yet, so the first interrupt (ctx) ends the wait.
func (r *Runner) waitVoters(ctx context.Context, t *target, masters []*target, lost map[*target]string, unsure map[*target]bool) error {
	if planVoters(masters) < 3 {
		return nil
	}
	token, unread := r.voteToken()
	waited, nobody, away := false, "", len(lost)
	var gone []raftServer
	err := r.waitUntil(ctx, voteTimeout, "enough voters without it", func() (bool, string) {
		reason := ""
		var o *target
		if o, nobody = r.seesLeader(t, masters, lost, unsure); o == nil {
			reason = nobody
		} else if unread == "" {
			cli := o.cli(r, token)
			servers, status, err := raftConfiguration(cli)
			if err == nil {
				err = r.markDown(cli, servers, masters)
			}
			switch {
			case status == http.StatusForbidden:
				unread = tokenRefused(token)
			case err != nil:
				reason, gone = err.Error(), nil
			default:
				reason, gone = r.votersMissing(servers, t, masters, lost)
			}
		}
		if reason != "" && !waited {
			waited = true
			r.printf("    [%s] not restarted yet: %s\n", t.node.Host, reason)
		}
		return reason == "", reason
	})
	if nobody != "" && ctx.Err() == nil {
		after := r.timeout(voteTimeout).Seconds()
		switch {
		case len(lost) < away: // t sees a leader itself, so it counts, and the others have to be back
			if err := r.othersHealthy(ctx, t, masters, lost); err != nil {
				return err
			}
			return r.waitVoters(ctx, t, masters, lost, unsure)
		case mostMoved(masters, lost):
			return fmt.Errorf("server [%s]: %w", t.node.Host, r.mostMovedError(masters, lost, nobody, ""))
		case nobody == noServerSeesLeader:
			r.printf("    [%s] %s after %.0fs, so its restart costs none\n", t.node.Host, nobody, after)
		default:
			r.printf("    [%s] %s after %.0fs: it restarts all the same, as its new files can be the repair\n", t.node.Host, nobody, after)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("server [%s]: %w.\n  Its restart could cost the cluster its leader. "+
			"See `norca operator autopilot health`, and apply again when all of them vote%s", t.node.Host, err, removePeers(gone))
	}
	if unread != "" {
		var names []string
		for _, m := range masters {
			if unsure[m] && m != t {
				names = append(names, config.NodeKey(m.node))
			}
		}
		if len(names) > 0 {
			waited = true
			r.printf("    [WARN] [%s] not restarted yet: %s can be without a vote, and the run cannot read that (%s): waiting %s, as long as autopilot needs by default\n",
				t.node.Host, strings.Join(names, ", "), unread, voteUnread)
			if err := sleep(ctx, voteUnread); err != nil {
				return fmt.Errorf("server [%s]: waiting for the votes of the others aborted: %w", t.node.Host, err)
			}
			clear(unsure)
		}
	}
	if !waited && len(lost) == away {
		return nil
	}
	// Time went by since the first look, or a server that counted as lost is a part of the quorum again.
	return r.othersHealthy(ctx, t, masters, lost)
}

// unsureVoters are the voters that can miss their vote although they are healthy: autopilot took
// them out of Raft or their address changed, and they are back since a short time. That is one that
// this run started, one that an earlier apply restarted without coming to its end, and one that
// started again by itself with another address.
func (r *Runner) unsureVoters(masters []*target, lost map[*target]string) map[*target]bool {
	unsure := map[*target]bool{}
	for _, t := range masters {
		_, moved := r.agentMoved(t.node)
		if _, away := lost[t]; isVoter(t.node) && !away && (moved || t.openRestart || !t.wasRunning) {
			unsure[t] = true
		}
	}
	return unsure
}
