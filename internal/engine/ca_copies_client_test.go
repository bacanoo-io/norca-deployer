// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

// joinedHost is a machine with a client that somebody joined by hand with a certificate that
// ends soon.
type joinedHost struct {
	*copyHost

	// sick: its agent is not healthy after a restart. silent: it does not answer.
	sick, silent bool
}

var (
	joinedCert = strings.Replace(nodeCAFile, "ca.pem", "client.pem", 1)
	joinedKey  = strings.Replace(nodeCAFile, "ca.pem", "client-key.pem", 1)
)

const joinedConfig = `
data_dir = "/srv/norca"
client { enabled = true }
tls {
  http      = true
  rpc       = true
  ca_file   = "/etc/norca.d/tls/ca.pem"
  cert_file = "/etc/norca.d/tls/client.pem"
  key_file  = "/etc/norca.d/tls/client-key.pem"
}
`

// joins puts a client into the cluster and on the list of the plan.
func (c *caCluster) joins(name, address, id string) *joinedHost {
	c.t.Helper()
	h := &joinedHost{copyHost: c.machine(address)}
	h.services = []string{"norca"}
	ca, err := loadCA(state.OpenReadOnly(c.plan, c.vault), filepath.Join(c.plan.BaseDir(), "certs", "norca-ca.pem"), caKeyFile(c.plan))
	if err != nil {
		c.t.Fatal(err)
	}
	pool, err := ca.IssueFor(pki.ClientIdentity("eu"), 10*day)
	if err != nil {
		c.t.Fatal(err)
	}
	h.files = map[string][]byte{
		service.UnitPath:         []byte("[Service]\nExecStart=/usr/local/bin/norca agent -config=/etc/norca.d/norca.hcl\n"),
		"/etc/norca.d/norca.hcl": []byte(joinedConfig),
		"/usr/local/bin/norca":   []byte("norca"),
		nodeCAFile:               ca.CertPEM, joinedCert: pool.CertPEM, joinedKey: pool.KeyPEM,
	}
	h.previewHost.answer = func(cmd string) (string, error, bool) {
		switch {
		case strings.Contains(cmd, "/v1/agent/health") && h.silent:
			return "connection refused", errors.New("exit status 1"), true
		case strings.Contains(cmd, "/v1/agent/health") && h.sick:
			return "< HTTP/1.1 500 Internal Server Error\n{\"client\":{\"ok\":false,\"message\":\"no heartbeat\"}}", errors.New("exit status 1"), true
		case strings.Contains(cmd, "/srv/norca/client/client-id"):
			return "client " + id + "\nserver \n", nil, true
		}
		if out, err, ok := h.copyHost.answer(cmd); ok {
			return out, err, ok
		}
		return c.answer(address, h.previewHost, cmd)
	}
	c.mu.Lock()
	c.start(address, h.previewHost)
	c.mu.Unlock()
	m := joinedByHand(name)
	m.ID = id
	c.machines.list = append(c.machines.list, m)
	c.name(config.CACopyConfig{Name: name, Address: address, Client: true})
	return h
}

const (
	edge7 = "00000000-0000-4000-8000-000000000077"
	edge8 = "00000000-0000-4000-8000-000000000088"
)

// restarted says how often the agent of a host started since the last call.
func (c *caCluster) restarted(host string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	c.starts = slices.DeleteFunc(c.starts, func(s string) bool {
		if s == host {
			n++
		}
		return s == host
	})
	return n
}

func (c *caCluster) mustSend(want string) string {
	c.t.Helper()
	res, out, err := c.send()
	if err != nil || states(res) != want {
		c.t.Fatalf("got %s, %v, want %s\n%s", states(res), err, want, out)
	}
	return out
}

// A client that send-ca looks after goes through a whole rotation, and no step needs the word of a
// person. The cluster of the test finds a start that cuts an agent off.
func TestSendCA_ClientInARotation(t *testing.T) {
	c := newCACluster(t)
	h := c.joins("edge-7", "10.0.0.77", edge7)
	c.restarted("10.0.0.77")

	// Its certificate ends soon, so it gets one as a client of the inventory.
	pool := h.files[joinedKey]
	if res, err := c.show(); err != nil || states(res) != "behind" || !strings.Contains(res.Machines[0].Detail, "needs a new certificate") {
		t.Fatalf("got %+v, %v", res, err)
	}
	out := c.mustSend("new")
	contains(t, out, "edge-7 (10.0.0.77) has the CA now. The old files are beside the new ones")
	if c.restarted("10.0.0.77") != 1 {
		t.Error("the agent did not restart once")
	}
	if !bytes.Equal(h.files[joinedKey+keptSuffix], pool) || h.files[nodeCAFile+keptSuffix] == nil || h.files[joinedCert+keptSuffix] == nil {
		t.Error("the old files are not kept")
	}
	if _, ok := h.files[nodeCAFile+openSuffix]; ok {
		t.Error("the restart is still open")
	}
	r := storeRunner(c.plan, nil)
	r.Out = io.Discard
	if err := r.loadPKI(); err != nil {
		t.Fatal(err)
	}
	id, err := r.nodeIdentity(r.target(&config.NodeConfig{Host: "10.0.0.77", Hostname: "edge-7"}, false))
	if err != nil {
		t.Fatal(err)
	}
	if !r.ca.Reusable(h.files[joinedCert], id, 300*day) {
		t.Error("the certificate is not that of a client of the inventory")
	}
	if strings.Contains(out, "PRIVATE KEY") {
		t.Error("a key was printed")
	}

	c.rotate(RotateCAOptions{})
	for _, step := range []caStep{caTrust, caIssue} {
		contains(t, c.applied(), "outside the plan", "(edge-7)")
		c.want(step)
		c.restarted("10.0.0.77")
		c.mustSend("new")
		if n := c.restarted("10.0.0.77"); n != 1 {
			t.Errorf("%s: the agent started %d times", step, n)
		}
		c.mustSend("has")
		if n := c.restarted("10.0.0.77"); n != 0 {
			t.Errorf("%s: a second run restarted it %d times", step, n)
		}
	}
	c.applied() // drop, and the end
	c.want("")
	c.mustSend("new")
	h.wantCAs(t, nodeCAFile, c.now())
	c.mustSend("has")
}

// Files that a person copied do not tell whether the agent has read them, so it restarts once in the
// step before the rotation goes on.
func TestSendCA_ClientWithTheFiles(t *testing.T) {
	c := newCACluster(t)
	h := c.joins("edge-7", "10.0.0.77", edge7)
	c.mustSend("new")
	c.to(caTrust)
	h.files[nodeCAFile] = slices.Clone(c.hosts["10.0.0.11"].files[nodeCAFile])
	if res, err := c.show(); err != nil || states(res) != "behind" || !strings.Contains(res.Machines[0].Detail, "waits until its agent has restarted") {
		t.Errorf("got %+v, %v", res, err)
	}
	kept := maps.Clone(h.files)
	c.restarted("10.0.0.77")
	c.mustSend("new")
	if c.restarted("10.0.0.77") != 1 {
		t.Error("the agent did not restart")
	}
	if !bytes.Equal(kept[nodeCAFile+keptSuffix], h.files[nodeCAFile+keptSuffix]) {
		t.Error("a restart alone changed the kept file")
	}
	c.mustSend("has")
	c.applied()
	c.want(caIssue)
}

// When a client does not come back, the others stay as they are. The next run goes on with it, and
// the kept files are still those that it ran with.
func TestSendCA_ClientDoesNotComeBack(t *testing.T) {
	old := healthPollInterval
	healthPollInterval = time.Millisecond
	t.Cleanup(func() { healthPollInterval = old })
	c := newCACluster(t)
	first, second := c.joins("edge-7", "10.0.0.77", edge7), c.joins("edge-8", "10.0.0.88", edge8)
	after := c.copyTo("monitoring", "10.0.0.50") // files go before the clients
	pool := first.files[joinedCert]
	first.sick = true
	c.plan.Upgrade.HealthTimeout = 0
	c.restarted("10.0.0.88")

	res, out, err := c.send()
	if err == nil || states(res) != "failed left new" {
		t.Fatalf("got %s, %v\n%s", states(res), err, out)
	}
	contains(t, err.Error(), "2 of 3 machines", "edge-7", "edge-8")
	if strings.Index(out, "monitoring (10.0.0.50") > strings.Index(out, "edge-7 (10.0.0.77") {
		t.Errorf("a client came before a file:\n%s", out)
	}
	contains(t, res.Machines[0].Detail, "did not come back", "no heartbeat", "To go back, copy "+nodeCAFile+keptSuffix)
	after.wantCAs(t, copiedCA, c.now())
	if c.restarted("10.0.0.88") != 0 || second.files[nodeCAFile+keptSuffix] != nil {
		t.Error("the second client was changed")
	}
	if res, err := c.show(); err != nil || !strings.Contains(res.Machines[0].Detail, "did not come back yet") {
		t.Errorf("got %+v, %v", res, err)
	}
	// An agent that does not even answer gets its restart all the same now.
	first.silent = true
	if _, _, err := c.send(); err == nil {
		t.Error("no error")
	}
	first.sick, first.silent = false, false
	c.mustSend("new new has")
	if !bytes.Equal(first.files[joinedCert+keptSuffix], pool) {
		t.Error("the kept certificate is not the one that the agent ran with")
	}
	c.mustSend("has has has")
}

// The first restart after a change of the CA file alone fails too. A later change does not take the
// place of the files that the agent ran with last.
func TestSendCA_ClientKeepsTheLastGoodFiles(t *testing.T) {
	old := healthPollInterval
	healthPollInterval = time.Millisecond
	t.Cleanup(func() { healthPollInterval = old })
	c := newCACluster(t)
	h := c.joins("edge-7", "10.0.0.77", edge7)
	c.mustSend("new")
	c.plan.Upgrade.HealthTimeout = 0
	good := h.files[nodeCAFile]
	c.to(caTrust)
	h.sick = true
	if _, _, err := c.send(); err == nil {
		t.Fatal("no error")
	}
	if res, err := c.show(); err != nil || !strings.Contains(res.Machines[0].Detail, "did not come back yet") {
		t.Errorf("got %+v, %v", res, err)
	}
	h.put(nodeCAFile, newTestCA(t, "other")) // somebody writes over the file meanwhile
	h.sick = false
	c.mustSend("new")
	if !bytes.Equal(h.files[nodeCAFile+keptSuffix], good) {
		t.Error("the kept file is not the one that the agent ran with")
	}
}

func TestSendCA_ClientRefuses(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(h *joinedHost)
		want   string
	}{
		"its agent is stopped":    {func(h *joinedHost) { h.silent = true }, "Start it first"},
		"no agent":                {func(h *joinedHost) { h.services = nil }, "no service norca"},
		"no program":              {func(h *joinedHost) { delete(h.files, "/usr/local/bin/norca") }, "norca is not in"},
		"never joined":            {func(h *joinedHost) { delete(h.files, joinedKey) }, "client-key.pem is not there"},
		"a directory as config":   {func(h *joinedHost) { delete(h.files, "/etc/norca.d/norca.hcl") }, "set path, cert_path and key_path"},
		"no paths in the config":  {func(h *joinedHost) { h.files["/etc/norca.d/norca.hcl"] = []byte(`tls { ca_file = "ca.pem" }`) }, "whole paths"},
		"two configs":             {func(h *joinedHost) { h.files[service.UnitPath] = []byte("ExecStart=/n -config=/a -config=/b\n") }, "2 times -config"},
		"a config with a secret":  {func(h *joinedHost) { h.files["/etc/norca.d/norca.hcl"] = []byte(`encrypt = "s3cret`) }, "no configuration of an agent"},
		"a key in the CA file":    {func(h *joinedHost) { h.files[nodeCAFile] = h.files[joinedKey] }, "it has a private key"},
		"a certificate and no CA": {func(h *joinedHost) { h.files[nodeCAFile] = h.files[joinedCert] }, "not one of a CA"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCACluster(t)
			h := c.joins("edge-7", "10.0.0.77", edge7)
			tt.change(h)
			before := maps.Clone(h.files)
			c.restarted("10.0.0.77")
			res, out, err := c.send()
			if err == nil || states(res) != "failed" || !strings.Contains(res.Machines[0].Detail, tt.want) {
				t.Fatalf("got %+v, %v, want %q", res, err, tt.want)
			}
			if strings.Contains(out+err.Error(), "s3cret") {
				t.Error("a secret was printed")
			}
			if c.restarted("10.0.0.77") != 0 || !maps.EqualFunc(before, h.files, bytes.Equal) {
				t.Error("the client was changed")
			}
		})
	}
}

// With the paths in the plan nobody needs the configuration.
func TestSendCA_ClientWithPaths(t *testing.T) {
	c := newCACluster(t)
	h := c.joins("edge-7", "10.0.0.77", edge7)
	delete(h.files, "/etc/norca.d/norca.hcl")
	m := &c.plan.Security.PKI.CACopies[0]
	m.Path, m.CertPath, m.KeyPath = nodeCAFile, joinedCert, joinedKey
	c.mustSend("new")
	c.mustSend("has")
}

// Without the key of the CA, a client keeps a certificate that the nodes trust, and one that it
// needs is an error that says why.
func TestSendCA_ClientWithoutTheKey(t *testing.T) {
	c := newCACluster(t)
	h := c.joins("edge-7", "10.0.0.77", edge7)
	if err := os.Remove(caKeyFile(c.plan)); err != nil {
		t.Fatal(err)
	}
	if res, err := c.show(); err != nil || states(res) != "has" {
		t.Errorf("got %+v, %v", res, err)
	}
	c.mustSend("has")
	foreign, err := newTestCA(t, "x").IssueFor(pki.ClientIdentity("eu"), day)
	if err != nil {
		t.Fatal(err)
	}
	h.files[joinedCert], h.files[joinedKey] = foreign.CertPEM, foreign.KeyPEM
	before := maps.Clone(h.files)
	res, _, err := c.send()
	if err == nil || !strings.Contains(res.Machines[0].Detail, "--lost-key") || !maps.EqualFunc(before, h.files, bytes.Equal) {
		t.Errorf("got %+v, %v", res, err)
	}
}

// The word of send-ca counts for a machine of node scaling that nobody replaces.
func TestFollowers_Confirmed(t *testing.T) {
	since := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	for name, m := range map[string]*fakeMachine{
		"by hand": joinedByHand("x"),
		"scaled":  scaledAt("x", since.Add(-day)),
	} {
		t.Run(name, func(t *testing.T) {
			r, ts, _, _ := lookRun(t, caTrust, since, m)
			look := func() bool {
				list, err := r.followers(t.Context(), ts, "", since)
				if err != nil || len(list) != 1 {
					t.Fatalf("got %+v, %v", list, err)
				}
				return list[0].Follows
			}
			if look() {
				t.Error("it follows without a word")
			}
			r.caProgress.Confirmed = &caConfirmed{Step: caTrust, Machines: map[string]string{m.ID: "x"}}
			if !look() {
				t.Error("the word does not count")
			}
			r.caProgress.Confirmed.Step = caIssue
			if look() {
				t.Error("the word for another step counts")
			}
		})
	}
}

func TestReadAgent(t *testing.T) {
	for name, tt := range map[string]struct {
		text string
		want joinedAgent
	}{
		"all": {joinedConfig + "ports { http = 4000 }", joinedAgent{ca: "/etc/norca.d/tls/ca.pem", cert: "/etc/norca.d/tls/client.pem",
			key: "/etc/norca.d/tls/client-key.pem", dataDir: "/srv/norca", port: 4000}},
		"JSON":       {`{"data_dir": "/d", "tls": {"http": true, "ca_file": "/a"}, "ports": {"http": 5}}`, joinedAgent{ca: "/a", dataDir: "/d", port: 5}},
		"plain HTTP": {`tls { ca_file = "/a" }`, joinedAgent{ca: "/a", plain: true}},
		"nothing":    {"", joinedAgent{plain: true}},
	} {
		if got, err := readAgent([]byte(tt.text)); err != nil || *got != tt.want {
			t.Errorf("%s: got %+v, %v, want %+v", name, got, err, tt.want)
		}
	}
	for _, text := range []string{"tls {", `data_dir = "\400"`, "\x00", `tls = "x"`} {
		if got, err := readAgent([]byte(text)); err == nil {
			t.Errorf("%q: got %+v", text, got)
		}
	}
}
