// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// booting is a region whose operator makes machines, with the join.deadline of its node groups. No
// machine has joined.
func booting(t *testing.T, deadlines ...string) *caCluster {
	t.Helper()
	c := scalingCluster(t)
	delete(c.agents, "scaled")
	delete(c.agents, "joined")
	c.machines.list, c.machines.groups = nil, map[string]nodeGroup{}
	for i, d := range deadlines {
		name := fmt.Sprintf("group-%d", i)
		c.machines.groups[name] = groupOf(t, `{"join": {"deadline": "`+d+`"}}`)
		c.machines.groups[name]["Name"] = name
	}
	return c
}

// A machine that the operator made just before the Variable of a step has the CAs of the step
// before, and nobody sees it until it joins. The next step waits until it cannot join any more.
func TestBootingMachines(t *testing.T) {
	c := booting(t, "10m", "1h", "")
	c.rotate(RotateCAOptions{})
	written := c.machines.now
	want := "Machines that boot now can still join until " + written.Add(65*time.Minute).Format(minuteLayout)
	first := c.applied()
	contains(t, first, want, `from before the step "trust"`)
	if n := strings.Count(first, "can still join until"); n != 1 {
		t.Errorf("the time is there %d times:\n%s", n, first)
	}
	c.want(caTrust)

	c.machines.now = written.Add(2 * time.Minute)
	contains(t, c.applied(), want)
	c.want(caTrust)
	late := scaledAt("late", written.Add(-30*time.Second))
	c.machines.now = written.Add(66 * time.Minute)
	c.machines.list = []*fakeMachine{late} // it joined
	contains(t, c.applied(), "Machines of node scaling from before the step \"trust\": 1 (late)")
	c.want(caTrust)
	c.machines.list = nil
	if out := c.applied(); !strings.Contains(out, "until "+c.machines.now.Add(65*time.Minute).Format(minuteLayout)) {
		t.Errorf("the next step has its own time:\n%s", out)
	}
	c.want(caIssue)
	c.machines.now = c.machines.now.Add(66 * time.Minute)
	c.applied()
	c.applied()
	c.want("")
}

// The time is in the plan, in the status and in what the other regions see.
func TestBootingMachines_Shown(t *testing.T) {
	c := booting(t, "")
	us := c.beside(caPlanUS)
	c.rotate(RotateCAOptions{})
	c.applied()
	us.applied()
	want := "Machines that boot now can still join until " + c.machines.now.Add(20*time.Minute).Format(minuteLayout)
	for _, h := range c.hosts {
		h.writes = 0
	}
	r, _ := c.newRun()
	if _, err := c.previewWith(t, r); err != nil {
		t.Fatal(err)
	}
	contains(t, strings.Join(r.Notes().Warnings, "\n"), want)
	contains(t, us.applied(), want)
	res, err := ShowCARotation(c.plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	contains(t, strings.Join(res.Waits, "\n"), want)
	for _, l := range (&statusRun{Runner: r}).caRotationLine() {
		if contains(t, l.Detail, `at the step "trust"`, want); l.Level != string(LevelOK) || l.Kind != "ca_rotation" {
			t.Errorf("got %+v", l)
		}
	}
	// Later nobody has to wait, and no line says it.
	c.machines.now = c.machines.now.Add(21 * time.Minute)
	r, _ = c.newRun()
	if _, err := c.previewWith(t, r); err != nil {
		t.Fatal(err)
	}
	if w := strings.Join(r.Notes().Warnings, "\n"); strings.Contains(w, "still join") {
		t.Errorf("the plan says\n%s", w)
	}
}

// Without a rotation the status has no line about one, and one that nobody can read is a warning.
func TestStatus_CARotation(t *testing.T) {
	c := newRotationCase(t, nil, false)
	line := func() []StatusLine { return (&statusRun{Runner: storeRunner(c.plan, nil)}).caRotationLine() }
	if got := line(); got != nil {
		t.Errorf("no rotation: %+v", got)
	}
	writeFiles(t, c.plan.BaseDir(), map[string]string{rotationState: "{"})
	if got := line(); len(got) != 1 || got[0].Level != string(LevelWarn) || !strings.Contains(got[0].Detail, "broken") {
		t.Errorf("a broken one: %+v", got)
	}
}

// Without a node group nobody makes a machine, so nobody waits.
func TestBootingMachines_NoGroup(t *testing.T) {
	c := booting(t)
	c.rotate(RotateCAOptions{})
	c.applied()
	c.applied()
	c.want(caIssue)
}

// Without the time of the servers, or without the groups, the step waits, and the apply says why.
func TestBootingMachines_NotKnown(t *testing.T) {
	c := booting(t, "")
	c.rotate(RotateCAOptions{})
	c.applied()
	c.machines.now = c.machines.now.Add(time.Hour)
	c.machines.fails = "/v1/objects/"
	contains(t, c.applied(), "nobody can tell which machines run outside the plan", "broken")
	c.want(caTrust)
	c.machines.fails = ""
	for _, h := range c.hosts {
		answer := h.answer
		h.answer = func(cmd string) (string, error, bool) {
			out, err, ok := answer(cmd)
			return strings.ReplaceAll(out, "< Date: ", "< Other: "), err, ok
		}
	}
	contains(t, c.applied(), "do not say what time it is")
	c.want(caTrust)
}

// With --immediately no step waits for them, and the text says that they lose the cluster.
func TestBootingMachines_Immediately(t *testing.T) {
	c := booting(t, "")
	c.hurries()
	out := c.applied()
	c.want("")
	for _, step := range []string{"issue", "drop"} {
		contains(t, out, fmt.Sprintf("The step %q also takes the cluster from the machines that boot now, until %s", step,
			c.machines.now.Add(20*time.Minute).Format(minuteLayout)))
	}
	if strings.Contains(out, "still join") {
		t.Errorf("the apply speaks of a wait:\n%s", out)
	}
}

// The operator reads the setting in this way.
func TestJoinDeadline(t *testing.T) {
	for spec, want := range map[string]time.Duration{
		`{}`:                             15 * time.Minute,
		`{"join": {}}`:                   15 * time.Minute,
		`{"join": {"deadline": ""}}`:     15 * time.Minute,
		`{"join": {"deadline": "0s"}}`:   15 * time.Minute,
		`{"join": {"deadline": "soon"}}`: 15 * time.Minute,
		`{"join": {"deadline": "90s"}}`:  90 * time.Second,
		`{"join": {"deadline": "1h5m"}}`: 65 * time.Minute,
		`{"join": {"deadline": "2d"}}`:   48 * time.Hour,
	} {
		if got := groupOf(t, spec).joinDeadline(); got != want {
			t.Errorf("%s: %v, want %v", spec, got, want)
		}
	}
}
