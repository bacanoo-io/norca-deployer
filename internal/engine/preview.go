// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"regexp"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// preview is the connection of a plan, nil in an apply.
func (t *target) preview() *connector.PreviewConn {
	p, _ := t.conn.(*connector.PreviewConn)
	return p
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
