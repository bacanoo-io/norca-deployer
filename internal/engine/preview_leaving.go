// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The nodes that the plan decommissions, in a run that only reads. An apply connects each
// of them when its turn comes, after the nodes of the plan, and stops at the first one that
// does not answer.

// leavingTargets are these nodes in the order of an apply.
func (r *Runner) leavingTargets() []*target {
	var res []*target
	for _, d := range leavingOrder(nil, r.decom) {
		res = append(res, leavingTarget(d))
	}
	return res
}

func leavingTarget(d *config.DecommissionNode) *target {
	return &target{node: &d.NodeConfig, isMaster: d.Role == config.RoleMaster, leaves: d}
}

// openLeaving connects a node that leaves as the decommission does.
func (r *Runner) openLeaving(t *target) {
	n, err := r.openDecommissioned(t.leaves)
	if err != nil {
		t.stops, t.err = err, cmp.Or(errors.Unwrap(err), err)
		return
	}
	if n != nil {
		t.machine, t.conn, t.facts, t.drivers, t.paths = n, n.conn, n.facts, n.drivers, n.paths
	}
}

// readLeaving records what the decommission removes from the machine.
func (r *Runner) readLeaving(t *target) error {
	if !t.machine.uninstalls() {
		return nil
	}
	err := r.removeNorca(t.machine, t.leaves)
	if lost := connector.Answers(t.conn); lost != nil {
		t.lost = true
		err = cmp.Or(err, lost)
	}
	return err
}

// leavingChanges are the lines of these nodes. c.leaving gets what goes from each machine.
// answer is the one of connect.
func (c *clusterRead) leavingChanges(answer error) {
	byName := c.leavingByName()
	if len(byName)+len(c.reading.leaving) == 0 {
		return
	}
	noToken, certain := c.leavingToken(answer)
	gone, unread := c.goneTargets(byName, cmp.Or(noToken, answer))
	leaving := slices.Concat(gone, c.reading.leaving)
	slices.SortStableFunc(leaving, func(a, b *target) int { return cmp.Compare(roleOf(a.isMaster), roleOf(b.isMaster)) })
	c.leaving = c.draftPlans(leaving)
	var done []string
	for i, t := range leaving {
		c.leaving[i].Key = leavingKey(c.installed, t.leaves)
		name := cmp.Or(t.leaves.Hostname, t.leaves.Host)
		stops := t.stops
		if cmp.Or(stops, unread[t]) == nil && !t.lost {
			stops, unread[t] = c.identified(t, answer)
		}
		if certain && c.stopped == "" {
			stops = noToken // asked before the first node
		}
		switch {
		case stops != nil:
			c.refused("node "+name, c.leavingStop(stops, done))
		case noToken != nil && !certain:
			c.unknown("node "+name, noToken)
		case unread[t] != nil:
			c.unknown("node "+name, unread[t])
		default:
			c.add(connector.ChangeDelete, "node "+name, leavingText(t.leaves, &c.leaving[i]))
			done = append(done, name)
		}
	}
}

// identified asks the agent of t which node it is, as an apply does before it changes anything for
// the node (identify). unread is why nobody knows what it would say. answer is the one of connect.
func (c *clusterRead) identified(t *target, answer error) (stops, unread error) {
	switch api, ok := c.client.(remoteAPI); {
	case nameless(c.installed, t.leaves) == "":
		return nil, nil
	case answer != nil || !ok:
		return nil, cmp.Or(answer, errors.New("the servers were not asked"))
	default:
		stops = c.identify(t.machine, t.leaves, api.cli.token, func(path string, v any) error { return c.need(path, rightNodes, v) })
	}
	if isRightError(stops) {
		return nil, stops
	}
	return stops, nil
}

// goneTargets are the nodes of the entries byName that the cluster has, as findByName tells an
// apply. The ones at which it stops are first, as it looks for all of them before the first
// node goes. unread says why nobody knows whether the cluster has one. answer is why the
// cluster cannot be asked, if so.
func (c *clusterRead) goneTargets(byName []*config.DecommissionNode, answer error) (res []*target, unread map[*target]error) {
	unread = map[*target]error{}
	if len(byName) == 0 {
		return nil, unread
	}
	var raft raftConfiguration
	if answer == nil {
		answer = c.need(raftConfigurationPath, rightOperator, &raft)
	}
	var stops []*target
	for _, d := range byName {
		var nodes []clientNode // of this name: all nodes of a large region would not come in time
		err := answer
		if err == nil {
			err = c.need(nodesPath+"?"+url.Values{"filter": {fmt.Sprintf("Name == %q", d.Hostname)}}.Encode(), rightNodes, &nodes)
		}
		if err != nil {
			t := leavingTarget(d)
			unread[t] = err
			res = append(res, t)
			continue
		}
		_, ids := nodesNamed(nodes, d.Hostname)
		switch found, err := inCluster(d, len(c.peersOf(raft, d, c.member(d))) > 0, len(ids) > 0); {
		case err != nil:
			t := leavingTarget(d)
			t.stops = err
			stops = append(stops, t)
		case found != nil:
			res = append(res, leavingTarget(found))
		}
	}
	return slices.Concat(stops, res), unread
}

// need is get for what every cluster has.
func (c *clusterRead) need(path, right string, v any) error {
	ok, err := c.get(path, right, v)
	if err == nil && !ok {
		err = fmt.Errorf("the servers do not know %s", path)
	}
	return err
}

// leavingStop is why an apply stops at a node that leaves, with what it did until then:
// done are the nodes that it took out before. Nothing is said of an apply that stops
// before, at another node or before its first change.
func (c *clusterRead) leavingStop(stops error, done []string) error {
	why := strings.ReplaceAll(stops.Error(), "\n  ", ". ")
	if c.stopped == "" && len(c.Notes().Refusals) == 0 {
		why += "; the nodes of the plan are done by then"
		if len(done) > 0 {
			why += ", and so is the decommission of " + strings.Join(done, ", ")
		}
	}
	return errors.New(why)
}

// leavingToken is nil when the deployer has the management token that a decommission needs,
// which is never the one that the user gave. certain says that the apply gets none: only
// the servers know whether it can still make one. If they refused a token, it is the stored
// one unless the user gave another.
func (c *clusterRead) leavingToken(answer error) (missing error, certain bool) {
	acl := c.plan.Security.ACL
	if acl == nil || !acl.Enabled {
		return nil, false
	}
	switch token, ok, err := c.store.ReadSecret(c.plan.ResolveLocalPath(acl.ManagementTokenOutput)); {
	case err != nil:
		return fmt.Errorf("the management token: %w", err), false
	case ok && token != "" && errors.Is(answer, errTokenRefused) && !c.given:
		return answer, false
	case ok && token != "":
		return nil, false
	case acl.AutoBootstrap:
		return fmt.Errorf("%w, and an apply makes one only if nobody bootstrapped the ACLs of the cluster before", needsToken(acl)), false
	}
	return needsToken(acl), true
}

// leavingText says in short what an apply does with a node that leaves and its machine.
func leavingText(d *config.DecommissionNode, n *nodeDraft) string {
	const does = "the apply decommissions it"
	switch {
	case d.Unreachable:
		return "the apply takes it out of the cluster, and leaves the machine as it is (unreachable: true)"
	case n.Error != "":
		_, why, _ := strings.Cut(n.Error, ": ")
		return does + "; what goes from the machine is " + notCompared + why
	}
	files := 0
	for _, ch := range n.changes {
		if ch.change.Kind == connector.ChangeDelete {
			files++
		}
	}
	if files == 0 {
		return does + "; the machine has no file of Norca"
	}
	text := fmt.Sprintf("%s and removes Norca from the machine (files and directories: %d); its data, logs and applications ", does, files)
	switch windows := strings.EqualFold(d.Platform, "windows"); {
	case windows && d.PurgeData:
		return text + "go too"
	case windows:
		return text + "stay"
	case d.PurgeData:
		return text + "go too, and its firewall rules stay"
	}
	return text + "stay, and so do its firewall rules"
}
