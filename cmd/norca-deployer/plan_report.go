// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/engine"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// What plan found on the nodes and in the cluster, as text and as JSON.

// manyLines is from how many equal lines on the text counts them in place of
// writing them all. A region can have ten thousand clients.
const manyLines = 20

// maxNameWidth is the widest column of names; a longer name moves its line only.
const maxNameWidth = 40

// planReading is what a plan that read the nodes knows.
type planReading struct {
	engine.Preview

	notes engine.Notes
	// err ended the reading: an interrupt, or a fault of the local files.
	err error
	// remove is how many nodes the plan takes out of the cluster.
	remove int
	// limitedTo names the nodes of a run with --limit, nil without one.
	limitedTo []string
}

// newPlanReading completes what the engine read: one of nodes, those of the plan or of --limit,
// that it says nothing about was not compared. report are the nodes with their state from
// earlier applies.
func newPlanReading(nodes, report []engine.NodeStatus, preview engine.Preview, notes engine.Notes, err error) *planReading {
	read := map[string]bool{}
	for i := range preview.Nodes {
		read[preview.Nodes[i].Key] = true
	}
	for _, n := range nodes {
		if !read[n.Key] {
			preview.Nodes = append(preview.Nodes, engine.NodePlan{Key: n.Key, Host: n.Host, Role: n.Role, Error: "not compared"})
		}
	}
	res := &planReading{Preview: preview, notes: notes, err: err}
	for _, n := range report {
		if n.Remove {
			res.remove++
		}
	}
	return res
}

// diffLine is a line of the difference of a file: Op is "-", "+" or " ".
type diffLine struct {
	Op   string `json:"op"`
	Text string `json:"text"`
}

// nodeChange is a change of a node. The kinds are those of connector.ChangeKind.
type nodeChange struct {
	Kind      string `json:"kind"`
	What      string `json:"what"`
	Detail    string `json:"detail,omitempty"`
	DependsOn string `json:"depends_on,omitempty"`
	// EveryTime: it runs at each apply, and is no difference.
	EveryTime bool       `json:"every_time,omitempty"`
	Diff      []diffLine `json:"diff,omitempty"`
	// DiffCut: more lines change; --full has them.
	DiffCut bool `json:"diff_cut,omitempty"`
	// Secret: something differs that is not shown, as it is a secret or may be
	// one. Hidden names it, if it has a name.
	Secret bool     `json:"secret,omitempty"`
	Hidden []string `json:"hidden,omitempty"`
}

// readNode is a node of the plan with what changes on it. The changes of a node with an
// error are those that were found before it.
type readNode struct {
	nodeStatus

	Error string `json:"error,omitempty"`
	// Remove: an apply takes the node out of the cluster and removes Norca from it.
	Remove bool `json:"remove,omitempty"`
	// Restart: the agent restarts for Reason. Starts: it does not run now, so it
	// starts.
	Restart bool         `json:"restart"`
	Starts  bool         `json:"starts"`
	Reason  string       `json:"reason,omitempty"`
	Changes []nodeChange `json:"changes"`
}

// clusterChange is a change of the cluster. Its kind is create, update, delete, run
// (at each apply, or a binding that it skips: no difference), unknown (not compared) or refused (an apply
// stops there).
type clusterChange struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Detail string `json:"detail,omitempty"`
}

type hostKey struct {
	Host        string `json:"host"`
	Fingerprint string `json:"fingerprint"`
}

// The results of a plan that read the nodes. With --detailed-exitcode they are the exit
// codes 0, 2 and 3; an incomplete plan is an error.
const (
	resultUnchanged  = "unchanged"
	resultChanges    = "changes"
	resultRefused    = "refused"
	resultIncomplete = "incomplete"
)

// planSummary counts what a plan found. Each node of the plan is in one of the first four
// numbers, and one that leaves the cluster is in the fifth.
type planSummary struct {
	Result string `json:"result"`
	// Complete: the reading came to its end.
	Complete         bool `json:"complete"`
	NodesToChange    int  `json:"nodes_to_change"`
	NodesUnchanged   int  `json:"nodes_unchanged"`
	NodesNotReached  int  `json:"nodes_not_reached"`
	NodesNotCompared int  `json:"nodes_not_compared"`
	NodesToRemove    int  `json:"nodes_to_remove"`
	AgentsToRestart  int  `json:"agents_to_restart"`
	AgentsToStart    int  `json:"agents_to_start"`
	// ClusterToChange and ClusterNotCompared count the changes of the cluster, without
	// the nodes to remove.
	ClusterToChange    int `json:"cluster_to_change"`
	ClusterNotCompared int `json:"cluster_not_compared"`
	Refusals           int `json:"refusals"`
}

// readResult is the JSON output of a plan that read the nodes: that of plan --offline
// with more keys.
type readResult struct {
	planResult

	// LimitedTo names the selected nodes of a run with --limit. Nodes has only them, and
	// ClusterChanges only the files on this machine.
	LimitedTo      []string        `json:"limited_to,omitempty"`
	Nodes          []readNode      `json:"nodes"`
	ClusterChanges []clusterChange `json:"cluster_changes"`
	// Refusals are the reasons for which an apply stops: one of its checks, or a refusal
	// in the cluster. An error at a server is only at its node.
	Refusals    []string  `json:"refusals"`
	Pending     []string  `json:"pending,omitempty"` // made by the first apply
	NewHostKeys []hostKey `json:"new_host_keys,omitempty"`
	Remarks     []string  `json:"remarks,omitempty"` // what is no fault
	// Error is why the reading ended before its end.
	Error   string      `json:"error,omitempty"`
	Summary planSummary `json:"summary"`
}

// nodeClass says which number of the summary a node is in.
type nodeClass int

const (
	nodeUnchanged nodeClass = iota
	nodeToChange
	nodeNotReached
	nodeNotCompared
)

func classOf(n *engine.NodePlan) nodeClass {
	switch {
	case n.NotReached:
		return nodeNotReached
	case n.Error != "":
		return nodeNotCompared
	}
	switch found, unknown := differences(n); {
	case n.Restart || found > 0:
		return nodeToChange
	case unknown > 0:
		return nodeNotCompared
	}
	return nodeUnchanged
}

// differences counts the changes of a node without those of each apply, and what was not
// compared on it.
func differences(n *engine.NodePlan) (found, unknown int) {
	for i := range n.Changes {
		switch c := &n.Changes[i]; {
		case c.EveryTime:
		case c.Kind == string(connector.ChangeUnknown):
			unknown++
		default:
			found++
		}
	}
	return found, unknown
}

// refusals are the reasons for which an apply stops.
func (r *planReading) refusals() []string {
	res := []string{}
	for _, f := range r.notes.Refusals {
		res = append(res, f.Reason)
	}
	for _, c := range r.Cluster {
		if c.Kind == engine.ClusterRefused {
			res = append(res, c.Name+": "+c.Detail)
		}
	}
	return res
}

func (r *planReading) summary() planSummary {
	s := planSummary{Complete: r.err == nil, NodesToRemove: r.remove, Refusals: len(r.refusals())}
	partly := false
	for i := range r.Nodes {
		n := &r.Nodes[i]
		switch classOf(n) {
		case nodeUnchanged:
			s.NodesUnchanged++
		case nodeToChange:
			s.NodesToChange++
		case nodeNotReached:
			s.NodesNotReached++
		case nodeNotCompared:
			s.NodesNotCompared++
		}
		switch {
		case n.Restart && n.Starts:
			s.AgentsToStart++
		case n.Restart:
			s.AgentsToRestart++
		}
		partly = partly || classOf(n) != nodeUnchanged
	}
	for _, c := range r.Cluster {
		if c.Leaves != nil {
			continue
		}
		switch connector.ChangeKind(c.Kind) {
		case connector.ChangeRun, engine.ClusterRefused:
		case connector.ChangeUnknown:
			s.ClusterNotCompared++
		default:
			s.ClusterToChange++
		}
	}
	switch {
	case !s.Complete:
		s.Result = resultIncomplete
	case s.Refusals > 0:
		s.Result = resultRefused
	case partly || s.NodesToRemove+s.ClusterToChange+s.ClusterNotCompared > 0:
		s.Result = resultChanges
	default:
		s.Result = resultUnchanged
	}
	return s
}

// detailedExit is the end of plan --detailed-exitcode. What was not reached or not
// compared counts as a difference: nobody knows that there is nothing to change.
func (r *planReading) detailedExit() error {
	switch r.summary().Result {
	case resultRefused:
		return silentBlocked{errors.New("an apply would stop")}
	case resultChanges:
		return errChangesPending
	}
	return nil
}

// buildReadResult is the document of a plan that read the nodes. report are the nodes with
// their state from earlier applies, in which each node of the plan is.
func buildReadResult(plan *config.DeploymentPlan, report []engine.NodeStatus, r *planReading) readResult {
	res := readResult{planResult: buildPlanResult(plan, report), Nodes: []readNode{}, ClusterChanges: []clusterChange{},
		Refusals: r.refusals(), LimitedTo: r.limitedTo, Summary: r.summary()}
	if r.err != nil {
		res.Error = r.err.Error()
	}
	read := map[string]*engine.NodePlan{}
	for i := range r.Nodes {
		read[r.Nodes[i].Key] = &r.Nodes[i]
	}
	for i, s := range res.planResult.Nodes {
		n := readNode{nodeStatus: s, Remove: report[i].Remove, Changes: []nodeChange{}}
		p := read[s.Key]
		switch {
		case n.Remove:
			// The first change is the node itself, then comes what goes from its machine.
			for _, c := range r.Cluster {
				if c.Leaves != nil && c.Leaves.Key == s.Key {
					n.Error = c.Leaves.Error
					n.Changes = append(n.Changes, nodeChange{Kind: c.Kind, What: c.Name, Detail: c.Detail})
					for i := range c.Leaves.Changes {
						n.Changes = append(n.Changes, changeOf(&c.Leaves.Changes[i]))
					}
				}
			}
		case p != nil:
			n.Error, n.Restart, n.Starts, n.Reason = p.Error, p.Restart, p.Restart && p.Starts, p.Reason
			if p.AddressFrom != "" {
				n.Address, n.AddressFrom, n.AddressBefore = p.Address, p.AddressFrom, p.AddressBefore
			}
			for i := range p.Changes {
				n.Changes = append(n.Changes, changeOf(&p.Changes[i]))
			}
		}
		res.Nodes = append(res.Nodes, n)
	}
	res.planResult.Nodes = nil
	for _, c := range r.Cluster {
		res.ClusterChanges = append(res.ClusterChanges, clusterChange{c.Kind, c.Name, c.Detail})
	}
	for _, p := range r.notes.Pending {
		res.Pending = append(res.Pending, p.What)
	}
	res.Remarks = r.notes.Remarks
	for _, k := range r.notes.NewHostKeys {
		res.NewHostKeys = append(res.NewHostKeys, hostKey(k))
	}
	return res
}

func changeOf(c *engine.PlanChange) nodeChange {
	res := nodeChange{Kind: c.Kind, What: c.What, Detail: c.Detail, DependsOn: c.DependsOn, EveryTime: c.EveryTime,
		DiffCut: c.DiffCut, Secret: c.Secret, Hidden: c.Hidden}
	for _, l := range c.Diff {
		res.Diff = append(res.Diff, diffLine(l))
	}
	return res
}

// writeReadJSON writes the document of a command that reads the nodes, with "<not shown>" as
// it is.
func writeReadJSON(w io.Writer, res any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(res)
}

// planText writes the text of a plan that read the nodes.
type planText struct {
	w io.Writer
	// full: nothing is left out (--full).
	full bool
}

func (p planText) printf(format string, args ...any) { fmt.Fprintf(p.w, format, args...) }

func (p planText) write(r *planReading) {
	p.addresses(r.Nodes)
	p.nodes(r.Nodes)
	p.cluster(r)
	if refused := r.notes.Refusals; len(refused) > 0 {
		p.printf("\nAn apply stops:\n")
		for _, f := range refused {
			p.printf("  ! %s\n", indented(f.Reason, "    "))
		}
	}
	p.hostKeys(r.notes.NewHostKeys)
	if pending := r.notes.Pending; len(pending) > 0 {
		names := make([]string, 0, len(pending))
		for _, v := range pending {
			names = append(names, v.What)
		}
		p.printf("\nMade by the first apply: %s\n", strings.Join(names, ", "))
	}
	if len(r.notes.Remarks) > 0 {
		p.printf("\n")
	}
	for _, remark := range r.notes.Remarks {
		p.printf("Note: %s\n", remark)
	}
	p.printf("\n%s\n", summaryText(r))
}

// addresses shows the address of each node whose plan names a network card: all that changed,
// and without --full only the first ones of the others.
func (p planText) addresses(nodes []engine.NodePlan) {
	var shown []*engine.NodePlan
	left := manyLines
	for i := range nodes {
		if nodes[i].AddressBefore != "" {
			left--
		}
	}
	more := 0
	var names []string
	for i := range nodes {
		n := &nodes[i]
		if n.AddressFrom == "" {
			continue
		}
		if n.AddressBefore == "" && !p.full {
			if left <= 0 {
				more++
				continue
			}
			left--
		}
		shown, names = append(shown, n), append(names, n.Key)
	}
	if len(shown) == 0 {
		return
	}
	width := nameWidth(names)
	p.printf("\nAddresses in the cluster:\n")
	for _, n := range shown {
		line := cmp.Or(n.Address, "not known") + " (" + n.AddressFrom + ")"
		if n.AddressBefore != "" {
			line += ", and " + n.AddressBefore + " before"
			if n.Role == config.RoleMaster {
				line += ": the server lists of all nodes change"
			}
		}
		p.printf("  %s   %s\n", padded(n.Key, width), line)
	}
	if more > 0 {
		p.printf("  ... and %d more (--full shows them)\n", more)
	}
}

// serverStops says once what an error at a server means for an apply.
const serverStops = "  An apply can stop at a server with an error."

// inOneLine says that a node has nothing of its own to tell: no change, or the reading
// ended before it. Many such nodes get one line with their number.
func inOneLine(n *engine.NodePlan) bool {
	return classOf(n) == nodeUnchanged || len(n.Changes) == 0 && (n.Error == "not compared" || n.Error == "not compared: interrupted")
}

func (p planText) nodes(nodes []engine.NodePlan) {
	same := map[string]int{} // nodes by their equal text
	var texts []string
	for i := range nodes {
		if n := &nodes[i]; inOneLine(n) {
			text := nodeText(n)
			if same[text] == 0 {
				texts = append(texts, text)
			}
			same[text]++
		}
	}
	counts := func(n *engine.NodePlan) bool { return inOneLine(n) && same[nodeText(n)] > manyLines }
	var names []string
	for i := range nodes {
		if !counts(&nodes[i]) {
			names = append(names, nodes[i].Key)
		}
	}
	width := nameWidth(names)

	p.printf("\nNodes (%d):\n", len(nodes))
	var always []string
	for i := range nodes {
		n := &nodes[i]
		for _, c := range n.Changes {
			if c.EveryTime && !slices.Contains(always, c.What) {
				always = append(always, c.What)
			}
		}
		if counts(n) {
			continue
		}
		p.printf("  %s   %s\n", padded(n.Key, width), indented(nodeText(n), "    "))
		for j := range n.Changes {
			if !n.Changes[j].EveryTime {
				p.change(&n.Changes[j])
			}
		}
	}
	for _, text := range texts {
		if same[text] > manyLines {
			p.printf("  %d nodes   %s (-o json names them)\n", same[text], text)
		}
	}
	if len(always) > 0 {
		p.printf("  At every apply, without a comparison: %s\n", p.list(always))
	}
	if slices.ContainsFunc(nodes, func(n engine.NodePlan) bool {
		return n.Role == config.RoleMaster && n.Error != "" && !n.NotReached && !inOneLine(&n)
	}) {
		p.printf("%s\n", serverStops)
	}
}

// nodeText is the line of a node after its name.
func nodeText(n *engine.NodePlan) string {
	found, unknown := differences(n)
	if n.Error != "" {
		if found+unknown > 0 {
			return counted(found+unknown, "change") + " found, then " + n.Error
		}
		return n.Error
	}
	changes := "no change"
	if found > 0 {
		changes = counted(found, "change")
	}
	if unknown > 0 {
		changes += ", " + counted(unknown, "part") + " not compared"
	}
	agent, why := "the agent restarts", ": "+n.Reason
	if n.Starts {
		agent, why = "the agent starts", ", as it does not run"
	}
	switch {
	case !n.Restart:
		return changes
	case found == 0:
		return changes + ", but " + agent + why
	}
	return changes + ", " + agent
}

// changeSign is the sign before a change: + something new, ~ something else, - something
// that goes, * something that runs or that each apply does anew, ? what was not compared, ! where an apply stops.
func changeSign(kind string) string {
	switch connector.ChangeKind(kind) {
	case connector.ChangeCreate:
		return "+"
	case connector.ChangeUpdate, connector.ChangeMode:
		return "~"
	case connector.ChangeDelete:
		return "-"
	case connector.ChangeRun:
		return "*"
	case engine.ClusterRefused:
		return "!"
	}
	return "?"
}

func (p planText) change(c *engine.PlanChange) {
	var details []string
	if c.Secret && len(c.Diff) == 0 {
		differs := "content differs"
		if len(c.Hidden) > 0 {
			differs += " in " + p.list(c.Hidden)
		}
		details = append(details, differs)
	}
	if c.Detail != "" {
		details = append(details, c.Detail)
	}
	if c.DependsOn != "" {
		details = append(details, "depends on: "+c.DependsOn)
	}
	if c.Kind == string(connector.ChangeUnknown) {
		details = append(details, "not compared")
	}
	line := "    " + changeSign(c.Kind) + " " + c.What
	if len(details) > 0 {
		line += "   " + strings.Join(details, "; ")
	}
	p.printf("%s\n", line)

	const indent = "        "
	for _, l := range c.Diff {
		p.printf("%s%s  %s\n", indent, l.Op, l.Text)
	}
	if c.DiffCut {
		p.printf("%s... more lines change (--full shows them)\n", indent)
	}
	switch {
	case len(c.Diff) == 0 || !c.Secret:
	case len(c.Hidden) > 0:
		p.printf("%sdiffers too, but is not shown: %s\n", indent, p.list(c.Hidden))
	default:
		p.printf("%ssomething that is not shown differs\n", indent)
	}
}

func (p planText) cluster(r *planReading) {
	p.printf("\nCluster:\n")
	if r.limitedTo != nil {
		p.printf("  left out: an apply with --limit changes nothing in the cluster\n")
	}
	if len(r.Cluster) == 0 && r.limitedTo == nil {
		if r.err != nil {
			p.printf("  not compared\n")
			return
		}
		p.printf("  no change\n")
		return
	}
	names := make([]string, 0, len(r.Cluster))
	for _, c := range r.Cluster {
		names = append(names, c.Name)
	}
	width := nameWidth(names)
	for _, c := range r.Cluster {
		p.printf("  %s\n", strings.TrimRight(changeSign(c.Kind)+" "+padded(c.Name, width)+"   "+c.Detail, " "))
		if p.full && c.Leaves != nil {
			for i := range c.Leaves.Changes {
				p.change(&c.Leaves.Changes[i])
			}
		}
	}
}

func (p planText) hostKeys(keys []engine.NewHostKey) {
	if len(keys) == 0 {
		return
	}
	p.printf("\nNew host keys, which an apply records:\n")
	shown := keys
	if !p.full && len(keys) > manyLines {
		shown = keys[:manyLines]
	}
	for _, k := range shown {
		p.printf("  %s %s\n", k.Host, k.Fingerprint)
	}
	if more := len(keys) - len(shown); more > 0 {
		p.printf("  ... and %d more (--full shows them)\n", more)
	}
}

// list joins names, of which it shows the first ones without --full.
func (p planText) list(names []string) string {
	if p.full || len(names) <= manyLines {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more (--full shows them)", strings.Join(names[:manyLines], ", "), len(names)-manyLines)
}

// summaryText is the last line of the text.
func summaryText(r *planReading) string {
	s := r.summary()
	if s.Result == resultUnchanged {
		switch len(r.limitedTo) {
		case 0:
			return "Plan: nothing to change."
		case 1:
			return "Plan: nothing to change on the selected node."
		}
		return "Plan: nothing to change on the selected nodes."
	}
	var b strings.Builder
	b.WriteString("Plan: ")
	if !s.Complete {
		b.WriteString("not complete, because it was interrupted. Until then: ")
	}
	nodes := "no node to change"
	if s.NodesToChange > 0 {
		nodes = counted(s.NodesToChange, "node") + " to change"
	}
	b.WriteString(nodes)
	if s.NodesToRemove > 0 {
		b.WriteString(", " + counted(s.NodesToRemove, "node") + " to remove")
	}
	if s.NodesNotReached > 0 {
		fmt.Fprintf(&b, ", %d not reached", s.NodesNotReached)
	}
	if s.NodesNotCompared > 0 {
		fmt.Fprintf(&b, ", %d not compared", s.NodesNotCompared)
	}
	b.WriteString(".")
	agents := func(n int, does, do string) {
		switch {
		case n == 1:
			b.WriteString(" The agent of 1 node " + does + ".")
		case n > 1:
			fmt.Fprintf(&b, " The agents of %d nodes %s.", n, do)
		}
	}
	agents(s.AgentsToRestart, "restarts", "restart")
	agents(s.AgentsToStart, "starts", "start")
	if s.ClusterToChange > 0 {
		b.WriteString(" " + counted(s.ClusterToChange, "change") + " in the cluster.")
	}
	switch {
	case s.ClusterNotCompared == 1:
		b.WriteString(" 1 part of the cluster was not compared.")
	case s.ClusterNotCompared > 1:
		fmt.Fprintf(&b, " %d parts of the cluster were not compared.", s.ClusterNotCompared)
	}
	if s.Refusals > 0 {
		b.WriteString(" An apply stops: see ! above.")
	}
	return b.String()
}

// counted is "1 change" or "2 changes".
func counted(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return fmt.Sprintf("%d %s", n, what)
}

// indented moves the further lines of a text to the right.
func indented(text, indent string) string {
	return strings.ReplaceAll(strings.TrimRight(text, "\n"), "\n", "\n"+indent)
}

func nameWidth(names []string) int {
	width := 0
	for _, n := range names {
		width = max(width, utf8.RuneCountInString(n))
	}
	return min(width, maxNameWidth)
}

func padded(name string, width int) string {
	return name + strings.Repeat(" ", max(0, width-utf8.RuneCountInString(name)))
}
