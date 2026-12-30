// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func groupOf(t *testing.T, spec string) nodeGroup {
	t.Helper()
	var g nodeGroup
	text := `{"ID": "g", "Name": "x", "Labels": {"team": "a"}, "ManagedBy": "rigger", "Owners": null, "ModifyIndex": 7, "Spec": ` + spec + `}`
	if err := json.Unmarshal([]byte(text), &g); err != nil {
		t.Fatal(err)
	}
	return g
}

// replaceRun is a run with --replace-machines at the step trust. The group web has a machine from
// before the step and one from after it, db has one from after it.
func replaceRun(t *testing.T, web string, machines ...*fakeMachine) (run func() string, r *Runner, f *fakeMachines, c *rotationCase) {
	t.Helper()
	since := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	fromDB := scaledAt("db-new", since.Add(time.Hour))
	fromDB.meta["norca.node_group"] = "db"
	list := append([]*fakeMachine{scaledAt("web-old", since.Add(-day)), scaledAt("web-new", since.Add(time.Hour)), fromDB, joinedByHand("extra")}, machines...)
	r, ts, f, c := lookRun(t, caTrust, since, list...)
	f.groups = map[string]nodeGroup{"web": groupOf(t, web), "db": groupOf(t, `{"count": 1}`)}
	for name, g := range f.groups {
		g["Name"] = name
	}
	r.ReplaceMachines = true
	return func() string {
		t.Helper()
		out := &strings.Builder{}
		r.Out, f.calls = out, nil
		if err := errors.Join(r.lookAtMachines(t.Context(), ts), r.replaceMachines(t.Context(), ts)); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}, r, f, c
}

// The group with a machine from before the step gets the next generation, once in the step, and
// nothing else of it changes. A stack that sets the old one again does not make a new one.
func TestReplaceMachines(t *testing.T) {
	run, r, f, c := replaceRun(t, `{"count": 12345678901234567, "rolling": {"generation": 3.0, "max_surge": 2}}`)
	db := f.groups["db"]
	out := run()
	contains(t, out, "[OK] The node group web replaces all its machines from before the step \"trust\" (generation 4)", "Their tasks move")
	if strings.Contains(out, "db") || strings.Contains(out, "belongs to") {
		t.Errorf("got\n%s", out)
	}
	web := f.groups["web"]
	if web.generation() != 4 || web.rolling()["max_surge"] != json.Number("2") || web.spec()["count"] != json.Number("12345678901234567") ||
		web["ManagedBy"] != "rigger" || web["Labels"].(map[string]any)["team"] != "a" || db.generation() != 0 {
		t.Errorf("the groups are %+v and %+v", web, db)
	}
	reg, err := c.reader().readRegion(c.rot, "eu")
	if err != nil || len(reg.Replaced) != 1 || reg.Replaced["web"] != (caReplaced{caTrust, 4}) {
		t.Errorf("recorded %+v, %v", reg, err)
	}

	contains(t, run(), "The node group web replaces its machines already")
	if f.count("PUT") != 0 || web.generation() != 4 {
		t.Errorf("raised twice: %q", f.calls)
	}
	web.raise(3)
	data, _ := json.Marshal(web)
	var old nodeGroup
	if err := json.Unmarshal(data, &old); err != nil {
		t.Fatal(err)
	}
	f.groups["web"] = old
	contains(t, run(), "(generation 4)")
	if got := f.groups["web"].generation(); got != 4 {
		t.Errorf("after the stack: generation %d", got)
	}

	// The next step is another one.
	since := r.caProgress.VariableAt
	r.rotation.Step, r.caProgress.VariableStep, r.caProgress.VariableAt = caIssue, caIssue, since.Add(2*time.Hour)
	contains(t, run(), "The node group web replaces all", "(generation 5)", "The node group db replaces all", "(generation 1)")
}

// The operator makes the new machine a few seconds after the Variable. Its generation says that it
// follows, and the clock alone does not.
func TestReplaceMachines_NewMachineFollows(t *testing.T) {
	c := scalingCluster(t)
	delete(c.agents, "scaled")
	delete(c.agents, "joined")
	f := c.machines
	f.groups = map[string]nodeGroup{"web": groupOf(t, `{"rolling": {"generation": 9}}`)}
	f.groups["web"]["Name"] = "web"
	old := scaledAt("web-1", f.now.Add(-day))
	old.meta["norca.node_group_generation"] = "9"
	f.list = []*fakeMachine{old}
	c.rotate(RotateCAOptions{})
	c.flags = func(r *Runner) { r.ReplaceMachines = true }
	c.applied()
	if f.groups["web"].generation() != 10 {
		t.Fatal("the generation is not raised")
	}
	made := scaledAt("web-2", f.now.Add(10*time.Second))
	made.meta["norca.node_group_generation"] = "9" // the operator had not seen the new generation yet
	f.list = []*fakeMachine{made}
	f.now = f.now.Add(time.Hour)
	c.applied()
	c.want(caTrust)
	made.meta["norca.node_group_generation"] = "10"
	c.applied()
	c.want(caIssue)
	// The generation of one step says nothing about the next one.
	if c.applied(); f.groups["web"].generation() != 11 {
		t.Errorf("the generation is %d", f.groups["web"].generation())
	}
	c.want(caIssue)
}

func TestAtLeast(t *testing.T) {
	for _, n := range []int64{1, 7, 9, 10, 19, 99, 100, 109, 990, 1234} {
		re := regexp.MustCompile(atLeast(n))
		for i := range int64(12500) {
			if got := re.MatchString(strconv.FormatInt(i, 10)); got != (i >= n) {
				t.Fatalf("%d at least %d: %t", i, n, got)
			}
		}
		for _, no := range []string{"", "x", "-" + strconv.FormatInt(n, 10), strconv.FormatInt(n, 10) + "x"} {
			if re.MatchString(no) {
				t.Errorf("%q is at least %d", no, n)
			}
		}
	}
}

// A run that stops between the note and the change raises the group once in all.
func TestReplaceMachines_Stopped(t *testing.T) {
	run, _, f, c := replaceRun(t, `{"count": 2}`)
	f.fails = "cas="
	contains(t, run(), "[WARN] --replace-machines: the node group web: the change: HTTP 500")
	reg, err := c.reader().readRegion(c.rot, "eu")
	if err != nil || reg.Replaced["web"].Generation != 1 || f.groups["web"].generation() != 0 {
		t.Fatalf("recorded %+v, %v", reg, err)
	}
	f.fails = ""
	run()
	if got := f.groups["web"].generation(); got != 1 {
		t.Errorf("generation %d", got)
	}
}

// Nobody loses a change that somebody else makes at the same time.
func TestReplaceMachines_ChangedMeanwhile(t *testing.T) {
	run, _, f, _ := replaceRun(t, `{"count": 2}`)
	f.changes = 2
	contains(t, run(), "[OK] The node group web")
	run, _, f, _ = replaceRun(t, `{"count": 2}`)
	f.changes = 3
	contains(t, run(), "[WARN]", "HTTP 409")
	if got := f.groups["web"].generation(); got != 0 {
		t.Errorf("generation %d", got)
	}
}

// The lines name the owner of a group, and a setting with which it replaces nothing.
func TestReplaceMachines_Lines(t *testing.T) {
	const releases = `[{"Namespace": "infra", "Name": "nodes", "Spec": {"owner": {"kind": "stack", "namespace": "infra", "name": "base"}},
		"Status": {"resources": [{"type": "object", "name": "norca.io/NodeGroup/web"}, {"type": "job", "name": "x"}]}}]`
	run, _, f, _ := replaceRun(t, `{"rolling": {"mode": "paused"}}`)
	f.releases = releases
	contains(t, run(), "[OK] The node group web", `it has rolling.mode = "paused"`,
		"[WARN] The node group web belongs to the release infra/nodes of the stack infra/base, whose next run")
	run, _, f, _ = replaceRun(t, `{"enforce": false}`)
	f.fails = "/v1/releases"
	contains(t, run(), "nobody can tell which releases own", "[OK] The node group web", "it has enforce = false")
}

// Nothing is changed when no machine that runs is behind, when nobody knows the machines, in a
// limited run and without the flag.
func TestReplaceMachines_Nothing(t *testing.T) {
	for name, change := range map[string]func(*Runner, *fakeMachines){
		"all followed":  func(_ *Runner, f *fakeMachines) { f.list = f.list[1:] },
		"only one down": func(_ *Runner, f *fakeMachines) { f.list[0].Status = "down" },
		"unknown":       func(_ *Runner, f *fakeMachines) { f.fails = nodesPath },
		"no groups":     func(_ *Runner, f *fakeMachines) { f.fails = "/v1/objects/" },
		"its group is gone": func(_ *Runner, f *fakeMachines) {
			delete(f.groups, "web")
		},
		"no Variable yet": func(r *Runner, _ *fakeMachines) { r.caProgress.VariableStep = caPrepared },
		"limited":         func(r *Runner, _ *fakeMachines) { r.Selection = &Selection{} },
		"no flag":         func(r *Runner, _ *fakeMachines) { r.ReplaceMachines = false },
	} {
		t.Run(name, func(t *testing.T) {
			run, r, f, _ := replaceRun(t, `{"count": 2}`)
			change(r, f)
			out := run()
			if f.count("PUT") > 0 || r.caProgress.Replaced != nil {
				t.Errorf("%q, %+v", f.calls, r.caProgress.Replaced)
			}
			quiet := slices.Contains([]string{"limited", "no flag"}, name)
			if quiet != (out == "") || !quiet && !strings.Contains(out, "--replace-machines") {
				t.Errorf("it says %q", out)
			}
		})
	}
}

// When the note cannot be saved, no group is changed.
func TestReplaceMachines_NotNoted(t *testing.T) {
	_, r, f, _ := replaceRun(t, `{"count": 2}`)
	ts := []*target{{node: &r.plan.Inventory.Masters[0], isMaster: true, paths: r.targets(r.plan.Inventory.Masters, true)[0].paths, conn: f.conn()}}
	if err := r.lookAtMachines(t.Context(), ts); err != nil {
		t.Fatal(err)
	}
	r.caDisk = &stoppingDisk{r.caRotationFiles().disk, 0}
	if err := r.replaceMachines(t.Context(), ts); !errors.Is(err, errStopped) || f.count("PUT") > 0 {
		t.Errorf("%v, %q", err, f.calls)
	}
}
