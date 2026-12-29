// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"errors"
	"fmt"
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
	for _, d := range leavingOrder(r.decom) {
		res = append(res, &target{node: &d.NodeConfig, isMaster: d.Role == config.RoleMaster, leaves: d})
	}
	return res
}

// openLeaving connects a node that leaves as the decommission does.
func (r *Runner) openLeaving(t *target) {
	n, err := r.openDecommissioned(t.leaves)
	if err != nil {
		t.stops, t.err = err, cmp.Or(errors.Unwrap(err), err)
		return
	}
	if n != nil {
		t.conn, t.facts, t.drivers, t.paths = n.conn, n.facts, n.drivers, n.paths
	}
}

// readLeaving records what the decommission removes from the machine.
func (r *Runner) readLeaving(t *target) error {
	if t.leaves.Unreachable {
		return nil
	}
	err := r.removeNorca(&decomNode{t.conn, t.facts, t.drivers, t.paths}, t.leaves)
	if lost := connector.Answers(t.conn); lost != nil {
		t.lost = true
		err = cmp.Or(err, lost)
	}
	return err
}

// leavingChanges are the lines of these nodes. c.leaving gets what goes from each machine.
func (c *clusterRead) leavingChanges() {
	c.leaving = c.draftPlans(c.reading.leaving)
	var done []string
	for i, t := range c.reading.leaving {
		c.leaving[i].Key = leavingKey(c.installed, t.leaves)
		name := cmp.Or(t.leaves.Hostname, t.leaves.Host)
		if t.stops == nil {
			c.add(connector.ChangeDelete, "node "+name, leavingText(t.leaves, &c.leaving[i]))
		} else {
			why := strings.ReplaceAll(t.stops.Error(), "\n  ", ". ") + "; the nodes of the plan are done by then"
			if len(done) > 0 {
				why += ", and so is the decommission of " + strings.Join(done, ", ")
			}
			c.refused("node "+name, errors.New(why))
		}
		done = append(done, name)
	}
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
		return text + "go too, and its firewall rules and their record stay"
	}
	return text + "stay, and so do its firewall rules and their record"
}
