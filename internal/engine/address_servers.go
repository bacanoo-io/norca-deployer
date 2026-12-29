// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The restart of servers whose address changed, on their network card or in the plan. Norca knows a
// server by its address. Until the agent of a server with another address on its card restarts, the
// others do not reach it. After the restart the leader takes it out of Raft and adds it again with the
// new address and without a vote, and autopilot gives it the vote when it was healthy for a while.

// checkKeptAddresses stops a run before its first change when a server that runs would get another
// address, and network.bind_address lets its agent listen on all of them. The others reach it at its old
// address after the restart too, so they keep that one and refuse the new one, and the restart of the next
// server can cost the leader. This is no case of a network card, as Serf listens only at the address of
// the card then. A run that cannot read the addresses in Raft goes on, and waits for each vote.
func (r *Runner) checkKeptAddresses(masters []*target) error {
	if !bindsAll(r.plan.Network.BindAddress) || len(masters) < 2 {
		return nil
	}
	ts := slices.DeleteFunc(slices.Clone(masters), func(t *target) bool {
		_, card := r.plan.AddressCard(t.node)
		_, known := plainAddr(t.node.Address())
		return t.leftOut || t.err != nil || card || !known || !r.isInstalled(t.node)
	})
	token, unread := r.voteToken()
	if unread != "" {
		return nil
	}
	var servers []raftServer
	for _, t := range ts { // one that does not run has no answer
		if servers, _, _ = raftConfiguration(t.cli(r, token)); len(servers) > 0 {
			break
		}
	}
	var kept []string
	for _, t := range ts {
		now, _ := plainAddr(t.node.Address())
		for _, s := range servers {
			before, known := s.address()
			if !known || before == now || !r.isRaftServer(s, t.node) {
				continue
			}
			if ok, _ := t.cli(r, "").healthy(0); ok { // else the others gave up its old address
				kept = append(kept, fmt.Sprintf("%s has %s in Raft, and the plan gives it %s", config.NodeKey(t.node), before, now))
			}
		}
	}
	if len(kept) == 0 {
		return nil
	}
	return fmt.Errorf("the others would keep the old address of a server after its restart (nothing was changed): %s.\n"+
		"  network.bind_address %s lets the agents listen on all addresses, so the old one still answers, and the next restart could cost the cluster its leader.\n"+
		"  Take network.bind_address out of the plan and apply. Then put it back and apply again", strings.Join(kept, ", "), r.plan.Network.BindAddress)
}

// movedTimeout is how long a run waits at least for a server that comes back with another address.
// The others have to find out that nobody is at the old address any more, and to forget it. Only then
// they take the new one: that needs two to three minutes with the default times of Norca. A server
// that listens on all addresses sees a leader in the meantime, so its vote gets that time too.
var movedTimeout = 5 * time.Minute

// lostServers are the servers that run and see no leader, because their agent has an address that
// their network card no longer has, or because an earlier apply restarted them with another address
// and did not see them healthy. Only their restart brings them back. Each has the address that the
// others do not reach, "" for the second kind. A server that sees a leader started again by itself
// since the last apply.
func (r *Runner) lostServers(masters []*target) map[*target]string {
	lost := map[*target]string{}
	for _, t := range masters {
		before, moved := r.agentMoved(t.node)
		if !moved {
			before = ""
		}
		if t.wasRunning && (moved || t.openRestart && r.addressPending(t.node)) {
			if ok, _ := t.cli(r, "").healthy(0); !ok {
				lost[t] = before
			}
		}
	}
	return lost
}

// readOpenRestarts asks the servers that a limited run leaves out whether an earlier apply left their
// restart open. The others were asked when they were prepared (loadRestartMarker).
func readOpenRestarts(masters []*target) (err error) {
	for _, t := range masters {
		if t.leftOut {
			if t.openRestart, err = t.conn.FileExists(restartMarker(t)); err != nil {
				return fmt.Errorf("node [%s]: restart marker: %w", t.node.Host, err)
			}
		}
	}
	return nil
}

// addressPending says whether a node has another address than before, and no apply has brought that to
// its end.
func (r *Runner) addressPending(n *config.NodeConfig) bool {
	if r.installed == nil {
		return false
	}
	e := r.installed.Nodes[config.NodeKey(n)]
	_, moved := r.moved(n)
	return moved || e != nil && e.Moved
}

// restartOrder are the servers in the order of the rolling restart: first those that are lost, as
// no other one may restart before all are healthy, then the voters without a vote (votersWithoutVote),
// then the others whose address changed, which can still miss their vote, and then the rest as the
// plan has them. One that an earlier apply restarted with another address, without seeing its vote,
// is among those whose address changed.
func (r *Runner) restartOrder(masters []*target, lost map[*target]string) []*target {
	voteless := r.votersWithoutVote(masters, lost)
	rank := func(t *target) int {
		if _, away := lost[t]; away {
			return 0
		}
		if voteless[t] {
			return 1
		}
		if _, moved := r.agentMoved(t.node); moved || t.openRestart && r.addressPending(t.node) {
			return 2
		}
		return 3
	}
	order := slices.Clone(masters)
	slices.SortStableFunc(order, func(a, b *target) int { return rank(a) - rank(b) })
	return order
}

// lostHint says what the lost servers have to do with a server o that is not healthy.
func lostHint(o *target, masters []*target, lost map[*target]string) string {
	if before, away := lost[o]; away { // the run leaves it out, as it restarts the others first
		if before == "" {
			return "\n  An earlier apply left its restart open. An apply that selects it restarts it first"
		}
		return fmt.Sprintf("\n  Its agent still has the address %s, and its network card has %s now, so the others do not reach it. "+
			"An apply that selects it restarts it first", before, o.node.Address())
	}
	var names []string
	for _, t := range masters {
		if lost[t] != "" {
			names = append(names, fmt.Sprintf("%s (%s, and %s now)", config.NodeKey(t.node), lost[t], t.node.Address()))
		}
	}
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf("\n  The agents of these servers still have the addresses from before, so the others do not reach them: %s.\n"+
		"  If the others are not more than half, the cluster has no leader, and an apply does not repair that: give their network cards the old addresses back and apply again. "+
		"Then change the address of one server at a time, with an apply after each", strings.Join(names, ", "))
}

// addressChange is what the restart of a server does to its address in the cluster.
type addressChange struct {
	// changed: the others know the server with another address than the one that it gets, or can.
	changed bool
	// before is that address, "" when no apply knows it.
	before string
}

// says is the change for the user.
func (c addressChange) says() string {
	if c.before == "" {
		return "its address may have changed"
	}
	return "its address changed"
}

// addressChange tells what the next restart of a server does to its address. It has to be asked
// before, as the restart writes the new address into the list (recordAgentAddress). It is no change
// for a server that nobody knows yet, and when nobody knows the address that it gets: a script of the
// plan can have made the card.
func (r *Runner) addressChange(t *target) addressChange {
	if r.installed == nil || !t.wasRunning && !r.isInstalled(t.node) {
		return addressChange{}
	}
	before, now := r.agentAddress(t.node), t.node.Address()
	_, card := r.plan.AddressCard(t.node)
	if card {
		if now = r.addrs.found[config.NodeKey(t.node)]; now == "" {
			return addressChange{}
		}
	} else if before == "" {
		before, _ = r.moved(t.node) // the address in the plan of its last apply
	}
	a, known := plainAddr(before)
	b, isAddr := plainAddr(now)
	same := before == now || known && isAddr && a == b
	switch {
	case before != "" && !same:
		return addressChange{changed: true, before: before}
	case t.openRestart && r.addressPending(t.node): // it restarted already, and nobody saw its vote
		return addressChange{changed: true}
	}
	return addressChange{changed: card && before == ""}
}

// restartServer starts the agent of a server, or restarts it. It has its address from the start on, so
// that comes into the list at once: if the card gets the address from before back, the agent has
// to restart again, also when this run stops before it is healthy.
func (r *Runner) restartServer(t *target) (addressChange, error) {
	change := r.addressChange(t)
	err := t.serviceManager().Restart(t.conn, t.paths)
	if err == nil {
		err = r.recordAgentAddress(t)
	}
	if err != nil {
		return change, fmt.Errorf("node [%s]: %w", t.node.Host, err)
	}
	return change, nil
}

// waitJoined waits after the start of the agent of a server until it is healthy and has its vote.
func (r *Runner) waitJoined(t *target, masters []*target, change addressChange, unsure map[*target]bool, expectPeers int) error {
	if !change.changed {
		return r.waitHealthy(t, expectPeers)
	}
	r.printf("    [%s] %s: this can take two to three minutes, as the others have to give up the old one first\n", t.node.Host, change.says())
	if err := r.waitHealthyAtLeast(movedTimeout, t, expectPeers); err != nil {
		return err
	}
	return r.waitVote(t, masters, change, unsure, expectPeers)
}

// voteAddress is the address with which a server has to be a voter before another one may stop, ""
// for a server that gets no vote: a standby and an observer. The only voter keeps its vote. With two
// voters each restart costs the leader for its time, but the second one has to wait all the same: a
// leader that is the only voter cannot change its own address in Raft, and then nobody else gets a
// vote. It is "" too for an address that is a name.
func voteAddress(t *target, masters []*target) string {
	addr, ok := plainAddr(t.node.Address())
	if !ok || !isVoter(t.node) || planVoters(masters) < 2 {
		return ""
	}
	return addr.String()
}

// waitVote waits until a server that came back with another address votes again. The other voters are
// fewer until then, and the stop of the next one could cost the quorum, although all are healthy.
// The server is not done before (restartDone), so that the next apply begins with it again.
func (r *Runner) waitVote(t *target, masters []*target, change addressChange, unsure map[*target]bool, expectPeers int) error {
	addr := voteAddress(t, masters)
	if addr == "" {
		return nil
	}
	token, unread := r.voteToken()
	cli := t.cli(r, token)
	if unread == "" {
		said := false
		err := r.waitAtLeast(movedTimeout, "a voter again", func() (bool, string) {
			servers, status, err := raftConfiguration(cli)
			i := slices.IndexFunc(servers, func(s raftServer) bool {
				at, _ := s.address()
				return r.isRaftServer(s, t.node) && at.String() == addr
			})
			switch {
			case status == http.StatusForbidden:
				unread = tokenRefused(token)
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
			if change.before != "" {
				from = " from " + change.before
			}
			return fmt.Errorf("server [%s] is healthy, but %w.\n  Its address changed%s to %s, so the others took it out of Raft and in again, "+
				"and autopilot gives it the vote when it is stable. Without it the restart of the next server could lose the quorum. "+
				"See `norca operator autopilot health`, and apply again", t.node.Host, err, from, addr)
		}
	}
	if unread == "" {
		return nil
	}
	// Everybody may read the addresses in Raft. The time of autopilot begins when the new one is there.
	err := r.waitAtLeast(movedTimeout, "in Raft with its new address", func() (bool, string) {
		peers, err := cli.peers()
		if err != nil {
			return false, err.Error()
		}
		return slices.ContainsFunc(peers, func(p string) bool {
			at, _ := raftServer{Address: p}.address()
			return at.String() == addr
		}), "the others have " + strings.Join(peers, ", ")
	})
	if err != nil {
		return fmt.Errorf("server [%s] is healthy, but %w.\n  Without it the restart of the next server could lose the quorum. Apply again", t.node.Host, err)
	}
	r.printf("    [WARN] [%s] %s, and the run cannot read when it has its vote again (%s): waiting %s, as long as autopilot needs by default\n",
		t.node.Host, change.says(), unread, voteUnread)
	if err := sleep(r.abortCtx(), voteUnread); err != nil {
		return fmt.Errorf("server [%s]: waiting for its vote aborted: %w", t.node.Host, err)
	}
	clear(unsure) // the others had that time too
	return r.waitHealthy(t, expectPeers)
}
