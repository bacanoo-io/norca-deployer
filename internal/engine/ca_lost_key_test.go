// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// loses removes the key of the CA of today.
func (c *caCluster) loses() {
	c.t.Helper()
	if err := os.Remove(caKeyFile(c.plan)); err != nil {
		c.t.Fatal(err)
	}
}

// The client certificates on this computer are no reason to stop. The next CA issues them.
func TestLostKey_LocalCertificates(t *testing.T) {
	c := newCACluster(t)
	c.plan.Security.VerifyHTTPSClient = true
	c.applied()
	c.loses()
	cli := filepath.Join(c.plan.BaseDir(), "certs", "cli.pem")
	good := readFile(t, cli)
	c.rotate(RotateCAOptions{LostKey: true})
	c.plan.Security.PKI = &config.PKIConfig{GenerateWorkerPoolCert: true} // a new one, and nobody can issue it

	const warning = "client-pool.pem does not exist"
	r, _ := c.newRun()
	changes, err := r.Preview(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	contains(t, strings.Join(r.Notes().Warnings, "\n"), warning)
	for _, ch := range changes.Cluster {
		if strings.Contains(ch.Name, "local certificate") {
			t.Errorf("the plan says that the step trust issues %+v", ch)
		}
	}

	out := c.applied()
	contains(t, out, "[WARN]", warning, `only the step "issue"`)
	if strings.Contains(out, "cli.pem") || readFile(t, cli) != good {
		t.Errorf("a certificate that is good was touched:\n%s", out)
	}
	if err := os.WriteFile(cli, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out = c.applied(); strings.Contains(out, "is due") {
		t.Errorf("the next CA signs, and the apply says:\n%s", out)
	}
	c.want(caIssue)
	_, next := c.caPEMs()
	for _, name := range []string{"cli", "client-pool"} {
		cert, err := parseCertificatePEM([]byte(readFile(t, filepath.Join(filepath.Dir(cli), name+".pem"))))
		if err != nil || cert.CheckSignatureFrom(pemCertificates(next)[0]) != nil {
			t.Errorf("%s: the next CA did not issue it: %v", name, err)
		}
	}
	c.applied()
	c.want("")
}

// A server with another address needs a new certificate, and nobody can issue it in the first step.
func TestLostKey_ServerWithAnotherAddress(t *testing.T) {
	c := newCACluster(t)
	c.applied()
	c.loses()
	c.rotate(RotateCAOptions{LostKey: true})
	starts := len(c.starts)
	c.plan.Security.PKI = &config.PKIConfig{ServerAdditionalIPSANs: []string{"192.0.2.7"}}
	_, err := c.run()
	if !errors.Is(err, errNoCAKey) || len(c.starts) != starts {
		t.Fatalf("%v, %q started", err, c.starts)
	}
	contains(t, err.Error(), "node [10.0.0.1]", "give a server its old addresses", `from the step "issue"`, "nothing was changed")
	c.want(caPrepared)
	c.plan.Security.PKI = nil
	c.applied()
	c.plan.Security.PKI = &config.PKIConfig{ServerAdditionalIPSANs: []string{"192.0.2.7"}}
	c.applied()
	c.applied()
	c.want("")
}

// A cancel brings back the state without a key: the certificates stay, and the next try can begin.
func TestLostKey_Cancel(t *testing.T) {
	c := newCACluster(t)
	c.applied()
	c.loses()
	files := c.caFiles()
	old := readFile(t, filepath.Join(c.plan.BaseDir(), "certs", "norca-ca.pem"))
	c.rotate(RotateCAOptions{LostKey: true})
	c.applied()
	c.want(caTrust)
	c.cancel()
	c.applied()
	c.want("")
	c.allHave("cancelled", []byte(old))
	for host, ca := range c.caFiles() {
		if files[host] != ca {
			t.Errorf("%s has another CA file than before", host)
		}
	}
	if !noLocalFile(caKeyFile(c.plan)) {
		t.Error("there is a key of the old CA")
	}
	contains(t, c.applied(), "The key of the CA is missing", "pki rotate-ca --lost-key")
	c.rotate(RotateCAOptions{LostKey: true})
	_, next := c.caPEMs()
	c.ends("the second try", next, c.nextKey())
}

// The step of the nodes needs only the key of the next CA.
func TestLostKey_StepFromNodes(t *testing.T) {
	c := newCACluster(t)
	c.applied()
	c.loses()
	c.rotate(RotateCAOptions{LostKey: true})
	_, next := c.caPEMs()
	nextKey := c.nextKey()
	c.olderCopy(caPrepared, caIssue)
	r, _ := c.newRun()
	ask, asked := answering(true)
	if _, err := r.StepFromNodes(t.Context(), ask); err != nil {
		t.Fatalf("%v\n%s", err, *asked)
	}
	c.want(caIssue)
	c.ends("from the nodes", next, nextKey)
}

// The key was stolen, and nobody has it.
func TestLostKey_Immediately(t *testing.T) {
	c := newCACluster(t)
	c.applied()
	c.loses()
	starts := len(c.starts)
	c.rotate(RotateCAOptions{LostKey: true, Immediately: true, Yes: true})
	_, next := c.caPEMs()
	nextKey := c.nextKey()
	contains(t, c.applied(), "has ended", "distrusted_ca_files")
	c.want("")
	c.hasKey("the end", c.plan, next, nextKey)
	if n := len(c.starts) - starts; n != 15 {
		t.Errorf("%d restarts", n)
	}
}

// With a CA of the user it is the same. The files of the user stay as they are.
func TestLostKey_CAOfTheUser(t *testing.T) {
	c := caClusterOf(t, loadPlan(t, caPlanEU))
	o, _ := c.ownCA()
	c.applied()
	c.loses()
	o.LostKey = true
	c.rotate(o)
	_, next := c.caPEMs()
	c.applied()
	c.applied()
	c.want(caIssue)
	c.plan.Security.PKI = &config.PKIConfig{CACertPath: "pki/next.pem", CAKeyPath: "pki/next-key.pem"}
	c.applied()
	c.applied()
	c.want("")
	c.allHave("the end", next)
}

// Each message about the missing key says what can be done at this step.
func TestKeyHint(t *testing.T) {
	const lost, cancel = "pki rotate-ca --lost-key", "pki rotate-ca --cancel"
	for name, tt := range map[string]struct {
		set       *caSet
		has, lack []string
	}{
		"no rotation": {nil, []string{lost}, []string{cancel}},
		"trust":       {&caSet{Step: caTrust}, []string{cancel, lost}, nil},
		"lost":        {&caSet{Step: caTrust, Lost: true}, []string{`step "issue"`}, []string{cancel, lost}},
		"issue":       {&caSet{Step: caIssue}, nil, []string{cancel, lost}},
	} {
		got := keyHint(tt.set)
		contains(t, got, tt.has...)
		for _, s := range tt.lack {
			if strings.Contains(got, s) {
				t.Errorf("%s: %q has %q", name, got, s)
			}
		}
	}
	// --lost-key is refused while a rotation of another CA is here.
	if got := (&Runner{rotation: &caRotation{}}).keyHint(); got != "" {
		t.Errorf("another rotation: %q", got)
	}

	c := newCACluster(t)
	c.applied()
	c.loses()
	if _, err := IssueNodeCA(c.plan, NodeCAOptions{}); err == nil || !strings.Contains(err.Error(), lost) {
		t.Errorf("no rotation: %v", err)
	}
	c.rotate(RotateCAOptions{LostKey: true})
	if _, err := IssueNodeCA(c.plan, NodeCAOptions{}); !errors.Is(err, errNoCAKey) || !strings.Contains(err.Error(), `before its step "issue"`) {
		t.Errorf("a lost key: %v", err)
	}
}
