// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The plan of the nodes is made in two steps. The first one compares the files, with
// their secrets, and is the one that takes time. The second one takes the secrets out,
// when the run knows all of them. What two lines differ in is found before that: they
// can be the same after it.

// nodeDraft is a NodePlan with its secrets.
type nodeDraft struct {
	NodePlan

	changes []changeDraft
}

// changeDraft is a change with its secrets.
type changeDraft struct {
	change connector.NodeChange
	detail string
	// compared: diff has the lines that change, of what may be shown of the file.
	compared bool
	diff     []DiffLine
	// secret: something differs that is not in diff. hidden names it, and shown has
	// the settings that differ and are in diff.
	secret bool
	hidden []string
	shown  []valueChange
}

// valueChange is another value of a setting.
type valueChange struct{ name, before, after string }

// nodePlans are the plans of nodes that were read, without a secret.
func (r *Runner) nodePlans(ts []*target) []NodePlan { return r.cleanPlans(r.draftPlans(ts)) }

func (r *Runner) draftPlans(ts []*target) []nodeDraft {
	res := make([]nodeDraft, 0, len(ts))
	for _, t := range ts {
		res = append(res, r.draftNode(t))
	}
	return res
}

// draftNode is nodePlan. A panic concerns that node only: a file of a node has
// whatever somebody wrote into it, and the plan of the others is worth something.
func (r *Runner) draftNode(t *target) (res nodeDraft) {
	defer func() {
		if p := recover(); p != nil {
			res = nodeDraft{Key: config.NodeKey(t.node), Host: t.node.Host, Role: roleOf(t.isMaster), Error: "not compared: " + faultError(p).Error()}
		}
	}()
	return r.nodePlan(t)
}

func faultError(p any) error { return fmt.Errorf("a fault of norca-deployer: %v", p) }

// compareNode is do for a node of eachNode, whose panic ends only that node in a run
// that reads. An apply must not go on after one.
func (r *Runner) compareNode(t *target, do func(*target)) {
	if r.reading != nil {
		defer func() {
			if p := recover(); p != nil {
				t.err = faultError(p)
			}
		}()
	}
	do(t)
}

// cleanPlans takes the secrets out of the drafts.
func (r *Runner) cleanPlans(drafts []nodeDraft) []NodePlan {
	out := r.redactor()
	var res []NodePlan
	for _, d := range drafts {
		n := d.NodePlan
		n.Error, n.Reason, n.AddressFrom = out.text(n.Error), out.text(n.Reason), out.text(n.AddressFrom)
		for _, c := range d.changes {
			n.Changes = append(n.Changes, r.cleanChange(c, out))
		}
		res = append(res, n)
	}
	return res
}

// planChange is what a user sees of a change, with the difference of a file as far
// as it is no secret.
func (r *Runner) planChange(t *target, c connector.NodeChange, out *redactor) PlanChange {
	return r.cleanChange(r.draftChange(t, c), out)
}

// draftChange compares the two sides of a change.
func (r *Runner) draftChange(t *target, c connector.NodeChange) changeDraft {
	res := changeDraft{change: c}
	var details []string
	if c.Detail != "" {
		details = append(details, c.Detail)
	}
	if c.Kind == connector.ChangeMode || c.Kind == connector.ChangeUpdate && c.BeforeMode != 0 && c.AfterMode != 0 && c.BeforeMode != c.AfterMode {
		details = append(details, fmt.Sprintf("mode %04o becomes %04o", connector.ChmodBits(c.BeforeMode), connector.ChmodBits(c.AfterMode)))
	}
	// A change with a detail has a mark as its content.
	if c.Kind == connector.ChangeUpdate && c.Detail == "" {
		if why := r.compareTexts(t, c, &res); why != "" {
			details = append(details, why)
		}
	}
	res.change.Before, res.change.After = nil, nil
	res.detail = strings.Join(details, ", ")
	return res
}

// compareTexts compares the content of an updated file, or says why it does not.
func (r *Runner) compareTexts(t *target, c connector.NodeChange, res *changeDraft) string {
	switch {
	case r.reading != nil && r.reading.ctx.Err() != nil:
		return "interrupted before the lines were compared"
	case c.Before == nil || c.After == nil:
		return "it is larger than 1 MiB"
	case !isText(c.Before) || !isText(c.After):
		return "it is no text"
	}
	texts, why, ok := t.shownTexts(c)
	if !ok {
		res.secret = true
		return why
	}
	res.compared = true
	res.diff = diffLines(texts.before, texts.after, 0)
	res.hidden, res.shown = texts.hidden, texts.shown
	res.secret = len(res.hidden) > 0
	return ""
}

// cleanChange takes the secrets out of a change.
func (r *Runner) cleanChange(d changeDraft, out *redactor) PlanChange {
	c := d.change
	res := PlanChange{Kind: string(c.Kind), What: out.what(c), Detail: out.title(d.detail), DependsOn: out.dependsOn(c),
		EveryTime: c.EveryTime, Secret: d.secret, Hidden: d.hidden}
	if !d.compared {
		return res
	}
	limit := maxDiffLines
	if r.FullDiff {
		limit = 0
	}
	diff := shownDiff(d.diff, out, limit)
	res.Diff, res.DiffCut = diff.lines, diff.cut
	names := diff.names
	if d.shown != nil { // the settings of a norca.hcl, with their blocks
		names = nil
		for _, s := range d.shown {
			if out.line(s.before) == out.line(s.after) {
				names = append(names, s.name)
			}
		}
	}
	for _, name := range names {
		if !slices.Contains(res.Hidden, name) {
			res.Hidden = append(res.Hidden, name)
		}
	}
	res.Secret = res.Secret || diff.hidden || len(res.Hidden) > 0 || len(res.Diff) == 0
	return res
}

// cleanDiff is a difference without its secrets.
type cleanDiff struct {
	lines []DiffLine
	// cut: there are more lines.
	cut bool
	// hidden: something that is not shown differs. names are the settings of lines
	// that are the same without it.
	hidden bool
	names  []string
}

// lineNameRe finds the name of the setting in a line of a unit or a sysctl file.
var lineNameRe = regexp.MustCompile(`^\s*([A-Za-z_][\w./-]{0,63})\s*[=:]`)

// shownDiff takes the secrets out of the lines of a difference, and shows at most
// limit of them (0: all). Two lines that are the same without their secret are left
// out: they would say that nothing changes.
func shownDiff(diff []DiffLine, out *redactor, limit int) cleanDiff {
	var res cleanDiff
	add := func(op, text string, from int) {
		res.hidden = res.hidden || op != lineStays && strings.Contains(text, notShown)
		if limit > 0 && len(res.lines) == limit {
			res.cut = true
			return
		}
		res.lines = append(res.lines, DiffLine{op, shownLine(text, from)})
	}
	clean := out.lines(diff)
	for i := 0; i < len(diff); {
		if diff[i].Op == lineStays {
			add(lineStays, clean[i], 0)
			i++
			continue
		}
		// A block: the lines that go, and those that come in their place.
		var gone, come []blockLine
		for ; i < len(diff) && diff[i].Op == lineGoes; i++ {
			gone = append(gone, blockLine{diff[i].Text, clean[i]})
		}
		for ; i < len(diff) && diff[i].Op == lineComes; i++ {
			come = append(come, blockLine{diff[i].Text, clean[i]})
		}
		gone, come = res.dropSame(gone, come)
		from := func(n int) int {
			if n < len(gone) && n < len(come) {
				return diffStart(gone[n].text, come[n].text)
			}
			return 0
		}
		for n, l := range gone {
			add(lineGoes, l.text, from(n))
		}
		for n, l := range come {
			add(lineComes, l.text, from(n))
		}
	}
	return res
}

// blockLine is a line with its secrets, and the text without them.
type blockLine struct{ raw, text string }

// dropSame takes the pairs out that differ only in their secrets.
func (d *cleanDiff) dropSame(gone, come []blockLine) (restGone, restCome []blockLine) {
	byText := map[string][]int{}
	for i, l := range come {
		byText[l.text] = append(byText[l.text], i)
	}
	dropped := make([]bool, len(come))
	for _, l := range gone {
		at := byText[l.text]
		if len(at) == 0 || come[at[0]].raw == l.raw {
			restGone = append(restGone, l)
			continue
		}
		byText[l.text], dropped[at[0]] = at[1:], true
		d.hidden = true
		if m := lineNameRe.FindStringSubmatch(l.text); m != nil {
			d.names = append(d.names, m[1])
		}
	}
	for i, l := range come {
		if !dropped[i] {
			restCome = append(restCome, l)
		}
	}
	return restGone, restCome
}

// The limits for a norca.hcl of a node, which can have anything in it. One of the
// deployer has some hundred settings, at most six blocks deep.
const (
	maxHCLSize     = 256 << 10
	maxHCLDepth    = 20
	maxHCLSettings = 5000
)

// hclLimit says that a text is too large or too deep to be parsed. It counts each
// bracket, also one in a text or a comment; hclView counts the real blocks.
func hclLimit(text string) error {
	if len(text) > maxHCLSize {
		return fmt.Errorf("larger than %d KiB", maxHCLSize>>10)
	}
	depth := 0
	for i := range len(text) {
		switch text[i] {
		case '{', '[', '(':
			if depth++; depth > maxHCLDepth {
				return errNoHCL
			}
		case '}', ']', ')':
			depth = max(0, depth-1)
		}
	}
	return nil
}

// textPair is what may be shown of both sides of a file. hidden names what differs
// and is not in it, and shown has the settings that are in it and differ.
type textPair struct {
	before, after string
	hidden        []string
	shown         []valueChange
}

// errNoHCL says that nobody knows what is a secret in a text.
var errNoHCL = errors.New("no HCL that can be shown")

// hclTexts is shownTexts of a norca.hcl.
func hclTexts(before, after string) (textPair, error) {
	for _, side := range []struct{ what, text string }{{"the file of the node is ", before}, {"the file of the plan is ", after}} {
		if err := hclLimit(side.text); err != nil {
			return textPair{}, fmt.Errorf("%s%w", side.what, err)
		}
	}
	names := hclNames(after)
	old, okOld := shownHCL(before, names)
	plan, okPlan := shownHCL(after, names)
	switch {
	case !okOld:
		return textPair{}, fmt.Errorf("the file of the node is %w", errNoHCL)
	case !okPlan:
		return textPair{}, fmt.Errorf("the file of the plan is %w", errNoHCL)
	}
	return textPair{before: old.text, after: plan.text, hidden: old.differs(plan), shown: append([]valueChange{}, changedValues(old.shown, plan.shown)...)}, nil
}

// changedValues are the settings that have another value in b than in a. One that is
// there more than once has all its values.
func changedValues(a, b []settingValue) []valueChange {
	join := func(list []settingValue) map[string]*strings.Builder {
		res := map[string]*strings.Builder{}
		for _, v := range list {
			b := res[v.name]
			if b == nil {
				b = &strings.Builder{}
				res[v.name] = b
			}
			b.WriteString(v.text + "\x00")
		}
		return res
	}
	text := func(b *strings.Builder) string {
		if b == nil {
			return ""
		}
		return b.String()
	}
	before, after := join(a), join(b)
	seen := map[string]bool{}
	var res []valueChange
	for _, v := range slices.Concat(b, a) {
		if seen[v.name] {
			continue
		}
		seen[v.name] = true
		if was, is := text(before[v.name]), text(after[v.name]); was != is {
			res = append(res, valueChange{v.name, was, is})
		}
	}
	return res
}
