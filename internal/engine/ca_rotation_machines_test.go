// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

// withNodeCA is a case at a step, with a node CA that the old CA signed for 90 days.
func withNodeCA(t *testing.T, configured bool, step caStep) (*rotationCase, []string) {
	t.Helper()
	c := newRotationCase(t, nil, configured)
	files, err := IssueNodeCA(c.plan, NodeCAOptions{Days: 90})
	if err != nil {
		t.Fatal(err)
	}
	return c.at(t, step), files
}

// checkNodeCA checks that the files of a node CA go together, and says which CA signed it.
func (c *rotationCase) checkNodeCA(t *testing.T, files []string) string {
	t.Helper()
	cert := readFile(t, files[0])
	if _, err := pki.ParseCA([]byte(cert), []byte(readFile(t, files[1]))); err != nil {
		t.Errorf("the node CA: %v", err)
	}
	signer := map[bool]*pki.CertificateAuthority{true: c.old, false: c.next}[pemCertificates([]byte(cert))[0].CheckSignatureFrom(c.old.Certificate) == nil]
	if readFile(t, files[2]) != cert+string(signer.CertPEM) {
		t.Error("the chain is not the node CA with the one CA that signed it")
	}
	return c.names(signer.CertPEM)
}

// The next CA issues the node CA again once it signs, for as long as the old one was valid. Before
// that, and after a cancel, the node CA stays.
func TestRenewNodeCA(t *testing.T) {
	for _, configured := range []bool{false, true} {
		for _, step := range allCASteps {
			c, files := withNodeCA(t, configured, step)
			if runtime.GOOS != "windows" {
				if err := os.Chmod(files[1], 0o400); err != nil {
					t.Fatal(err)
				}
			}
			oldKey := readFile(t, files[1])
			r := c.loaded(t)
			var out strings.Builder
			r.Out = &out
			if err := r.renewNodeCA(nil, ""); err != nil {
				t.Fatalf("%s: %v", step, err)
			}
			if !step.nextSigns() {
				if got := c.checkNodeCA(t, files); got != "old" || readFile(t, files[1]) != oldKey || out.Len() > 0 {
					t.Errorf("%s: the node CA is of the CA %q: %s", step, got, out.String())
				}
				continue
			}
			newKey := readFile(t, files[1])
			if got := c.checkNodeCA(t, files); got != "next" || newKey == oldKey {
				t.Errorf("%s: the node CA is of the CA %q, or has its old key", step, got)
			}
			cert := pemCertificates([]byte(readFile(t, files[0])))[0]
			if left := time.Until(cert.NotAfter); left < 90*day-time.Minute || left > 90*day {
				t.Errorf("%s: the new node CA is valid for %s", step, left)
			}
			for _, path := range files {
				if !noLocalFile(path + ".new") {
					t.Errorf("%s: %s.new is left", step, path)
				}
			}
			if info, err := os.Stat(files[1]); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o400 {
				t.Errorf("%s: the rights of the key changed: %v, %v", step, info.Mode(), err)
			}
			contains(t, out.String(), files[0], "again")
			for line := range strings.SplitSeq(strings.TrimSpace(newKey), "\n") {
				if strings.Contains(out.String(), line) {
					t.Errorf("%s: the output has the key", step)
				}
			}

			out.Reset()
			if err := r.renewNodeCA(nil, ""); err != nil || out.Len() > 0 || readFile(t, files[1]) != newKey {
				t.Errorf("%s: the second time it is issued again: %v\n%s", step, err, out.String())
			}
		}
	}
}

// Without a node CA none is made, and one that no CA of the rotation signed is not touched.
func TestRenewNodeCA_NoneOrAnother(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caIssue)
	files := nodeCAFiles(c.plan, "eu")
	if err := c.loaded(t).renewNodeCA(nil, ""); err != nil || !noLocalFile(files[0]) || !noLocalFile(files[1]) {
		t.Errorf("a node CA was made: %v", err)
	}
	other, _ := testCA(t, func(*x509.Certificate) {})
	writeFiles(t, c.plan.BaseDir(), map[string]string{"certs/node-ca-eu.pem": other})
	if err := c.loaded(t).renewNodeCA(nil, ""); err != nil || readFile(t, files[0]) != other {
		t.Errorf("another one: %v", err)
	}
	writeFiles(t, c.plan.BaseDir(), map[string]string{"certs/node-ca-eu.pem": "broken"})
	if err := c.loaded(t).renewNodeCA(nil, ""); err == nil || !strings.Contains(err.Error(), files[0]) {
		t.Errorf("a broken one: %v", err)
	}
}

// A stop at any change leaves files with which the next apply goes on, and no certificate of the
// next CA before its key and its chain are there.
func TestRenewNodeCA_StopsAtEveryPoint(t *testing.T) {
	stops := 0
	for ; ; stops++ {
		c, files := withNodeCA(t, false, caIssue)
		r := c.loaded(t)
		r.caDisk = &stoppingDisk{r.caRotationFiles().disk, stops}
		err := r.renewNodeCA(nil, "")
		if err == nil {
			break
		}
		if !errors.Is(err, errStopped) || strings.Contains(err.Error(), "PRIVATE KEY") {
			t.Fatal(err)
		}
		if pemCertificates([]byte(readFile(t, files[0])))[0].CheckSignatureFrom(c.next.Certificate) == nil {
			c.checkNodeCA(t, files)
		}
		if err := c.loaded(t).renewNodeCA(nil, ""); err != nil {
			t.Fatal(err)
		}
		if got := c.checkNodeCA(t, files); got != "next" {
			t.Errorf("after stop %d the node CA is of the CA %q", stops, got)
		}
	}
	if stops != 6 {
		t.Errorf("it stopped %d times", stops)
	}
}

// The node CA ends before the CA that signs it, and without the key of that one the step waits.
func TestRenewNodeCA_TheSigner(t *testing.T) {
	c, files := withNodeCA(t, false, caIssue)
	r := c.loaded(t)
	key := r.caSet.Signer.PrivateKey
	r.caSet.Signer.PrivateKey = nil
	before := dirTree(t, c.plan.BaseDir())
	if err := r.renewNodeCA(nil, ""); !errors.Is(err, errNoCAKey) || !strings.Contains(err.Error(), "norca-ca-next-key.pem") {
		t.Errorf("without a key: %v", err)
	}
	sameTree(t, before, dirTree(t, c.plan.BaseDir()))

	r.caSet.Signer.PrivateKey = key
	r.caSet.Signer.Certificate.NotAfter = time.Now().Add(30 * day)
	if err := r.renewNodeCA(nil, ""); err != nil {
		t.Fatal(err)
	}
	if end := pemCertificates([]byte(readFile(t, files[0])))[0].NotAfter; end.After(r.caSet.Signer.Certificate.NotAfter) || time.Until(end) < 29*day {
		t.Errorf("it ends on %s", end)
	}
}

// scalingRun is a runner of a plan with node scaling at a step, with the API of its cluster.
func scalingRun(t *testing.T, step caStep, nodeCA bool) (*Runner, *target, *apiRecorder, *rotationCase) {
	t.Helper()
	c := newRotationCase(t, nil, false)
	c.plan.NodeScaling = &config.NodeScalingConfig{Enabled: true}
	if nodeCA {
		if _, err := IssueNodeCA(c.plan, NodeCAOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	r := c.at(t, step).loaded(t)
	r.caProgress.NodeScaling = true
	api := &apiRecorder{bodies: map[string]string{}, conflict: map[string]bool{}, answers: map[string]string{}, queued: map[string][]string{}}
	first := c.nodes()[0]
	first.conn = api.conn()
	return r, first, api, c
}

const putBootstrap = "PUT /v1/var/nodescaler/bootstrap/eu"

func writtenAt(at time.Time) string {
	return fmt.Sprintf(answer200+`{"ModifyTime": %d}`, at.UnixNano())
}

// The first write in a step says since when new machines have its CAs. The time is the one of the
// servers. A later write in the same step is another change of the plan, and says nothing new.
func TestPublishNodeScaling_RecordsTheStep(t *testing.T) {
	r, first, api, c := scalingRun(t, caTrust, true)
	at := time.Date(2026, 12, 30, 10, 0, 0, 123, time.UTC)
	write := func(name string, at time.Time, wantStep caStep, wantAt time.Time, wantPuts int) {
		t.Helper()
		_, statErr := os.Stat(r.store.Path("nodescaler"))
		isNew := statErr != nil
		api.calls, api.answers[putBootstrap] = nil, writtenAt(at)
		if err := r.publishNodeScaling(first, ""); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		reg, err := c.reader().readRegion(c.rot, "eu")
		if err != nil || reg == nil || reg.VariableStep != wantStep || !reg.VariableAt.Equal(wantAt) {
			t.Errorf("%s: recorded %+v, %v", name, reg, err)
		}
		if got := strings.Count(strings.Join(api.calls, "\n"), putBootstrap); got != wantPuts {
			t.Errorf("%s: %d writes", name, got)
		}
		if network := strings.Contains(strings.Join(api.calls, "\n"), "nodescaler/network"); network != isNew {
			t.Errorf("%s: %q", name, api.calls)
		}
	}
	write("the first apply", at, caTrust, at, 1)
	write("nothing changed", at.Add(time.Hour), caTrust, at, 0)
	r.plan.NodeScaling.Validity = "30d"
	write("another change", at.Add(2*time.Hour), caTrust, at, 1)
	marker := r.store.Path("nodescaler")
	if err := os.RemoveAll(marker); err != nil {
		t.Fatal(err)
	}
	r.caProgress.Followed, r.caProgress.Renewed, r.caProgress.JoinsUntil = caTrust, []string{"id-1"}, at.Add(day)
	write("a cluster without the Variable", at.Add(3*time.Hour), caTrust, at.Add(3*time.Hour), 1)
	if r.caProgress.Followed != "" || r.caProgress.Renewed != nil || !r.caProgress.JoinsUntil.IsZero() {
		t.Errorf("machines from before the Variable count: %+v", r.caProgress)
	}

	// Cancelled before a write in this step: the content is the one of the Variable, and nobody
	// knows since when.
	r.caProgress.VariableStep = caPrepared
	write("written for another step", at.Add(4*time.Hour), caTrust, at.Add(4*time.Hour), 1)
}

// While nobody knows that the Variable has the CAs of the step, and since when, the step is open.
func TestPublishNodeScaling_StepStaysOpen(t *testing.T) {
	check := func(name string, r *Runner, want bool) {
		t.Helper()
		waits, err := r.caWaits(nil)
		if err != nil || len(waits) > 1 || (len(waits) == 1 && waits[0].variable) != want {
			t.Errorf("%s: it waits for %+v, %v", name, waits, err)
		}
	}
	r, first, api, _ := scalingRun(t, caTrust, true)
	check("before the write", r, true)
	key := strings.TrimSpace(readFile(t, nodeCAFiles(r.plan, "eu")[1]))
	inOneLine := strings.ReplaceAll(key, "\n", `\n`)
	for name, answer := range map[string]string{
		"refused":        "< HTTP/1.1 500 Internal Server Error\nno leader",
		"no time":        answer200 + `{"Items": {"node_ca_key": "` + inOneLine + `"}}`,
		"another answer": answer200 + `{"Items": {"node_ca_key": "` + inOneLine + `"}, "ModifyTime": "now"}`,
	} {
		api.answers[putBootstrap] = answer
		err := r.publishNodeScaling(first, "")
		if err == nil || !strings.Contains(err.Error(), "nodescaler/bootstrap/eu") || strings.Contains(err.Error(), "PRIVATE KEY") {
			t.Errorf("%s: %v", name, err)
		}
		check(name, r, true)
	}
	api.answers[putBootstrap] = writtenAt(time.Now())
	r.plan.Security.ACL = &config.ACLConfig{Enabled: true}
	if err := r.publishNodeScaling(first, ""); err != nil {
		t.Fatal(err)
	}
	check("without a token", r, true)
	if err := r.publishNodeScaling(first, "token"); err != nil {
		t.Fatal(err)
	}
	check("written", r, false)

	// Nothing is written for a rotation that no node knows about, or without one.
	r, first, api, c := scalingRun(t, caPrepared, true)
	for range 2 {
		if err := r.publishNodeScaling(first, ""); err != nil {
			t.Error(err)
		}
	}
	if len(api.calls) != 2 {
		t.Errorf("prepared: %q", api.calls)
	}
	if reg, err := c.reader().readRegion(c.rot, "eu"); reg != nil || err != nil {
		t.Errorf("prepared: %+v, %v", reg, err)
	}
}

// A region without a node CA makes no machine, so its step does not wait for a Variable. But one
// that an earlier apply wrote still has the CAs of an earlier step.
func TestPublishNodeScaling_NoNodeCA(t *testing.T) {
	r, first, api, c := scalingRun(t, caTrust, false)
	if err := r.publishNodeScaling(first, ""); err != nil {
		t.Fatal(err)
	}
	reg, err := c.reader().readRegion(c.rot, "eu")
	if err != nil || reg == nil || reg.VariableStep != caTrust || !reg.VariableAt.IsZero() || strings.Contains(strings.Join(api.calls, " "), "bootstrap") {
		t.Errorf("%q, recorded %+v, %v", api.calls, reg, err)
	}

	r, first, api, _ = scalingRun(t, caTrust, true)
	api.answers[putBootstrap] = writtenAt(time.Now())
	if err := r.publishNodeScaling(first, ""); err != nil {
		t.Fatal(err)
	}
	r.caProgress.VariableStep = caPrepared
	for _, path := range nodeCAFiles(r.plan, "eu") {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	var out strings.Builder
	r.Out = &out
	if err := r.publishNodeScaling(first, ""); err != nil || r.caProgress.VariableStep != caPrepared {
		t.Errorf("%+v, %v", r.caProgress, err)
	}
	contains(t, out.String(), "[WARN] An earlier apply wrote the Variable norca-system/nodescaler/bootstrap/eu")
}

// An apply writes the Variable in each step, and a plan says so also when its content stays.
func TestPreviewCluster_VariableOfTheStep(t *testing.T) {
	r, first, api, _ := scalingRun(t, caTrust, true)
	api.answers[putBootstrap] = writtenAt(time.Now())
	if err := r.publishNodeScaling(first, ""); err != nil {
		t.Fatal(err)
	}
	for step, want := range map[caStep]string{caTrust: "", caPrepared: "update Variable norca-system/nodescaler/bootstrap/eu"} {
		r.caProgress.VariableStep = step
		read, got := &clusterRead{Runner: r, ctx: t.Context()}, ""
		if err := read.nodeScaling(); err != nil {
			t.Fatal(err)
		}
		for _, change := range read.changes {
			got += change.Kind + " " + change.Name
		}
		if got != want {
			t.Errorf("written for %s: got %q, want %q", step, got, want)
		}
	}
}

// A plan says that an apply issues the node CA again.
func TestPreviewCluster_NodeCA(t *testing.T) {
	for step, want := range map[caStep]string{caTrust: "", caIssue: "update local certificate node-ca-eu.pem"} {
		c, files := withNodeCA(t, false, step)
		read := &clusterRead{Runner: c.loaded(t), ctx: t.Context()}
		if err := read.nodeCA(); err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, change := range read.changes {
			got += change.Kind + " " + change.Name
		}
		if got != want {
			t.Errorf("%s: got %q, want %q", step, got, want)
		}
		if step == caIssue {
			writeFiles(t, c.plan.BaseDir(), map[string]string{"certs/node-ca-eu.pem": "broken"})
			read.changes = nil
			if err := read.nodeCA(); err != nil || len(read.changes) != 1 || read.changes[0].Kind != ClusterRefused {
				t.Errorf("a broken %s: %v, %v", files[0], read.changes, err)
			}
		}
	}
}
