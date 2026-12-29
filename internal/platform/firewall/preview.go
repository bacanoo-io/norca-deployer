// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package firewall

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// change says what a command does, for a preview. The commands themselves are
// the same at each apply: a firewall program takes a rule that it has already.
type change struct {
	kind connector.ChangeKind // empty: ChangeRun
	what string               // for a person, without "firewall: "
	// needed says in a preview whether the node still lacks the change; nil is
	// always. An apply never asks it.
	needed func() (bool, error)
}

func known(b bool) func() (bool, error) { return func() (bool, error) { return b, nil } }

// lacks is true when a condition of the shell does not hold on the node.
func lacks(conn connector.Connector, cond string) func() (bool, error) {
	return func() (bool, error) {
		has, err := connector.Holds(conn, cond)
		return !has, err
	}
}

func added(what string, needed bool) change {
	return change{kind: connector.ChangeCreate, what: what, needed: known(needed)}
}

func gone(what string) change { return change{kind: connector.ChangeDelete, what: what} }

// run runs a command that changes the node, a failure is a warning. A preview
// records the change when the node lacks it. It returns false after a refused command.
func (res *Result) run(conn connector.Connector, c change, cmd string) (ok bool) {
	if err := res.must(conn, c, cmd); err != nil {
		res.Warnings = append(res.Warnings, err.Error())
		return false
	}
	return true
}

// must is run for a command without which the node is not as the plan wants it: a
// failure is an error, and no warning. A preview runs no command, so it returns none:
// a question that failed ends the preview later (Configure).
func (res *Result) must(conn connector.Connector, c change, cmd string) error {
	what := "firewall: " + c.what
	if p, ok := conn.(*connector.PreviewConn); ok {
		if res.err != nil {
			return nil //nolint:nilerr // Configure returns it
		}
		if c.needed != nil {
			if needed, err := c.needed(); err != nil || !needed {
				res.fail(err)
				return nil
			}
		}
		res.changed = true
		p.Record(connector.NodeChange{Kind: cmp.Or(c.kind, connector.ChangeRun), What: what})
		return nil
	}
	if out, err := connector.Change(conn, what, cmd); err != nil {
		return fmt.Errorf("%s: %s", cmd, cmp.Or(strings.TrimSpace(out), err.Error()))
	}
	return nil
}

// list returns the output of a command that lists rules. A list that fails is
// empty in an apply, which then adds every rule. For a preview that would be a
// false difference, so it ends with the error.
func (res *Result) list(conn connector.Connector, cmd string) (out string, ok bool) {
	out, err := connector.Query(conn, cmd)
	if _, ok := conn.(*connector.PreviewConn); ok && err != nil {
		res.fail(fmt.Errorf("%s: %w (output: %s)", cmd, err, strings.TrimSpace(out)))
	}
	return out, err == nil
}

// reloadNFTables records in a preview that the table is loaded again, when the
// loaded one is not that of the ruleset or cannot be compared with it.
func (res *Result) reloadNFTables(conn connector.Connector, ruleset string, lines *NFTLines) {
	same, unread, err := nftLoaded(conn, ruleset, lines)
	if err != nil {
		res.fail(err)
		return
	}
	why := "as it is not the one of its file"
	if unread != "" {
		why = "as its loaded rules cannot be compared with its file: unknown form of the line: " + unread
	}
	res.run(conn, change{what: "the nftables table " + NFTTable + " is loaded again, " + why, needed: known(!same)}, "")
}

// fail keeps the first error of a preview.
func (res *Result) fail(err error) {
	if res.err == nil {
		res.err = err
	}
}

// firewalldRules are the ports and rich rules of the default zone.
type firewalldRules struct {
	open   []string // the ports as firewalld lists them
	rich   []string
	listed bool // no list failed
}

// listFirewalld lists the rules of the files with "firewall-cmd --permanent ",
// and the running ones with "firewall-cmd ".
func listFirewalld(conn connector.Connector, res *Result, cmd string) firewalldRules {
	open, ok1 := res.list(conn, cmd+"--list-ports")
	rich, ok2 := res.list(conn, cmd+"--list-rich-rules")
	r := firewalldRules{open: strings.Fields(open), listed: ok1 && ok2}
	for line := range strings.SplitSeq(rich, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			r.rich = append(r.rich, line)
		}
	}
	return r
}

// same says whether two lists open the same, in any order.
func (r firewalldRules) same(o firewalldRules) bool {
	return newPortSet(r.open...).equal(newPortSet(o.open...)) &&
		slices.Equal(slices.Sorted(slices.Values(r.rich)), slices.Sorted(slices.Values(o.rich)))
}
