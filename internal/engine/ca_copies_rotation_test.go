// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"strings"
	"testing"
)

const isBehind = "monitoring (10.0.0.50:/etc/prometheus/norca-ca.pem) is behind: "

func (c *caCluster) planWarnings() string {
	c.t.Helper()
	for _, h := range c.hosts {
		h.writes = 0
	}
	r, _ := c.newRun()
	if _, err := c.previewWith(c.t, r); err != nil {
		c.t.Fatal(err)
	}
	return strings.Join(r.Notes().Warnings, "\n")
}

// copyLines are the lines of a status about the copies, with their levels.
func (c *caCluster) copyLines() []string {
	c.t.Helper()
	r, _ := c.newRun()
	report, err := r.Status(c.t.Context(), "")
	if err != nil {
		c.t.Fatal(err)
	}
	var res []string
	for _, l := range report.Certificates {
		if l.Kind == "ca_copy" {
			res = append(res, l.Level+" "+l.Name+": "+l.Detail)
		}
	}
	return res
}

// apply, plan and status name who is behind while a rotation is open, and change nothing there.
func TestCopiesInRotation(t *testing.T) {
	c := newCACluster(t)
	m, away := c.copyTo("monitoring", "10.0.0.50"), c.copyTo("away", "10.0.0.51")
	c.down["10.0.0.51"] = true

	// Without a rotation nobody asks them, not even before its first step.
	quiet := func(when string) {
		t.Helper()
		if out := c.applied() + c.planWarnings() + strings.Join(c.copyLines(), "\n"); strings.Contains(out, "monitoring") || m.calls != 0 {
			t.Errorf("%s: the machine was asked %d times:\n%s", when, m.calls, out)
		}
	}
	quiet("without a rotation")
	c.rotate(RotateCAOptions{})
	if strings.Contains(c.planWarnings(), "monitoring") || len(c.copyLines()) != 0 || m.calls != 0 {
		t.Error("the machine was asked before the first step")
	}

	out := c.applied()
	contains(t, out, `do not have the CAs of the step "trust"`, "pki send-ca", "     - "+isBehind, "     - away (10.0.0.51", "[SUCCESS]")
	c.want(caTrust)
	contains(t, c.planWarnings(), isBehind, "away (")
	lines := c.copyLines()
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "warn monitoring (") || !strings.Contains(lines[0], "pki send-ca") || !strings.HasPrefix(lines[1], "warn away (") {
		t.Errorf("got %q", lines)
	}
	if len(m.files) != 0 || len(m.restarts) != 0 || len(away.files) != 0 {
		t.Error("a look changed a machine")
	}
	before := m.calls
	if out := c.applied("c1"); strings.Contains(out, isBehind) || m.calls != before {
		t.Error("a limited run asked the machine")
	}

	c.down["10.0.0.51"] = false
	c.mustSend("new new")
	if lines := c.copyLines(); len(lines) != 2 || !strings.HasPrefix(lines[0], "ok monitoring (") {
		t.Errorf("got %q", lines)
	}
	if out := c.planWarnings(); strings.Contains(out, "ca_copies") {
		t.Errorf("a plan names machines that have the CAs:\n%s", out)
	}
	c.want(caTrust)
	out = c.applied()
	if strings.Contains(out, isBehind) {
		t.Errorf("the step issue changes nothing for them:\n%s", out)
	}
	c.want(caIssue)
	// The last apply names them once more, and the rotation is over after it.
	contains(t, c.applied(), `the step "drop"`, isBehind, "still has", "has ended")
	c.want("")
}

func TestSomeLines(t *testing.T) {
	list := []string{"a", "b", "c"}
	if got := someLines(list, 3); got != "a\nb\nc" {
		t.Errorf("got %q", got)
	}
	if got := someLines(list, 2); got != "a\nb\nand 1 more" {
		t.Errorf("got %q", got)
	}
}
