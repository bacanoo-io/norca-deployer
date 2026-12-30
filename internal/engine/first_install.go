// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The servers of a first installation whose plan gave them addresses at which they do not reach each other
// never have a leader, so a rolling restart cannot correct them: it waits for a leader before each stop.
// They have nothing to lose, and start together as a new cluster.

// checkFirstInstall decides about servers that no apply saw healthy, and that run. If all of them say that they
// belong to no cluster, restartMasters stops them first (startsAnew). If one cannot say that, or the run may
// not start a cluster, it stops when the agents have other addresses than they get now. decided is false if
// there is nothing of that, and the usual checks go on.
func (r *Runner) checkFirstInstall(servers []*target) (decided bool, err error) {
	began := func(t *target) bool { return r.installed != nil && r.installed.Nodes[config.NodeKey(t.node)] != nil }
	if !slices.ContainsFunc(servers, began) || len(r.stoppedServers(servers)) > 0 || r.checkNoServerReplacement("", "") != nil {
		return false, nil // no apply was here, or the servers are of a cluster that had a leader, or join one
	}
	if err := r.askRunning(servers); err != nil {
		return true, err
	}
	running := slices.DeleteFunc(slices.Clone(servers), func(t *target) bool { return !t.wasRunning })
	free, belongs := r.outsideClusters(running)
	if free == 0 || belongs {
		return false, nil
	}
	if r.Selection == nil && free == len(servers) {
		r.startsAnew = true
		r.printf("    [WARN] %s run, and none of them belongs to a cluster: the apply stops their agents and starts them together as a new cluster\n",
			strings.Join(targetNames(servers), ", "))
		return true, nil
	}
	var left []string
	for _, t := range running {
		if before, is := r.addressLeft(t.node); is {
			left = append(left, fmt.Sprintf("%s (%s, and %s now)", config.NodeKey(t.node), before, t.node.Address()))
		}
	}
	if len(left) == 0 {
		return false, nil
	}
	again := ""
	if r.Selection != nil {
		again = " without --limit"
	}
	return true, errors.New("these servers never had a leader, and their agents have other addresses than the plan: " + strings.Join(left, ", ") +
		" (nothing was changed).\n  Stop the agents on " + strings.Join(targetNames(running), ", ") + " and apply again" + again +
		": all servers start together with the right addresses")
}

// outsideClusters asks servers that run whether they belong to a cluster. free is how many say no, and
// belongs says that one says yes.
func (r *Runner) outsideClusters(running []*target) (free int, belongs bool) {
	in, errs := make([]bool, len(running)), make([]error, len(running))
	r.eachNode(running, func(t *target) {
		i := slices.Index(running, t)
		in[i], errs[i] = r.belongsToCluster(t)
	})
	for i := range running {
		if errs[i] == nil && !in[i] {
			free++
		}
	}
	return free, slices.Contains(in, true)
}

// stopFirstInstall stops the servers of checkFirstInstall, so that they are a new cluster for restartMasters. It
// asks them once more, as they can have made a cluster in the meantime.
func (r *Runner) stopFirstInstall(masters []*target) error {
	if !r.startsAnew {
		return nil
	}
	if free, _ := r.outsideClusters(masters); free < len(masters) {
		return nil
	}
	for _, t := range masters {
		r.printf("    [%s] stopping its agent for the start of all servers together\n", t.node.Host)
		if err := t.serviceManager().Stop(t.conn); err != nil {
			return fmt.Errorf("node [%s]: %w. The agents of some servers can stand still now. Apply again", t.node.Host, err)
		}
		t.wasRunning = false
	}
	return nil
}

func targetNames(ts []*target) []string {
	names := make([]string, len(ts))
	for i, t := range ts {
		names[i] = config.NodeKey(t.node)
	}
	return names
}
