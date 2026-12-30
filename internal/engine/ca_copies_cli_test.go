// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

const (
	copiedCLI    = "/etc/prometheus/cli.pem"
	copiedCLIKey = "/etc/prometheus/cli-key.pem"
)

// withPair is a region whose API wants client certificates, with a machine that gets the pair.
func withPair(t *testing.T) (*caCluster, *copyHost) {
	c := newCACluster(t)
	c.plan.Security.VerifyHTTPSClient = true
	c.applied()
	h := c.copyTo("ci", "10.0.0.60")
	c.plan.Security.PKI.CACopies[0].CLI = true
	return c, h
}

// localPair are the files of the directory.
func (c *caCluster) localPair() (cert, key []byte) {
	c.t.Helper()
	dir := filepath.Join(c.plan.BaseDir(), "certs")
	cert, err := os.ReadFile(filepath.Join(dir, "cli.pem"))
	if err != nil {
		c.t.Fatal(err)
	}
	if key, err = os.ReadFile(filepath.Join(dir, "cli-key.pem")); err != nil {
		c.t.Fatal(err)
	}
	return cert, key
}

// hasPair says that the machine has the pair of the directory and nothing else of it.
func (c *caCluster) hasPair(h *copyHost) {
	c.t.Helper()
	cert, key := c.localPair()
	if !bytes.Equal(h.files[copiedCLI], cert) || !bytes.Equal(h.files[copiedCLIKey], key) {
		c.t.Error("the machine does not have the pair of the directory")
	}
	for name := range h.files {
		if strings.Contains(name, "cli") && strings.HasPrefix(name, "/etc/prometheus/") && name != copiedCLI && name != copiedCLIKey {
			c.t.Errorf("%s was left there", name)
		}
	}
}

func TestSendCA_CLI(t *testing.T) {
	c, h := withPair(t)
	res, err := c.show()
	if err != nil || states(res) != "behind" || !strings.Contains(res.Machines[0].Detail, "it does not have certs/cli.pem yet") || h.swaps != 0 {
		t.Errorf("got %+v, %v", res, err)
	}
	out := c.mustSend("new")
	c.hasPair(h)
	contains(t, out, "Its "+copiedCLI+" is the current one")
	if !slices.Equal(h.restarts, []string{"prometheus"}) {
		t.Errorf("one restart is for both files, got %q", h.restarts)
	}
	for name, data := range h.files {
		if bytes.Contains(data, []byte("PRIVATE KEY")) && name != copiedCLIKey {
			t.Errorf("a key is in %s", name)
		}
	}
	c.mustSend("has")
	if res, err := c.show(); err != nil || states(res) != "has" || !strings.Contains(strings.Join(res.Machines[0].Notes, " "), "is the current one") {
		t.Errorf("got %+v, %v", res, err)
	}
	if h.swaps != 1 || len(h.restarts) != 1 {
		t.Errorf("a second run changed the machine: %d, %q", h.swaps, h.restarts)
	}

	// Only the pair is another one now. The service reads it, so it restarts.
	dir := filepath.Join(c.plan.BaseDir(), "certs")
	if err := os.Remove(filepath.Join(dir, "cli-key.pem")); err != nil {
		t.Fatal(err)
	}
	c.applied()
	if res, err := c.show(); err != nil || states(res) != "behind" || !strings.Contains(res.Machines[0].Detail, "not the current ones") {
		t.Errorf("got %+v, %v", res, err)
	}
	c.mustSend("new")
	c.hasPair(h)
	if len(h.restarts) != 2 {
		t.Errorf("got the restarts %q", h.restarts)
	}
	if _, ok := h.file(copiedCA + openSuffix); ok {
		t.Error("the restart is still open")
	}

	// A restart that failed after a change of the pair alone is open for the next run.
	if err := os.Remove(filepath.Join(dir, "cli-key.pem")); err != nil {
		t.Fatal(err)
	}
	c.applied()
	h.broken = true
	if res, _, err := c.send(); err == nil || states(res) != "failed" {
		t.Errorf("got %+v, %v", res, err)
	}
	h.broken = false
	c.mustSend("new")
	c.hasPair(h)
	if len(h.restarts) != 3 {
		t.Errorf("got the restarts %q", h.restarts)
	}
}

// Regions of one directory share the pair. The one that applied last gives it its name, and the
// servers of the other accept it too.
func TestSendCA_CLIOfTwoRegions(t *testing.T) {
	c, h := withPair(t)
	c.mustSend("new")
	us := c.beside(caPlanUS)
	us.plan.Security.VerifyHTTPSClient = true
	us.applied()
	old := h.files[copiedCLI]
	if local, _ := c.localPair(); bytes.Equal(local, old) {
		t.Error("the other region did not make the pair again")
	}
	c.mustSend("new")
	c.hasPair(h)
	for _, data := range [][]byte{old, h.files[copiedCLI]} {
		cert, err := parseCertificatePEM(data)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range slices.Concat(c.plan.Inventory.Masters, us.plan.Inventory.Masters) {
			agent := c.agents[m.Host]
			if agent == nil {
				agent = us.agents[m.Host]
			}
			if !trustedBy(cert, agent.trusted) {
				t.Errorf("%s does not accept a pair", m.Host)
			}
		}
	}
	c.mustSend("has")
}

// Nobody gets the pair without the field, also not with --to, and without the check of the clients
// there is no pair.
func TestSendCA_CLINotAsked(t *testing.T) {
	c, h := withPair(t)
	c.plan.Security.PKI.CACopies[0].CLI = false
	c.mustSend("new")
	other := c.machine("10.0.0.61")
	to, err := config.ParseCACopyTarget("anna@10.0.0.61:/home/anna/ca.pem")
	if err != nil {
		t.Fatal(err)
	}
	to.Connection.SSHKeyPath = "~/.ssh/id"
	if res, _, err := c.send(to); err != nil || states(res) != "new" {
		t.Errorf("got %+v, %v", res, err)
	}
	c.plan.Security.PKI.CACopies[0].CLI = true
	c.plan.Security.VerifyHTTPSClient = false
	c.mustSend("has")
	if h.swaps != 0 {
		t.Error("a machine got a pair that nobody needs")
	}
	c.plan.Security.VerifyHTTPSClient = true
	next := c.copyTo("monitoring", "10.0.0.50")
	c.mustSend("new new")
	if h.swaps != 1 || other.swaps != 0 || next.swaps != 0 {
		t.Error("the pair is not only on the machine with the field")
	}
}

// The servers have to accept the pair of the machine at each moment, also before the run of a step.
func TestSendCA_CLIInARotation(t *testing.T) {
	c, h := withPair(t)
	c.mustSend("new")
	accepted := func(when string) {
		t.Helper()
		cert, err := parseCertificatePEM(h.files[copiedCLI])
		if err != nil || !isKeyOf(h.files[copiedCLI], h.files[copiedCLIKey]) {
			t.Fatalf("%s: the machine has no pair: %v", when, err)
		}
		for _, m := range c.plan.Inventory.Masters {
			if !trustedBy(cert, c.agents[m.Host].trusted) {
				t.Errorf("%s: %s does not accept the pair", when, m.Host)
			}
		}
	}
	c.rotate(RotateCAOptions{})
	for _, tt := range []struct {
		step  caStep
		swaps int
	}{{caTrust, 1}, {caIssue, 2}, {"", 2}} {
		c.applied()
		if tt.step != "" {
			c.want(tt.step)
		}
		accepted("after the apply of " + string(tt.step))
		if tt.step == caIssue {
			if res, err := c.show(); err != nil || states(res) != "behind" || !strings.Contains(res.Machines[0].Detail, "not the current ones") {
				t.Errorf("got %+v, %v", res, err)
			}
		}
		c.mustSend("new")
		accepted("after send-ca of " + string(tt.step))
		c.hasPair(h)
		if h.swaps != tt.swaps {
			t.Errorf("after the step %s the machine got the pair %d times, want %d", tt.step, h.swaps, tt.swaps)
		}
	}
}

// A machine that was left out in the step issue still has the pair of the old CA after the rotation.
func TestSendCA_CLIAfterARotation(t *testing.T) {
	c, h := withPair(t)
	c.mustSend("new")
	c.rotate(RotateCAOptions{})
	for range 3 {
		c.applied()
	}
	c.want("")
	c.mustSend("new")
	c.hasPair(h)
}

// What belongs to somebody else stays, with its name in the output. The CA is sent all the same.
func TestSendCA_CLIOfOthers(t *testing.T) {
	foreign, err := newTestCA(t, "x").IssueFor(pki.ClientIdentity("eu"), day)
	if err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		put  func(c *caCluster, h *copyHost)
		want string
	}{
		"a certificate of others": {func(_ *caCluster, h *copyHost) {
			h.files[copiedCLI], h.files[copiedCLIKey] = foreign.CertPEM, foreign.KeyPEM
		}, copiedCLI + " stays as it is: it is not a client certificate"},
		"some text": {func(_ *caCluster, h *copyHost) { h.files[copiedCLI] = []byte("s3cret") }, copiedCLI + " stays as it is"},
		"a CA":      {func(c *caCluster, h *copyHost) { h.files[copiedCLI] = c.disk("certs/norca-ca.pem") }, copiedCLI + " stays as it is"},
		"a server of the cluster": {func(c *caCluster, h *copyHost) {
			h.files[copiedCLI], _ = c.hosts["10.0.0.1"].file(strings.Replace(nodeCAFile, "ca.pem", "server.pem", 1))
		}, copiedCLI + " stays as it is"},
		"a key alone": {func(_ *caCluster, h *copyHost) { h.files[copiedCLIKey] = foreign.KeyPEM }, copiedCLIKey + " stays as it is: it is not the key"},
		"a key of others": {func(c *caCluster, h *copyHost) {
			h.files[copiedCLI], _ = c.localPair()
			h.files[copiedCLIKey] = foreign.KeyPEM
		}, copiedCLIKey + " stays as it is"},
		"a certificate with more": {func(c *caCluster, h *copyHost) {
			cert, _ := c.localPair()
			h.files[copiedCLI] = append(cert, foreign.CertPEM...)
		}, copiedCLI + " stays as it is: it has more than a certificate"},
		"a certificate with a text": {func(c *caCluster, h *copyHost) {
			cert, _ := c.localPair()
			h.files[copiedCLI] = append([]byte("a note of somebody\n"), cert...)
		}, copiedCLI + " stays as it is: it has more than a certificate"},
		"a key with more": {func(c *caCluster, h *copyHost) {
			cert, key := c.localPair()
			h.files[copiedCLI], h.files[copiedCLIKey] = cert, slices.Concat(key, cert)
		}, copiedCLIKey + " stays as it is: it has more than a key"},
		"a link, also one of root": {func(c *caCluster, h *copyHost) {
			h.files["/etc/real.pem"], _ = c.localPair()
			h.links = map[string]string{copiedCLI: "/etc/real.pem"}
		}, copiedCLI + " is a link. Remove it"},
		"a link in the place of the key": {func(_ *caCluster, h *copyHost) {
			h.links = map[string]string{copiedCLIKey: "/etc/none.pem"}
		}, copiedCLIKey + " is a link. Remove it"},
		"no pair here": {func(c *caCluster, _ *copyHost) {
			if err := os.Remove(filepath.Join(c.plan.BaseDir(), "certs", "cli.pem")); err != nil {
				c.t.Fatal(err)
			}
		}, "certs/cli.pem is not there yet. Run apply first"},
		"no key here": {func(c *caCluster, _ *copyHost) {
			if err := os.WriteFile(filepath.Join(c.plan.BaseDir(), "certs", "cli-key.pem"), foreign.KeyPEM, 0o600); err != nil {
				c.t.Fatal(err)
			}
		}, "certs/cli-key.pem is not the key of certs/cli.pem"},
		"a pair of another CA here": {func(c *caCluster, _ *copyHost) {
			if err := os.WriteFile(filepath.Join(c.plan.BaseDir(), "certs", "cli.pem"), foreign.CertPEM, 0o600); err != nil {
				c.t.Fatal(err)
			}
		}, "not signed by the CA that signs now"},
	} {
		t.Run(name, func(t *testing.T) {
			c, h := withPair(t)
			c.t = t
			tt.put(c, h)
			cert, key := h.files[copiedCLI], h.files[copiedCLIKey]
			res, out, err := c.send()
			if err == nil || states(res) != "failed" || !strings.Contains(res.Machines[0].Detail, tt.want) || !strings.Contains(err.Error(), "or the current certs/cli.pem") {
				t.Errorf("got %+v, %v, want %q", res, err, tt.want)
			}
			if !bytes.Equal(cert, h.files[copiedCLI]) || !bytes.Equal(key, h.files[copiedCLIKey]) || h.swaps != 0 {
				t.Error("the pair was changed")
			}
			h.wantCAs(t, copiedCA, c.now())
			if strings.Contains(out, "s3cret") || strings.Contains(out, "PRIVATE") {
				t.Error("a secret was printed")
			}
		})
	}
}

// A run that ended in the middle of the change is repaired by the next one, also when the directory
// has another pair by then. The old pair stays under its other name until the new one is there.
func TestSendCA_CLIStopped(t *testing.T) {
	issue := func(c *caCluster) (cert, key []byte) {
		c.t.Helper()
		ca, err := pki.ParseCA(c.disk("certs/norca-ca.pem"), c.disk("certs/norca-ca-key.pem"))
		if err != nil {
			c.t.Fatal(err)
		}
		b, err := ca.IssueFor(pki.ClientIdentity("eu"), day)
		if err != nil {
			c.t.Fatal(err)
		}
		return b.CertPEM, b.KeyPEM
	}
	for name, put := range map[string]func(c *caCluster, h *copyHost){
		"new key, old certificate": func(c *caCluster, h *copyHost) {
			h.files[copiedCLI], h.files[copiedCLIKey+keptSuffix] = issue(c)
			h.files[copiedCLI+keptSuffix] = h.files[copiedCLI]
			_, h.files[copiedCLIKey] = c.localPair()
		},
		"the key of a pair that is gone": func(c *caCluster, h *copyHost) {
			h.files[copiedCLI], h.files[copiedCLIKey+keptSuffix] = issue(c)
			_, h.files[copiedCLIKey] = issue(c)
		},
		"both names taken away": func(c *caCluster, h *copyHost) {
			h.files[copiedCLI+keptSuffix], h.files[copiedCLIKey+keptSuffix] = issue(c)
		},
		"a certificate without its key": func(c *caCluster, h *copyHost) { h.files[copiedCLI], _ = c.localPair() },
		"a key without its certificate": func(c *caCluster, h *copyHost) { _, h.files[copiedCLIKey] = c.localPair() },
		"an old key that stayed": func(c *caCluster, h *copyHost) {
			h.files[copiedCLI], h.files[copiedCLIKey] = c.localPair()
			_, h.files[copiedCLIKey+keptSuffix] = issue(c)
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, h := withPair(t)
			c.t = t
			put(c, h)
			c.mustSend("new")
			c.hasPair(h)
		})
	}
}

// A key that a run left there when it was cut off opens the API as the pair does. The machine is
// behind until it is gone, and the pair itself does not change for that.
func TestSendCA_CLIWithLeftovers(t *testing.T) {
	c, h := withPair(t)
	c.mustSend("new")
	left := copiedCLIKey + ".norca-0123456789abcdef"
	h.files[left], h.young = []byte("a key"), true
	res, err := c.show()
	if err != nil || states(res) != "behind" || !strings.Contains(res.Machines[0].Detail, left) || len(h.cleaned) != 0 {
		t.Errorf("got %+v, %v", res, err)
	}
	if res, _, err := c.send(); err == nil || states(res) != "behind" || !strings.Contains(res.Machines[0].Detail, "older than one hour") {
		t.Errorf("got %+v, %v", res, err)
	}
	h.young = false
	contains(t, c.mustSend("has"), "are gone")
	c.hasPair(h)
	if h.swaps != 1 || len(h.restarts) != 1 {
		t.Errorf("the pair was written %d times, with the restarts %q", h.swaps, h.restarts)
	}
	if want := []string{copiedCA, copiedCLI, copiedCLIKey}; !slices.Equal(h.cleaned[len(h.cleaned)-3:], want) {
		t.Errorf("the leftovers of %q were removed", h.cleaned)
	}
}

// Somebody gave others the right to read the key, perhaps for a service. The command says what that
// means, and changes nothing.
func TestSendCA_CLIReadByOthers(t *testing.T) {
	c, h := withPair(t)
	c.mustSend("new")
	h.wide = copiedCLIKey
	res, err := c.show()
	if err != nil || states(res) != "has" || len(res.Machines[0].Warnings) != 1 || !strings.Contains(res.Machines[0].Warnings[0], copiedCLIKey+" there can be read by others") {
		t.Errorf("got %+v, %v", res, err)
	}
	contains(t, c.mustSend("has"), "[WARN] "+copiedCLIKey+" there can be read by others")
	if h.swaps != 1 {
		t.Error("the pair was written again")
	}
	h.wide = copiedCLI
	if res, err := c.show(); err != nil || len(res.Machines[0].Warnings) != 0 {
		t.Errorf("a certificate is no secret: got %+v, %v", res, err)
	}
}

// The service gets its restart for the CA also when the pair cannot be written.
func TestSendCA_CLIFails(t *testing.T) {
	c, h := withPair(t)
	h.full = true
	res, _, err := c.send()
	if err == nil || states(res) != "failed" || !strings.Contains(res.Machines[0].Detail, "no space left") || !strings.Contains(res.Machines[0].Detail, "It has the CA") {
		t.Errorf("got %+v, %v", res, err)
	}
	if len(h.restarts) != 1 {
		t.Errorf("got the restarts %q", h.restarts)
	}
	for name, data := range h.files {
		if bytes.Contains(data, []byte("PRIVATE KEY")) {
			t.Errorf("a key was left in %s", name)
		}
	}
	h.full = false
	c.mustSend("new")
	c.hasPair(h)
}

// A client gets both. Its agent does not use the pair, so it does not restart for it, and the
// rotation does not wait for it.
func TestSendCA_CLIAndClient(t *testing.T) {
	c := newCACluster(t)
	c.plan.Security.VerifyHTTPSClient = true
	c.applied()
	h := c.joins("edge-7", "10.0.0.77", edge7)
	c.plan.Security.PKI.CACopies[0].CLI = true
	c.to(caTrust)
	c.restarted("10.0.0.77")
	c.mustSend("new")
	pair := func() {
		t.Helper()
		cert, key := c.localPair()
		if !bytes.Equal(h.files["/etc/norca.d/tls/cli.pem"], cert) || !bytes.Equal(h.files["/etc/norca.d/tls/cli-key.pem"], key) {
			t.Error("the client does not have the pair")
		}
	}
	pair()
	if n := c.restarted("10.0.0.77"); n != 1 {
		t.Errorf("the agent restarted %d times", n)
	}
	delete(h.files, "/etc/norca.d/tls/cli.pem")
	delete(h.files, "/etc/norca.d/tls/cli-key.pem")
	c.applied()
	c.want(caIssue) // the note about the client is still right
	c.mustSend("new")
	pair()
	c.restarted("10.0.0.77")
	delete(h.files, "/etc/norca.d/tls/cli.pem")
	c.mustSend("new")
	pair()
	if n := c.restarted("10.0.0.77"); n != 0 {
		t.Errorf("the agent restarted %d times for the pair", n)
	}
}

// The agent of a client can have its own certificate under the name of the pair.
func TestSendCA_CLIIsOfTheAgent(t *testing.T) {
	c := newCACluster(t)
	c.plan.Security.VerifyHTTPSClient = true
	c.applied()
	h := c.joins("edge-7", "10.0.0.77", edge7)
	c.plan.Security.PKI.CACopies[0].CLI = true
	conf := "/etc/norca.d/norca.hcl"
	h.files[conf] = bytes.ReplaceAll(h.files[conf], []byte("client.pem"), []byte("cli.pem"))
	h.files["/etc/norca.d/tls/cli.pem"] = h.files[joinedCert]
	res, _, err := c.send()
	if err == nil || !strings.Contains(res.Machines[0].Detail, "/etc/norca.d/tls/cli.pem stays as it is: something else uses it") {
		t.Errorf("got %+v, %v", res, err)
	}
	if local, _ := c.localPair(); bytes.Equal(h.files["/etc/norca.d/tls/cli.pem"], local) {
		t.Error("the certificate of the agent was replaced")
	}
}

// The script in the shells of the nodes.
func TestWritePair(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		for name, tt := range map[string]struct {
			there map[string]string
			whole bool
		}{
			"nothing there":           {},
			"an old pair":             {map[string]string{"cli.pem": "old cert", "cli-key.pem": "old key"}, true},
			"an old pair with a rest": {map[string]string{"cli.pem": "old cert", "cli-key.pem": "old key", "cli-key.pem" + keptSuffix: "older"}, true},
			"stopped before": {map[string]string{"cli.pem": "old cert", "cli-key.pem": "lost", "cli.pem" + keptSuffix: "old cert",
				"cli-key.pem" + keptSuffix: "old key"}, false},
		} {
			t.Run(name, func(t *testing.T) {
				c := newShellConn(t, shell)
				c.write("ca.pem", "", 0o644)
				for f, text := range tt.there {
					c.write(f, text, 0o644)
				}
				p := &pairCopy{cert: remoteFile{path: c.path("cli.pem")}, key: remoteFile{path: c.path("cli-key.pem")}, whole: tt.whole}
				if err := c.files().writePair(p, c.path("ca.pem"), []byte("new cert"), []byte("new key"), c.path("mark")); err != nil {
					t.Fatal(err)
				}
				c.want("cli.pem", "new cert")
				c.want("cli-key.pem", "new key")
				if names := c.names(); !slices.Equal(names, []string{"ca.pem", "cli-key.pem", "cli.pem", "mark"}) {
					t.Errorf("the directory has %q", names)
				}
				for f, mode := range map[string]os.FileMode{"cli-key.pem": 0o600, "cli.pem": 0o644} {
					if info, err := os.Stat(filepath.Join(c.dir, f)); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != mode {
						t.Errorf("%s: got %v, %v, want the mode %o", f, info, err, mode)
					}
				}
			})
		}
	})
}

// A certificate that cannot be moved brings the old key back, and so does one with an older rest.
func TestWritePair_Fails(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		for name, whole := range map[string]bool{"a pair": true, "a pair with a rest": true, "stopped before": false} {
			c := newShellConn(t, shell)
			c.write("ca.pem", "", 0o644)
			c.write("cli.pem", "old cert", 0o644)
			c.write("cli-key.pem", "old key", 0o600)
			names := []string{"ca.pem", "cli-key.pem", "cli.pem"}
			if name == "a pair with a rest" {
				c.write("cli-key.pem"+keptSuffix, "older", 0o600)
			}
			if !whole {
				c.write("cli-key.pem", "lost", 0o600)
				c.write("cli-key.pem"+keptSuffix, "old key", 0o600)
				c.write("cli.pem"+keptSuffix, "old cert", 0o600)
			}
			p := &pairCopy{cert: remoteFile{path: c.path("cli.pem")}, key: remoteFile{path: c.path("cli-key.pem")}, whole: whole}
			// A function of the shell takes the place of the program for one of the two moves.
			c.first += "mv() { case \"$*\" in *norca-new/cli.pem\\ *) echo 'the disk is full' >&2; return 1;; esac; command mv \"$@\"; }\n"
			if err := c.files().writePair(p, c.path("ca.pem"), []byte("new cert"), []byte("new key"), ""); err == nil || !strings.Contains(err.Error(), "the disk is full") {
				t.Errorf("got the error %v", err)
			}
			c.noUpload()
			c.want("cli.pem", "old cert")
			c.want("cli-key.pem", "old key")
			if got := c.names(); !slices.Equal(got, names) {
				t.Errorf("%s: the directory has %q", name, got)
			}
		}
	})
}

// Links that somebody puts there after the look have no part in it, or the command refuses.
func TestWritePair_LinkAfterTheLook(t *testing.T) {
	for name, tt := range map[string]struct {
		links map[string]string
		ok    bool
	}{
		"the key":                  {map[string]string{"d/cli-key.pem": "victim"}, false},
		"the key, to a directory":  {map[string]string{"d/cli-key.pem": "other"}, false},
		"the certificate":          {map[string]string{"d/cli.pem": "victim"}, false},
		"the certificate, to none": {map[string]string{"d/cli.pem": "none"}, false},
		"the CA file":              {map[string]string{"d/ca.pem": "victim"}, false},
		"the directory":            {map[string]string{"d": "other"}, false},
		"the old names": {map[string]string{"d/cli-key.pem" + keptSuffix: "victim", "d/cli.pem" + keptSuffix: "other",
			"d/ca.pem" + openSuffix: "victim"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			linkShells(t, func(t *testing.T, shell []string) {
				c := newShellConn(t, shell)
				c.mkdir("d", "other")
				c.write("victim", "victim", 0o600)
				for _, f := range []string{"ca.pem", "cli.pem", "cli-key.pem"} {
					c.write("d/"+f, "old", 0o600)
					c.write("other/"+f, "victim", 0o600)
				}
				for from, to := range tt.links {
					if err := os.RemoveAll(filepath.Join(c.dir, from)); err != nil {
						t.Fatal(err)
					}
					c.link(c.path(to), from)
				}
				p := &pairCopy{cert: remoteFile{path: c.path("d/cli.pem")}, key: remoteFile{path: c.path("d/cli-key.pem")}, whole: true}
				if err := c.files().writePair(p, c.path("d/ca.pem"), []byte("new cert"), []byte("new key"), c.path("d/ca.pem"+openSuffix)); err != nil == tt.ok {
					t.Errorf("got the error %v", err)
				}
				c.want("victim", "victim")
				for _, f := range []string{"ca.pem", "cli.pem", "cli-key.pem"} {
					c.want("other/"+f, "victim")
				}
				if entries, err := os.ReadDir(filepath.Join(c.dir, "other")); err != nil || len(entries) != 3 {
					t.Errorf("the other directory has %v, %v", entries, err)
				}
				if tt.ok {
					c.want("d/cli-key.pem", "new key")
					c.want("d/cli.pem", "new cert")
					c.want("d/ca.pem"+openSuffix, "")
				}
				if out, _ := c.ExecuteCommand("grep -rl 'new key' " + connector.ShellQuote(c.at)); (out != "") != tt.ok {
					t.Errorf("the new key is in %q", out)
				}
				c.noUpload()
			})
		})
	}
}

func TestWritePair_WindowsLength(t *testing.T) {
	c := &commandLengths{Connector: connector.NewFakeConnector()}
	m := remoteFiles{conn: c, windows: true}
	dir := `C:\Program Files\` + strings.Repeat("d", 60) + `\`
	p := &pairCopy{cert: remoteFile{path: dir + "cli.pem"}, key: remoteFile{path: dir + "cli-key.pem"}}
	if err := m.writePair(p, dir+"ca.pem", nil, nil, dir+"ca.pem"+openSuffix); err != nil {
		t.Fatal(err)
	}
	if c.longest == 0 || c.longest >= 8191 {
		t.Errorf("the longest command has %d characters, and cmd.exe takes 8191", c.longest)
	}
}
