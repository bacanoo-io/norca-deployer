// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// hurries begins a rotation in which one apply does all steps.
func (c *caCluster) hurries() (next []byte, nextKey string) {
	c.t.Helper()
	c.rotate(RotateCAOptions{Immediately: true, Yes: true})
	_, next = c.caPEMs()
	return next, c.nextKey()
}

// losesMachines says that the machines outside the plan may lose the nodes.
func (c *caCluster) losesMachines() {
	for _, m := range c.machines.list {
		c.apart[m.Name] = true
	}
}

// One apply does the three steps, each with the restart of all agents. No agent loses the others.
func TestImmediately_WholeWay(t *testing.T) {
	c := newCACluster(t)
	next, nextKey := c.hurries()
	out := c.applied()
	c.want("")
	c.allHave("the end", next)
	c.hasKey("the end", c.plan, next, nextKey)
	round := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.11", "10.0.0.12"}
	if len(c.starts) != 15 {
		t.Fatalf("%q started", c.starts)
	}
	for i := range 3 {
		got := c.starts[5*i : 5*i+5]
		if slices.Sort(got[3:]); !slices.Equal(got, round) { // the clients restart side by side
			t.Errorf("step %d: %q started", i+1, got)
		}
	}
	retired, err := filepath.Glob(filepath.Join(c.plan.BaseDir(), "certs", "retired", "*[0-9a-f].pem"))
	if err != nil || len(retired) != 1 {
		t.Fatal(retired, err)
	}
	contains(t, out, `to "trust"`, `to "issue"`, `to "drop"`, "has ended", "security.pki.distrusted_ca_files", retired[0])
	for text, want := range map[string]int{OldBackups: 1, "[SUCCESS]": 1, "The next apply": 0, "distrusted_ca_files": 1} {
		if n := strings.Count(out, text); n != want {
			t.Errorf("%q is there %d times, want %d:\n%s", text, n, want, out)
		}
	}
	if !strings.HasSuffix(strings.TrimSpace(out), OldBackups) {
		t.Errorf("the line about the backups is not the last one:\n%s", out)
	}
	// The servers can refuse the old CA now.
	c.plan.Security.PKI = &config.PKIConfig{DistrustedCAFiles: []string{retired[0]}}
	c.applied()
}

// The state keeps how the rotation goes on. An apply that stopped anywhere needs no flag to go on,
// and one more ends the rotation.
func TestImmediately_StopAndGoOn(t *testing.T) {
	for all, stride := range map[bool]int{false: 5, true: 47} { // each stop needs a cluster of its own
		for name, cluster := range map[string]func(*testing.T) *caCluster{"": newCACluster, " with node scaling": scalingCluster} {
			for from := range 2 {
				t.Run(fmt.Sprintf("all %t%s %d", all, name, from), func(t *testing.T) {
					t.Parallel()
					stops, old := 0, 0
					for left := from * stride / 2; ; left += stride {
						c := cluster(t)
						c.losesMachines()
						next, nextKey := c.hurries()
						c.kill = &killer{all: all, left: left}
						was := c.step()
						out, err := c.run()
						over := c.kill.over
						c.kill = nil
						if !over {
							if err != nil {
								t.Fatal(err)
							}
							break
						}
						stops++
						if c.step() != was {
							old++
							if strings.Count(out, OldBackups) != 1 {
								t.Errorf("stop %d: the backups are old, and the apply says:\n%s", left, out)
							}
						}
						if c.step() != "" {
							c.applied()
						}
						c.want("")
						c.allHave(fmt.Sprint("stop ", left), next)
						if c.hasKey(fmt.Sprint("stop ", left), c.plan, next, nextKey); t.Failed() {
							t.FailNow()
						}
					}
					if stops < 5 || old < 4 {
						t.Errorf("the run stopped only %d times, and %d times after a change of the step", stops, old)
					}
				})
			}
		}
	}
}

// Ctrl+C between two steps ends the apply there.
func TestImmediately_Interrupted(t *testing.T) {
	c := newCACluster(t)
	next, nextKey := c.hurries()
	ctx, cancel := context.WithCancel(t.Context())
	last := c.hosts["10.0.0.12"]
	answer := last.answer
	last.answer = func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "systemctl restart norca") {
			cancel()
		}
		return answer(cmd)
	}
	out, err := c.runUntil(ctx)
	if !errors.Is(err, context.Canceled) || strings.Count(out, OldBackups) != 1 {
		t.Errorf("%v\n%s", err, out)
	}
	c.want(caTrust)
	last.answer = answer
	c.applied()
	c.want("")
	c.hasKey("interrupted", c.plan, next, nextKey)
}

// Ctrl+C at the end of a step, when no node is left to restart, keeps the step too.
func TestImmediately_InterruptedAtTheEnd(t *testing.T) {
	c := scalingCluster(t)
	c.losesMachines()
	c.hurries()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := c.hosts["10.0.0.1"]
	answer := first.answer
	first.answer = func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, nodesPath) && c.started() {
			cancel()
		}
		return answer(cmd)
	}
	out, err := c.runUntil(ctx)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), `interrupted before the step "issue"`) {
		t.Errorf("%v\n%s", err, out)
	}
	c.want(caTrust)

	// The command plan names the machines that the next apply takes the cluster from.
	first.answer = answer
	for _, h := range c.hosts {
		h.writes = 0
	}
	r, _ := c.newRun()
	if _, err := c.previewWith(t, r); err != nil {
		t.Fatal(err)
	}
	warnings := strings.Join(r.Notes().Warnings, "\n")
	contains(t, warnings, `The step "issue" takes the cluster from 2 machines`)
	if strings.Contains(warnings, "--replace-machines") {
		t.Errorf("the plan speaks of a wait: %s", warnings)
	}
}

// A node of the plan that did not follow stops the apply at its step. The next apply goes on, also
// when the node was decommissioned.
func TestImmediately_NodeIsLost(t *testing.T) {
	for _, host := range []string{"10.0.0.2", "10.0.0.12"} {
		for _, gone := range []bool{false, true} {
			c := newCACluster(t)
			next, nextKey := c.hurries()
			first := c.hosts["10.0.0.1"]
			answer, starts := first.answer, 0
			first.answer = func(cmd string) (string, error, bool) {
				if strings.Contains(cmd, "systemctl restart norca") {
					if starts++; starts == 2 { // in the step issue
						c.mu.Lock()
						c.down[host] = true
						c.mu.Unlock()
						c.hosts[host].answer = func(string) (string, error, bool) { return "", errors.New("connection reset"), true }
					}
				}
				return answer(cmd)
			}
			quickPolls(t)
			timeout := c.plan.Upgrade.HealthTimeout
			c.plan.Upgrade.HealthTimeout = 1
			out, err := c.run()
			c.plan.Upgrade.HealthTimeout = timeout
			if err == nil || !strings.Contains(err.Error(), host) || strings.Count(out, OldBackups) != 1 {
				t.Errorf("%s is away: %v\n%s", host, err, out)
			}
			c.want(caIssue)
			first.answer = answer
			if gone && host == "10.0.0.12" {
				c.plan.Inventory.Clients = c.plan.Inventory.Clients[:1]
				c.plan.Inventory.Decommission = []config.DecommissionNode{{Hostname: "c2", Unreachable: true}}
				delete(c.agents, host)
				delete(c.hosts, host)
			} else {
				c.down[host] = false
				c.answers(host)
			}
			c.applied()
			c.want("")
			c.allHave(host, next)
			c.hasKey(host, c.plan, next, nextKey)
		}
	}
}

// The servers have no leader for a while after each restart. The next server waits for one.
func TestImmediately_LeaderChange(t *testing.T) {
	quickPolls(t)
	c := newCACluster(t)
	next, nextKey := c.hurries()
	without := 0
	for host, h := range c.hosts {
		answer := h.answer
		h.answer = func(cmd string) (string, error, bool) {
			c.mu.Lock()
			restarts := strings.Contains(cmd, "systemctl restart norca") && c.isServer(host)
			if restarts && without > 0 {
				t.Errorf("%s restarts while there is no leader", host)
			}
			if restarts {
				without = 3
			} else if strings.Contains(cmd, "/v1/status/leader") && without > 0 {
				without--
				c.mu.Unlock()
				return answer200 + `""`, nil, true
			}
			c.mu.Unlock()
			return answer(cmd)
		}
	}
	c.applied()
	c.want("")
	c.hasKey("the end", c.plan, next, nextKey)
}

// Each step waits for the people who unseal the servers.
func TestImmediately_SealedServers(t *testing.T) {
	quickPolls(t)
	c := newCACluster(t)
	c.plan.Keyring = &config.KeyringConfig{Seal: config.KeyringSealShares, Shares: 3, Threshold: 2}
	c.applied()
	c.hurries()
	c.seals = true
	unseals := 0
	for host, h := range c.hosts {
		answer, asked := h.answer, 0
		h.answer = func(cmd string) (string, error, bool) {
			c.mu.Lock()
			if strings.Contains(cmd, sealPath) && c.sealed[host] {
				if asked++; asked%3 == 0 {
					unseals++
					delete(c.sealed, host) // people entered their shares
				}
			}
			for other := range c.sealed {
				if strings.Contains(cmd, "systemctl restart norca") && c.isServer(host) {
					t.Errorf("%s restarts while %s is sealed", host, other)
				}
			}
			c.mu.Unlock()
			return answer(cmd)
		}
	}
	c.applied()
	c.want("")
	if unseals+len(c.sealed) != 9 {
		t.Errorf("%d unseals, and %d servers are sealed at the end, want 9 together", unseals, len(c.sealed))
	}
}

// A step needs all regions. Each apply goes as far as it can, and says which plans come next.
func TestImmediately_TwoRegions(t *testing.T) {
	c := newCACluster(t)
	us := c.beside(caPlanUS)
	next, nextKey := c.hurries()
	contains(t, c.applied(), "in this order", "us, eu, us", "eu 1 time, us 2 times")
	c.want(caTrust)
	contains(t, us.applied(), "eu, us", "eu 1 time, us 1 time")
	if c.want(caIssue); len(us.starts) != 4 {
		t.Errorf("us: %q started", us.starts)
	}
	out := c.applied()
	contains(t, out, "in this order: us (us 1 time)")
	if c.want(caDrop); len(c.starts) != 10 || strings.Count(out, OldBackups) != 1 {
		t.Errorf("eu: %q started\n%s", c.starts, out)
	}
	contains(t, us.applied(), "has ended", "distrusted_ca_files")
	c.want("")
	c.allHave("eu", next)
	us.allHave("us", next)
	c.hasKey("the end", c.plan, next, nextKey)
}

func TestAppliesLeft(t *testing.T) {
	for _, tt := range []struct {
		step            caStep
		pending, others string
		want            string
	}{
		{caTrust, "a", "a", "a"},
		{caTrust, "a b", "a b", "a b a b"},
		{caTrust, "b", "a b", "b a b"},
		{caIssue, "a", "a b", "a b"},
		{caDrop, "b", "a b", "b"},
		{caDrop, "b a", "a b", "b a"},
		{caTrust, "a b c", "a b c", "a b c a b a c"},
	} {
		if got := strings.Join(appliesLeft(tt.step, strings.Fields(tt.pending), strings.Fields(tt.others)), " "); got != tt.want {
			t.Errorf("%s, %q: got %q, want %q", tt.step, tt.pending, got, tt.want)
		}
	}
}

// A region with another CA has no part in the order.
func TestOrderOfApplies(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caTrust)
	region := c.plan.Metadata.Region
	install(t, c.plan, nil, region, "s1")
	install(t, c.plan, nil, "other", "o1")
	other := c.rot.newRegion()
	for otherCA, want := range map[bool]string{false: region + " 2 times", true: ""} {
		other.OtherCA = otherCA
		if err := c.files().writeRegion("other", other); err != nil {
			t.Fatal(err)
		}
		order, err := c.files().orderOfApplies(c.rot, []string{region})
		if err != nil || !strings.Contains(order, want) || (order == "") != otherCA {
			t.Errorf("another CA %t: %q, %v, want %q", otherCA, order, err, want)
		}
	}
}

// No step waits for the machines outside the plan. The apply names those that lose the cluster.
func TestImmediately_NodeScaling(t *testing.T) {
	c := scalingCluster(t)
	c.losesMachines()
	next, _ := c.hurries()
	old, _ := c.caPEMs()
	out := c.confirming(caPrepared)
	c.want("")
	c.scalesWith(next)
	contains(t, out, "--ca-rotation-confirm prepared was not taken: a rotation that was begun with --immediately waits for no machine")
	for _, step := range []string{"issue", "drop"} {
		contains(t, out, fmt.Sprintf(`[WARN] The step %q takes the cluster from 2 machines outside the plan: joined, scaled`, step))
		if strings.Index(out, fmt.Sprintf("The step %q takes", step)) > strings.Index(out, fmt.Sprintf("to %q\n", step)) {
			t.Errorf("%s: the machines are named after the step begins:\n%s", step, out)
		}
	}
	if strings.Contains(out, "--replace-machines") || strings.Contains(out, "next step waits") {
		t.Errorf("the apply speaks of a wait:\n%s", out)
	}
	if pemCertificates(old)[0].Equal(pemCertificates(next)[0]) {
		t.Fatal("no rotation")
	}

	// New machines would come with the CA of before without the Variable, so its failure stops the
	// apply. The machines are not known then either, and that does not stop it.
	c = scalingCluster(t)
	c.losesMachines()
	next, _ = c.hurries()
	c.machines.fails = "/bootstrap/"
	if out, err := c.run(); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Errorf("no Variable: %v\n%s", err, out)
	}
	c.want(caTrust)
	c.machines.fails = nodesPath
	contains(t, c.applied(), "[WARN] Nobody can tell which machines outside the plan lose the cluster", "broken")
	c.want("")
	c.scalesWith(next)
}

// A limited apply cannot go from step to step.
func TestImmediately_Limited(t *testing.T) {
	c := newCACluster(t)
	c.hurries()
	const want = "--limit does not go with a rotation of the cluster CA that was begun with --immediately"
	if out, err := c.run("c1"); err == nil || !strings.Contains(err.Error(), want) || len(c.starts) > 0 {
		t.Errorf("%v\n%s", err, out)
	}
	for _, h := range c.hosts {
		h.writes = 0
	}
	if _, refusals := c.previewed("c1"); len(refusals) != 1 || !strings.Contains(refusals[0], want) {
		t.Errorf("the plan refuses %q", refusals)
	}
	c.want(caPrepared)
	// Nobody is in a hurry after a cancel.
	f := newCARotationFiles(c.plan, state.New(c.plan, nil), false)
	rot, err := f.read()
	if err == nil {
		err = f.advance(rot, caTrust)
	}
	if err != nil {
		t.Fatal(err)
	}
	c.cancel()
	c.applied("c1")
	c.applied()
	c.want("")
}

// Another apply that runs all the time keeps the step. This one does not try for ever.
func TestImmediately_AnotherApplyRuns(t *testing.T) {
	shortCALock(t, 5*time.Millisecond)
	c := newCACluster(t)
	c.hurries()
	other := func() {}
	last := c.hosts["10.0.0.12"]
	answer := last.answer
	last.answer = func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "systemctl restart norca") {
			other = (&rotationCase{plan: c.plan}).held(t, true)
		}
		return answer(cmd)
	}
	out := c.applied()
	contains(t, out, "Another apply runs", `"issue"`, "apply again")
	if c.want(caTrust); len(c.starts) != 5 {
		t.Errorf("%q started", c.starts)
	}
	last.answer = answer
	other()
	c.applied()
	c.want("")
}

// The plan and the check of the daemon say that one apply does all steps that are left.
func TestImmediately_PlanSaysAllSteps(t *testing.T) {
	c := newCACluster(t)
	texts := func() (plan, check string) {
		t.Helper()
		for _, h := range c.hosts {
			h.writes = 0
		}
		r, _ := c.newRun()
		if _, err := c.previewWith(t, r); err != nil {
			t.Fatal(err)
		}
		checker := NewNodeChecker(c.plan, c.vault)
		checker.connect = r.connect
		res, err := checker.Check(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(r.Notes().Warnings, "\n"), res.Rotation
	}
	c.rotate(RotateCAOptions{})
	if plan, check := texts(); strings.Contains(plan, "One apply does") || check != "" {
		t.Errorf("a slow rotation: %q, %q", plan, check)
	}
	c.hurries()
	const want = `is at the step "prepared". One apply does all steps that are left (trust, issue, drop)`
	plan, check := texts()
	contains(t, plan, want, "end with the first of these restarts")
	contains(t, check, want)
	c.applied()
	c.want("")
	if plan, check := texts(); strings.Contains(plan, "One apply does") || check != "" {
		t.Errorf("after the end: %q, %q", plan, check)
	}
}

// The operator never replaces a protected machine, and none of a group that enforces nothing. The
// question and the apply say so.
func TestImmediately_MachinesThatNobodyReplaces(t *testing.T) {
	c := newCACluster(t)
	if _, err := IssueNodeCA(c.plan, NodeCAOptions{Vault: c.vault}); err != nil {
		t.Fatal(err)
	}
	c.plan.NodeScaling = &config.NodeScalingConfig{Enabled: true}
	c.applied()
	f := c.machines
	f.groups = map[string]nodeGroup{"web": groupOf(t, `{"count": 1}`), "db": groupOf(t, `{"enforce": false}`)}
	for name, g := range f.groups {
		g["Name"] = name
	}
	old := f.now.Add(-day)
	keep, joined, still, other := scaledAt("keep", old), joinedAt("joined", old, time.Time{}, old), joinedAt("still", old, time.Time{}, old), scaledAt("other", old)
	keep.meta["norca.scale.protect"], joined.meta["norca.scale.protect"], still.meta["norca.node_group"] = "true", "true", "db"
	f.list = []*fakeMachine{keep, joined, still, other}
	const want = "Node scaling makes new machines in place of its own, but not of 3 machines: joined, keep, still. " +
		"They are protected (norca.scale.protect), or their node group has enforce = false. Drain and remove them yourself"
	asked, _, err := c.hurry(RotateCAOptions{}, true)
	if err != nil {
		t.Fatal(err)
	}
	contains(t, asked, "4 machines outside the plan lose the cluster: joined, keep, other, still. "+want)
	out := c.applied()
	contains(t, out, `The step "issue" takes the cluster from 4 machines outside the plan: joined, keep, other, still. `+want)
}

// / The plan can name the next CA of a user only when that signs, so it takes a second apply.
func TestImmediately_CAOfTheUser(t *testing.T) {
	c := caClusterOf(t, loadPlan(t, caPlanEU))
	o, _ := c.ownCA()
	o.Immediately, o.Yes = true, true
	c.applied()
	c.rotate(o)
	_, next := c.caPEMs()
	contains(t, c.applied(), `The step "drop" waits: `, "before the plan names the next one")
	if c.want(caIssue); len(c.starts) != 10 {
		t.Errorf("%q started", c.starts)
	}
	c.plan.Security.PKI = &config.PKIConfig{CACertPath: "pki/next.pem", CAKeyPath: "pki/next-key.pem"}
	out := c.applied()
	contains(t, out, "has ended", "the file of the old CA", "security.pki.distrusted_ca_files")
	c.want("")
	c.allHave("the end", next)
	if _, err := os.Stat(filepath.Join(c.plan.BaseDir(), "certs", "retired")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("files of the user were copied: %v", err)
	}
}

// The settings of an apply hold for all its passes, but for those that one pass has done.
func TestNextPass(t *testing.T) {
	c := newCACluster(t)
	r, out := c.newRun()
	r.Abort = t.Context()
	r.Adopt, r.AcceptRelease, r.ReplaceMachines = true, true, true
	r.ForceRestart, r.StartStoppedCluster, r.ConfirmCAStep = true, true, string(caTrust)
	r.caGoesOn, r.caProgress = true, &caRegion{}
	r.nextPass()
	if r.plan != c.plan || r.connect == nil || r.Out != out || r.Abort == nil || !r.Adopt || !r.AcceptRelease || !r.ReplaceMachines {
		t.Errorf("a setting is lost: %+v", r)
	}
	if r.ForceRestart || r.StartStoppedCluster || r.ConfirmCAStep != "" || r.caGoesOn || r.caProgress != nil {
		t.Errorf("the pass before is still there: %+v", r)
	}
}

// hurry runs pki rotate-ca --immediately with an answer. It returns the question with what was found.
func (c *caCluster) hurry(o RotateCAOptions, yes bool) (string, *CARotationReport, error) {
	c.t.Helper()
	o.Immediately = true
	r, _ := c.newRun()
	ask, asked := answering(yes)
	res, err := r.RotateCA(c.t.Context(), o, time.Now(), ask)
	return *asked, res, err
}

// The question has the machines that lose the cluster, the unseals and the restarts. A no changes
// nothing.
func TestHurry_Question(t *testing.T) {
	c := scalingCluster(t)
	c.plan.Keyring = &config.KeyringConfig{Seal: config.KeyringSealShares, Shares: 3, Threshold: 2}
	files := c.certs()
	for _, h := range c.hosts {
		h.writes = 0
	}
	asked, _, err := c.hurry(RotateCAOptions{}, false)
	if !errors.Is(err, errNotWanted) {
		t.Errorf("no: %v", err)
	}
	contains(t, asked, "(trust, issue, drop), with a rolling restart of all agents for each: 3 times",
		"2 machines outside the plan lose the cluster: joined, scaled", "9 unseals", "Begin the rotation?")
	if strings.Contains(asked, "in this order") || strings.Contains(asked, "are not counted") || strings.Contains(asked, "certificate of the next CA already") {
		t.Errorf("one region, and it says\n%s", asked)
	}
	if now := c.certs(); !maps.Equal(now, files) {
		t.Errorf("a no changed the files: %q, before %q", slices.Sorted(maps.Keys(now)), slices.Sorted(maps.Keys(files)))
	}
	for host, h := range c.hosts {
		if h.writes > 0 {
			t.Errorf("%s was written", host)
		}
	}
	c.machines.list = nil
	asked, _, err = c.hurry(RotateCAOptions{}, false)
	if contains(t, asked, "No machine outside the plan loses the cluster"); !errors.Is(err, errNotWanted) {
		t.Error(err)
	}
}

// A cluster that does not answer is no reason to keep a stolen key.
func TestHurry_NoAnswer(t *testing.T) {
	c := newCACluster(t)
	c.allDown("10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.11", "10.0.0.12")
	asked, res, err := c.hurry(RotateCAOptions{}, true)
	if err != nil || !res.Immediately || res.Hurried {
		t.Fatalf("%+v, %v", res, err)
	}
	contains(t, asked, "nobody can tell which ones there are", "s1", "no route to host")
	c.want(caPrepared)

	// The ACL token of the question is not in what it says.
	c = scalingCluster(t)
	c.machines.fails = nodesPath
	asked, _, err = c.hurry(RotateCAOptions{}, true)
	if contains(t, asked, "nobody can tell which ones there are", "broken"); err != nil || strings.Contains(asked, "secret-token") {
		t.Errorf("%v\n%s", err, asked)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c = newCACluster(t)
	r, _ := c.newRun()
	if _, err := r.RotateCA(ctx, RotateCAOptions{Immediately: true}, time.Now(), func([]string, string) bool {
		t.Error("it asks after an interrupt")
		return true
	}); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	c.want("")
}

// A rotation that runs becomes an immediate one, from its present step on.
func TestHurry_Running(t *testing.T) {
	for step, want := range map[caStep][]string{
		caPrepared: {"3 times", "9 unseals", "2 machines"},
		caTrust:    {"(issue, drop)", "2 times", "7 unseals", "2 machines"},
		caIssue:    {"(drop)", "1 time", "4 unseals", "1 machine outside the plan lose", ": scaled"},
	} {
		t.Run(string(step), func(t *testing.T) {
			t.Parallel()
			c := scalingCluster(t)
			c.follows = true
			c.to(step)
			_, next := c.caPEMs()
			nextKey := c.nextKey()
			files := newCARotationFiles(c.plan, state.New(c.plan, nil), false)
			if step != caPrepared { // one server still has to do the step
				rot, err := files.read()
				if err != nil {
					t.Fatal(err)
				}
				reg, err := files.readRegion(rot, "eu")
				if err != nil {
					t.Fatal(err)
				}
				delete(reg.Nodes, slices.Sorted(maps.Keys(reg.Nodes))[2])
				if step == caIssue { // the one with norca-join has its new certificate
					reg.Renewed = []string{c.machines.list[1].ID}
					c.machines.list[0].meta["norca.created_at"] = c.machines.now.Add(-24 * time.Hour).Format(time.RFC3339)
				}
				if err := files.writeRegion("eu", reg); err != nil {
					t.Fatal(err)
				}
			}
			if step == caIssue { // no apply read the record of its certificate yet
				rot, err := files.read()
				if err != nil {
					t.Fatal(err)
				}
				reg, err := files.readRegion(rot, "eu")
				if err != nil {
					t.Fatal(err)
				}
				renewed := reg.Renewed
				reg.Renewed = nil
				if err := files.writeRegion("eu", reg); err != nil {
					t.Fatal(err)
				}
				c.machines.list[1].record["renewed"], c.machines.list[1].changed = c.machines.now.Format(time.RFC3339), reg.VariableAt.Add(time.Hour)
				asked, _, _ := c.hurry(RotateCAOptions{}, false)
				contains(t, asked, "2 machines outside the plan lose", "Of these, 1 machine can have a certificate of the next CA already")
				reg.Renewed = renewed
				if err := files.writeRegion("eu", reg); err != nil {
					t.Fatal(err)
				}
			}
			c.plan.Keyring = &config.KeyringConfig{Seal: config.KeyringSealShares, Shares: 3, Threshold: 2}
			if _, _, err := c.hurry(RotateCAOptions{}, false); !errors.Is(err, errNotWanted) {
				t.Errorf("no: %v", err)
			}
			if rot, err := files.read(); err != nil || rot.Immediately {
				t.Errorf("a no changed the state: %+v, %v", rot, err)
			}
			asked, res, err := c.hurry(RotateCAOptions{}, true)
			if err != nil || !res.Hurried || !res.Immediately || res.Step != string(step) {
				t.Fatalf("%+v, %v", res, err)
			}
			contains(t, asked, append(want, "Go on with the rotation like this?")...)
			c.want(step)
			if _, _, err := c.hurry(RotateCAOptions{}, true); err == nil || !strings.Contains(err.Error(), "already") {
				t.Errorf("once more: %v", err)
			}
			c.plan.Keyring = nil
			c.follows = false
			c.losesMachines()
			c.applied()
			c.want("")
			c.hasKey("the end", c.plan, next, nextKey)
		})
	}
}

// A rotation that is given up or at its last step cannot be hurried, and one that runs takes no
// option of a new one.
func TestHurry_Refused(t *testing.T) {
	c := newCACluster(t)
	c.to(caTrust)
	refused := func(o RotateCAOptions, want string) {
		t.Helper()
		step := c.step()
		if asked, _, err := c.hurry(o, true); err == nil || !strings.Contains(err.Error(), want) || asked != "" {
			t.Errorf("%v, want %q, asked %q", err, want, asked)
		}
		c.want(step)
	}
	refused(RotateCAOptions{LostKey: true}, "begun already")
	refused(RotateCAOptions{CACert: "a.pem", CAKey: "b.pem"}, "begun already")
	c.cancel()
	refused(RotateCAOptions{}, "given up")
	c = newCACluster(t)
	c.to(caIssue)
	files := newCARotationFiles(c.plan, state.New(c.plan, nil), false)
	rot, err := files.read()
	if err == nil {
		err = files.advance(rot, caDrop)
	}
	if err != nil {
		t.Fatal(err)
	}
	refused(RotateCAOptions{}, "last step")
}

// The question has the order of the plans of all regions, and what nobody looked at.
func TestHurry_Regions(t *testing.T) {
	c := newCACluster(t)
	us := c.beside(caPlanUS)
	asked, _, _ := us.hurry(RotateCAOptions{}, false)
	contains(t, asked, "in this order: us, eu, us, eu (eu 2 times, us 2 times)", "of the region eu are not counted here")
	c.rotate(RotateCAOptions{})
	us.applied()
	c.applied()
	asked, _, _ = us.hurry(RotateCAOptions{}, false) // all have the step
	contains(t, asked, "in this order: us, eu, us (eu 1 time, us 2 times)")
	us.cancel()
	c.applied()
	us.applied()
	c.rotate(RotateCAOptions{})
	c.applied()
	asked, _, err := us.hurry(RotateCAOptions{}, true)
	if err != nil {
		t.Fatal(err)
	}
	contains(t, asked, "in this order: us, eu, us (eu 1 time, us 2 times)")
	us.applied()
	c.applied()
	us.applied()
	c.want("")
}

// A CA of the user needs a change of the plan in the middle.
func TestHurry_CAOfTheUser(t *testing.T) {
	c := caClusterOf(t, loadPlan(t, caPlanEU))
	o, _ := c.ownCA()
	c.applied()
	asked, res, err := c.hurry(o, true)
	if err != nil {
		t.Fatal(err)
	}
	contains(t, asked, `only from the step "issue" on`, "security.pki")
	contains(t, res.OldAfter, "the file of the old CA")
}

// Every node finished the step, and a client that is away ends the apply with an error. So this apply
// does not go on, and does not say so.
func TestImmediately_ClientAwayAfterTheStep(t *testing.T) {
	quickPolls(t)
	c := newCACluster(t)
	c.to(caIssue)
	files := newCARotationFiles(c.plan, state.New(c.plan, nil), false)
	rot, err := files.read()
	if err != nil {
		t.Fatal(err)
	}
	region, err := files.readRegion(rot, "eu")
	if err != nil {
		t.Fatal(err)
	}
	delete(region.Nodes, "c1") // it finishes the step in this apply
	if err := files.writeRegion("eu", region); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.hurry(RotateCAOptions{}, true); err != nil {
		t.Fatal(err)
	}
	c.down["10.0.0.12"] = true
	out, err := c.run()
	if err == nil || strings.Contains(out, "This apply goes on") || !strings.Contains(out, `finished the step "issue" of the rotation of the cluster CA. The next apply of the whole plan does the next one`) {
		t.Errorf("%v\n%s", err, out)
	}
	c.down["10.0.0.12"] = false
	c.applied()
	c.want("")
}
