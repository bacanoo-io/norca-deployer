// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// preview is the connection of a plan, nil in an apply.
func (t *target) preview() *connector.PreviewConn {
	p, _ := t.conn.(*connector.PreviewConn)
	return p
}

// NodePlan is what an apply would do on a node.
type NodePlan struct {
	// Key is the name of the node in the plan (config.NodeKey), Role is master
	// or client.
	Key, Host, Role string
	// Error says that the node was not reached, or why it could not be compared
	// to the end. Changes has what was found until then, and says nothing about
	// the rest; Restart is not known.
	Error string
	// Restart: the agent restarts, or starts, for Reason.
	Restart bool
	Reason  string
	Changes []PlanChange
}

// PlanChange is one change of a node. It has no secret: what of a file cannot be
// told apart from one is not shown.
type PlanChange struct {
	// Kind is a connector.ChangeKind.
	Kind string
	// What is the path of a file or a directory, or what runs.
	What string
	// Detail says more: the reason of a new certificate, another mode.
	Detail string
	// DependsOn names the earlier change that decides about this one, so that
	// nobody can know it yet.
	DependsOn string
	// EveryTime: it runs at each apply, and is no difference.
	EveryTime bool
	// Diff are the lines of an updated file that change. It is nil for a file that
	// is new or goes, one that is no text, and one that may be a secret as a whole.
	Diff []DiffLine
	// DiffCut: more lines change than those of Diff (Runner.FullDiff).
	DiffCut bool
	// Secret: the content differs in something that is not shown, as it is a
	// secret or may be one. Hidden names it, if it has a name.
	Secret bool
	Hidden []string
}

// PreviewNodes says what an apply would do on each node of the plan, and changes
// nothing: not on a node, and not in the directory of the plan. Notes has what
// it found out beside that, with the reasons for which an apply would refuse. A
// runner does this once.
//
// A node with an error is in its NodePlan. The error of PreviewNodes is one of the
// local files, or the end of ctx; what was read until then is returned too.
func (r *Runner) PreviewNodes(ctx context.Context) ([]NodePlan, error) {
	defer r.closeReadOnly()
	masters, clients, err := r.readNodes(ctx)
	if r.reading == nil {
		return nil, err
	}
	res := r.nodePlans(slices.Concat(masters, clients))
	if err == nil && r.reading.ctx.Err() != nil {
		err = fmt.Errorf("interrupted: %w", r.reading.ctx.Err())
	}
	return res, r.redactor().err(err)
}

// nodePlans are the plans of nodes that were read, without a secret.
func (r *Runner) nodePlans(ts []*target) []NodePlan {
	out := r.redactor()
	var res []NodePlan
	for _, t := range ts {
		n := r.nodePlan(t, out)
		n.Error, n.Reason = out.text(n.Error), out.text(n.Reason)
		res = append(res, n)
	}
	return res
}

// nodePlan is the plan of a node that was read.
func (r *Runner) nodePlan(t *target, out *redactor) NodePlan {
	res := NodePlan{Key: config.NodeKey(t.node), Host: t.node.Host, Role: roleOf(t.isMaster)}
	end := r.reading.ctx.Err()
	switch {
	case !t.compared && end != nil && (t.err == nil || errors.Is(t.err, end)):
		res.Error = "not compared: interrupted"
		return res
	case !r.reading.reached[t.node]:
		res.Error = "not reached: " + t.err.Error()
		return res
	case t.err != nil:
		res.Error = "not compared: " + t.err.Error()
	default:
		res.Restart, res.Reason = r.needsRestart(t), r.restartReason(t)
	}
	if p := t.preview(); p != nil && !t.lost {
		for _, c := range p.Changes() {
			res.Changes = append(res.Changes, r.planChange(t, c, out))
		}
	}
	return res
}

// restartReason says why the agent of a node restarts, "" when it does not.
func (r *Runner) restartReason(t *target) string {
	switch {
	case !t.wasRunning:
		return "the agent does not run"
	case t.changed:
		return strings.Join(t.reasons, ", ")
	case r.ForceRestart:
		return "every agent restarts (--force-restart)"
	}
	return ""
}

// planChange is what a user sees of a change, with the difference of a file as far
// as it is no secret.
func (r *Runner) planChange(t *target, c connector.NodeChange, out *redactor) PlanChange {
	res := PlanChange{Kind: string(c.Kind), What: out.title(c.What), Detail: out.title(c.Detail), DependsOn: out.title(c.DependsOn), EveryTime: c.EveryTime}
	if c.Kind == connector.ChangeMode {
		res.Detail = fmt.Sprintf("mode %04o becomes %04o", connector.ChmodBits(c.BeforeMode), connector.ChmodBits(c.AfterMode))
	}
	// A change with a detail has a mark as its content.
	if c.Kind != connector.ChangeUpdate || c.Detail != "" || c.Before == nil || c.After == nil || !isText(c.Before) || !isText(c.After) {
		return res
	}
	before, after, hidden, ok := t.shownTexts(c)
	if !ok {
		res.Secret = true
		return res
	}
	limit := maxDiffLines
	if r.FullDiff {
		limit = 0
	}
	res.Diff, res.DiffCut = lineDiff(out.lines(before), out.lines(after), 0, limit)
	res.Hidden = hidden
	res.Secret = len(hidden) > 0 || slices.ContainsFunc(res.Diff, func(l DiffLine) bool { return strings.Contains(l.Text, notShown) }) ||
		len(res.Diff) == 0
	return res
}

// packageChangeRe finds the changes that the package managers tell of
// (internal/platform/packages): "package NAME 1.0 is installed", "package
// NAME 1.0 becomes 1.1" and "package NAME 1.0 may change, ...".
var packageChangeRe = regexp.MustCompile(`^package (\S+) (?:.* )?(is installed|becomes|may change)\b`)

// pendingPackage returns the recorded change of a package of names that the run
// installs, "" for none. What the package brings is not on the node yet, so a
// preview cannot look at it. With versions a package counts too that is there
// and gets another version.
func pendingPackage(p *connector.PreviewConn, versions bool, names ...string) string {
	if p == nil {
		return ""
	}
	for _, c := range p.Changes() {
		m := packageChangeRe.FindStringSubmatch(c.What)
		if m != nil && slices.Contains(names, m[1]) && (versions || m[2] == "is installed") {
			return c.What
		}
	}
	return ""
}

// pendingAny returns what the run does before that can bring anything to the
// node: new packages, and scripts that are new or changed.
func pendingAny(p *connector.PreviewConn) string {
	var found []string
	for _, c := range p.Changes() {
		m := packageChangeRe.FindStringSubmatch(c.What)
		script := c.Kind == connector.ChangeRun && !c.EveryTime && strings.HasPrefix(c.What, "script ")
		if script || m != nil && m[2] == "is installed" {
			found = append(found, c.What)
		}
	}
	if len(found) > 1 {
		return "the packages and scripts before it"
	}
	return strings.Join(found, "")
}

// dependsOn records something that a preview cannot compare, because an earlier
// change of the run decides it.
func dependsOn(p *connector.PreviewConn, what, on string) {
	p.Record(connector.NodeChange{Kind: connector.ChangeRun, What: what, DependsOn: on})
}

// leftOpen says whether something that a node lacks can come with what the run
// does before. Then a preview records it with now, what is wrong today, and it is
// no error. The caller asks only for an error that this can cure. A node that
// does not answer is one that stays.
func (t *target) leftOpen(what, now string) bool {
	p := t.preview()
	if p == nil {
		return false
	}
	on := pendingAny(p)
	if on == "" {
		return false
	}
	if _, err := connector.Holds(p, ":"); err != nil {
		return false
	}
	dependsOn(p, what+" (now: "+now+")", on)
	return true
}
