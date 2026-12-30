// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"crypto/ecdsa"
	"crypto/tls"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-pki"

	"github.com/bacanoo-io/norca-deployer/internal/state"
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

// ending issues a certificate of the CA of today again with another end.
func (c *caCluster) ending(cert []byte, left time.Duration) []byte {
	c.t.Helper()
	pair, err := tls.LoadX509KeyPair(filepath.Join(c.plan.BaseDir(), "certs", "norca-ca.pem"), caKeyFile(c.plan))
	if err != nil {
		c.t.Fatal(err)
	}
	return shortCert(c.t, &pki.CertificateAuthority{Certificate: pair.Leaf, PrivateKey: pair.PrivateKey.(*ecdsa.PrivateKey)}, cert, left)
}

const clientCert = "/etc/norca.d/tls/client.pem"

// endsSoon gives the client c1 the certificate that ends first. Then the key of the CA is lost.
func (c *caCluster) endsSoon(left time.Duration) (end string) {
	c.t.Helper()
	h := c.hosts["10.0.0.11"]
	h.files[clientCert] = c.ending(h.files[clientCert], left)
	c.loses()
	return parseCertPEM(c.t, h.files[clientCert]).NotAfter.UTC().Format(minuteLayout)
}

// A certificate that is still valid stays, also with little time left. Each text names the node, the
// end and what has to be done before.
func TestLostKey_CertificateThatEndsSoon(t *testing.T) {
	c := newCACluster(t)
	end := c.endsSoon(20 * day)
	want := "The certificate of the node c1 ends on " + end + `. The step "issue" of the rotation has to be done before that`
	kept := string(c.hosts["10.0.0.11"].files[clientCert])

	r, _ := c.newRun()
	var before []string
	if _, err := r.RotateCA(t.Context(), RotateCAOptions{LostKey: true}, time.Now(), func(found []string, question string) bool {
		if before = found; question != "" || !newCARotationFiles(c.plan, state.New(c.plan, nil), false).none() {
			t.Errorf("it asks %q, or the rotation is there already", question)
		}
		return false
	}); err != nil {
		t.Fatal(err)
	}
	contains(t, strings.Join(before, "\n"), want)

	for _, h := range c.hosts {
		h.writes = 0
	}
	r, _ = c.newRun()
	if _, err := c.previewWith(t, r); err != nil {
		t.Fatal(err)
	}
	contains(t, strings.Join(r.Notes().Warnings, "\n"), want)
	if got := r.Notes().Refusals; len(got) > 0 {
		t.Errorf("the plan refuses %+v", got)
	}

	out := c.applied()
	if contains(t, out, "[WARN] "+want); strings.Count(out, end) != 1 {
		t.Errorf("the end is there %d times:\n%s", strings.Count(out, end), out)
	}
	c.want(caTrust)
	if string(c.hosts["10.0.0.11"].files[clientCert]) != kept {
		t.Error("the certificate was changed")
	}
	c.applied()
	c.want(caIssue)
	if string(c.hosts["10.0.0.11"].files[clientCert]) == kept {
		t.Error("the next CA did not issue the certificate")
	}
	if out := c.applied(); strings.Contains(out, end) {
		t.Errorf("the end counts no more:\n%s", out)
	}
	c.want("")
}

// Only a certificate that ended stops the step, before the first change.
func TestLostKey_CertificateThatEnded(t *testing.T) {
	c := newCACluster(t)
	end := c.endsSoon(-time.Hour)
	asked, _, err := c.hurry(RotateCAOptions{LostKey: true}, true)
	if err != nil {
		t.Fatal(err)
	}
	contains(t, asked, "The certificate of the node c1 ended on "+end)
	out, err := c.run()
	if !errors.Is(err, errNoCAKey) || len(c.starts) > 0 {
		t.Fatalf("%v, %q started\n%s", err, c.starts, out)
	}
	contains(t, err.Error(), "node [10.0.0.11]", "ended on", "nothing was changed", "inventory.decommission with unreachable: true", `until the rotation is at the step "issue"`)
	for _, no := range []string{"goes on to the step", "for a leader", "new cluster"} {
		if strings.Contains(err.Error(), no) {
			t.Errorf("%q does not count here: %v", no, err)
		}
	}
	c.want(caPrepared)
}

const serverCert = "/etc/norca.d/tls/server.pem"

// A node whose certificate ended leaves the cluster and comes back once the next CA signs, a server
// too, while enough others stay.
func TestLostKey_EndedNodeOutAndIn(t *testing.T) {
	quickPolls(t)
	for _, server := range []bool{false, true} {
		c := newCACluster(t)
		host, path, name := "10.0.0.12", clientCert, "c2"
		if server {
			host, path, name = "10.0.0.3", serverCert, "s3"
		}
		h, plan := c.hosts[host], c.plan.Inventory
		h.files[path] = c.ending(h.files[path], -time.Hour)
		c.loses()
		c.rotate(RotateCAOptions{LostKey: true})
		_, err := c.run()
		if !errors.Is(err, errNoCAKey) || strings.Contains(err.Error(), "enough other servers have to stay for a leader") != server {
			t.Fatalf("%s: %v", name, err)
		}
		if server {
			c.plan.Inventory.Masters = plan.Masters[:2]
		} else {
			c.plan.Inventory.Clients = plan.Clients[:1]
		}
		c.plan.Inventory.Decommission = []config.DecommissionNode{{Hostname: name, Unreachable: true}}
		c.down[host] = true
		delete(c.agents, host)
		c.applied()
		c.want(caTrust)
		c.applied()
		c.want(caIssue)

		c.plan.Inventory = plan
		c.down[host] = false
		c.applied()
		if string(h.files[path]) == "" || !time.Now().Before(parseCertPEM(t, h.files[path]).NotAfter) {
			t.Errorf("%s has no new certificate", name)
		}
		c.applied()
		c.want("")
	}
}

// When the certificates of most servers ended, no node can leave any more.
func TestLostKey_MostServersEnded(t *testing.T) {
	c := newCACluster(t)
	for _, host := range []string{"10.0.0.1", "10.0.0.3"} {
		h := c.hosts[host]
		h.files[serverCert] = c.ending(h.files[serverCert], -time.Hour)
	}
	c.loses()
	r, _ := c.newRun()
	var said []string
	if _, err := r.RotateCA(t.Context(), RotateCAOptions{LostKey: true}, time.Now(), func(found []string, _ string) bool { said = found; return true }); err != nil {
		t.Fatal(err)
	}
	contains(t, strings.Join(said, "\n"), "The cluster stops when the certificates of most servers end", "Only the key of the old CA or a new cluster is left then")
	_, err := c.run()
	if err == nil {
		t.Fatal("no error")
	}
	contains(t, err.Error(), "The certificates of 2 of 3 servers ended", "Only the key of the old CA helps now, or a new cluster")
	if strings.Contains(err.Error(), "inventory.decommission") {
		t.Errorf("no node can leave: %v", err)
	}
}

// The machines outside the plan can take longer than the certificate. The apply and the other
// regions say so, and an immediate rotation is the way on, also when the certificate has ended.
func TestLostKey_MachinesTakeLonger(t *testing.T) {
	c := newCACluster(t)
	us := c.beside(caPlanUS)
	key := []byte(readFile(t, caKeyFile(c.plan)))
	end := c.endsSoon(20 * day)
	c.machines.list = []*fakeMachine{joinedByHand("extra")}
	c.rotate(RotateCAOptions{LostKey: true})
	const slow = "The certificate of the node c1 can end before these machines are ready. Then `norca-deployer pki rotate-ca --immediately` goes on"
	for range 2 {
		if out := c.applied(); strings.Count(out, end) != 1 || !strings.Contains(out, slow) {
			t.Errorf("the end is there %d times:\n%s", strings.Count(out, end), out)
		}
		c.want(caTrust)
	}
	contains(t, us.applied(), `the region "eu" has not finished`, "The certificate of the node c1 ends on "+end)
	res, err := ShowCARotation(c.plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	contains(t, strings.Join(res.Waits, "\n"), "The certificate of the node c1 ends on "+end)

	// The certificate has ended meanwhile.
	h := c.hosts["10.0.0.11"]
	if err := os.WriteFile(caKeyFile(c.plan), key, 0o600); err != nil {
		t.Fatal(err)
	}
	h.files[clientCert] = c.ending(h.files[clientCert], -time.Hour)
	c.loses()
	_, err = c.run()
	if !errors.Is(err, errNoCAKey) {
		t.Fatalf("the certificate has ended: %v", err)
	}
	contains(t, err.Error(), "`norca-deployer pki rotate-ca --immediately`")
	if _, _, err := c.hurry(RotateCAOptions{}, true); err != nil {
		t.Fatal(err)
	}
	c.applied()
	c.want(caIssue)
	us.applied()
	c.applied()
	us.applied()
	c.want("")
}

// A machine that is ready in time is no reason for a line, and one that nobody can tell is.
func TestSaySlowMachines(t *testing.T) {
	end := time.Now().Add(10 * day)
	for name, tt := range map[string]struct {
		end  *certEnd
		m    *caMachines
		want bool
	}{
		"in time":        {&certEnd{"x", end}, &caMachines{list: []follower{{Kind: kindScaled, Earliest: end.Add(-day)}}}, false},
		"later":          {&certEnd{"x", end}, &caMachines{list: []follower{{Kind: kindScaled, Earliest: end.Add(day)}}}, true},
		"they boot long": {&certEnd{"x", end}, &caMachines{joinsUntil: end.Add(day), list: []follower{{Kind: kindScaled, Earliest: end.Add(-day)}}}, true},
		"nobody knows":   {&certEnd{"x", end}, &caMachines{list: []follower{{Kind: kindJoin, Unread: true}}}, true},
		"protected":      {&certEnd{"x", end}, &caMachines{list: []follower{{Kind: kindScaled, Earliest: end.Add(-day), Protected: true}}}, true},
		"no answer":      {&certEnd{"x", end}, &caMachines{err: errors.New("away")}, true},
		"followed":       {&certEnd{"x", end}, &caMachines{list: []follower{{Kind: kindOther, Follows: true}}}, false},
		"with the key":   {nil, &caMachines{list: []follower{{Kind: kindOther}}}, false},
	} {
		out := &strings.Builder{}
		r := &Runner{Out: out, rotation: &caRotation{Step: caTrust}, caMachines: tt.m, firstCertEnd: tt.end}
		r.sayMachines()
		if got := strings.Contains(out.String(), "The certificate of x can end before"); got != tt.want {
			t.Errorf("%s: %q", name, out)
		}
	}
}

// The progress of a region keeps the end after the step trust, and from then on it says nothing: the
// next CA issues new certificates.
func TestCAWait_FirstEnd(t *testing.T) {
	progress := &caRegion{FirstEnd: &certEnd{"the node c1", time.Now().Add(day)}}
	for step, want := range map[caStep]bool{caTrust: true, caIssue: false, caDrop: false} {
		w := caWait{region: "eu", nodes: []string{"c1"}}
		w.others(progress, &caRotation{Step: step, LostKey: true})
		if got := strings.Contains(w.text(step), "The certificate of the node c1 ends on"); got != want {
			t.Errorf("%s: %s", step, w.text(step))
		}
	}
}

// A limited apply reads some nodes only, so it leaves the end of the whole region where it is.
func TestLostKey_LimitedApply(t *testing.T) {
	c := newCACluster(t)
	end := c.endsSoon(20 * day)
	c.rotate(RotateCAOptions{LostKey: true})
	c.down["10.0.0.12"] = true
	if _, err := c.run(); err == nil {
		t.Fatal("a node is away")
	}
	c.want(caTrust)
	c.down["10.0.0.12"] = false
	c.machines.list = []*fakeMachine{joinedByHand("extra")}
	c.applied()
	contains(t, c.applied("c2"), "The certificate of the node c1 ends on "+end)
	res, err := ShowCARotation(c.plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	contains(t, strings.Join(res.Waits, "\n"), "The certificate of the node c1 ends on "+end)
}

// People can take days for an unseal. When the certificate ends meanwhile, the apply says it once.
func TestWaitUnsealed_CertificateEnds(t *testing.T) {
	quickPolls(t)
	c := newCACluster(t)
	c.to(caTrust)
	c.plan.Keyring = &config.KeyringConfig{Seal: config.KeyringSealShares, Shares: 3, Threshold: 2}
	r, _ := c.at(caTrust)
	out := &strings.Builder{}
	r.Out, r.caSet = out, &caSet{Step: caTrust}
	r.firstCertEnd = &certEnd{"the node c1", time.Now().Add(time.Hour)}
	tg, h := r.targets(c.plan.Inventory.Masters, true)[0], c.hosts["10.0.0.1"]
	tg.conn = h
	asked := 0
	h.answer = func(string) (string, error, bool) {
		switch asked++; asked {
		case 3:
			if strings.Contains(out.String(), "c1") {
				t.Errorf("nothing has ended: %q", out)
			}
			r.firstCertEnd.At = time.Now().Add(-time.Minute)
		case 6:
			return answer200 + `{"Servers":[{"Sealed":false,"Initialized":true}]}`, nil, true
		}
		return answer200 + `{"Servers":[{"Sealed":true,"Initialized":true}]}`, nil, true
	}
	if err := r.waitUnsealed(t.Context(), tg); err != nil {
		t.Fatal(err)
	}
	if strings.Count(out.String(), "[WARN] The certificate of the node c1 ended on") != 1 {
		t.Errorf("got %q", out)
	}
}

// The lines name the first end, the others with little time, the node CA and the files of this
// computer.
func TestCertEndLines(t *testing.T) {
	now := time.Now()
	if got := certEndLines(nil); got != nil {
		t.Errorf("got %q", got)
	}
	got := strings.Join(certEndLines([]certEnd{{"the node b", now.Add(20 * day)}, {"the node c", now.Add(90 * day)}, {"the node a", now.Add(10 * day)}}), "\n")
	contains(t, got, "The certificate of the node a ends on", "have less than 30 days left too: the node b (")
	if strings.Contains(got, "node c") {
		t.Errorf("got %s", got)
	}

	c := newCACluster(t)
	if _, err := IssueNodeCA(c.plan, NodeCAOptions{Days: 5}); err != nil {
		t.Fatal(err)
	}
	c.plan.Security.VerifyHTTPSClient = true
	c.applied()
	c.plan.NodeScaling = &config.NodeScalingConfig{Enabled: true}
	cli := filepath.Join(c.plan.BaseDir(), "certs", "cli.pem")
	if err := os.WriteFile(cli, c.ending([]byte(readFile(t, cli)), 3*day), 0o600); err != nil {
		t.Fatal(err)
	}
	c.loses()
	c.down["10.0.0.12"] = true
	r, _ := c.newRun()
	said := ""
	if _, err := r.RotateCA(t.Context(), RotateCAOptions{LostKey: true}, now, func(found []string, _ string) bool { said = strings.Join(found, "\n"); return true }); err != nil {
		t.Fatal(err)
	}
	contains(t, said, "The certificate of the node CA (node-ca-eu.pem) ends on", "The client certificate cli.pem on this computer ends on", "Nobody could read", ": c2")
	c.down["10.0.0.12"] = false
	contains(t, c.applied(), "The certificate of the node CA (node-ca-eu.pem) ends on", "[WARN] The client certificate cli.pem on this computer ends on")
}

// The status has the end in the line of the rotation, only while nobody can renew the certificate.
func TestStatus_LostKey(t *testing.T) {
	c := newCACluster(t)
	end := c.endsSoon(20 * day)
	c.rotate(RotateCAOptions{LostKey: true})
	line := func() StatusLine {
		r, _ := c.newRun()
		s := &statusRun{Runner: r, now: time.Now()}
		for _, n := range c.plan.Inventory.Clients {
			cert := parseCertPEM(t, c.hosts[n.Host].files[clientCert])
			s.clients = append(s.clients, &nodeState{target: &target{node: &n}, cert: cert})
		}
		res := s.caRotationLine()
		if len(res) != 1 {
			t.Fatalf("got %+v", res)
		}
		return res[0]
	}
	for _, step := range []caStep{caPrepared, caTrust} {
		c.want(step)
		got := line()
		if contains(t, got.Detail, "The certificate of the node c1 ends on "+end); got.Level != string(LevelWarn) || got.End == nil {
			t.Errorf("%s: got %+v", step, got)
		}
		if strings.Count(got.Detail, end) != 1 {
			t.Errorf("%s: more than once: %s", step, got.Detail)
		}
		if step == caTrust {
			c.machines.list = nil
		} else {
			c.machines.list = []*fakeMachine{joinedByHand("extra")}
		}
		c.applied()
	}
	c.want(caIssue)
	if got := line(); got.End != nil || got.Level != string(LevelOK) {
		t.Errorf("the next CA signs: %+v", got)
	}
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
	if strings.Contains(err.Error(), "ended") || strings.Contains(err.Error(), "goes on to the step") {
		t.Errorf("no certificate ended, and the step did not begin: %v", err)
	}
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

// A key file that nobody can open is a lost key for a plan too, which opens none. With another file
// in its place, nobody knows that any more.
func TestLostKey_KeyFileThatNobodyCanOpen(t *testing.T) {
	c := newCACluster(t)
	h, key := c.hosts["10.0.0.11"], readFile(t, caKeyFile(c.plan))
	h.files[clientCert] = c.ending(h.files[clientCert], 20*day)
	soon, ended := h.files[clientCert], c.ending(h.files[clientCert], -time.Hour)
	if err := os.WriteFile(caKeyFile(c.plan), []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.rotate(RotateCAOptions{LostKey: true})
	if state := readFile(t, newCARotationFiles(c.plan, state.New(c.plan, nil), false).state); strings.Contains(state, "broken\"") || strings.Contains(state, "norca-ca-key") {
		t.Errorf("the state has the path or the reason:\n%s", state)
	}
	preview := func() Notes {
		t.Helper()
		for _, h := range c.hosts {
			h.writes = 0
		}
		r, _ := c.newRun()
		if _, err := c.previewWith(t, r); err != nil {
			t.Fatal(err)
		}
		return r.Notes()
	}
	const end = "The certificate of the node c1 ends on"
	if got := preview(); len(got.Refusals) > 0 || !strings.Contains(strings.Join(got.Warnings, "\n"), end) {
		t.Errorf("the plan: %+v", got)
	}
	h.files[clientCert] = ended
	if got := preview(); len(got.Refusals) != 1 || !strings.Contains(got.Refusals[0].Reason, "ended on") {
		t.Errorf("the certificate has ended, and the plan refuses %+v", got.Refusals)
	}
	h.files[clientCert] = soon

	// The file is another one now, and an apply sees that nobody can open this one either.
	if err := os.WriteFile(caKeyFile(c.plan), []byte("also broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.touched(caKeyFile(c.plan), time.Hour)
	c.applied()
	c.want(caTrust)
	if got := preview(); !strings.Contains(strings.Join(got.Warnings, "\n"), "The key of the CA is missing") {
		t.Errorf("the plan after the apply: %+v", got)
	}

	// Somebody found the key.
	if err := os.WriteFile(caKeyFile(c.plan), []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	c.touched(caKeyFile(c.plan), 2*time.Hour)
	if got := preview(); len(got.Refusals) > 0 || strings.Contains(strings.Join(got.Warnings, "\n"), "is missing") {
		t.Errorf("the key is there: %+v", got)
	}
	files := newCARotationFiles(c.plan, state.New(c.plan, nil), false)
	rot, err := files.read()
	if err != nil {
		t.Fatal(err)
	}
	if at := files.unopened(rot); !at.IsZero() {
		t.Errorf("a note about a good key: %v", at)
	}
	rot.Step, rot.Unopened = caIssue, changedAt(files.nextKey)
	if set, err := files.set(rot, false); err != nil || set.NoKey {
		t.Errorf("the note is about the old key only: %+v, %v", set, err)
	}
}

// touched gives a file another time than that of its last change, whatever the disk can tell apart.
func (c *caCluster) touched(path string, later time.Duration) {
	c.t.Helper()
	at := time.Now().Add(later)
	if err := os.Chtimes(path, at, at); err != nil {
		c.t.Fatal(err)
	}
}
