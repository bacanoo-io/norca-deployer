// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The restart of servers whose address changed, on their network card or in the plan. Norca knows a
// server by its address. Until the agent of a server with another address on its card restarts, the
// others do not reach it. After the restart the leader takes it out of Raft and adds it again with the
// new address and without a vote, and autopilot gives it the vote when it was healthy for a while.

// goneTimeout is how long an agent stands still at most until the others gave up its old address
// (leaveOldAddress), and how long it does if nobody can tell. With the default times of Norca each server
// looks at one of the others every 5 seconds. One that does not answer is suspect about 5 seconds later,
// and failed 30 seconds after that. With six servers or more this lasts longer, until four of them found
// it suspect. Three to seven real servers needed 36 to 70 seconds.
var goneTimeout = 2 * time.Minute

// othersThatRun are the servers other than t that can say what they know of it.
func othersThatRun(t *target, masters []*target) []*target {
	return slices.DeleteFunc(slices.Clone(masters), func(o *target) bool { return o == t || !o.wasRunning && !o.settled })
}

// addressesKept are the addresses other than its new one at which the others have t as a server that
// runs. Norca refuses another address for the name of such a server. unread is why the run cannot
// tell, and err a question without an answer, which can come later.
func (r *Runner) addressesKept(t *target, others []*target) (kept []string, unread string, err error) {
	token, unread := r.voteToken()
	if unread != "" {
		return nil, unread, nil
	}
	now, _ := plainAddr(t.node.Address())
	known := false
	for _, o := range others {
		status, out, callErr := o.cli(r, token).api(reads, "GET", membersPath, nil)
		var reply struct {
			Members []struct{ Name, Addr, Status string }
		}
		switch {
		case status == http.StatusForbidden:
			return nil, tokenRefused(token), nil
		case callErr != nil || status != http.StatusOK:
			return nil, "", apiError("members of "+config.NodeKey(o.node), status, out, callErr)
		}
		if err := json.Unmarshal([]byte(out), &reply); err != nil {
			return nil, "", fmt.Errorf("members of %s: %w", config.NodeKey(o.node), err)
		}
		for _, m := range reply.Members {
			if !r.isRaftServer(raftServer{Node: m.Name, Address: net.JoinHostPort(m.Addr, "0")}, t.node) {
				continue
			}
			known = true
			at, _ := plainAddr(m.Addr)
			if m.Status != "failed" && m.Status != "left" && at != now && !slices.Contains(kept, at.String()) {
				kept = append(kept, at.String())
			}
		}
	}
	if !known && t.node.Hostname == "" {
		return nil, "the plan has no hostname of the server", nil
	}
	return kept, "", nil
}

// answersAt says whether the gossip of t can come to its new agent at an address that it had before.
// It cannot if the agent listens at one other address, and the machine has the old one itself: nobody
// listens there. If the run does not know it, it can: the address can lead to the new one, as behind
// NAT.
func (r *Runner) answersAt(t *target, old string) bool {
	bind := r.plan.Network.BindAddress
	if _, card := r.plan.AddressCard(t.node); card && t.node.FoundAddress != "" && bindsAll(bind) || bind == "" {
		bind = t.node.Address() // as the file of the agent has it (GenerateNorcaConfig)
	}
	at, one := plainAddr(bind)
	before, _ := plainAddr(old) // no card has one that is no address
	if !one || at.IsUnspecified() || before == at {
		return true
	}
	have, err := readCards(t.conn, t.isWindows())
	return err != nil || !slices.ContainsFunc(have, func(a cardAddress) bool { return a.addr == before })
}

// startsFirst is what follows for a server whose agent a run left standing still: the marker of its restart
// is there.
const startsFirst = "The next apply starts it before it restarts another server"

// leaveOldAddress makes the others give up the address from before of a server whose agent is about to
// start with another one. As long as something answers for the server there, they keep it and refuse
// the new one, and the server gets no vote with it. That is so when the agent listens on all addresses,
// and when the old address leads to the machine as before. So the agent stands still until each other
// server has it as failed. From then on they take it back only from the server itself, which tells them
// its new address, and they take that one about a minute later.
//
// The marker of the restart is there first: if the run ends here, the next one starts the server before
// it restarts another one. stands says that the agent stands still now, and nothing started it.
func (r *Runner) leaveOldAddress(t *target, masters []*target, lost map[*target]string, change addressChange) (stands bool, err error) {
	others := othersThatRun(t, masters)
	if _, away := lost[t]; away || !change.changed || len(others) == 0 {
		return false, nil // nobody reaches it at the old address, or there is none, or nobody knows it
	}
	kept, unread, err := r.addressesKept(t, others)
	if unread != "" || err != nil {
		before := cmp.Or(change.before, r.addressInLastPlan(t))
		stoppedNow := t.wasRunning || t.openRestart // another one stands still since some time
		if !stoppedNow || r.hasNewAddress(t, others, before) {
			return false, nil
		}
		kept = []string{before}
	}
	if kept = slices.DeleteFunc(kept, func(old string) bool { return !r.answersAt(t, old) }); len(kept) == 0 {
		return false, nil
	}
	if err := r.markRestartPending(t); err != nil {
		return false, fmt.Errorf("node [%s]: %w", t.node.Host, err)
	}
	if t.wasRunning {
		if err := t.serviceManager().Stop(t.conn); err != nil {
			return false, fmt.Errorf("node [%s]: %w. Its agent can stand still now. %s", t.node.Host, err, startsFirst)
		}
	}
	old, moves := "", ""
	if kept[0] != "" {
		old = " (" + strings.Join(kept, ", ") + ")"
	}
	if t.needsClient() {
		moves = ". Norca can move the allocations of its client in that time"
	}
	starts := fmt.Sprintf("when they gave that up, after %.0fs at most", goneTimeout.Seconds())
	if unread != "" {
		starts = fmt.Sprintf("after %.0fs, as the run cannot read when they gave that up (%s)", goneTimeout.Seconds(), unread)
	}
	if isVoter(t.node) && planVoters(masters) < 3 {
		starts += ". The cluster has no leader in that time"
	}
	r.printf("    [%s] its agent stands still: the others would keep its address from before%s. It starts %s%s\n", t.node.Host, old, starts, moves)
	reason := ""
	for deadline := time.Now().Add(goneTimeout); ; {
		if unread == "" {
			if kept, unread, err = r.addressesKept(t, others); unread == "" && err == nil && len(kept) == 0 {
				return true, nil
			}
			if reason = "they have " + strings.Join(kept, ", "); err != nil {
				reason = err.Error()
			}
		}
		if time.Now().After(deadline) {
			break
		}
		if err := sleep(r.abortCtx(), healthPollInterval); err != nil {
			return true, fmt.Errorf("node [%s]: its agent stands still, and waiting for the others to give up its address from before aborted: %w. %s",
				t.node.Host, err, startsFirst)
		}
	}
	if unread == "" {
		r.printf("    [WARN] [%s] the others did not give up its address from before (%s): it starts all the same\n", t.node.Host, reason)
	}
	return true, nil
}

// addressInLastPlan is the address of a server that the plan of its last apply told, "" when nobody
// kept one. The agent had it if that plan named no network card.
func (r *Runner) addressInLastPlan(t *target) string {
	if r.installed == nil || r.installed.Nodes[config.NodeKey(t.node)] == nil {
		return ""
	}
	e := r.installed.Nodes[config.NodeKey(t.node)]
	return cmp.Or(e.Node.ClusterAddress, e.Node.Host)
}

// hasNewAddress says whether the others have a server with its new address, if the run cannot read
// what they know of it. Everybody may read the addresses in Raft, but not whose they are.
func (r *Runner) hasNewAddress(t *target, others []*target, old string) bool {
	now, _ := plainAddr(t.node.Address())
	before, _ := plainAddr(old)
	for _, o := range others {
		peers, err := o.cli(r, "").peers()
		if err != nil {
			continue
		}
		has := func(want netip.Addr) bool {
			return slices.ContainsFunc(peers, func(p string) bool {
				at, ok := raftServer{Address: p}.address()
				return ok && at == want
			})
		}
		return has(now) && (before == now || !has(before)) // an earlier apply can have brought it
	}
	return false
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

// mostMoved says whether the voters without another address are too few for a leader. moved has the
// addresses that the agents of the others still have. The only voter needs nobody.
func mostMoved(masters []*target, moved map[*target]string) bool {
	voters, stay := planVoters(masters), 0
	for _, m := range masters {
		if isVoter(m.node) && moved[m] == "" {
			stay++
		}
	}
	return voters > 1 && stay*2 <= voters
}

// mostMovedText is what happened to moved, and the way back.
func (r *Runner) mostMovedText(moved map[*target]string) (what, back string) {
	for t := range moved {
		if _, card := r.plan.AddressCard(t.node); !card {
			return "most servers have another address in the plan or on their network card than their agents",
				"put the old addresses into the plan and onto the machines, and apply again. " + oneByOne
		}
	}
	return "most servers have another address on their network card than their agents", addressesBack
}

// addressLeft says whether the agent of a server has another address than the one that it gets now, on its
// card or in the plan, and which one that is. A plan that names a card for the first time does not count:
// what the plan had before leads to the machine as ever.
func (r *Runner) addressLeft(n *config.NodeConfig) (before string, left bool) {
	if _, card := r.plan.AddressCard(n); card {
		return r.agentMoved(n)
	}
	before, _ = r.moved(n)
	before = cmp.Or(r.agentAddress(n), before)
	return before, before != "" && !sameAddress(before, n.Address())
}

// sameAddress says whether two texts are the same name, or the same address in any form.
func sameAddress(a, b string) bool {
	x, isAddr := plainAddr(a)
	y, too := plainAddr(b)
	return a == b || isAddr && too && x == y
}

// mostMovedError stops a run when most servers moved and there is no leader. seen is what the servers
// say about that, and until is what the run did not do until now.
func (r *Runner) mostMovedError(masters []*target, moved map[*target]string, seen, until string) error {
	what, back := r.mostMovedText(moved)
	return fmt.Errorf("%s, and %s%s.\n  %s.\n"+
		"  This run does not repair that: %s", what, seen, until, movedServers(masters, moved), back)
}

// checkMovedServers stops a run about servers before its first change when the addresses of most of
// them changed together and there is no leader. The run would restart one that nobody takes back.
func (r *Runner) checkMovedServers(ctx context.Context, all []*target) error {
	servers := slices.DeleteFunc(slices.Clone(all), func(t *target) bool { return !t.isMaster })
	if len(takingPart(servers)) == 0 || slices.ContainsFunc(servers, func(t *target) bool { return t.err != nil }) {
		return nil // it restarts none, or a plan has said the errors of the servers
	}
	if decided, err := r.checkFirstInstall(servers); decided {
		return err
	}
	moved := map[*target]string{}
	for _, t := range servers {
		if before, is := r.addressLeft(t.node); is {
			moved[t] = before
		}
	}
	if !mostMoved(servers, moved) {
		return nil
	}
	if err := r.askRunning(servers); err != nil {
		return err
	}
	running := slices.DeleteFunc(slices.Clone(servers), func(t *target) bool { return !t.wasRunning })
	maps.DeleteFunc(moved, func(t *target, _ string) bool { return !t.wasRunning }) // it starts with the new one
	if !mostMoved(servers, moved) {
		return nil
	}
	said := false
	for deadline := time.Now().Add(voteTimeout); ; { // an election can be on
		answered := false
		for _, t := range running {
			ok, reason := t.cli(r, "").healthy(0)
			if ok {
				return nil // the old addresses still work
			}
			answered = answered || reason == seesNoLeader
		}
		switch {
		case !answered:
			return nil // nobody knows it yet. waitVoters asks again
		case r.reading != nil:
			return r.mostMovedError(servers, moved, noServerSeesLeader,
				" (nothing was changed; this run looked only once and an election can be on, and an apply waits for its end)")
		case time.Now().After(deadline):
			return r.mostMovedError(servers, moved, noServerSeesLeader, " (nothing was changed)")
		case !said:
			said = true
			what, _ := r.mostMovedText(moved)
			r.printf("    Not going on yet: %s, and %s\n", what, noServerSeesLeader)
		}
		if err := sleep(ctx, healthPollInterval); err != nil {
			return interrupted(ctx, "the first change")
		}
	}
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
	if o.openRestart && !o.wasRunning && !o.settled {
		return "\n  An earlier apply stopped before it started its agent. An apply that selects it starts it first"
	}
	text := movedServers(masters, lost)
	if text == "" {
		return ""
	}
	return fmt.Sprintf("\n  %s.\n"+
		"  If the others are not more than half, the cluster has no leader, and this run does not repair that: %s", text, addressesBack)
}

// addressesBack is the way out when the cards of most servers moved, and oneByOne the end of each way.
const (
	addressesBack = "give their network cards the old addresses back and apply again. " + oneByOne
	oneByOne      = "Then change the address of one server at a time, with an apply after each"
)

// movedServers names the servers whose agents have an address from before, "" for none.
func movedServers(masters []*target, moved map[*target]string) string {
	var names []string
	for _, t := range masters {
		if moved[t] != "" {
			names = append(names, fmt.Sprintf("%s (%s, and %s now)", config.NodeKey(t.node), moved[t], t.node.Address()))
		}
	}
	if len(names) == 0 {
		return ""
	}
	return "The agents of these servers still have the addresses from before, so the others do not reach them: " + strings.Join(names, ", ")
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
	switch {
	case before != "" && !sameAddress(before, now):
		return addressChange{changed: true, before: before}
	case t.openRestart && r.addressPending(t.node): // it restarted already, and nobody saw its vote
		return addressChange{changed: true}
	}
	return addressChange{changed: card && before == ""}
}

// restartServer starts the agent of a server, or restarts it. It has its address from the start on, so
// that comes into the list at once: if the card gets the address from before back, the agent has
// to restart again, also when this run stops before it is healthy.
func (r *Runner) restartServer(t *target, masters []*target, lost map[*target]string) (addressChange, error) {
	change := r.addressChange(t)
	stands, err := r.leaveOldAddress(t, masters, lost, change)
	if err != nil {
		return change, err
	}
	if err := t.serviceManager().Restart(t.conn, t.paths); err != nil {
		if stands {
			err = fmt.Errorf("%w. Its agent stands still. %s", err, startsFirst)
		}
		return change, fmt.Errorf("node [%s]: %w", t.node.Host, err)
	}
	if err := r.recordAgentAddress(t); err != nil {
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
