// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The step began in another region. This one looks at its machines before it restarts a server,
// because one that joined after its last apply loses the cluster then.
func TestApplyRotation_StepOfAnotherRegion(t *testing.T) {
	for _, immediately := range []bool{false, true} {
		c := newCACluster(t)
		us := c.beside(caPlanUS)
		c.rotate(RotateCAOptions{})
		c.applied()
		us.applied()
		if immediately {
			c.hurries()
			c.machines.list = []*fakeMachine{joinedByHand("mine")}
		}
		if out := c.applied(); strings.Contains(out, "began in another run") || strings.Contains(out, `The step "issue" takes the cluster from 1 machine`) != immediately {
			t.Errorf("immediately %t: the run that begins the step says\n%s", immediately, out)
		}
		c.want(caIssue)

		us.machines.list = []*fakeMachine{joinedByHand("extra")} // it has the CA file of before
		for _, h := range us.hosts {
			h.writes = 0
		}
		r, _ := us.newRun()
		if _, err := us.previewWith(t, r); err != nil {
			t.Fatal(err)
		}
		const want = `The step "issue" began in another run, and it takes the cluster from 1 machine outside the plan: extra`
		contains(t, strings.Join(r.Notes().Warnings, "\n"), want)
		out := us.applied()
		if at, restart := strings.Index(out, want), strings.Index(out, "Rolling restart of Master nodes"); at < 0 || at > restart {
			t.Errorf("immediately %t: not before the restart:\n%s", immediately, out)
		}
		if n := strings.Count(out, want); n != 1 {
			t.Errorf("immediately %t: %d times", immediately, n)
		}
		if out := us.applied(); strings.Contains(out, "began in another run") {
			t.Errorf("immediately %t: the servers have the step already:\n%s", immediately, out)
		}
	}
}

// // A server that comes back from an older disk does not take the cluster from machines that somebody
// confirmed for the step, also when another one joined since.
func TestStepOfAnotherRegion_ServerFromAnOlderDisk(t *testing.T) {
	quickPolls(t)
	c := newCACluster(t)
	us := c.beside(caPlanUS)
	c.rotate(RotateCAOptions{})
	c.applied()
	us.applied()
	restore := c.saved("10.0.0.3")
	c.machines.list = []*fakeMachine{joinedByHand("extra")}
	c.confirming(caTrust)
	c.confirming(caIssue)
	c.want(caIssue)
	for _, late := range []bool{false, true} {
		if late {
			c.machines.list = append(c.machines.list, joinedByHand("late"))
			c.applied()
		}
		restore()
		if out := c.applied(); strings.Contains(out, "began in another run") {
			t.Errorf("another machine %t:\n%s", late, out)
		}
	}
}

// Machines that followed are not named, and one that nobody could read is no lost one.
func TestStepOfAnotherRegion_Followed(t *testing.T) {
	since := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	r, ts, f, _ := lookRun(t, caIssue, since, scaledAt("new", since.Add(time.Hour)), scaledAt("old", since.Add(-day)))
	out := &strings.Builder{}
	r.Out, r.caProgress.VariableStep, r.caProgress.Confirmed = out, caTrust, &caConfirmed{Step: caTrust}
	for _, target := range ts {
		target.isMaster, target.caLevel = true, caHasBoth
	}
	rot, progress := r.rotation, r.caProgress
	if err := r.sayLeftBehind(t.Context(), ts); err != nil {
		t.Fatal(err)
	}
	contains(t, out.String(), "1 machine outside the plan: old. Node scaling makes new machines in place of its own. Any other one")
	out.Reset()
	f.list[1].meta["norca.scale.protect"] = "true"
	if err := r.sayLeftBehind(t.Context(), ts); err != nil {
		t.Fatal(err)
	}
	contains(t, out.String(), "in place of its own, but not of 1 machine: old. They are protected")
	if r.rotation != rot || r.caProgress != progress || r.rotation.Step != caIssue || r.caProgress.Followed != "" {
		t.Error("the look changed the state of the run")
	}

	// The Variable has the CAs of the step already, so an apply of this region said it before.
	out.Reset()
	r.caProgress.NodeScaling, r.caProgress.VariableStep, f.calls = true, caIssue, nil
	if err := r.sayLeftBehind(t.Context(), ts); err != nil || out.String() != "" || len(f.calls) > 0 {
		t.Errorf("the Variable is of the step: %v, %q, %d calls", err, out, len(f.calls))
	}
	r.caProgress.NodeScaling, r.caProgress.VariableStep = false, caTrust

	// Every machine followed the step already.
	r.caProgress.Followed = caIssue
	if err := r.sayLeftBehind(t.Context(), ts); err != nil || out.String() != "" || len(f.calls) > 0 {
		t.Errorf("all followed: %v, %q, %d calls", err, out, len(f.calls))
	}
	r.caProgress.Followed = ""

	reads := joinReads
	t.Cleanup(func() { joinReads = reads })
	joinReads = 0
	f.list = []*fakeMachine{joinedAt("renewed", since.Add(-day), since.Add(time.Hour), since.Add(time.Hour))}
	if err := r.sayLeftBehind(t.Context(), ts); err != nil {
		t.Fatal(err)
	}
	if contains(t, out.String(), "no apply has read yet whether 1 machine"); strings.Contains(out.String(), "takes the cluster") {
		t.Errorf("a machine that can have followed counts as lost: %q", out)
	}

	out.Reset()
	f.fails = nodesPath
	if err := r.sayLeftBehind(t.Context(), ts); err != nil {
		t.Fatal(err)
	}
	contains(t, out.String(), "Nobody can tell which machines outside the plan lose the cluster")

	out.Reset()
	f.fails, f.calls = "", nil
	for _, target := range ts {
		target.caLevel = caNextSigns
	}
	if err := r.sayLeftBehind(t.Context(), ts); err != nil || out.String() != "" || len(f.calls) > 0 {
		t.Errorf("the servers have the step: %v, %q, %d calls", err, out, len(f.calls))
	}
}

// install writes the list of installed nodes of a region, as its applies do it.
func install(t *testing.T, plan *config.DeploymentPlan, vault *crypto.Vault, region string, nodes ...string) {
	t.Helper()
	store := state.New(plan, vault)
	inst, err := store.LoadInstalled(region)
	if err != nil {
		t.Fatal(err)
	}
	clear(inst.Nodes)
	for _, key := range nodes {
		inst.Nodes[key] = &state.InstalledNode{Role: config.RoleClient, Node: config.NodeConfig{Host: key, Hostname: key}, State: state.StateInstalled}
	}
	if err := store.SaveInstalled(inst); err != nil {
		t.Fatal(err)
	}
}

// done writes the progress of a region: the nodes that finished a step, and that no other machine
// is behind.
func (c *rotationCase) done(t *testing.T, region string, step caStep, nodes ...string) {
	t.Helper()
	reg := c.rot.newRegion()
	reg.Followed = c.rot.Step
	for _, key := range nodes {
		reg.Nodes[key] = step
	}
	if err := c.files().writeRegion(region, reg); err != nil {
		t.Fatal(err)
	}
}

// waiting is what a step waits for: "region: node node", in one line.
func (c *rotationCase) waiting(t *testing.T) string {
	t.Helper()
	waits, err := c.reader().waits(c.rot)
	if err != nil {
		t.Fatal(err)
	}
	var res []string
	for _, w := range waits {
		text := w.region + ": " + strings.Join(w.nodes, " ")
		if w.err != nil {
			text = w.region + ": error"
		}
		if w.variable {
			text += " +variable"
		}
		if w.machines {
			text += " +machines"
		}
		res = append(res, text)
	}
	return strings.Join(res, "; ")
}

// A step is finished when every installed node of every region with this CA has it.
func TestCARotation_Waits(t *testing.T) {
	c := newRotationCase(t, testVault(t), false).at(t, caTrust)
	check := func(name, want string) {
		t.Helper()
		if got := c.waiting(t); got != want {
			t.Errorf("%s: waits for %q, want %q", name, got, want)
		}
	}
	check("no node is installed", "")
	install(t, c.plan, c.vault, "eu", "s1", "vm-01")
	install(t, c.plan, c.vault, "us", "u1")
	install(t, c.plan, c.vault, "ap") // a region whose last node was removed
	check("nobody began", "eu: s1 vm-01; us: u1")
	c.done(t, "eu", caTrust, "s1")
	c.done(t, "ap", caTrust)
	check("half of a region", "eu: vm-01; us: u1")
	c.done(t, "eu", caTrust, "s1", "vm-01", "gone")
	check("one region", "us: u1")
	c.done(t, "us", caPrepared, "u1")
	check("a node of the step before", "us: u1")

	other := c.rot.newRegion()
	other.OtherCA = true
	if err := c.files().writeRegion("us", other); err != nil {
		t.Fatal(err)
	}
	check("a region with another CA", "")
	c.done(t, "us", caTrust, "u1")
	check("all regions", "")
	if err := c.files().advance(c.rot, caIssue); err != nil {
		t.Fatal(err)
	}
	check("the next step", "eu: s1 vm-01 +machines; us: u1 +machines")
	list := state.New(c.plan, nil).Path("nodes-us.json")
	if err := os.Rename(list, list+".gone"); err != nil {
		t.Fatal(err)
	}
	check("a region whose list was moved away", "eu: s1 vm-01 +machines")
}

// A region with node scaling has not finished a step before its Variable has the CAs of the step.
// This holds for a region of another plan too.
func TestCARotation_WaitsForTheVariable(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caTrust)
	install(t, c.plan, nil, "us", "u1")
	for _, tt := range []struct {
		scaling bool
		written caStep
		node    caStep
		want    string
	}{
		{true, "", caTrust, "us:  +variable"},
		{true, caPrepared, caTrust, "us:  +variable"},
		{true, caTrust, caTrust, ""},
		{true, "", caPrepared, "us: u1 +variable"},
		{false, "", caTrust, ""},
	} {
		reg := c.rot.newRegion()
		reg.Followed = caTrust
		reg.Nodes["u1"], reg.NodeScaling, reg.VariableStep = tt.node, tt.scaling, tt.written
		if err := c.files().writeRegion("us", reg); err != nil {
			t.Fatal(err)
		}
		if got := c.waiting(t); got != tt.want {
			t.Errorf("%+v: it waits for %q", tt, got)
		}
	}
	reg := c.rot.newRegion()
	reg.Nodes["u1"], reg.NodeScaling = caTrust, true
	if err := c.files().writeRegion("us", reg); err != nil {
		t.Fatal(err)
	}
	waits, err := c.reader().waits(c.rot)
	if err != nil || len(waits) != 1 {
		t.Fatalf("%+v, %v", waits, err)
	}
	contains(t, waits[0].text(caTrust), `"us"`, `"trust"`, "the Variable of node scaling", "Apply its plan")
	if text := waits[0].text(caTrust); strings.Contains(text, " on ") {
		t.Errorf("it names nodes: %s", text)
	}
}

// A region waits for its machines outside the plan before the steps that take something from them.
func TestCARotation_WaitsForTheMachines(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caPrepared)
	install(t, c.plan, nil, "us", "u1")
	for _, tt := range []struct {
		step, followed caStep
		want           string
	}{
		{caTrust, "", "us:  +machines"},
		{caTrust, caTrust, ""},
		{caIssue, caTrust, "us:  +machines"},
		{caIssue, caIssue, ""},
		{caDrop, caIssue, ""},
	} {
		if c.rot.Step != tt.step {
			if err := c.files().advance(c.rot, tt.step); err != nil {
				t.Fatal(err)
			}
		}
		reg := c.rot.newRegion()
		reg.Nodes["u1"], reg.Followed = tt.step, tt.followed
		if err := c.files().writeRegion("us", reg); err != nil {
			t.Fatal(err)
		}
		if got := c.waiting(t); got != tt.want {
			t.Errorf("%+v: it waits for %q", tt, got)
		}
	}
	text := caWait{region: "us", machines: true}.text(caTrust)
	contains(t, text, "machines outside the plan", "norca-deployer plan", "Apply its plan")
}

// Nobody began with the next CA at the step prepared. After a cancel only the regions count whose
// nodes can have it.
func TestCARotation_WaitsAtTheEnds(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caPrepared)
	install(t, c.plan, nil, "eu", "s1")
	install(t, c.plan, nil, "us", "u1")
	if got := c.waiting(t); got != "" {
		t.Errorf("prepared waits for %q", got)
	}
	if err := c.files().advance(c.rot, caTrust); err != nil {
		t.Fatal(err)
	}
	c.done(t, "eu", caTrust, "s1")
	if err := c.files().advance(c.rot, caCancel); err != nil {
		t.Fatal(err)
	}
	if got := c.waiting(t); got != "eu: s1" {
		t.Errorf("a cancel waits for %q", got)
	}
}

// Nobody knows how far a region is whose files cannot be read, so the step waits for it.
func TestCARotation_WaitsForWhatCannotBeRead(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caTrust)
	install(t, c.plan, nil, "us", "u1")
	c.done(t, "us", caTrust, "u1")
	progress := c.files().regionPath("us")
	good := readFile(t, progress)
	for name, text := range map[string]string{"broken": "{", "newer": `{"version": 2, "nodes": 1}`, "without a version": "{}"} {
		if err := os.WriteFile(progress, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		waits, err := c.reader().waits(c.rot)
		if err != nil || len(waits) != 1 || waits[0].err == nil || !strings.Contains(waits[0].err.Error(), progress) {
			t.Fatalf("%s: %+v, %v", name, waits, err)
		}
		if newer := errors.Is(waits[0].err, errNewerCARotation); newer != (name == "newer") {
			t.Errorf("%s: %v", name, waits[0].err)
		}
	}
	// The file of an earlier rotation says nothing about this one.
	old := strings.Replace(good, c.rot.Next, c.rot.Old, 1)
	if err := os.WriteFile(progress, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := c.waiting(t); got != "us: u1" {
		t.Errorf("with the file of an earlier rotation: %q", got)
	}
	writeFiles(t, c.plan.BaseDir(), map[string]string{"certs/ca-rotation-us.json": good, ".norca-deployer/nodes-us.json": "{"})
	if got := c.waiting(t); got != "us: error" {
		t.Errorf("a broken list: %q", got)
	}
}

// A list in plain text is encrypted by the applies of its region alone. Another one could write an
// old list over a new one.
func TestCARotation_WaitsLeavesTheLists(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caTrust)
	install(t, c.plan, nil, "us", "u1")
	c.vault = testVault(t)
	before := dirTree(t, c.plan.BaseDir())
	if waits, err := c.files().waits(c.rot); err != nil || len(waits) != 1 {
		t.Fatalf("%+v, %v", waits, err)
	}
	sameTree(t, before, dirTree(t, c.plan.BaseDir()))
}

// The user can see for what the step waits, and what a region is that will never finish it.
func TestCAWait_Text(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caTrust)
	install(t, c.plan, nil, "eu", "s1", "vm-01")
	install(t, c.plan, nil, "us", "u1")
	waits, err := c.reader().waits(c.rot)
	if err != nil || len(waits) != 2 {
		t.Fatalf("%+v, %v", waits, err)
	}
	if text := (caWait{region: "eu", own: true, machines: true}).text(caTrust); strings.Contains(text, "gone") {
		t.Errorf("no node waits: %s", text)
	}
	list := state.New(c.plan, nil).Path("nodes-us.json")
	for i, want := range [][]string{
		{`"eu"`, "s1, vm-01", `"trust"`, "gone for good", "inventory.decommission", "unreachable: true"},
		{`"us"`, "u1", `"trust"`, list, "move", "the rotation does not reach nodes of it that still run", "another CA"},
	} {
		text := waits[i].text(c.rot.Step)
		for _, w := range want {
			if !strings.Contains(text, w) {
				t.Errorf("%s\nwants %q", text, w)
			}
		}
		if own := i == 0; own == strings.Contains(text, "move") || strings.Contains(text, "\n") {
			t.Errorf("the own region %t: %q", own, text)
		}
	}
}

// The end of a rotation removes the files of all regions. When it stops anywhere, the next run
// goes on with it, and no region has to begin its step again.
func TestCARotationFiles_EndStopsAtEveryPoint(t *testing.T) {
	regionFiles := func(c *rotationCase) []string {
		names, err := fs.Glob(os.DirFS(c.path("certs")), "ca-rotation*.json")
		if err != nil {
			t.Fatal(err)
		}
		return names
	}
	for _, step := range []caStep{caDrop, caCancel} {
		stops := 0
		for ; ; stops++ {
			c := newRotationCase(t, nil, false).at(t, step)
			for _, region := range []string{"eu", "us"} {
				install(t, c.plan, nil, region, "n1")
				c.done(t, region, step, "n1")
			}
			f := c.files()
			f.disk = &stoppingDisk{f.disk, stops}
			err := f.end(c.rot)
			if err == nil {
				if names := regionFiles(c); len(names) > 0 {
					t.Errorf("%s: %q are left", step, names)
				}
				break
			}
			if !errors.Is(err, errStopped) {
				t.Fatal(err)
			}
			if stops > 0 && c.files().none() {
				t.Fatalf("%s, stop %d: an error, and nothing is left", step, stops)
			}
			rot, err := c.files().readEnded()
			if err != nil {
				t.Fatalf("%s, stop %d: %v", step, stops, err)
			}
			if ended := stops > 0; rot.ended != ended { // before the first change nothing happened
				t.Errorf("%s, stop %d: ended %t", step, stops, rot.ended)
			}
			if names := regionFiles(c); rot.ended && len(names) > 0 {
				t.Errorf("%s, stop %d: %q are left", step, stops, names)
			}
			if got := c.waiting(t); !rot.ended && got != "" {
				t.Errorf("%s, stop %d: it waits for %q again", step, stops, got)
			}
		}
		if stops < 4 { // the state, two regions, the state again
			t.Errorf("%s: the end has only %d changes", step, stops)
		}
	}
}

// What the last step finished is no rotation any more: a new one can begin, and there is none to
// cancel.
func TestRotateCA_AfterAnEndThatStopped(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		c := newRotationCase(t, nil, false).at(t, caDrop)
		f := c.files()
		f.disk = &stoppingDisk{f.disk, 1}
		if err := f.end(c.rot); !errors.Is(err, errStopped) {
			t.Fatal(err)
		}
		res, err := rotateOrCancel(c.plan, nil, cancel)
		if cancel {
			if !errors.Is(err, errNoCARotation) {
				t.Errorf("cancel: %+v, %v", res, err)
			}
			continue
		}
		if err != nil || res.Old != caInfo(c.next.Certificate) || res.Step != string(caPrepared) {
			t.Errorf("a new rotation: %+v, %v", res, err)
		}
	}
}

// The file of a region has the times of the machines outside the plan too.
func TestCARegion_JSON(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caTrust)
	at := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	reg := c.rot.newRegion()
	reg.Nodes["s1"], reg.VariableAt, reg.VariableStep = caTrust, at, caTrust
	reg.Followed, reg.Renewed, reg.Confirmed = caTrust, []string{"id-1"}, &caConfirmed{caTrust, map[string]string{"id-2": "byhand"}}
	if err := c.files().writeRegion("eu", reg); err != nil {
		t.Fatal(err)
	}
	got, err := c.reader().readRegion(c.rot, "eu")
	if err != nil || got.Nodes["s1"] != caTrust || !got.VariableAt.Equal(at) || got.VariableStep != caTrust || got.OtherCA ||
		got.Followed != caTrust || !slices.Equal(got.Renewed, reg.Renewed) || got.Confirmed.Step != caTrust || got.Confirmed.Machines["id-2"] != "byhand" {
		t.Errorf("got %+v, %v", got, err)
	}
	if none, err := c.reader().readRegion(c.rot, "us"); none != nil || err != nil {
		t.Errorf("a region without a file: %+v, %v", none, err)
	}
	if text := readFile(t, c.path("certs/ca-rotation-eu.json")); !strings.HasPrefix(text, "{\n  \"version\": 1,\n") {
		t.Errorf("the file does not begin with its version: %.40s", text)
	}
	if text := readFile(t, c.path("certs/ca-rotation.json")); strings.Contains(text, "regions") {
		t.Errorf("the state has regions:\n%s", text)
	}
	if err := c.reader().writeRegion("eu", reg); !errors.Is(err, state.ErrReadOnly) {
		t.Errorf("a run that only reads: %v", err)
	}
}

// A region whose name the plan writes in other letters is the same one where the disk says so.
func TestCARotation_RegionInOtherLetters(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caTrust)
	install(t, c.plan, nil, "EU", "s1")
	oneName := true
	if _, err := os.Stat(state.New(c.plan, nil).Path("nodes-eu.json")); err != nil {
		oneName = false
	}
	c.done(t, "eu", caTrust, "s1")
	want := "EU: s1"
	if oneName {
		want = ""
	}
	if got := c.waiting(t); got != want {
		t.Errorf("waits for %q, want %q", got, want)
	}
	if err := c.files().advance(c.rot, caIssue); err != nil {
		t.Fatal(err)
	}
	waits, err := c.reader().waits(c.rot)
	if err != nil || len(waits) != 1 || waits[0].own != oneName {
		t.Errorf("%+v, %v", waits, err)
	}
	names, err := c.reader().regionNames()
	if wantNames := []string{"EU", "eu"}; err != nil || !oneName && !slices.Equal(names, wantNames) || oneName && !slices.Equal(names, wantNames[1:]) {
		t.Errorf("regions %s, %v", fmt.Sprint(names), err)
	}
}

func TestShowCARotation_Regions(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caTrust)
	install(t, c.plan, nil, "us", "u1")
	show := func() *CARotationReport {
		t.Helper()
		res, err := ShowCARotation(c.plan, nil)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := show(); !slices.Equal(res.Regions, []string{"eu", "us"}) || len(res.Waits) != 1 || !strings.Contains(res.Waits[0], "u1") || res.Warnings != nil {
		t.Errorf("got %+v", res)
	}
	c.done(t, "us", caTrust, "u1")
	if res := show(); res.Waits != nil {
		t.Errorf("it waits for %q", res.Waits)
	}
	// The rotation is shown also when nobody can read a list.
	writeFiles(t, c.plan.BaseDir(), map[string]string{".norca-deployer/nodes-us.json": "{"})
	if res := show(); len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "nodes-us.json") || len(res.Waits) != 1 {
		t.Errorf("got %+v", res)
	}
}
