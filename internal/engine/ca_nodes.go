// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The changes of a rotation of the cluster CA that look at the nodes first. The directory can be an
// older copy, for example a backup, and then only the nodes know how far the rotation is. Nothing
// is changed on a node.

// AskUser shows what a command found, and says whether the user wants to go on. Without a question
// the lines are warnings, and the command goes on.
type AskUser func(found []string, question string) bool

var errNotWanted = errors.New("nothing was changed: answer the question with yes, or give --yes")

// caNode is a node of the region with what it has of a rotation. err of the target says that
// nobody could read it.
type caNode struct {
	*target

	key string
	// listed: the node is in the list of installed nodes.
	listed bool
	// hasNextCert: the certificate of the agent is of the next CA.
	hasNextCert bool
	// why is err for the user.
	why string
}

// changeRotation is the frame of a change that looks at the nodes. It has the lock alone from before the
// look until its end, so no apply can make the answer of the nodes an old one. laterPlan: the plan can
// name the CA of a later step than that of the state.
func (r *Runner) changeRotation(laterPlan bool, do func(files caRotationFiles, rot *caRotation) (*CARotationReport, error)) (*CARotationReport, error) {
	files := newCARotationFiles(r.plan, state.New(r.plan, r.vault), false)
	files.laterPlan = laterPlan
	if r.caDisk != nil {
		files.disk = r.caDisk
	}
	switch {
	case !r.plan.Security.TLSEnabled:
		return nil, errNoTLS
	case files.none():
		return nil, errNoCARotation
	}
	unlock, err := files.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	rot, err := files.readEnded()
	switch {
	case err != nil:
		return nil, err
	case rot == nil || rot.ended && !rot.NotBegun: // the last apply finished it
		return nil, errNoCARotation
	case rot.other:
		return nil, files.errOtherCA(rot)
	}
	return do(files, rot)
}

// CancelCARotation gives up the rotation before the next CA signs. The state of the directory can
// be older than the cluster, so it looks for an agent that uses the next CA already. If it cannot
// look, it asks.
func (r *Runner) CancelCARotation(ctx context.Context, ask AskUser) (*CARotationReport, error) {
	return r.changeRotation(false, func(files caRotationFiles, rot *caRotation) (*CARotationReport, error) {
		switch {
		case rot.ended:
			return files.reportCancel(rot)
		case rot.Step == caCancel:
			return nil, fmt.Errorf("the rotation of the cluster CA is given up already (%s), and the next apply ends it: it went %s",
				files.state, rot.describe())
		case !slices.Contains(caStepsAfter[rot.Step], caCancel):
			return nil, fmt.Errorf("the rotation of the cluster CA cannot be cancelled any more: at the step %q the agents have "+
				"certificates of the next CA. It goes %s", rot.Step, rot.describe())
		}
		nodes, lookErr := r.askCANodes(ctx, rot, nil)
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("interrupted (nothing was changed): %w", err)
		}
		var ahead, silent, servers, clients []string // servers and clients: the silent ones
		away := func(n *caNode) {
			silent = append(silent, n.text())
			if n.isMaster {
				servers = append(servers, n.text())
			} else {
				clients = append(clients, n.text())
			}
		}
		seen, known := 0, false
		for _, n := range nodes {
			switch {
			case n.err != nil:
				away(n)
			case n.hasNextCert || n.caLevel >= caNextSigns:
				ahead = append(ahead, n.key)
			case n.caLevel >= caHasOld:
				seen++
				known = known || n.caLevel == caHasBoth
			case n.caLevel == caNoFile && !n.listed: // a new node of the plan
			default:
				away(n)
			}
		}
		if len(ahead) > 0 {
			return nil, fmt.Errorf("the rotation of the cluster CA cannot be cancelled (nothing was changed): agents use the next CA "+
				"already: %s. This directory can be an older copy. If it is all that is left, %s", fewNames(ahead), stepFromNodesHint(files))
		}
		var unknown []string
		var warning []string
		switch {
		case seen == 0:
			unknown = append(unknown, r.nobodyKnows(silent, lookErr))
		default:
			// The next step begins with the servers, so one that is away can be the only one that has it.
			if len(servers) > 0 {
				unknown = append(unknown, "These servers did not say whether they use the next CA: "+fewNames(servers))
			}
			if len(clients) > 0 {
				warning = append(warning, "These clients did not say whether they use the next CA: "+fewNames(clients))
			}
		}
		if others := files.otherRegions(); others != "" {
			unknown = append(unknown, "the nodes of "+others+" are not in this plan, so nobody looked at them")
		}
		question := ""
		if len(unknown) > 0 {
			question = "If an agent there uses the next CA already, the cluster needs this rotation. Cancel it?"
		}
		if lines := slices.Concat(unknown, warning); len(lines) > 0 && !ask(lines, question) {
			return nil, errNotWanted
		}
		if err := files.cancel(rot, known); err != nil {
			return nil, err
		}
		return files.reportCancel(rot)
	})
}

// StepFromNodes writes the step of the nodes into the state, for a directory that is an older copy
// and the only one that is left. It goes only forward: the nodes know no step that begins later.
func (r *Runner) StepFromNodes(ctx context.Context, ask AskUser) (*CARotationReport, error) {
	return r.changeRotation(true, func(files caRotationFiles, rot *caRotation) (*CARotationReport, error) {
		switch {
		case rot.ended || rot.Step == caCancel:
			return nil, fmt.Errorf("the rotation of the cluster CA is given up in this directory (%s), and no step follows. If the nodes "+
				"go on with it, restore certs/ from the backup once more. The key of the next CA is in %s", files.state, files.retired)
		case followingCAStep[rot.Step] == caEnded:
			return nil, fmt.Errorf("the rotation of the cluster CA is at its last step (%q), and no step follows", rot.Step)
		}
		regions, err := files.regionNames()
		if err != nil {
			return nil, err
		}
		nodes, err := r.askCANodes(ctx, rot, nil)
		if err := cmp.Or(ctx.Err(), err); err != nil {
			return nil, fmt.Errorf("the nodes of the region (nothing was changed): %w", err)
		}
		to, found, err := stepOfNodes(rot, nodes)
		if err != nil {
			return nil, fmt.Errorf("cannot take the step from the nodes (nothing was changed): %w%s", err, listOf(found))
		}
		if err := files.canJump(rot, to); err != nil {
			return nil, fmt.Errorf("the rotation cannot go on from the step %q of the nodes (nothing was changed): %w", to, err)
		}
		question := fmt.Sprintf("The state %s has the step %q. Write %q into it?", files.state, rot.Step, to)
		if len(regions) > 1 {
			question = "No other region is looked at. Each one has to apply its plan before the next step. " + question
		}
		if !ask(found, question) {
			return nil, errNotWanted
		}
		if err := files.jump(rot, to); err != nil {
			return nil, err
		}
		return files.report(rot), nil
	})
}

// stepFromNodesHint says how a user goes on with an older copy of the directory.
func stepFromNodesHint(files caRotationFiles) string {
	return "run `norca-deployer pki rotate-ca --step-from-nodes`: it reads the step from the nodes and writes it into " + files.state
}

func listOf(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return "\n - " + strings.Join(lines, "\n - ")
}

// stepOfNodes is the later step that the nodes have, with lines about what they said. Each server
// has to answer, and more than half of all nodes. They can have two steps that follow each other: a
// step begins only when all nodes have the one before, so the cluster is in the middle of the later
// one then.
func stepOfNodes(rot *caRotation, nodes []*caNode) (to caStep, found []string, err error) {
	byLevel := map[caLevel][]string{}
	var silent, silentServers []string
	total := 0
	for _, n := range nodes {
		empty := n.err == nil && n.caLevel == caNoFile
		if empty && !n.listed {
			continue // a new node of the plan
		}
		total++
		if n.err == nil && !empty {
			byLevel[n.caLevel] = append(byLevel[n.caLevel], n.key)
			continue
		}
		silent = append(silent, n.text())
		if n.isMaster {
			silentServers = append(silentServers, n.key)
		}
	}
	answered := total - len(silent)
	var level caLevel
	var all []string // of found, with every node
	for l := caForeign; l <= caHasNext; l++ {
		if len(byLevel[l]) > 0 {
			level = l
			found = append(found, fmt.Sprintf("%s: %s", l.text(), fewNames(byLevel[l])))
			all = append(all, fmt.Sprintf("%s: %s", l.text(), strings.Join(byLevel[l], ", ")))
		}
	}
	before := level - 1
	neighbours := len(byLevel) == 2 && before >= caHasOld && len(byLevel[before]) > 0
	if len(silent) > 0 {
		found = append(found, "no answer: "+fewNames(silent))
	}
	switch {
	case total == 0:
		return "", nil, errors.New("the region has no installed node")
	case len(silentServers) > 0:
		return "", found, fmt.Errorf("every server has to answer, and these did not: %s. If one of them is gone for good, put it into "+
			"inventory.decommission with unreachable: true", fewNames(silentServers))
	case 2*answered <= total:
		return "", found, fmt.Errorf("only %d of %d nodes answered, and it needs more than half", answered, total)
	case len(byLevel) > 1 && !neighbours:
		return "", all, errors.New("the nodes have different CAs, and not those of two steps that follow each other")
	case level == caForeign:
		return "", found, fmt.Errorf("the nodes have another CA than the two of this rotation, which goes %s", rot.describe())
	case level <= rot.Step.level():
		return "", found, fmt.Errorf("the nodes have no later step than the state (%q)", rot.Step)
	}
	for _, s := range []caStep{caTrust, caIssue, caDrop} {
		if s.level() == level {
			to = s
		}
	}
	if neighbours {
		found = append(found, fmt.Sprintf("so the step %q has begun, and it is not on all nodes. The next apply brings it to the others", to))
	}
	return to, found, nil
}

// text says in a word what the CA file of a node has.
func (l caLevel) text() string {
	switch l {
	case caHasOld:
		return "only the old CA"
	case caHasBoth:
		return fmt.Sprintf("both CAs, and the old one signs (step %q)", caTrust)
	case caNextSigns:
		return fmt.Sprintf("both CAs, and the next one signs (step %q)", caIssue)
	case caHasNext:
		return fmt.Sprintf("only the next CA (step %q)", caDrop)
	}
	return "another CA"
}

// text names a node that did not say what it has.
func (n *caNode) text() string {
	switch {
	case n.err != nil:
		return n.key + " (" + n.why + ")"
	case n.caLevel == caNoFile:
		return n.key + " (it has no CA file)"
	}
	return n.key + " (it has another CA)"
}

// nobodyKnows says why the nodes of the region did not tell whether they know the next CA.
func (r *Runner) nobodyKnows(silent []string, err error) string {
	what := fmt.Sprintf("no node of the region %q says which CA it has", r.plan.Metadata.Region)
	switch {
	case err != nil:
		return fmt.Sprintf("%s: %v", what, err)
	case len(silent) > 0:
		return what + ": " + fewNames(silent)
	}
	return what + ": no apply installed one"
}

// otherRegions names the regions of the directory without the one of the plan, "" when there is
// none.
func (f caRotationFiles) otherRegions() string {
	names, err := f.regionNames()
	if err != nil {
		return "a region whose list nobody can read (" + err.Error() + ")"
	}
	names = slices.DeleteFunc(names, func(name string) bool { return name == f.region })
	switch len(names) {
	case 0:
		return ""
	case 1:
		return "the region " + names[0]
	}
	return "the regions " + strings.Join(names, ", ")
}

// askCANodes reads the CA files and the certificates of the nodes in the plan and in the list of
// installed nodes, as an older list can lack some. A node that is gone for good by the plan is left
// out. more, if it is not nil, can ask the nodes something else while they are connected.
func (r *Runner) askCANodes(ctx context.Context, rot *caRotation, more func(ctx context.Context, all []*target)) ([]*caNode, error) {
	if err := r.openReadOnly(ctx); err != nil {
		return nil, err
	}
	defer r.closeReadOnly()
	r.reading.limit = statusLimit
	inst, err := r.store.LoadInstalled(r.plan.Metadata.Region)
	if err != nil {
		return nil, err
	}
	r.installed = inst
	if r.decom, _, err = resolveDecommission(r.plan, inst); err != nil {
		return nil, err
	}
	r.noteLogins(r.reading.ctx)

	gone := map[string]bool{}
	for _, d := range r.decom {
		gone[config.NodeKey(&d.NodeConfig)] = d.Unreachable
	}
	var nodes []*caNode
	there := map[string]bool{}
	add := func(t *target) {
		key := config.NodeKey(t.node)
		if !there[key] && !gone[key] {
			nodes = append(nodes, &caNode{target: t, key: key, listed: inst.Nodes[key] != nil})
		}
		there[key] = true
	}
	for _, t := range slices.Concat(r.targets(r.plan.Inventory.Masters, true), r.targets(r.plan.Inventory.Clients, false)) {
		add(t)
	}
	for _, key := range inst.Keys() {
		e := inst.Nodes[key]
		add(r.target(&e.Node, e.Role == config.RoleMaster))
	}

	ts := make([]*target, 0, len(nodes))
	of := make(map[*target]*caNode, len(nodes))
	for _, n := range nodes {
		ts, of[n.target] = append(ts, n.target), n
	}
	r.openBastions(r.reading.ctx)
	r.eachForwardedLast(ts, func(t *target) {
		if t.err = r.reading.ctx.Err(); t.err == nil {
			t.err = r.askCANode(of[t], rot)
		}
	})
	out := r.redactor()
	for _, n := range nodes {
		if n.err != nil {
			n.why = cut(out.text(n.err.Error()), maxText)
		}
	}
	if more != nil {
		more(r.reading.ctx, ts)
	}
	return nodes, nil
}

func (r *Runner) askCANode(n *caNode, rot *caRotation) error {
	if err := r.openTarget(n.target); err != nil {
		return err
	}
	certs, err := nodeCAs(n.conn, caPath(n.target))
	if err != nil {
		return err
	}
	n.cas, n.caLevel = certs, rot.levelOf(certs)
	path, _ := n.nodeCertPaths()
	exists, err := n.conn.FileExists(path)
	if err != nil {
		return err
	}
	if exists {
		cert, err := nodeCertificate(n.target)
		if err != nil && !errors.Is(err, errNoCertificate) {
			return err
		}
		n.hasNextCert = cert != nil && cert.CheckSignatureFrom(rot.next) == nil
		if cert != nil {
			n.certEnd = cert.NotAfter
		}
	}
	return connector.Answers(n.conn) // a connection that broke can look like a file that is not there
}
