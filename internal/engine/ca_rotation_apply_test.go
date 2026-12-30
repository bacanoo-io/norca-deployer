// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

// caPEMs are the certificates of the rotation on the disk.
func (c *caCluster) caPEMs() (old, next []byte) {
	c.t.Helper()
	rot := readRotation(c.t, c.plan, c.vault)
	return rot.OldPEM, rot.NextPEM
}

// Each apply does one step, on all nodes, and the cluster stays whole at every restart.
func TestApplyRotation_WholeWay(t *testing.T) {
	c := newCACluster(t)
	c.rotate(RotateCAOptions{})
	old, next := c.caPEMs()

	out := c.applied()
	c.want(caTrust)
	c.allHave("trust", old, next)
	contains(t, out, `from the step "prepared" to "trust"`, "Every node finished", `"trust"`, "certs", "not in the plan")
	if len(c.starts) != 5 {
		t.Errorf("the agents of %q started", c.starts)
	}

	out = c.applied()
	c.want(caIssue)
	c.allHave("issue", next, old)
	contains(t, out, `from the step "trust" to "issue"`)

	out = c.applied()
	c.want("")
	c.allHave("drop", next)
	contains(t, out, `from the step "issue" to "drop"`, "has ended", "retired")
	if got := readFile(t, filepath.Join(c.plan.BaseDir(), "certs", "norca-ca.pem")); got != string(next) {
		t.Error("the directory has another CA than the nodes")
	}
	names, err := filepath.Glob(filepath.Join(c.plan.BaseDir(), "certs", "ca-rotation*.json"))
	if err != nil || len(names) > 0 {
		t.Errorf("files of the rotation are left: %q, %v", names, err)
	}

	c.applied()
	if len(c.starts) > 0 {
		t.Errorf("an apply after the rotation starts %q", c.starts)
	}
	if entries, err := os.ReadDir(filepath.Join(c.plan.BaseDir(), "certs", "retired")); err != nil || len(entries) != 2 {
		t.Errorf("the old CA is not kept: %v, %v", entries, err)
	}
}

// ends checks that the applies which are left bring the rotation to its end, without the loss of a
// key.
func (c *caCluster) ends(what string, next []byte, nextKey string) {
	c.t.Helper()
	for range 4 {
		if c.step() == "" {
			break
		}
		c.applied()
	}
	if c.want(""); c.t.Failed() {
		c.t.Fatal(what)
	}
	c.allHave(what, next)
	c.hasKey(what, c.plan, next, nextKey)
}

// hasKey checks that a CA is the one of the directory, with its key.
func (c *caCluster) hasKey(what string, plan *config.DeploymentPlan, cert []byte, key string) {
	c.t.Helper()
	certPath, keyPath, _ := caPaths(plan)
	ca, err := loadCA(state.OpenReadOnly(plan, c.vault), certPath, keyPath)
	if err != nil {
		c.t.Fatalf("%s: %v", what, err)
	}
	if string(ca.CertPEM) != string(cert) || string(ca.KeyPEM) != key {
		c.t.Fatalf("%s: the directory has another CA", what)
	}
}

// nextKey is the key of the next CA in plain text.
func (c *caCluster) nextKey() string {
	c.t.Helper()
	f := newCARotationFiles(c.plan, state.OpenReadOnly(c.plan, c.vault), true)
	key, ok, err := f.store.ReadUserSecret(f.nextKey)
	if err != nil || !ok {
		c.t.Fatal(ok, err)
	}
	return key
}

// A run can end before each of its changes, on a node or on the disk of the deployer. The next
// runs go on, no agent loses the others, and no key is lost.
func TestApplyRotation_StopAndGoOn(t *testing.T) {
	for _, step := range []caStep{caPrepared, caTrust, caIssue, caCancel} {
		for all, stride := range map[bool]int{false: 2, true: 19} { // each stop needs a cluster of its own
			for name, cluster := range map[string]func(*testing.T) *caCluster{"": newCACluster, " with node scaling": scalingCluster} {
				t.Run(fmt.Sprintf("%s all %t%s", step, all, name), func(t *testing.T) {
					t.Parallel()
					stops := 0
					for left := int(step[0]) % stride; stoppedApply(t, cluster(t), step, &killer{all: all, left: left}); left += stride {
						stops++
					}
					if stops < 3 {
						t.Errorf("the run stopped only %d times", stops)
					}
				})
			}
		}
	}
}

// stoppedApply is an apply from a step on that stops, with those that go on. It says whether the
// apply stopped before its end.
func stoppedApply(t *testing.T, c *caCluster, step caStep, kill *killer) bool {
	t.Helper()
	c.follows = len(c.machines.list) > 0
	old := readFile(t, filepath.Join(c.plan.BaseDir(), "certs", "norca-ca.pem"))
	oldKey := strings.TrimSpace(readFile(t, filepath.Join(c.plan.BaseDir(), "certs", "norca-ca-key.pem")))
	if step == caCancel {
		c.to(caTrust)
	} else {
		c.to(step)
	}
	_, next := c.caPEMs()
	nextKey := c.nextKey()
	if step == caCancel {
		c.cancel()
		next, nextKey = []byte(old), oldKey
	}
	c.kill = kill
	out, err := c.run()
	c.kill = nil
	if !kill.over {
		if err != nil {
			t.Fatal(err)
		}
		return false
	}
	if err == nil && !strings.Contains(out, errStopped.Error()) { // a marker that stays is a warning
		t.Fatalf("stop %d: the apply says nothing", kill.left)
	}
	c.ends("stopped at "+string(step), next, nextKey)
	if c.follows {
		c.scalesWith(next)
	}
	return true
}

// scalesWith checks that new machines come with one CA, and that it signed the node CA.
func (c *caCluster) scalesWith(ca []byte) {
	c.t.Helper()
	items := c.machines.bootstrap
	cert := pemCertificates([]byte(items["node_ca"]))
	if items["ca"] != string(ca) || len(cert) != 1 || cert[0].CheckSignatureFrom(pemCertificates(ca)[0]) != nil {
		c.t.Errorf("new machines have other CAs")
	}
	if _, err := pki.ParseCA([]byte(items["node_ca"]), []byte(items["node_ca_key"])); err != nil {
		c.t.Errorf("the node CA of new machines: %v", err)
	}
}

// With node scaling the rotation waits before issue and before drop until each machine followed.
// The Variable has the CAs of the step at the end of the apply that begins it.
func TestApplyRotation_NodeScaling(t *testing.T) {
	c := scalingCluster(t)
	c.rotate(RotateCAOptions{})
	old, next := c.caPEMs()
	c.scalesWith(old)
	for _, tt := range []struct {
		step caStep
		ca   []byte
	}{{caTrust, slices.Concat(old, next)}, {caIssue, slices.Concat(next, old)}} {
		out := c.applied()
		for range 2 {
			c.want(tt.step)
			contains(t, out, "1 (scaled)", "1 (joined)", "--replace-machines", "the next step can begin around")
			if c.machines.bootstrap["ca"] != string(tt.ca) {
				t.Errorf("%s: new machines get other CAs", tt.step)
			}
			out = c.applied()
		}
		c.operate()
	}
	contains(t, c.applied(), `from the step "issue" to "drop"`, "has ended")
	c.want("")
	c.scalesWith(next)
	c.operate()
	c.applied()
	if len(c.starts) > 0 {
		t.Errorf("an apply after the rotation starts %q", c.starts)
	}
}

// A cancel takes the next CA from the Variable. It does not wait for the machines, which have the
// old CA too.
func TestApplyRotation_NodeScalingCancel(t *testing.T) {
	c := scalingCluster(t)
	c.to(caTrust)
	old, _ := c.caPEMs()
	c.operate()
	c.cancel()
	c.applied()
	c.want("")
	c.scalesWith(old)
}

// When the Variable cannot be written, the step stays open, also for the apply of another region.
func TestApplyRotation_NodeScalingTwoRegions(t *testing.T) {
	c := scalingCluster(t)
	us := c.beside(caPlanUS)
	c.rotate(RotateCAOptions{})
	c.machines.fails = "/bootstrap/"
	if out, err := c.run(); err == nil {
		t.Errorf("no error\n%s", out)
	}
	for range 2 {
		contains(t, us.applied(), `"eu"`, "the Variable of node scaling")
		c.want(caTrust)
	}
	c.machines.fails = ""
	c.applied()
	contains(t, us.applied(), `"eu"`, "machines outside the plan")
	c.want(caTrust)
	c.operate()
	c.applied()
	c.want(caIssue)
}

// Machines that still run count too when the plan has no node scaling any more.
func TestApplyRotation_NodeScalingTurnedOff(t *testing.T) {
	for name, scaling := range map[string]*config.NodeScalingConfig{"disabled": {}, "no block": nil} {
		c := scalingCluster(t)
		c.rotate(RotateCAOptions{})
		c.plan.NodeScaling = scaling
		for range 3 {
			contains(t, c.applied(), "2 (joined, scaled)", "--ca-rotation-confirm trust")
		}
		if step := c.step(); step != caTrust {
			t.Errorf("%s: the step is %q", name, step)
		}
	}

	// The Variable stays at the step in which the plan still had node scaling. A machine that was
	// made later has the CAs of that step.
	c := scalingCluster(t)
	c.to(caTrust)
	c.operate()
	c.plan.NodeScaling = nil
	const off = "Node scaling is turned off in the plan, and the Variable norca-system/nodescaler/bootstrap/eu still has the CAs from before the step"
	for range 3 {
		contains(t, c.applied(), "2 (joined, scaled)", "--ca-rotation-confirm issue", off+` "issue"`, "turn node_scaling on again")
		c.want(caIssue)
		c.operate()
	}
	for _, h := range c.hosts {
		h.writes = 0
	}
	r, _ := c.newRun()
	if _, err := c.previewWith(t, r); err != nil {
		t.Fatal(err)
	}
	contains(t, strings.Join(r.Notes().Warnings, "\n"), off)

	// Turning it on again is the way on.
	c.plan.NodeScaling = &config.NodeScalingConfig{Enabled: true}
	if out := c.applied(); strings.Contains(out, "turned off") {
		t.Errorf("node scaling is on again:\n%s", out)
	}
	c.operate()
	c.applied()
	c.operate()
	c.applied()
	c.want("")

	// The Variable is behind too when nobody could write it. Node scaling is on then.
	c = scalingCluster(t)
	c.rotate(RotateCAOptions{})
	c.machines.fails = "/v1/var/nodescaler/bootstrap"
	if _, err := c.run(); err == nil {
		t.Fatal("the write did not fail")
	}
	c.machines.fails = ""
	for _, h := range c.hosts {
		h.writes = 0
	}
	r, _ = c.newRun()
	if _, err := c.previewWith(t, r); err != nil {
		t.Fatal(err)
	}
	if w := strings.Join(r.Notes().Warnings, "\n"); strings.Contains(w, "turned off") {
		t.Errorf("the write failed, and node scaling is on:\n%s", w)
	}

	// A region that never had it says nothing.
	c = newCACluster(t)
	c.rotate(RotateCAOptions{})
	if out := c.applied(); strings.Contains(out, "turned off") {
		t.Errorf("node scaling was never on:\n%s", out)
	}
}

// Half of the servers got a step when the apply ended. The next one gives it to the others, and
// does not go on before.
func TestApplyRotation_HalfOfTheServers(t *testing.T) {
	for _, step := range []caStep{caTrust, caIssue, caDrop} {
		c := newCACluster(t)
		c.to(map[caStep]caStep{caTrust: caPrepared, caIssue: caTrust, caDrop: caIssue}[step])
		ctx, cancel := context.WithCancel(t.Context())
		h := c.hosts["10.0.0.1"]
		answer := h.answer
		h.answer = func(cmd string) (string, error, bool) {
			if strings.Contains(cmd, "systemctl restart norca") {
				cancel() // Ctrl+C during the restart of the first server
			}
			return answer(cmd)
		}
		if _, err := c.runUntil(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("%s: %v", step, err)
		}
		h.answer = answer
		c.want(step)
		if !slices.Equal(c.starts, []string{"10.0.0.1"}) {
			t.Errorf("%s: %q started", step, c.starts)
		}
		waits := newCARotationFiles(c.plan, state.OpenReadOnly(c.plan, nil), true)
		if got, err := waits.waits(readRotation(t, c.plan, nil)); err != nil || len(got) != 1 || !slices.Equal(got[0].nodes, []string{"c1", "c2", "s2", "s3"}) {
			t.Errorf("%s: it waits for %+v, %v", step, got, err)
		}
		c.applied()
		if slices.Contains(c.starts, "10.0.0.1") || len(c.starts) != 4 {
			t.Errorf("%s: the second apply started %q", step, c.starts)
		}
		if step != caDrop {
			c.want(step)
		} else {
			c.want("")
		}
	}
}

// The step waits for all regions. An apply that comes too early does its normal work.
func TestApplyRotation_TwoRegions(t *testing.T) {
	c := newCACluster(t)
	us := c.beside(caPlanUS)
	c.rotate(RotateCAOptions{})
	old, next := c.caPEMs()
	files := map[caStep][][]byte{caTrust: {old, next}, caIssue: {next, old}, caDrop: {next}}
	list := state.New(c.plan, nil).Path("nodes-us.json")
	for _, step := range []caStep{caTrust, caIssue, caDrop} {
		for i := range 2 {
			out := c.applied()
			c.want(step)
			c.allHave("eu", files[step]...)
			contains(t, out, "the next step waits", `"us"`, "u1", "d1", list, "the rotation does not reach nodes of it that still run")
			if i == 1 && len(c.starts) > 0 {
				t.Errorf("%s: a second apply started %q", step, c.starts)
			}
		}
		out := us.applied()
		us.allHave("us", files[step]...)
		if strings.Contains(out, "the next step waits") {
			t.Errorf("%s: %s", step, out)
		}
	}
	c.want("")
	c.applied()
	us.applied()
	if len(c.starts)+len(us.starts) > 0 {
		t.Errorf("after the end %q and %q started", c.starts, us.starts)
	}
}

// Applies of two regions at the same time go through a rotation without another order than one
// after the other: no region is two steps behind the other one.
func TestApplyRotation_SideBySide(t *testing.T) {
	shortCALock(t, caLockWait)
	for _, cancel := range []bool{false, true} {
		c := newCACluster(t)
		us := c.beside(caPlanUS)
		c.rotate(RotateCAOptions{})
		old, next := c.caPEMs()
		levels := &caRotation{old: pemCertificates(old)[0], next: pemCertificates(next)[0]}
		for round := 0; c.step() != ""; round++ {
			if round > 30 {
				t.Fatalf("the rotation does not end: %q", c.step())
			}
			if step := c.step(); cancel && step == caTrust {
				c.cancel()
				next = old
			}
			var wg sync.WaitGroup
			for _, region := range []*caCluster{c, us} {
				wg.Go(func() {
					if out, err := region.run(); err != nil {
						t.Errorf("%v\n%s", err, out)
					}
				})
			}
			wg.Wait()
			lowest, highest := caHasNext, caNoFile
			for _, region := range []*caCluster{c, us} {
				for _, file := range region.caFiles() {
					level := levels.levelOf(pemCertificates([]byte(file)))
					lowest, highest = min(lowest, level), max(highest, level)
				}
			}
			if highest-lowest > 1 {
				t.Errorf("round %d: the nodes are between %d and %d", round, lowest, highest)
			}
			if t.Failed() {
				return
			}
		}
		c.allHave("eu", next)
		us.allHave("us", next)
	}
}

// While an apply of another region runs, the step cannot change.
func TestApplyRotation_AnotherApplyRuns(t *testing.T) {
	shortCALock(t, 5*time.Millisecond)
	c := newCACluster(t)
	c.to(caTrust)
	other := (&rotationCase{plan: c.plan}).held(t, true)
	out := c.applied()
	c.want(caTrust)
	contains(t, out, "Another apply runs", `"issue"`, "waits")
	if len(c.starts) > 0 {
		t.Errorf("%q started", c.starts)
	}
	other()
	c.applied()
	c.want(caIssue)

	// The last apply cannot end the rotation then, and says so. The next one ends it first.
	c.applied()
	c = newCACluster(t)
	c.to(caIssue)
	host := c.hosts["10.0.0.12"]
	answer := host.answer
	host.answer = func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "systemctl restart norca") {
			other = (&rotationCase{plan: c.plan}).held(t, true)
		}
		return answer(cmd)
	}
	contains(t, c.applied(), "ends the rotation")
	c.want(caDrop)
	other()
	host.answer = answer
	contains(t, c.applied("c1"), "The next apply of the whole plan ends the rotation")
	c.want(caDrop)
	contains(t, c.applied(), "has ended")
	c.want("")
	if len(c.starts) > 0 {
		t.Errorf("%q started", c.starts)
	}
}

// Each change of the step makes the backups of the directory old ones, and the apply says so once.
func TestApplyRotation_SaysThatBackupsAreOld(t *testing.T) {
	c := newCACluster(t)
	c.rotate(RotateCAOptions{})
	for _, step := range []caStep{caTrust, caIssue, caDrop} {
		if out := c.applied(); strings.Count(out, OldBackups) != 1 {
			t.Errorf("%s: %s", step, out)
		}
	}
	c.want("")
	if out := c.applied(); strings.Contains(out, OldBackups) {
		t.Errorf("no rotation: %s", out)
	}
}

// A node that is away gets the step when it is back, and the next step waits for it.
func TestApplyRotation_NodeAway(t *testing.T) {
	const away = "10.0.0.12"
	for _, step := range []caStep{caTrust, caIssue, caDrop} {
		c := newCACluster(t)
		c.to(map[caStep]caStep{caTrust: caPrepared, caIssue: caTrust, caDrop: caIssue}[step])
		_, next := c.caPEMs()
		nextKey := c.nextKey()
		c.down[away] = true
		for range 2 {
			if out, err := c.run(); err == nil || !strings.Contains(err.Error(), away) || !strings.Contains(out, "the next step waits") || !strings.Contains(out, "c2") {
				t.Errorf("%s: %v\n%s", step, err, out)
			}
			c.want(step)
		}
		c.down[away] = false
		c.applied()
		if !slices.Equal(c.starts, []string{away}) {
			t.Errorf("%s: %q started", step, c.starts)
		}
		c.ends(string(step), next, nextKey)
	}
}

// The text about a node that waits names a way out for one that is gone for good.
func TestApplyRotation_NodeGone(t *testing.T) {
	const gone = "10.0.0.12"
	c := newCACluster(t)
	c.rotate(RotateCAOptions{})
	_, next := c.caPEMs()
	nextKey := c.nextKey()
	c.down[gone] = true
	if out, err := c.run(); err == nil || !strings.Contains(out, "inventory.decommission with unreachable: true") {
		t.Fatalf("%v\n%s", err, out)
	}
	c.plan.Inventory.Clients = c.plan.Inventory.Clients[:1]
	c.plan.Inventory.Decommission = []config.DecommissionNode{{Hostname: "c2", Unreachable: true}}
	delete(c.agents, gone)
	delete(c.hosts, gone)
	c.ends("without the node", next, nextKey)
}

// A new node gets the files of the step, and no step waits for it before.
func TestApplyRotation_NewNode(t *testing.T) {
	for _, step := range []caStep{caPrepared, caTrust, caIssue, caCancel} {
		c := newCACluster(t)
		if step == caCancel {
			c.to(caTrust)
		} else {
			c.to(step)
		}
		old, next := c.caPEMs()
		nextKey := c.nextKey()
		if step == caCancel {
			nextKey = strings.TrimSpace(readFile(t, filepath.Join(c.plan.BaseDir(), "certs", "norca-ca-key.pem")))
			c.cancel()
			next = old
		}
		c.addNode("10.0.0.13", "c3")
		c.applied()
		c.allHave(string(step), map[caStep][][]byte{
			caPrepared: {old, next}, caTrust: {next, old}, caIssue: {next}, caCancel: {old},
		}[step]...)
		c.ends(string(step), next, nextKey)
	}
}

// A copy of the directory from an earlier step would take the CA which signs now from the nodes.
func TestApplyRotation_OldCopy(t *testing.T) {
	for _, step := range []caStep{caPrepared, caTrust, caIssue} {
		c := newCACluster(t)
		c.to(step)
		dir := t.TempDir()
		if err := os.CopyFS(dir, os.DirFS(c.plan.BaseDir())); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			c.applied() // the first one finishes the step of the copy, or goes on
		}
		plan := *c.plan
		c.plan = loadPlanFile(t, filepath.Join(dir, "plan.yaml"))
		c.plan.Release, c.plan.Upgrade = plan.Release, plan.Upgrade
		before, files := dirTree(t, dir), c.caFiles()
		_, err := c.run()
		if err == nil {
			t.Fatalf("%s: an old copy is accepted", step)
		}
		contains(t, err.Error(), "nothing was changed", "old copy", `"`+string(step)+`"`, "10.0.0.1")
		sameTree(t, onlyBelow(before, "certs"), onlyBelow(dirTree(t, dir), "certs"))
		if len(c.starts) > 0 || !mapsEqual(files, c.caFiles()) {
			t.Errorf("%s: the nodes were changed, and %q started", step, c.starts)
		}

		// If the copy is all that is left, a cancel must not take the CA that signs from the cluster,
		// and the error says how to go on.
		shown := map[caStep]caStep{caPrepared: caIssue, caTrust: caDrop, caIssue: caDrop}[step]
		_, next := c.caPEMs()
		nextKey := c.nextKey()
		contains(t, err.Error(), "`norca-deployer pki rotate-ca --step-from-nodes`", filepath.Join(dir, "certs", caRotationFile))
		never := func(found []string, question string) bool {
			t.Errorf("%s: it asks %q, and found %q", step, question, found)
			return true
		}
		r, _ := c.newRun()
		if _, err := r.CancelCARotation(t.Context(), never); err == nil || step != caIssue && !strings.Contains(err.Error(), "--step-from-nodes") {
			t.Errorf("%s: cancel: %v", step, err)
		}
		sameTree(t, onlyBelow(before, "certs"), onlyBelow(dirTree(t, dir), "certs"))
		r, _ = c.newRun()
		if _, err := r.StepFromNodes(t.Context(), func([]string, string) bool { return false }); !errors.Is(err, errNotWanted) {
			t.Errorf("%s: the user says no: %v", step, err)
		}
		sameTree(t, onlyBelow(before, "certs"), onlyBelow(dirTree(t, dir), "certs"))
		r, _ = c.newRun()
		res, err := r.StepFromNodes(t.Context(), func(found []string, question string) bool {
			contains(t, strings.Join(found, "\n"), fmt.Sprintf("(step %q): s1, s2, s3, c1, c2", shown))
			contains(t, question, `"`+string(step)+`"`, `"`+string(shown)+`"`)
			return true
		})
		if err != nil || res.Step != string(shown) {
			t.Fatalf("%s: %+v, %v", step, res, err)
		}
		c.want(shown)
		c.ends("from "+string(step), next, nextKey)
	}
}

func mapsEqual(a, b map[string]string) bool {
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return len(a) == len(b)
}

// A machine can come back from a backup with an older CA. The record says that it finished the
// step, and the file says that it did not.
func TestApplyRotation_RestoredMachine(t *testing.T) {
	for _, host := range []string{"10.0.0.2", "10.0.0.11"} {
		for _, step := range []caStep{caTrust, caIssue, caDrop} {
			c := newCACluster(t)
			restore := c.saved(host)
			before := caTrust
			if step == caDrop {
				before = caIssue
			}
			c.to(before)
			_, next := c.caPEMs()
			nextKey := c.nextKey()
			if step == caIssue {
				c.applied() // the other nodes have the step already
			}
			restore()
			out := c.applied()
			if step == caTrust { // the node fits this step, but not the next one
				c.want(caTrust)
			} else {
				contains(t, out, "[WARN] Nodes have older CAs", host)
				if step == caDrop && c.step() == "" {
					t.Errorf("%s: the step did not wait for %s", step, host)
				}
			}
			if len(c.starts) == 0 || c.starts[0] != host {
				t.Errorf("%s: %q started, and %s has no connection", step, c.starts, host)
			}
			c.ends(host+" at "+string(step), next, nextKey)
		}
	}
}

const caPlanOne = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
security: {tls_enabled: true}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1}
`

// The only server of a region comes back from a snapshot. Nobody can confirm the step then, so the
// apply stops. The error names a way that keeps the data of the server, and this test goes it.
func TestApplyRotation_OnlyServerRestored(t *testing.T) {
	way := regexp.MustCompile(`put (\S+) on the node \[10\.0\.0\.1\] as (\S+), and apply again`)
	for _, step := range []caStep{caIssue, caDrop} {
		c := caClusterOf(t, loadPlan(t, caPlanOne))
		c.applied()
		us := c.beside(caPlanUS)
		restore := c.saved("10.0.0.1")
		c.to(caPrepared)
		_, next := c.caPEMs()
		nextKey := c.nextKey()
		for range 3 {
			if c.applied(); c.step() == step {
				break
			}
			us.applied()
		}
		c.want(step) // the other region did not finish it
		restore()
		before := c.caFiles()
		_, err := c.run()
		if err == nil {
			t.Fatalf("%s: nobody confirmed the step, and the apply goes on", step)
		}
		contains(t, err.Error(), "nothing was changed", "a node is behind that had finished a later step")
		if len(c.starts) > 0 || !mapsEqual(before, c.caFiles()) {
			t.Errorf("%s: the node was changed", step)
		}
		m := way.FindStringSubmatch(err.Error())
		if m == nil || m[2] != nodeCAFile {
			t.Fatalf("%s: the error names no way: %v", step, err)
		}
		c.hosts["10.0.0.1"].files[m[2]] = []byte(readFile(t, m[1]))
		c.applied()
		if !slices.Equal(c.starts, []string{"10.0.0.1"}) {
			t.Errorf("%s: %q started", step, c.starts)
		}
		for range 3 {
			us.applied()
			c.applied()
		}
		c.want("")
		c.allHave(string(step), next)
		c.hasKey(string(step), c.plan, next, nextKey)
	}
}

// If most nodes are older than the step, the directory is not the one of this cluster.
func TestApplyRotation_MostNodesBehind(t *testing.T) {
	c := newCACluster(t)
	var restore []func()
	for _, host := range []string{"10.0.0.2", "10.0.0.11", "10.0.0.12"} {
		restore = append(restore, c.saved(host))
	}
	c.to(caIssue)
	for _, f := range restore {
		f()
	}
	before := dirTree(t, c.plan.BaseDir())
	_, err := c.run()
	if err == nil {
		t.Fatal("no error")
	}
	contains(t, err.Error(), "3 of 5 nodes are behind", "nothing was changed", "old copy", "10.0.0.11")
	sameTree(t, onlyBelow(before, "certs"), onlyBelow(dirTree(t, c.plan.BaseDir()), "certs"))
	if len(c.starts) > 0 {
		t.Errorf("%q started", c.starts)
	}
}

// A limited run brings its nodes to the step of now, and it neither begins the next step nor ends
// the rotation.
func TestApplyRotation_Limited(t *testing.T) {
	c := newCACluster(t)
	c.rotate(RotateCAOptions{})
	_, next := c.caPEMs()
	nextKey := c.nextKey()
	c.applied("s1", "c1")
	c.want(caPrepared)
	c.down["10.0.0.11"] = true
	if _, err := c.run(); err == nil {
		t.Error("c1 is away, and the apply says nothing")
	}
	c.want(caTrust)
	c.down["10.0.0.11"] = false
	for range 2 {
		out := c.applied("c1")
		c.want(caTrust)
		contains(t, out, "The next apply of the whole plan")
	}
	c.down["10.0.0.11"] = true
	if _, err := c.run(); err == nil {
		t.Error("c1 is away, and the apply says nothing")
	}
	c.down["10.0.0.11"] = false
	c.applied("c1")
	if _, err := c.run("s1"); err != nil {
		t.Error(err)
	}
	c.want(caIssue)
	c.ends("limited", next, nextKey)
}

// The checks before a step that cannot be undone. The apply does its normal work without it.
func TestApplyRotation_NotReady(t *testing.T) {
	days := func(n int) *caCluster {
		c := newCACluster(t)
		f := newCARotationFiles(c.plan, state.New(c.plan, nil), false)
		old, err := loadCA(f.store, f.cert, f.key)
		if err != nil {
			t.Fatal(err)
		}
		cert, key := testCA(t, func(c *x509.Certificate) { c.NotAfter = time.Now().Add(time.Duration(n)*24*time.Hour + time.Hour) })
		next, err := pki.ParseCA([]byte(cert), []byte(key))
		if err != nil {
			t.Fatal(err)
		}
		rot := newCARotation(old, next, time.Now())
		if err := errors.Join(f.prepare(rot, next.KeyPEM), f.advance(rot, caTrust)); err != nil {
			t.Fatal(err)
		}
		c.applied()
		c.want(caTrust)
		return c
	}
	c := days(29)
	contains(t, c.applied(), "[WARN]", `stays at the step "trust"`, "in 29 days", "--cancel")
	c.want(caTrust)
	c = days(59)
	contains(t, c.applied(), "[WARN]", "in 59 days", "another rotation")
	c.want(caIssue)

	c = days(100)
	key := newCARotationFiles(c.plan, state.New(c.plan, nil), true).nextKey
	if err := os.Rename(key, key+".away"); err != nil {
		t.Fatal(err)
	}
	contains(t, c.applied(), "[WARN]", `stays at the step "trust"`, key)
	c.want(caTrust)
}

// previewed are the nodes with changes in the command plan, and the reasons why an apply stops.
func (c *caCluster) previewed(limit ...string) (changed, refusals []string) {
	c.t.Helper()
	r, _ := c.newRun()
	r.AcceptRelease = true
	if len(limit) > 0 {
		r.Selection = selected(c.t, c.plan, limit...)
	}
	nodes, err := c.previewWith(c.t, r)
	if err != nil {
		c.t.Fatal(err)
	}
	for _, n := range nodes {
		if n.Error != "" {
			c.t.Errorf("%s: %s", n.Key, n.Error)
		}
		if len(counted(n)) > 0 {
			changed = append(changed, n.Key)
		}
	}
	for _, refusal := range r.Notes().Refusals {
		refusals = append(refusals, refusal.Reason)
	}
	return changed, refusals
}

// The command plan shows the changes of the next step, and it changes nothing. A check of the
// daemon compares the nodes with the step of now.
func TestApplyRotation_Preview(t *testing.T) {
	c := newCACluster(t)
	c.rotate(RotateCAOptions{})
	everyNode := []string{"s1", "s2", "s3", "c1", "c2"}
	for _, step := range []caStep{caPrepared, caTrust, caIssue} {
		c.want(step)
		for _, h := range c.hosts {
			h.writes = 0
		}
		if changed, refusals := c.previewed(); !slices.Equal(changed, everyNode) || refusals != nil {
			t.Errorf("%s: plan has changes on %q and says %q", step, changed, refusals)
		}
		if changed, refusals := c.previewed("c1"); changed != nil || refusals != nil {
			t.Errorf("%s: plan --limit has changes on %q and says %q", step, changed, refusals)
		}
		for _, n := range c.check(t, c.checker(nil)).Nodes {
			if len(counted(n)) > 0 {
				t.Errorf("%s: the daemon finds %q on %s", step, counted(n), n.Key)
			}
		}
		c.applied()
	}

	// The step waits for the other region, so the plan does nothing.
	c = newCACluster(t)
	us := c.beside(caPlanUS)
	c.rotate(RotateCAOptions{})
	c.applied()
	for _, h := range c.hosts {
		h.writes = 0
	}
	if changed, refusals := c.previewed(); changed != nil || refusals != nil {
		t.Errorf("plan has changes on %q and says %q", changed, refusals)
	}
	us.applied()
	if changed, _ := c.previewed(); !slices.Equal(changed, everyNode) {
		t.Errorf("after the other region: plan has changes on %q", changed)
	}

	// A machine came back with older files, so the plan shows them, and not the next step.
	c = newCACluster(t)
	restore := c.saved("10.0.0.12")
	c.to(caTrust)
	restore()
	for _, h := range c.hosts {
		h.writes = 0
	}
	if changed, refusals := c.previewed(); !slices.Equal(changed, []string{"c2"}) || refusals != nil {
		t.Errorf("a restored machine: plan has changes on %q and says %q", changed, refusals)
	}

	// Every node has the last step, and only the end of the rotation is left. It changes no node.
	c.applied()
	c.applied()
	c.want(caIssue)
	host := c.hosts["10.0.0.12"]
	answer := host.answer
	var other func()
	host.answer = func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "systemctl restart norca") {
			other = (&rotationCase{plan: c.plan}).held(t, true)
		}
		return answer(cmd)
	}
	c.applied()
	other()
	c.want(caDrop)
	for _, h := range c.hosts {
		h.writes = 0
	}
	if changed, refusals := c.previewed(); changed != nil || refusals != nil {
		t.Errorf("before the end: plan has changes on %q and says %q", changed, refusals)
	}
	c.want(caDrop)
}

// An apply writes its progress while a check of the daemon runs. The check keeps its result.
func TestNodeCheck_DuringAnApply(t *testing.T) {
	c := newCACluster(t)
	c.to(caTrust)
	host := c.hosts["10.0.0.12"]
	host.writes = 0
	rot := readRotation(t, c.plan, nil)
	f := newCARotationFiles(c.plan, state.New(c.plan, nil), false)
	host.before = func(string) {
		if err := f.writeRegion("eu", rot.newRegion()); err != nil {
			t.Error(err)
		}
	}
	res, err := c.checker(nil).Check(t.Context())
	if err != nil || len(res.ChangedFiles) > 0 || len(res.Nodes) != 5 {
		t.Errorf("%d nodes, changed files %q, %v", len(res.Nodes), res.ChangedFiles, err)
	}
	host.before = func(string) { // the step itself is another matter
		if rot.Step == caTrust {
			if err := f.advance(rot, caIssue); err != nil {
				t.Error(err)
			}
		}
	}
	if res, err = c.checker(nil).Check(t.Context()); err != nil || len(res.ChangedFiles) == 0 {
		t.Errorf("after a change of the step: changed files %q, %v", res.ChangedFiles, err)
	}
}

// The deployer waits for the people who unseal a server, before it restarts the next one.
func TestApplyRotation_SealedServers(t *testing.T) {
	quickPolls(t)
	c := newCACluster(t)
	c.plan.Keyring = &config.KeyringConfig{Seal: config.KeyringSealShares, Shares: 3, Threshold: 2}
	c.applied()
	c.rotate(RotateCAOptions{})
	c.seals = true
	asked := map[string]int{}
	var order []string
	for host, h := range c.hosts {
		answer := h.answer
		h.answer = func(cmd string) (string, error, bool) {
			c.mu.Lock()
			if strings.Contains(cmd, sealPath) && c.sealed[host] {
				if asked[host]++; asked[host] == 3 {
					order = append(order, host)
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
	out := c.applied()
	contains(t, out, "is sealed", "norca operator unseal", "unsealed")
	if !slices.Equal(order, []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}) {
		t.Errorf("the servers were unsealed in the order %q", order)
	}

	// Ctrl+C ends the wait. The next apply does not restart another server before the first one is
	// unsealed, also when that one has the step already.
	clear(asked)
	ctx, cancel := context.WithCancel(t.Context())
	first := c.hosts["10.0.0.1"]
	answer := first.answer
	first.answer = func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, sealPath) && c.started() {
			cancel()
			return answer200 + `{"Servers":[{"Sealed":true,"Initialized":true}]}`, nil, true
		}
		return answer(cmd)
	}
	if _, err := c.runUntil(ctx); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "sealed") || len(c.starts) != 1 {
		t.Errorf("Ctrl+C: %v, %q started", err, c.starts)
	}
	first.answer = answer
	c.applied()
	c.want(caIssue)
	if len(c.starts) != 4 {
		t.Errorf("%q started", c.starts)
	}
}

func quickPolls(t *testing.T) {
	t.Helper()
	old := healthPollInterval
	healthPollInterval = time.Millisecond
	t.Cleanup(func() { healthPollInterval = old })
}

// A cluster whose seal nobody can ask about does not begin a step, as all its servers would be
// sealed at the end.
func TestApplyRotation_SealWithoutToken(t *testing.T) {
	c := newCACluster(t)
	c.plan.Keyring = &config.KeyringConfig{Seal: config.KeyringSealShares, Shares: 3, Threshold: 2}
	c.rotate(RotateCAOptions{})
	r, _ := c.newRun()
	r.store = state.New(c.plan, nil)
	c.plan.Security.ACL = &config.ACLConfig{Enabled: true, ManagementTokenOutput: "token"}
	files := r.caRotationFiles()
	rot := readRotation(t, c.plan, nil)
	set, err := files.set(rot, false)
	if err != nil {
		t.Fatal(err)
	}
	r.rotation, r.caSet, r.caProgress = rot, set, rot.newRegion()
	if err := r.readyFor(caTrust); err == nil || !strings.Contains(err.Error(), "no management token") || !strings.Contains(err.Error(), "token") {
		t.Errorf("got %v", err)
	}
	writeFiles(t, c.plan.BaseDir(), map[string]string{"token": "secret-token"})
	if err := r.readyFor(caTrust); err != nil {
		t.Errorf("with the token: %v", err)
	}
	if token, err := r.sealToken(); token != "secret-token" || err != nil {
		t.Errorf("got a token of %d characters, %v", len(token), err)
	}
}

// What a server says about its seal.
func TestRemoteCLI_Sealed(t *testing.T) {
	for _, tt := range []struct {
		body, server string
		sealed       bool
		err          string
	}{
		{`{"Servers":[{"Sealed":true,"Initialized":true}]}`, "s 1", true, ""},
		{`{"Servers":[{"Sealed":false,"Initialized":true}]}`, "s1", false, ""},
		{`{"Servers":[{"Sealed":true,"Initialized":false}]}`, "s1", false, ""}, // no shares yet
		{`{"Servers":[{"Sealed":false,"Initialized":true},{"Sealed":true,"Initialized":true}]}`, "", true, ""},
		{`{"Servers":[]}`, "s1", false, "no server"},
		{`{`, "s1", false, "the seal"},
	} {
		c := newCACluster(t)
		h := c.hosts["10.0.0.1"]
		var asked string
		h.answer = func(cmd string) (string, error, bool) {
			asked = cmd
			return answer200 + tt.body, nil, true
		}
		r, _ := c.newRun()
		tg := r.targets(c.plan.Inventory.Masters, true)[0]
		tg.conn = h
		sealed, err := tg.cli(r, "").sealed(tt.server)
		if sealed != tt.sealed || (err == nil) != (tt.err == "") || err != nil && !strings.Contains(err.Error(), tt.err) {
			t.Errorf("%s: sealed %t, %v", tt.body, sealed, err)
		}
		if want := map[string]string{"s 1": "?server_id=s+1", "s1": "?server_id=s1"}[tt.server]; !strings.Contains(asked, sealPath+want) || want == "" && strings.Contains(asked, "server_id") {
			t.Errorf("it asks %q", asked)
		}
	}
}

// A server that does not tell about its seal stops the rollout after a time.
func TestApplyRotation_SealUnknown(t *testing.T) {
	quickPolls(t)
	c := newCACluster(t)
	c.plan.Keyring = &config.KeyringConfig{Seal: config.KeyringSealShares, Shares: 3, Threshold: 2}
	c.applied()
	c.rotate(RotateCAOptions{})
	h := c.hosts["10.0.0.1"]
	answer := h.answer
	h.answer = func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, sealPath) && c.started() {
			return "< HTTP/1.1 403 Forbidden\nPermission denied", errors.New("exit status 1"), true
		}
		return answer(cmd)
	}
	out, err := c.run()
	if err == nil || !strings.Contains(err.Error(), "Permission denied") || !strings.Contains(err.Error(), "10.0.0.1") {
		t.Errorf("%v\n%s", err, out)
	}
	if len(c.starts) != 1 {
		t.Errorf("%q started", c.starts)
	}
}

// A region whose plan has another CA, or no TLS, is not part of the rotation. Its apply says so,
// and no step waits for it.
func TestApplyRotation_RegionWithoutTheCA(t *testing.T) {
	for name, leave := range map[string]func(*config.DeploymentPlan){
		"no TLS": func(p *config.DeploymentPlan) { p.Security.TLSEnabled = false },
		"another CA": func(p *config.DeploymentPlan) {
			p.Security.PKI = &config.PKIConfig{CACertPath: ownCACert, CAKeyPath: ownCAKey}
		},
	} {
		c := newCACluster(t)
		cert, key := testCA(t, func(*x509.Certificate) {})
		writeFiles(t, c.plan.BaseDir(), map[string]string{ownCACert: cert, ownCAKey: key, "other.yaml": caPlanUS})
		us := caClusterOf(t, loadPlanFile(t, filepath.Join(c.plan.BaseDir(), "other.yaml")))
		leave(us.plan)
		if name == "no TLS" {
			us.agents = nil // its agents have no certificates
			for host, h := range us.hosts {
				h.answer = healthyAgent
				us.hosts[host] = h
			}
		}
		runs := func(limit ...string) string {
			t.Helper()
			r, out := us.newRun()
			if r.AcceptRelease = true; len(limit) > 0 {
				r.Selection = selected(t, us.plan, limit...)
			}
			if err := r.Apply(t.Context()); err != nil {
				t.Fatalf("%s: %v\n%s", name, err, out)
			}
			for _, h := range us.hosts {
				h.fresh = false
			}
			return out.String()
		}
		runs()
		c.rotate(RotateCAOptions{})
		contains(t, c.applied(), "the next step waits", `"us"`, "another CA or no TLS")
		if out := runs("d1"); strings.Contains(out, "no step waits") { // u1 can have the CA
			t.Errorf("%s: a limited run speaks for the region\n%s", name, out)
		}
		contains(t, runs(), "no step waits for its nodes")
		if out := runs(); strings.Contains(out, "no step waits") {
			t.Errorf("%s: it says it again\n%s", name, out)
		}
		c.applied()
		c.want(caIssue)
		c.applied()
		c.want("")
	}
}

// A region that uses the CA again counts again, before its first node gets it.
func TestApplyRotation_RegionComesBack(t *testing.T) {
	c := newCACluster(t)
	c.to(caTrust)
	f := newCARotationFiles(c.plan, state.New(c.plan, nil), false)
	rot := readRotation(t, c.plan, nil)
	reg := rot.newRegion()
	reg.OtherCA = true
	if err := f.writeRegion("eu", reg); err != nil {
		t.Fatal(err)
	}
	c.kill = &killer{left: 1} // the file of the region, and nothing more
	if _, err := c.run(); err == nil {
		t.Fatal("the run did not stop")
	}
	c.kill = nil
	c.want(caTrust)
	if reg, err := f.readRegion(rot, "eu"); err != nil || reg == nil || reg.OtherCA {
		t.Errorf("got %+v, %v", reg, err)
	}
}

// The file of the region follows what the run saw on the nodes, before the first change of a node.
// Another region reads it to know whether the next step can begin.
func TestSyncProgress(t *testing.T) {
	c := newCACluster(t)
	c.to(caTrust)
	f := newCARotationFiles(c.plan, state.New(c.plan, nil), false)
	for name, change := range map[string]func(*caRegion, []*target){
		"the region uses the CA again": func(reg *caRegion, _ []*target) { reg.OtherCA = true },
		"a node has older files":       func(_ *caRegion, ts []*target) { ts[4].caLevel = caHasOld },
		"no node scaling any more":     func(reg *caRegion, _ []*target) { reg.NodeScaling = true },
	} {
		r, _ := c.at(caTrust)
		reg := r.rotation.newRegion()
		all := append(r.targets(c.plan.Inventory.Masters, true), r.targets(c.plan.Inventory.Clients, false)...)
		for _, tg := range all {
			tg.caLevel = caHasBoth
			reg.Nodes[config.NodeKey(tg.node)] = caTrust
		}
		change(reg, all)
		if err := f.writeRegion("eu", reg); err != nil {
			t.Fatal(err)
		}
		r.caProgress, r.caJoined = reg, true
		if err := r.syncProgress(all); err != nil {
			t.Fatal(err)
		}
		got, err := f.readRegion(r.rotation, "eu")
		if err != nil || got.OtherCA || got.NodeScaling || (got.Nodes["c2"] == caTrust) != (all[4].caLevel == caHasBoth) || got.Nodes["c1"] != caTrust {
			t.Errorf("%s: the file has %+v, %v", name, got, err)
		}
	}
	c.plan.NodeScaling = &config.NodeScalingConfig{Enabled: true}
	r, _ := c.at(caTrust)
	r.caProgress, r.caJoined = r.rotation.newRegion(), true
	if err := r.syncProgress(nil); err != nil {
		t.Fatal(err)
	}
	if got, err := f.readRegion(r.rotation, "eu"); err != nil || !got.NodeScaling {
		t.Errorf("a region with node scaling: %+v, %v", got, err)
	}
}

// A node that waits is in the list of installed nodes, and the run reached it too. Its name comes
// once.
func TestCAWaits_NamesOnce(t *testing.T) {
	c := newCACluster(t)
	c.to(caTrust)
	r, _ := c.at(caTrust)
	r.caProgress = r.rotation.newRegion()
	if err := r.caRotationFiles().writeRegion("eu", r.caProgress); err != nil {
		t.Fatal(err)
	}
	all := append(r.targets(c.plan.Inventory.Masters, true), r.targets(c.plan.Inventory.Clients, false)...)
	for _, tg := range all {
		tg.caLevel = caHasOld
	}
	waits, err := r.caWaits(all)
	if err != nil || len(waits) != 1 || !slices.Equal(waits[0].nodes, []string{"c1", "c2", "s1", "s2", "s3"}) {
		t.Errorf("it waits for %+v, %v", waits, err)
	}
}

// A region whose progress cannot be read does its step again. The file of a newer version is not
// for this program.
func TestApplyRotation_BrokenProgress(t *testing.T) {
	c := newCACluster(t)
	c.to(caTrust)
	path := filepath.Join(c.plan.BaseDir(), "certs", "ca-rotation-eu.json")
	writeFiles(t, c.plan.BaseDir(), map[string]string{"certs/ca-rotation-eu.json": `{"version": 2}`})
	if _, err := c.run(); !errors.Is(err, errNewerCARotation) || len(c.starts) > 0 {
		t.Errorf("a newer version: %v, %q started", err, c.starts)
	}
	writeFiles(t, c.plan.BaseDir(), map[string]string{"certs/ca-rotation-eu.json": `{"version": 1, "nod`})
	contains(t, c.applied(), "[WARN]", path)
	c.want(caTrust)
	if len(c.starts) > 0 {
		t.Errorf("%q started", c.starts)
	}
	c.applied()
	c.want(caIssue)
}

// The progress is lost, or it is older than the nodes: the files of the nodes decide.
func TestApplyRotation_ProgressAndNodesDiffer(t *testing.T) {
	c := newCACluster(t)
	restore := c.saved("10.0.0.12")
	c.to(caTrust)
	restore() // the record says that c2 trusts the next CA
	if step := func() caStep { c.applied(); return c.step() }(); step != caTrust {
		t.Fatalf("the step %q began, and c2 has only the old CA", step)
	}
	if !slices.Equal(c.starts, []string{"10.0.0.12"}) {
		t.Errorf("%q started", c.starts)
	}

	// Without the list of installed nodes nobody waits for a node that this run does not reach.
	// The ones that it reaches count.
	if err := os.Remove(state.New(c.plan, nil).Path("nodes-eu.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(c.plan.BaseDir(), "certs", "ca-rotation-eu.json")); err != nil {
		t.Fatal(err)
	}
	c.applied()
	c.want(caTrust)
	c.applied()
	c.want(caIssue)
}

// Two servers of three come back from a backup and hold the leader. The first one that starts
// goes to the third one, and the cluster is whole again.
func TestApplyRotation_ServersWithoutQuorum(t *testing.T) {
	quickPolls(t)
	c := newCACluster(t)
	c.addNode("10.0.0.13", "c3")
	c.addNode("10.0.0.14", "c4")
	c.applied()
	restore := []func(){c.saved("10.0.0.2"), c.saved("10.0.0.3")}
	c.to(caTrust)
	_, next := c.caPEMs()
	nextKey := c.nextKey()
	for i := range 2 { // s1 and the clients have the step issue
		c.down[fmt.Sprintf("10.0.0.%d", 11+i)] = i == 1
	}
	if _, err := c.run(); err == nil {
		t.Fatal("c2 is away, and the apply says nothing")
	}
	c.want(caIssue)
	clear(c.down)
	for _, f := range restore {
		f()
	}
	contains(t, c.applied(), "older CAs", "10.0.0.2", "10.0.0.3")
	if want := []string{"10.0.0.2", "10.0.0.3", "10.0.0.12"}; !slices.Equal(c.starts, want) {
		t.Errorf("%q started, want %q", c.starts, want)
	}
	c.ends("two servers", next, nextKey)
}

// A rotation cannot begin while an apply runs.
func TestApplyRotation_BeganBefore(t *testing.T) {
	c := newCACluster(t)
	c.addNode("10.0.0.13", "c3")
	h := c.hosts["10.0.0.13"]
	answer := h.answer
	var began error
	h.answer = func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "systemctl restart norca") {
			_, began = rotateCA(c.plan, nil, RotateCAOptions{}, time.Now())
		}
		return answer(cmd)
	}
	c.applied()
	if !errors.Is(began, errFileLocked) || !strings.Contains(began.Error(), "apply") {
		t.Errorf("rotate-ca during an apply: %v", began)
	}
	c.want("")
	h.answer = answer
	c.rotate(RotateCAOptions{})
	c.applied()
	c.want(caTrust)
}

// Nobody has the key of the old CA. No node needs a certificate of it, so the steps go on.
func TestApplyRotation_LostKey(t *testing.T) {
	c := newCACluster(t)
	if err := os.Remove(filepath.Join(c.plan.BaseDir(), "certs", "norca-ca-key.pem")); err != nil {
		t.Fatal(err)
	}
	c.rotate(RotateCAOptions{LostKey: true})
	_, next := c.caPEMs()
	c.ends("lost key", next, c.nextKey())

	// At the step trust the old CA signs, and a new node needs a certificate. At the next step it
	// can get one.
	c = newCACluster(t)
	if err := os.Remove(filepath.Join(c.plan.BaseDir(), "certs", "norca-ca-key.pem")); err != nil {
		t.Fatal(err)
	}
	c.rotate(RotateCAOptions{LostKey: true})
	c.addNode("10.0.0.13", "c3")
	if _, err := c.run(); !errors.Is(err, errNoCAKey) || len(c.starts) > 0 {
		t.Errorf("a new node at the first step: %v, %q started", err, c.starts)
	}
	c.want(caPrepared)
	clients := c.plan.Inventory.Clients
	c.plan.Inventory.Clients = clients[:2]
	c.applied()
	c.want(caTrust)
	c.plan.Inventory.Clients = clients
	c.applied()
	c.want(caIssue)
	if c.agents["10.0.0.13"] == nil {
		t.Error("the new node does not run")
	}

	// The step trust waits for another region, so the old CA still signs. The apply stops before it
	// changes a node.
	c = newCACluster(t)
	us := c.beside(caPlanUS)
	if err := os.Remove(filepath.Join(c.plan.BaseDir(), "certs", "norca-ca-key.pem")); err != nil {
		t.Fatal(err)
	}
	c.rotate(RotateCAOptions{LostKey: true})
	c.applied()
	c.addNode("10.0.0.13", "c3")
	for _, h := range c.hosts {
		h.writes = 0
	}
	if _, refusals := c.previewed(); len(refusals) != 1 || !strings.Contains(refusals[0], "norca-ca-key.pem") {
		t.Errorf("the plan refuses %q", refusals)
	}
	if _, err := c.run(); !errors.Is(err, errNoCAKey) {
		t.Errorf("a new node at the step trust: %v", err)
	}
	for host, h := range c.hosts {
		if h.writes > 0 {
			t.Errorf("%s was changed", host)
		}
	}
	us.applied()
	c.applied()
	c.want(caIssue)
}

// People need longer than the health timeout, and then one question fails. The time counts from
// the last answer.
func TestWaitUnsealed_LongerThanTheTimeout(t *testing.T) {
	quickPolls(t)
	c := newCACluster(t)
	c.to(caTrust)
	c.plan.Keyring = &config.KeyringConfig{Seal: config.KeyringSealShares, Shares: 3, Threshold: 2}
	c.plan.Upgrade.HealthTimeout = 2
	r, _ := c.at(caTrust)
	r.caSet = &caSet{Step: caTrust}
	tg, h := r.targets(c.plan.Inventory.Masters, true)[0], c.hosts["10.0.0.1"]
	tg.conn = h
	began, failed := time.Now(), false
	h.answer = func(string) (string, error, bool) {
		switch {
		case time.Since(began) < 2100*time.Millisecond:
			return answer200 + `{"Servers":[{"Sealed":true,"Initialized":true}]}`, nil, true
		case !failed:
			failed = true
			return "connection refused", errors.New("exit status 1"), true
		}
		return answer200 + `{"Servers":[{"Sealed":false,"Initialized":true}]}`, nil, true
	}
	if err := r.waitUnsealed(t.Context(), tg); err != nil || !failed {
		t.Errorf("one question failed (%t): %v", failed, err)
	}
}

// A server came back with the old CA while the others change to the CA that signs next. It starts
// first, as no other server may stop before it is back.
func TestApplyRotation_BehindFirst(t *testing.T) {
	c := newCACluster(t)
	restore := c.saved("10.0.0.3")
	c.to(caTrust)
	_, next := c.caPEMs()
	nextKey := c.nextKey()
	ctx, cancel := context.WithCancel(t.Context())
	h := c.hosts["10.0.0.1"]
	answer := h.answer
	h.answer = func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "systemctl restart norca") {
			cancel()
		}
		return answer(cmd)
	}
	if _, err := c.runUntil(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	h.answer = answer
	c.want(caIssue)
	restore()
	c.applied()
	if want := []string{"10.0.0.3", "10.0.0.2"}; len(c.starts) != 4 || !slices.Equal(c.starts[:2], want) {
		t.Errorf("%q started, want %q first", c.starts, want)
	}
	c.ends("one server is behind", next, nextKey)

	r, _ := c.newRun()
	tg := r.targets(c.plan.Inventory.Masters, true)[0]
	tg.conn, tg.behind = h, true
	if r.restartDone(tg); tg.behind {
		t.Error("a server is behind after its restart")
	}
}

// stopsBeforeRestart is an apply that gets an interrupt when the servers that were restored have the
// files of the step, and their agents did not restart. The servers get their files at the same time, so
// the last one of them makes the interrupt.
func (c *caCluster) stopsBeforeRestart(hosts ...string) {
	c.t.Helper()
	ctx, cancel := context.WithCancel(c.t.Context())
	defer cancel()
	var mu sync.Mutex
	ready := map[string]bool{}
	files := c.caFiles()
	for _, host := range hosts {
		h, was := c.hosts[host], files[host]
		answer := h.answer
		h.answer = func(cmd string) (string, error, bool) {
			if strings.HasPrefix(cmd, "systemctl is-active --quiet norca") {
				if data, _ := h.file(nodeCAFile); string(data) != was {
					mu.Lock()
					if ready[host] = true; len(ready) == len(hosts) {
						cancel()
					}
					mu.Unlock()
				}
			}
			return answer(cmd)
		}
		defer func() { h.answer = answer }()
	}
	if _, err := c.runUntil(ctx); !errors.Is(err, context.Canceled) {
		c.t.Fatal(err)
	}
	if len(c.starts) > 0 {
		c.t.Fatalf("%q started", c.starts)
	}
}

// startByHand is a person who restarts the agent of a host.
func (c *caCluster) startByHand(host string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.start(host, c.hosts[host])
}

// An apply that repairs restored servers can stop when their files are new and their agents still
// run with the old CA. The files do not tell then that these servers have no connection.
func TestApplyRotation_StopBeforeTheRestart(t *testing.T) {
	quickPolls(t)
	for _, tt := range []struct {
		name string
		// restored are the servers that come back from a backup, and then is what brings them back.
		restored []string
		then     func(t *testing.T, c *caCluster)
		first    []string // that started first in the last run
	}{
		{"two servers", []string{"10.0.0.2", "10.0.0.3"}, func(_ *testing.T, c *caCluster) { c.applied() }, []string{"10.0.0.2", "10.0.0.3"}},
		{"two servers, one after the other", []string{"10.0.0.2", "10.0.0.3"}, func(_ *testing.T, c *caCluster) {
			c.applied("s3")
			c.applied("s2")
		}, []string{"10.0.0.2"}},
		{"two servers, and one restarted by hand", []string{"10.0.0.2", "10.0.0.3"}, func(_ *testing.T, c *caCluster) {
			c.startByHand("10.0.0.2")
			c.applied() // the cluster keeps its leader, so the other one is first
		}, []string{"10.0.0.3", "10.0.0.2"}},
		{"two servers, and both restarted by hand", []string{"10.0.0.2", "10.0.0.3"}, func(_ *testing.T, c *caCluster) {
			c.startByHand("10.0.0.2")
			c.startByHand("10.0.0.3")
			c.applied()
		}, []string{"10.0.0.2", "10.0.0.3"}},
		{"one server, and all others restart too", []string{"10.0.0.3"}, func(_ *testing.T, c *caCluster) {
			c.flags = func(r *Runner) { r.ForceRestart = true }
			c.applied()
			c.flags = nil
		}, []string{"10.0.0.3"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newCACluster(t)
			var restore []func()
			for _, host := range tt.restored {
				restore = append(restore, c.saved(host))
			}
			c.to(caIssue)
			_, next := c.caPEMs()
			nextKey := c.nextKey()
			for _, f := range restore {
				f()
			}
			c.stopsBeforeRestart(tt.restored...)
			f := newCARotationFiles(c.plan, state.New(c.plan, nil), true)
			rot, err := f.read()
			if err != nil {
				t.Fatal(err)
			}
			behind := func() []string {
				reg, err := f.readRegion(rot, "eu")
				if err != nil {
					t.Fatal(err)
				}
				return reg.Behind
			}
			if got := behind(); len(got) != len(tt.restored) || !slices.Contains(got, "s3") {
				t.Errorf("the servers %q are behind", got)
			}
			tt.then(t, c)
			if len(c.starts) < len(tt.first) || !slices.Equal(c.starts[:len(tt.first)], tt.first) {
				t.Errorf("%q started, want %q first", c.starts, tt.first)
			}
			if got := behind(); len(got) > 0 {
				t.Errorf("the servers %q are behind after their restart", got)
			}
			c.want(caIssue)
			c.ends(tt.name, next, nextKey)
		})
	}
}

// Servers that are behind have no connection to the others. So they start first, and nothing
// waits for a leader that they cannot see.
func TestApart(t *testing.T) {
	servers := func(behind string) []*target {
		var res []*target
		for _, b := range behind {
			res = append(res, &target{behind: b == 'b', node: &config.NodeConfig{Host: "10.0.0.1"}})
		}
		return res
	}
	for _, tt := range []struct {
		behind string // b: the server is behind
		t, o   int
		want   bool
	}{
		{"...", 0, 1, false},
		{"b..", 0, 1, false}, // the other two have a leader, and nobody may stop them
		{"b..", 1, 0, false},
		{"bb.", 0, 1, true},
		{"bb.", 0, 2, true}, // one of three has no leader
		{"bb...", 0, 1, true},
		{"bb...", 0, 2, false},
		{"bb..", 0, 2, true},
	} {
		ms := servers(tt.behind)
		if got := apart(ms[tt.t], ms[tt.o], ms); got != tt.want {
			t.Errorf("%s: server %d, and %d stops: %t", tt.behind, tt.o, tt.t, got)
		}
	}
	ms := servers(".b.b")
	r := storeRunner(loadPlan(t, spiffePlan), nil)
	if got := r.restartOrder(ms, map[*target]string{ms[2]: ""}); !slices.Equal(got, []*target{ms[1], ms[2], ms[3], ms[0]}) {
		t.Error("the servers that are behind or that nobody reaches are not the first ones")
	}
}

// One server is behind in a rotation, and nobody reaches the address of another one. Neither waits
// for the other one, as both need their restart. The rest waits for both.
func TestOthersHealthy_TwoReasonsToBeCutOff(t *testing.T) {
	quickPolls(t)
	r := storeRunner(loadPlan(t, spiffePlan), nil)
	r.Out, r.plan.Upgrade.HealthTimeout = io.Discard, 0
	var ms []*target
	for i := range 5 {
		conn := connector.NewFakeConnector()
		conn.Handler = healthyAgent
		if i < 2 {
			conn.Handler = func(string) (string, error, bool) { return "connection refused", errors.New("exit status 1"), true }
		}
		n := &config.NodeConfig{Host: fmt.Sprintf("10.0.0.%d", i+1)}
		ms = append(ms, &target{node: n, paths: storage.ResolveNodePaths(n, r.plan), conn: conn, isMaster: true})
	}
	ms[0].behind = true
	lost := map[*target]string{ms[1]: "10.0.9.2"}
	for i, m := range ms[:3] {
		if err := r.othersHealthy(t.Context(), m, ms, lost); (err == nil) != (i < 2) {
			t.Errorf("server %d: %v", i, err)
		}
	}
}

// ownCA gives the plan a CA of the user. It returns the options for a rotation to another one, and
// the files of both.
func (c *caCluster) ownCA() (o RotateCAOptions, files map[string]string) {
	c.t.Helper()
	old, oldKey := testCA(c.t, func(*x509.Certificate) {})
	next, nextKey := testCA(c.t, func(*x509.Certificate) {})
	files = map[string]string{ownCACert: old, ownCAKey: oldKey, "pki/next.pem": next, "pki/next-key.pem": nextKey}
	writeFiles(c.t, c.plan.BaseDir(), files)
	c.plan.Security.PKI = &config.PKIConfig{CACertPath: ownCACert, CAKeyPath: ownCAKey}
	dir := filepath.Join(c.plan.BaseDir(), "pki")
	return RotateCAOptions{CACert: filepath.Join(dir, "next.pem"), CAKey: filepath.Join(dir, "next-key.pem")}, files
}

// A CA of the user goes the same way. The plan names the files of the next one before the last
// step, and the deployer changes none of the user's files.
func TestApplyRotation_CAOfTheUser(t *testing.T) {
	c := caClusterOf(t, loadPlan(t, caPlanEU))
	o, files := c.ownCA()
	c.applied()
	c.rotate(o)
	oldPEM, nextPEM := c.caPEMs()

	contains(t, c.applied(), "give both CAs", "ca-next.pem", "The next apply of the whole plan does the next one")
	c.want(caTrust)
	c.allHave("trust", oldPEM, nextPEM)
	const promise = "The next apply of the whole plan does the next one"
	if out := c.applied(); strings.Contains(out, promise) {
		t.Errorf("the plan does not name the next CA, and the next step is promised:\n%s", out)
	} else {
		contains(t, out, `[WARN] Every node finished the step "issue"`, `The step "drop" waits: `, "before the plan names the next one")
	}
	c.want(caIssue)
	contains(t, c.applied(), "[WARN]", `stays at the step "issue"`, "before the plan names the next one")
	c.want(caIssue)
	c.allHave("issue", nextPEM, oldPEM)
	if len(c.starts) > 0 {
		t.Errorf("%q started", c.starts)
	}

	c.plan.Security.PKI = &config.PKIConfig{CACertPath: "pki/next.pem", CAKeyPath: "pki/next-key.pem"}
	contains(t, c.applied(), "has ended")
	c.want("")
	c.allHave("drop", nextPEM)
	c.applied()
	if len(c.starts) > 0 {
		t.Errorf("after the rotation %q started", c.starts)
	}
	for name, want := range files {
		if got := readFile(t, filepath.Join(c.plan.BaseDir(), filepath.FromSlash(name))); got != want {
			t.Errorf("%s was changed", name)
		}
	}
}

// at is a runner that read the rotation when it was at a step.
func (c *caCluster) at(step caStep) (*Runner, *strings.Builder) {
	c.t.Helper()
	r, out := c.newRun()
	r.store = state.New(c.plan, c.vault)
	rot := *readRotation(c.t, c.plan, c.vault)
	rot.Step = step
	r.rotation = &rot
	return r, out
}

// Between the look at the nodes and the lock for the change, another run can have done the step,
// or a region can have begun to use the CA.
func TestTakeCAStep_ChangedMeanwhile(t *testing.T) {
	c := newCACluster(t)
	c.to(caTrust)
	r, _ := c.at(caPrepared)
	if last, err := r.takeCAStep(t.Context(), caTrust); last || err != nil {
		t.Errorf("the step was done already: last %t, %v", last, err)
	}
	c.want(caTrust)

	// The run that did the step goes on now. Nobody has to wait for its end.
	other := (&rotationCase{plan: c.plan}).held(t, true)
	r, out := c.at(caPrepared)
	shortCALock(t, time.Hour)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if last, err := r.takeCAStep(ctx, caTrust); !last || err != nil || out.Len() > 0 {
		t.Errorf("the run that did the step goes on: last %t, %v, %q", last, err, out)
	}
	other()

	r, _ = c.at(caTrust)
	inst, err := r.store.LoadInstalled("us")
	if err != nil {
		t.Fatal(err)
	}
	inst.Nodes["u1"] = &state.InstalledNode{}
	if err := r.store.SaveInstalled(inst); err != nil {
		t.Fatal(err)
	}
	if last, err := r.takeCAStep(t.Context(), caIssue); last || err != nil {
		t.Errorf("a new region: last %t, %v", last, err)
	}
	c.want(caTrust)
}

// The same at the end of the rotation.
func TestTryEnd_ChangedMeanwhile(t *testing.T) {
	c := newCACluster(t)
	c.to(caIssue)
	f, rot := newCARotationFiles(c.plan, state.New(c.plan, nil), false), readRotation(t, c.plan, nil)
	if err := f.advance(rot, caDrop); err != nil {
		t.Fatal(err)
	}
	r, _ := c.at(caDrop)
	if ended, err := r.tryEnd(); ended || err != nil { // no node has the step
		t.Errorf("a region is not there: ended %t, %v", ended, err)
	}
	c.want(caDrop)
	if err := f.end(rot); err != nil {
		t.Fatal(err)
	}
	r.releaseCA()
	if ended, err := r.tryEnd(); !ended || err != nil {
		t.Errorf("another run ended it: ended %t, %v", ended, err)
	}
	c.want("")
}

// While an apply waited for the lock, another run ended the rotation, and nobody waited for this
// region: its list of nodes was away. The apply sees that its nodes have the old CA.
func TestApplyRotation_EndedMeanwhile(t *testing.T) {
	c := newCACluster(t)
	c.to(caTrust)
	f, rot := newCARotationFiles(c.plan, state.New(c.plan, nil), false), readRotation(t, c.plan, nil)
	h := c.hosts["10.0.0.12"]
	var once sync.Once
	other := (&rotationCase{plan: c.plan}).held(t, true)
	shortCALock(t, caLockWait)
	r, out := c.newRun()
	r.Out = writerFunc(func(p []byte) (int, error) {
		if strings.Contains(string(p), "Another run uses the CA") { // the apply looked at its nodes
			once.Do(func() {
				other()
				if err := errors.Join(f.advance(rot, caIssue), f.advance(rot, caDrop), f.end(rot)); err != nil {
					t.Error(err)
				}
			})
		}
		return out.Write(p)
	})
	c.starts, h.writes = nil, 0
	err := r.Apply(t.Context())
	if err == nil {
		t.Fatalf("no error\n%s", out)
	}
	contains(t, err.Error(), "another CA", "nothing was changed", "10.0.0.12")
	if len(c.starts) > 0 || h.writes > 0 {
		t.Errorf("%q started, and c2 was changed %d times", c.starts, h.writes)
	}
}

// A cancel has to know that a region began. So its file is there before a node has the next CA.
func TestApplyRotation_RegionBegins(t *testing.T) {
	c := newCACluster(t)
	c.rotate(RotateCAOptions{})
	rot := readRotation(t, c.plan, nil)
	f := newCARotationFiles(c.plan, state.New(c.plan, nil), true)
	seen := false
	for _, h := range c.hosts {
		h.before = func(string) {
			h.equivHost.mu.Lock()
			n := len(pemCertificates(h.files[nodeCAFile]))
			h.equivHost.mu.Unlock()
			if n < 2 {
				return
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			seen = true
			if reg, err := f.readRegion(rot, "eu"); reg == nil || err != nil {
				t.Errorf("a node has the next CA, and the region has no file: %v", err)
			}
		}
	}
	c.applied()
	if !seen {
		t.Error("no node has the next CA")
	}
}

// After an error in the change of the step, the disk can have the new step or the old one. The
// error says which one it is.
func TestTakeCAStep_Fails(t *testing.T) {
	for left, want := range map[int]caStep{0: caTrust, 1: caIssue} {
		c := newCACluster(t)
		c.to(caTrust)
		c.kill = &killer{left: left}
		out, err := c.run()
		c.kill = nil
		if !errors.Is(err, errStopped) {
			t.Fatalf("%d changes: %v\n%s", left, err, out)
		}
		c.want(want)
		contains(t, err.Error(), `from the step "trust" to "issue"`, "no node was changed", fmt.Sprintf("the rotation is at the step %q now", want))
		if len(c.starts) > 0 {
			t.Errorf("%q started", c.starts)
		}
	}
}
