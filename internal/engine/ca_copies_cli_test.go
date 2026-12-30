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
	if h.cleaned != 2 {
		t.Errorf("leftovers of %d files were removed, want those of the pair", h.cleaned)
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
func TestSwapPair(t *testing.T) {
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
				c.write("up-cert", "new cert", 0o600)
				c.write("up-key", "new key", 0o640)
				for f, text := range tt.there {
					c.write(f, text, 0o644)
				}
				p := &pairCopy{cert: remoteFile{path: c.path("cli.pem")}, key: remoteFile{path: c.path("cli-key.pem")}, whole: tt.whole}
				if err := (remoteFiles{conn: c}).swapPair(p, c.path("ca.pem"), c.path("up-cert"), c.path("up-key"), c.path("mark")); err != nil {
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
func TestSwapPair_Fails(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		for name, whole := range map[string]bool{"a pair": true, "a pair with a rest": true, "stopped before": false} {
			c := newShellConn(t, shell)
			c.write("ca.pem", "", 0o644)
			c.write("up-key", "new key", 0o600)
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
			c.write("up-cert", "new cert", 0o600)
			p := &pairCopy{cert: remoteFile{path: c.path("cli.pem")}, key: remoteFile{path: c.path("cli-key.pem")}, whole: whole}
			// A function of the shell takes the place of the program for one of the two moves.
			failing := remoteFiles{conn: firstLine{c, "mv() { case \"$*\" in *up-cert*) echo 'the disk is full' >&2; return 1;; esac; command mv \"$@\"; }\n"}}
			if err := failing.swapPair(p, c.path("ca.pem"), c.path("up-cert"), c.path("up-key"), ""); err == nil || !strings.Contains(err.Error(), "the disk is full") {
				t.Errorf("got the error %v", err)
			}
			c.want("cli.pem", "old cert")
			c.want("cli-key.pem", "old key")
			if got := c.names(); !slices.Equal(got, names) {
				t.Errorf("%s: the directory has %q", name, got)
			}
		}
	})
}

// firstLine runs a line before each command.
type firstLine struct {
	*shellConn
	line string
}

func (c firstLine) ExecuteCommand(cmd string) (string, error) {
	return c.shellConn.ExecuteCommand(c.line + cmd)
}

func TestSwapPair_WindowsLength(t *testing.T) {
	c := &commandLengths{Connector: connector.NewFakeConnector()}
	m := remoteFiles{c, true}
	dir := `C:\Program Files\` + strings.Repeat("d", 60) + `\`
	id := ".norca-0123456789abcdef"
	p := &pairCopy{cert: remoteFile{path: dir + "cli.pem"}, key: remoteFile{path: dir + "cli-key.pem"}}
	if err := m.pairPlaces(dir+"ca.pem", p.cert.path+id, p.key.path+id); err != nil {
		t.Fatal(err)
	}
	if err := m.swapPair(p, dir+"ca.pem", p.cert.path+id, p.key.path+id, dir+"ca.pem"+openSuffix); err != nil {
		t.Fatal(err)
	}
	if c.longest == 0 || c.longest >= 8191 {
		t.Errorf("the longest command has %d characters, and cmd.exe takes 8191", c.longest)
	}
}
