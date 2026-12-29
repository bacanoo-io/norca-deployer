// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sync/atomic"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// checksWithoutSilent are the checks before the first change for a run that is about clients
// only. A server that does not answer is no reason to stop it, if leaveSilent says so.
func (r *Runner) checksWithoutSilent(masters, all []*target, checks []func() error) []func() error {
	for i, check := range checks {
		checks[i] = func() error { return r.withoutSilent(masters, check) }
	}
	// Some checks take no answer for "not known", and the last one can take minutes. So the servers
	// are asked once more. One that said its release and is gone now is like one that never did.
	return append(checks, func() error {
		if _, refused := r.leaveSilent(masters); refused != nil {
			return refused
		}
		if !slices.ContainsFunc(masters, func(t *target) bool { return t.silent && !t.unknownRelease }) {
			return nil
		}
		return r.withoutSilent(masters, func() error { return r.checkLimited(all) })
	})
}

// withoutSilent is a check of a run about clients. When it fails, a server that stopped to answer
// may be the reason: then the check comes again without that server, if the run can go on.
func (r *Runner) withoutSilent(masters []*target, check func() error) error {
	for {
		err := check()
		if err == nil {
			return nil
		}
		// Each round finds another server, so there is an end.
		found, refused := r.leaveSilent(masters)
		if refused != nil {
			return refused
		}
		if !found {
			return err
		}
	}
}

// leaveSilent finds the servers that do not answer, and decides whether a run about clients goes
// on without them: most servers of the plan must answer, and one of them must know a leader. So a
// broken server does not hinder the repair of a client, and a run on a cluster that does not work
// stops. found says that there is one which nobody knew of before.
func (r *Runner) leaveSilent(masters []*target) (found bool, refused error) {
	r.eachNode(masters, func(t *target) {
		if t.silent || t.conn == nil || connector.Silent(t.err) {
			return
		}
		if err := connector.Answers(t.conn); connector.Silent(err) {
			t.err = err
		}
	})
	var added, answering []*target
	for _, t := range masters {
		switch {
		case t.err == nil:
			answering = append(answering, t)
		case !t.silent && connector.Silent(t.err):
			t.silent = true
			added = append(added, t)
		}
	}
	if len(added) == 0 {
		return false, nil
	}
	answer := "answer"
	if len(answering) == 1 {
		answer = "answers"
	}
	count := fmt.Sprintf("%d of %d servers %s", len(answering), len(masters), answer)
	switch {
	case 2*len(answering) <= len(masters):
	case !r.leaderKnown(answering):
		count = "no server that answers knows a leader"
	default:
		for _, t := range added {
			r.printf("    [WARN] the server %s does not answer, and the run goes on without it, as %s and the cluster has a leader: %v\n",
				config.NodeKey(t.node), count, t.err)
		}
		return true, nil
	}
	return true, r.silentRefusal(masters, count)
}

// silentRefusal is the error of a run about clients that cannot go on without the servers that do
// not answer.
func (r *Runner) silentRefusal(masters []*target, why string) error {
	return fmt.Errorf("%w\n  A run about clients goes on without a server that does not answer, if most servers of the plan answer and one of them knows a leader. Here %s",
		r.unreadServers(collect(masters)), why)
}

// leaderKnown asks servers for the leader of the cluster. The answer of one is enough.
func (r *Runner) leaderKnown(servers []*target) bool {
	var known atomic.Bool
	r.eachNode(servers, func(t *target) {
		status, body, err := t.cli(r, "").api(reads, http.MethodGet, "/v1/status/leader", nil)
		var leader string
		if err == nil && status == http.StatusOK && json.Unmarshal([]byte(body), &leader) == nil && leader != "" {
			known.Store(true)
		}
	})
	return known.Load()
}

// silentServers are the servers that a run about clients goes on without.
func silentServers(all []*target) []string {
	var names []string
	for _, t := range all {
		if t.silent {
			names = append(names, config.NodeKey(t.node))
		}
	}
	return names
}

// answeringMasters are the servers without the silent ones.
func answeringMasters(masters []*target) []*target {
	return slices.DeleteFunc(slices.Clone(masters), func(t *target) bool { return t.silent })
}
