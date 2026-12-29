// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// PhaseNodes is the phase of the log entry of a check of the nodes (DaemonConfig.NodeCheck),
// and TriggerNodes the trigger of all entries about it.
const (
	PhaseNodes   = "NODES"
	TriggerNodes = "node-check"
)

// The limits of what an entry and an event of the nodes say: a region can have ten
// thousand of them.
const (
	maxNodesNamed   = 20
	maxChangesNamed = 5
	maxChangeBytes  = 200
	maxReasonBytes  = 500
)

// NodeCheckResult is what a check of the nodes found. It has no secret.
type NodeCheckResult struct {
	// Nodes are the nodes of the plan that are installed.
	Nodes []CheckedNode
	// Certificates are the ends of the certificates on the machine of the daemon, by
	// what they are. Those of the nodes are in Nodes.
	Certificates map[string]time.Time
	// Notes are for the log only: a host key that nobody knew, why an apply would stop.
	Notes []string
	// Void says why the check knows nothing of any node, although nothing failed. The rest is
	// empty then, and what the check before found stays.
	Void string
}

// CheckedNode is a node that was compared with the plan.
type CheckedNode struct {
	Name string
	// Unknown says why it was not reached (NotReached), or not compared to the end. Then
	// Changes and Digest say nothing.
	Unknown    string
	NotReached bool
	// Changes are the differences in words, and Digest stands for them with all that
	// belongs to them. Both are empty when there is none.
	Changes []string
	Digest  string
	// RestartOpen: the only difference is that an apply left the restart of the agent open.
	// While an apply runs each node is so for a time, so it counts as a difference when the
	// next comparison finds it too.
	RestartOpen bool
	// CertEnd is the end of the certificate of its agent. Zero: it has none, or, when it
	// is Unknown, nobody read it.
	CertEnd time.Time
}

// NodesNote is what the event node-drifted says of the nodes.
type NodesNote struct {
	// Checked is how many installed nodes the plan has.
	Checked int `json:"checked"`
	// Drifted are the first of the DriftedCount nodes that differ from the plan. One
	// that is in Unreachable or NotCompared too differed when it was compared the last
	// time.
	DriftedCount int           `json:"drifted_count"`
	Drifted      []DriftedNode `json:"drifted"`
	// Unreachable are the first of the UnreachableCount nodes that were not reached.
	UnreachableCount int      `json:"unreachable_count"`
	Unreachable      []string `json:"unreachable"`
	// NotCompared are the first of the NotComparedCount nodes that were reached and not
	// compared to the end.
	NotComparedCount int      `json:"not_compared_count"`
	NotCompared      []string `json:"not_compared"`
}

// DriftedNode is a node that differs from the plan, with the first of its changes.
type DriftedNode struct {
	Node        string   `json:"node"`
	Changes     []string `json:"changes"`
	MoreChanges int      `json:"more_changes,omitempty"`
}

// nodeWatch runs the checks of the nodes and tells what they found.
type nodeWatch struct {
	check    func(context.Context) (NodeCheckResult, error)
	every    time.Duration
	logger   *RingLogger
	notifier *Notifier
	metrics  *Metrics

	// Only the loop of the checks uses the rest.

	// known is what the last comparison of each node found.
	known map[string]knownNode
	// told are the nodes that differed at the last event, with their digests.
	told map[string]string
}

// nodeCounts are the numbers of a check.
type nodeCounts struct {
	all, differ, unreached, uncompared int
	// open are those with an open restart that does not count yet.
	open int
	// first are those that no check since the start of the daemon compared before.
	first int
}

// unknown is what a text says of the nodes that are not known, "" when there is none.
func (c nodeCounts) unknown() string {
	var res string
	if n := c.unreached; n > 0 {
		res = fmt.Sprintf(", %d of %d %s not reached", n, c.all, verb(n, "was", "were"))
	}
	if n := c.uncompared; n > 0 {
		res += fmt.Sprintf(", %d of %d %s not compared", n, c.all, verb(n, "was", "were"))
	}
	if n := c.open; n > 0 {
		res += fmt.Sprintf(", %d of %d %s an open restart", n, c.all, verb(n, "has", "have"))
	}
	return res
}

type knownNode struct {
	compared bool
	changes  []string
	digest   string
	certEnd  time.Time
	// open: the last comparison found only an open restart, and the one before did not. The
	// rest is that of the one before.
	open bool
}

// pass runs one check. One that the end of the daemon cuts says nothing.
func (w *nodeWatch) pass(ctx context.Context) {
	start := time.Now()
	res, err := w.check(ctx)
	if ctx.Err() != nil {
		return
	}
	took := time.Since(start).Milliseconds()
	if err != nil {
		w.metrics.nodeCheckFailed()
		w.logger.Log(LogEntry{Trigger: TriggerNodes, Phase: "FAILED", Details: "The nodes were not compared with the plan",
			DurationMs: took, Error: clip(redact(err.Error()), maxMessageBytes)})
		return
	}

	if res.Void != "" {
		w.logger.Log(LogEntry{Trigger: TriggerNodes, Phase: PhaseNodes, Details: "The nodes were not compared with the plan: " + oneLine(res.Void, maxReasonBytes), DurationMs: took})
		return
	}

	count := nodeCounts{all: len(res.Nodes), first: w.learn(res.Nodes)}
	for i := range res.Nodes {
		n := &res.Nodes[i]
		switch {
		case n.Unknown != "" && n.NotReached:
			count.unreached++
		case n.Unknown != "":
			count.uncompared++
		}
		k := w.known[n.Name]
		if k.digest != "" {
			count.differ++
		}
		if n.Unknown == "" && k.open {
			count.open++
		}
	}
	w.metrics.nodesChecked(count, w.certificateEnds(res.Certificates))
	w.logger.Log(LogEntry{Trigger: TriggerNodes, Phase: PhaseNodes, Details: w.entry(&res, count), DurationMs: took})
	w.tell(res.Nodes, count)
}

// learn takes over what a check found. A node that it did not compare keeps what is known
// of it, and one that is not installed any more is forgotten. first counts the nodes that were
// compared and never before.
func (w *nodeWatch) learn(nodes []CheckedNode) (first int) {
	known := make(map[string]knownNode, len(nodes))
	for i := range nodes {
		n := &nodes[i]
		k := w.known[n.Name]
		if n.Unknown == "" && !k.compared {
			first++
		}
		switch {
		case n.Unknown != "":
			if !n.CertEnd.IsZero() {
				k.certEnd = n.CertEnd
			}
		case n.RestartOpen && !k.open && k.digest != n.Digest:
			k.compared, k.open, k.certEnd = true, true, n.CertEnd
		default:
			k = knownNode{compared: true, changes: n.Changes, digest: n.Digest, certEnd: n.CertEnd}
		}
		known[n.Name] = k
	}
	w.known = known
	return first
}

// tell sends an event when other nodes than at the last one differ, or in another way.
func (w *nodeWatch) tell(nodes []CheckedNode, count nodeCounts) {
	note := &NodesNote{Checked: count.all, Drifted: []DriftedNode{},
		UnreachableCount: count.unreached, Unreachable: []string{}, NotComparedCount: count.uncompared, NotCompared: []string{}}
	differ := map[string]string{}
	for i := range nodes {
		name := nodes[i].Name
		if nodes[i].Unknown != "" {
			names := &note.NotCompared
			if nodes[i].NotReached {
				names = &note.Unreachable
			}
			if len(*names) < maxNodesNamed {
				*names = append(*names, name)
			}
		}
		k := w.known[name]
		if k.digest == "" {
			continue
		}
		differ[name] = k.digest
		if len(note.Drifted) < maxNodesNamed {
			shown, more := shownChanges(k.changes)
			note.Drifted = append(note.Drifted, DriftedNode{Node: name, Changes: shown, MoreChanges: more})
		}
	}
	if maps.Equal(differ, w.told) {
		return
	}
	w.told = differ
	note.DriftedCount = len(differ)

	summary := "no node differs from the plan any more"
	if n := len(differ); n > 0 {
		summary = fmt.Sprintf("%d of %s %s from the plan", n, countOf(len(nodes), "node"), verb(n, "differs", "differ"))
	}
	w.notifier.Notify(Notification{Event: config.NotifyNodeDrifted, Summary: summary + count.unknown(), Nodes: note})
}

// certificateEnds are the ends of all certificates by the label of their series. There is
// one for each file on this machine and for each installed node, so their number is
// bounded by the plan.
func (w *nodeWatch) certificateEnds(local map[string]time.Time) map[string]float64 {
	res := make(map[string]float64, len(local)+len(w.known))
	for what, end := range local {
		res[what] = float64(end.Unix())
	}
	for name, k := range w.known {
		if !k.certEnd.IsZero() {
			res["node/"+name] = float64(k.certEnd.Unix())
		}
	}
	return res
}

// entry is the text of the entry of a check, on one line. As in the event, a node differs
// that did when it was compared the last time.
func (w *nodeWatch) entry(res *NodeCheckResult, count nodeCounts) string {
	var b strings.Builder
	b.WriteString(countOf(count.all, "node") + " compared with the plan")
	switch count.first {
	case 0:
	case count.all:
		b.WriteString(", for the first time since the start")
	default:
		fmt.Fprintf(&b, ", %d of them for the first time since the start", count.first)
	}
	b.WriteString(": ")
	switch {
	case count.differ > 0:
		fmt.Fprintf(&b, "%d %s", count.differ, verb(count.differ, "differs", "differ"))
	case count.unreached+count.uncompared+count.open > 0:
		b.WriteString("none known to differ")
	default:
		b.WriteString("none differs")
	}
	if count.unreached > 0 {
		fmt.Fprintf(&b, ", %d not reached", count.unreached)
	}
	if count.uncompared > 0 {
		fmt.Fprintf(&b, ", %d not compared", count.uncompared)
	}
	if count.open > 0 {
		fmt.Fprintf(&b, ", %d with an open restart", count.open)
	}
	// list names the nodes of a kind, with what there is to say of each.
	list := func(title string, count int, say func(n *CheckedNode, k knownNode) (text string, ok bool)) {
		if count == 0 {
			return
		}
		b.WriteString(". " + title + ": ")
		named := 0
		for i := range res.Nodes {
			n := &res.Nodes[i]
			text, ok := say(n, w.known[n.Name])
			if !ok {
				continue
			}
			if named++; named > 1 {
				b.WriteString(", ")
			}
			b.WriteString(n.Name)
			if text != "" {
				b.WriteString(" (" + text + ")")
			}
			if named == maxNodesNamed {
				break
			}
		}
		b.WriteString(andMore(count - named))
	}
	list(verb(count.differ, "Differs", "Differ"), count.differ, func(_ *CheckedNode, k knownNode) (string, bool) {
		if k.digest == "" {
			return "", false
		}
		shown, more := shownChanges(k.changes)
		return strings.Join(shown, "; ") + andMore(more), true
	})
	unknown := func(reached bool) func(*CheckedNode, knownNode) (string, bool) {
		return func(n *CheckedNode, _ knownNode) (string, bool) {
			if n.Unknown == "" || n.NotReached == reached {
				return "", false
			}
			return oneLine(n.Unknown, maxReasonBytes), true
		}
	}
	list("Not reached", count.unreached, unknown(false))
	list("Not compared", count.uncompared, unknown(true))
	list("An open restart, as while an apply runs, counts when the next check finds it too", count.open, func(n *CheckedNode, k knownNode) (string, bool) {
		return "", n.Unknown == "" && k.open
	})
	for i, note := range res.Notes {
		if i == maxNodesNamed {
			fmt.Fprintf(&b, ". %d more notes", len(res.Notes)-i)
			break
		}
		b.WriteString(". Note: " + oneLine(note, maxReasonBytes))
	}
	return b.String()
}

// shownChanges are the first changes of a node, and how many are left out.
func shownChanges(changes []string) (shown []string, more int) {
	shown = []string{}
	for _, c := range changes[:min(len(changes), maxChangesNamed)] {
		shown = append(shown, oneLine(c, maxChangeBytes))
	}
	return shown, len(changes) - len(shown)
}

// oneLine is a text for a list, without its line ends and not longer than n bytes. The
// check took the secrets out that it knows; what only looks like one goes before the cut.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(redact(s)), " ")
	if short := clip(s, n); short != s {
		return short + "..."
	}
	return s
}

func andMore(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf(", and %d more", n)
}

func countOf(n int, what string) string { return fmt.Sprintf("%d %s", n, verb(n, what, what+"s")) }

func verb(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// nodesText are the lines of the event node-drifted in a text message.
func nodesText(n *NodesNote) string {
	var b strings.Builder
	for _, d := range n.Drifted {
		fmt.Fprintf(&b, "\n- %s: %s%s", d.Node, strings.Join(d.Changes, "; "), andMore(d.MoreChanges))
	}
	if more := n.DriftedCount - len(n.Drifted); more > 0 {
		fmt.Fprintf(&b, "\n- and %d more", more)
	}
	return b.String()
}
