// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package firewall

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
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
// records the change when the node lacks it.
func (res *Result) run(conn connector.Connector, c change, cmd string) {
	what := "firewall: " + c.what
	if p, ok := conn.(*connector.PreviewConn); ok {
		if res.err != nil {
			return
		}
		if c.needed != nil {
			if needed, err := c.needed(); err != nil || !needed {
				res.fail(err)
				return
			}
		}
		res.changed = true
		p.Record(connector.NodeChange{Kind: cmp.Or(c.kind, connector.ChangeRun), What: what})
		return
	}
	if out, err := connector.Change(conn, what, cmd); err != nil {
		res.Warnings = append(res.Warnings, fmt.Sprintf("%s: %s", cmd, strings.TrimSpace(out)))
	}
}

// list returns the output of a command that lists rules. A list that fails is
// empty in an apply, which then adds every rule. For a preview that would be a
// false difference, so it ends with the error.
func (res *Result) list(conn connector.Connector, cmd string) string {
	out, err := connector.Query(conn, cmd)
	if _, ok := conn.(*connector.PreviewConn); ok && err != nil {
		res.fail(fmt.Errorf("%s: %w (output: %s)", cmd, err, strings.TrimSpace(out)))
	}
	return out
}

// reloadNFTables records in a preview that the table is loaded again, when the
// loaded one is not that of the ruleset or cannot be compared with it.
func (res *Result) reloadNFTables(conn connector.Connector, ruleset string) {
	same, unread, err := nftLoaded(conn, ruleset)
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
	ports map[string][][2]int // by protocol, sorted and joined
	rich  map[string]bool
}

// listFirewalld lists the rules in a preview: those of the files with
// "firewall-cmd --permanent ", the running ones with "firewall-cmd ". The ports
// that goes finds are left out, as the same run removes them; nil finds none. An
// apply does not need the list.
func listFirewalld(conn connector.Connector, res *Result, cmd string, goes func(port string) bool) firewalldRules {
	r := firewalldRules{ports: map[string][][2]int{}, rich: map[string]bool{}}
	for p := range strings.FieldsSeq(res.list(conn, cmd+"--list-ports")) {
		if proto, rng, ok := portRange(p); ok && (goes == nil || !goes(p)) {
			r.ports[proto] = append(r.ports[proto], rng)
		}
	}
	for proto, list := range r.ports {
		slices.SortFunc(list, func(a, b [2]int) int { return cmp.Compare(a[0], b[0]) })
		joined := list[:1]
		for _, rng := range list[1:] {
			if last := &joined[len(joined)-1]; rng[0] <= last[1]+1 {
				last[1] = max(last[1], rng[1])
			} else {
				joined = append(joined, rng)
			}
		}
		r.ports[proto] = joined
	}
	for line := range strings.SplitSeq(res.list(conn, cmd+"--list-rich-rules"), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			r.rich[line] = true
		}
	}
	return r
}

// portRange reads "4646/tcp" or "4646-4648/tcp".
func portRange(p string) (proto string, rng [2]int, ok bool) {
	ports, proto, _ := strings.Cut(p, "/")
	first, last, isRange := strings.Cut(ports, "-")
	if !isRange {
		last = first
	}
	var err1, err2 error
	rng[0], err1 = strconv.Atoi(first)
	rng[1], err2 = strconv.Atoi(last)
	return proto, rng, err1 == nil && err2 == nil
}

// port says whether a port or range is open. firewalld joins ports that are
// next to each other, so its list can have them in a wider range.
func (r firewalldRules) port(p string) bool {
	proto, want, ok := portRange(p)
	return ok && slices.ContainsFunc(r.ports[proto], func(has [2]int) bool { return has[0] <= want[0] && want[1] <= has[1] })
}

func (r firewalldRules) same(o firewalldRules) bool {
	return maps.Equal(r.rich, o.rich) && maps.EqualFunc(r.ports, o.ports, slices.Equal[[][2]int])
}
