// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The restart of servers whose address on a network card changed. Norca knows a server by its
// address. Until the agent of such a server restarts, the others do not reach it. After the restart
// the leader takes it out of Raft and adds it again with the new address and without a vote, and
// autopilot gives it the vote when it was healthy for a while.

// lostServers are the servers that run with an address that their network card no longer has, and
// that see no leader, with their old address. Only their restart brings them back. One that sees a
// leader started again by itself since the last apply.
func (r *Runner) lostServers(masters []*target) map[*target]string {
	lost := map[*target]string{}
	for _, t := range masters {
		if before, moved := r.agentMoved(t.node); moved && t.wasRunning {
			if ok, _ := t.cli(r, "").healthy(0); !ok {
				lost[t] = before
			}
		}
	}
	return lost
}

// restartOrder are the servers in the order of the rolling restart: first those that are lost, as
// no other one may restart before all are healthy, then the others whose address changed, which can
// still miss their vote, and then the rest as the plan has them.
func (r *Runner) restartOrder(masters []*target, lost map[*target]string) []*target {
	rank := func(t *target) int {
		if lost[t] != "" {
			return 0
		}
		if _, moved := r.agentMoved(t.node); moved {
			return 1
		}
		return 2
	}
	order := slices.Clone(masters)
	slices.SortStableFunc(order, func(a, b *target) int { return rank(a) - rank(b) })
	return order
}

// lostHint says what the lost servers have to do with a server o that is not healthy.
func lostHint(o *target, masters []*target, lost map[*target]string) string {
	if len(lost) == 0 {
		return ""
	}
	if lost[o] != "" { // the run leaves it out, as it restarts the others first
		return fmt.Sprintf("\n  Its agent still has the address %s, and its network card has %s now, so the others do not reach it. "+
			"An apply that selects it restarts it first", lost[o], o.node.Address())
	}
	var names []string
	for _, t := range masters {
		if lost[t] != "" {
			names = append(names, fmt.Sprintf("%s (%s, and %s now)", config.NodeKey(t.node), lost[t], t.node.Address()))
		}
	}
	return fmt.Sprintf("\n  The agents of these servers still have the addresses from before, so the others do not reach them: %s.\n"+
		"  If the others are not more than half, the cluster has no leader, and an apply does not repair that: give their network cards the old addresses back and apply again. "+
		"Then change the address of one server at a time, with an apply after each", strings.Join(names, ", "))
}

// waitJoined waits after the start of the agent of a server until it is healthy and has its vote.
func (r *Runner) waitJoined(t *target, masters []*target, expectPeers int) error {
	if err := r.waitHealthy(t, expectPeers); err != nil {
		return err
	}
	return r.waitVote(t, masters, expectPeers)
}

// voteAddress is the address with which a server has to be a voter before another one may stop, ""
// for a server that kept its vote or gets none. That is not one with the address of its last start,
// a new one, a standby and an observer. The vote changes nothing with one or two voters, where each
// restart costs the leader for its time. It is "" too when nobody knows the address: a script of the
// plan can have made the card, and host can be a name.
func (r *Runner) voteAddress(t *target, masters []*target) string {
	voters := 0
	for _, m := range masters {
		if isVoter(m.node) {
			voters++
		}
	}
	if !isVoter(t.node) || voters < 3 {
		return ""
	}
	before, now := r.agentAddress(t.node), t.node.Address()
	if _, card := r.plan.AddressCard(t.node); card {
		now = r.addrs.found[config.NodeKey(t.node)]
	} else if before == "" {
		return ""
	}
	addr, err := netip.ParseAddr(now)
	if err != nil || now == before || !t.wasRunning && !r.isInstalled(t.node) {
		return ""
	}
	return addr.Unmap().WithZone("").String() // the form in which Raft has it
}

// voteUnread is how long a run waits for a vote that it cannot read: server_stabilization_time of
// autopilot (10s by default), one round in which autopilot gives votes (10s), and the time until it
// has seen that the server is healthy.
var voteUnread = 25 * time.Second

// waitVote waits until a server that came back with another address votes again. The other voters are
// fewer until then, and the stop of the next one could cost the quorum, although all are healthy.
// The server is not done before (restartDone), so that the next apply begins with it again.
func (r *Runner) waitVote(t *target, masters []*target, expectPeers int) error {
	addr := r.voteAddress(t, masters)
	if addr == "" {
		return nil
	}
	token, unread := r.voteToken()
	if unread == "" {
		cli, rpc := t.cli(r, token), net.JoinHostPort(addr, strconv.Itoa(r.plan.Network.Ports.RPC))
		said := false
		err := r.waitFor("a voter again", func() (bool, string) {
			servers, status, err := raftConfiguration(cli)
			i := slices.IndexFunc(servers, func(s raftServer) bool { return s.Address == rpc })
			switch {
			case status == http.StatusForbidden:
				unread = "the servers refuse the stored token"
				if token == "" {
					unread = "the servers want a token, and the plan has no ACLs"
				}
				return true, ""
			case err == nil && i >= 0 && servers[i].Voter:
				return true, ""
			}
			if !said {
				said = true
				r.printf("    [%s] its address changed, waiting for its vote\n", t.node.Host)
			}
			switch {
			case err != nil:
				return false, err.Error()
			case i < 0:
				return false, "the others do not have its new address yet"
			}
			return false, "it has no vote yet"
		})
		if err != nil {
			from := ""
			if before := r.agentAddress(t.node); before != "" {
				from = " from " + before
			}
			return fmt.Errorf("server [%s] is healthy, but %w.\n  Its address changed%s to %s, so the others took it out of Raft and in again, "+
				"and autopilot gives it the vote when it is stable. Without it the restart of the next server could lose the quorum. "+
				"See `norca operator autopilot health`, and apply again", t.node.Host, err, from, addr)
		}
	}
	if unread == "" {
		return nil
	}
	changed := "changed"
	if r.agentAddress(t.node) == "" {
		changed = "may have changed"
	}
	r.printf("    [WARN] [%s] its address %s, and the run cannot read when it has its vote again (%s): waiting %s, as long as autopilot needs by default\n",
		t.node.Host, changed, unread, voteUnread)
	if err := sleep(r.abortCtx(), voteUnread); err != nil {
		return fmt.Errorf("server [%s]: waiting for its vote aborted: %w", t.node.Host, err)
	}
	return r.waitHealthy(t, expectPeers)
}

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

// errNoManagementToken says that no apply stored the management token.
var errNoManagementToken = errors.New("the deployer has no management token of this cluster")
