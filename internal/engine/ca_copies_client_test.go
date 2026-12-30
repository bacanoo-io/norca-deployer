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
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

// joinedHost is a machine with a client that somebody joined by hand with a certificate that
// ends soon.
type joinedHost struct {
	*copyHost

	// sick: its agent is not healthy after a restart. silent: it does not answer. alone: it has no
	// connection to a server.
	sick, silent, alone bool
	// leader is what a server tells it about the leader, when that is not one of the region.
	leader string
	// noise is what the program says when the agent is sick.
	noise string
	// command is what the service gives the agent, and running what the agent of now got.
	command, running string
	// parts is what the agent says that runs in it.
	parts string
	t     *testing.T
	// others are the command lines of other agents there.
	others string
}

// loadedConfig is what the agent makes of its command line. The test has no other reader of it than
// the one of the deployer, so the texts of the tests are simple.
func (h *joinedHost) loadedConfig() *joinedAgent {
	a := &joinedAgent{}
	for _, place := range strings.Split(h.running, " -config=")[1:] {
		for _, file := range h.configs(place) {
			_ = a.add(h.files[file])
		}
	}
	return a
}

// configs are the files of a -config, one or those of a directory.
func (h *joinedHost) configs(place string) []string {
	if _, ok := h.file(place); ok {
		return []string{place}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var res []string
	for name := range h.files {
		if rest, ok := strings.CutPrefix(name, place+"/"); ok && !strings.Contains(rest, "/") && strings.HasSuffix(name, ".hcl") && !strings.HasPrefix(rest, ".#") {
			res = append(res, name)
		}
	}
	// The agent takes them by their names. A directory lists them in another order.
	slices.Sort(res)
	return res
}

// unchanged compares the files with those of before. The program of the client has its environment
// in another file meanwhile, which does not count.
func (h *joinedHost) unchanged(before map[string][]byte) bool {
	ofClient := func(files map[string][]byte) map[string][]byte {
		res := maps.Clone(files)
		maps.DeleteFunc(res, func(name string, _ []byte) bool { return strings.HasPrefix(name, "/var/lib/norca-deployer/cli-") })
		return res
	}
	return maps.EqualFunc(ofClient(before), ofClient(h.files), bytes.Equal)
}

var (
	joinedCert = strings.Replace(nodeCAFile, "ca.pem", "client.pem", 1)
	joinedKey  = strings.Replace(nodeCAFile, "ca.pem", "client-key.pem", 1)
)

const joinedConfig = `
region = "eu"
data_dir = "/srv/norca"
client {
  enabled = true
  servers = ["10.0.0.1:4647", "10.0.0.9"]
}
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
	h := &joinedHost{copyHost: c.machine(address), parts: `{"client":{"ok":true}}`, command: "/usr/local/bin/norca agent -config=/etc/norca.d/norca.hcl"}
	h.services = []string{"norca"}
	ca, err := loadCA(state.OpenReadOnly(c.plan, c.vault), filepath.Join(c.plan.BaseDir(), "certs", "norca-ca.pem"), caKeyFile(c.plan))
	if err != nil {
		c.t.Fatal(err)
	}
	pool, err := ca.IssueFor(pki.ClientIdentity(c.plan.Metadata.Region), 10*day)
	if err != nil {
		c.t.Fatal(err)
	}
	h.files = map[string][]byte{
		"/etc/norca.d/norca.hcl":      []byte(strings.Replace(joinedConfig, `"eu"`, `"`+c.plan.Metadata.Region+`"`, 1)),
		"/srv/norca/client/client-id": []byte(id + "\n"),
		"/usr/local/bin/norca":        []byte("norca"),
		nodeCAFile:                    ca.CertPEM, joinedCert: pool.CertPEM, joinedKey: pool.KeyPEM,
	}
	h.previewHost.answer = func(cmd string) (string, error, bool) {
		switch {
		case strings.Contains(cmd, "'operator' 'api'") && h.silent:
			return "connection refused", errors.New("exit status 1"), true
		case strings.Contains(cmd, "/v1/agent/health") && h.sick:
			return h.noise + "\n< HTTP/1.1 500 Internal Server Error\n{\"client\":{\"ok\":false,\"message\":\"no heartbeat\"}}", errors.New("exit status 1"), true
		case strings.Contains(cmd, "/v1/agent/health'"):
			return answer200 + h.parts, nil, true
		case strings.Contains(cmd, "/v1/status/") && h.alone:
			return "< HTTP/1.1 500 Internal Server Error\nno servers", errors.New("exit status 1"), true
		case strings.Contains(cmd, "/v1/status/leader") && h.leader != "":
			return answer200 + h.leader, nil, true
		case strings.HasPrefix(cmd, "systemctl show --property=ExecStart -- norca.service"):
			return "ExecStart={ path=/usr/local/bin/norca ; argv[]=" + h.command + " ; ignore_errors=no ; pid=0 }\n", nil, true
		case strings.HasPrefix(cmd, "for norca_proc in "):
			out := h.others
			if h.running != "" {
				out += h.running + " \n"
			}
			return out + "norca-end\n", nil, true
		case strings.HasPrefix(cmd, "norca_config='"):
			out := ""
			dir := strings.Split(cmd, "'")[1]
			files := h.configs(dir)
			slices.Reverse(files)
			for _, name := range files {
				out += "norca-config " + name + "\n"
			}
			if len(files) > 1 {
				out += "norca-config " + dir + "/.#z.hcl\n"
			}
			if out == "" {
				out = "norca-none\n"
			}
			return out + "norca-end\n", nil, true
		}
		if out, err, ok := h.copyHost.answer(cmd); ok {
			return out, err, ok
		}
		return c.answer(address, h.previewHost, cmd)
	}
	if c.loads == nil {
		c.loads = map[string]func() (string, string){}
	}
	c.loads[address] = func() (string, string) {
		h.running = h.command
		a := h.loadedConfig()
		return a.ca, a.cert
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
	contains(t, res.Machines[0].Detail, "did not come back", "no heartbeat", "No other client was changed")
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

// The agent restarts and finds the servers later than the command waits. The client showed the leader
// of this cluster before its change, so the next run goes on, also when its configuration does not
// name a server of the plan.
func TestSendCA_ClientIsSlow(t *testing.T) {
	old := healthPollInterval
	healthPollInterval = time.Millisecond
	t.Cleanup(func() { healthPollInterval = old })
	const conf = "/etc/norca.d/norca.hcl"
	for name, servers := range map[string]string{"found by Consul": "", "behind a load balancer": `servers = ["norca.internal"]`} {
		t.Run(name, func(t *testing.T) {
			c := newCACluster(t)
			h := c.joins("edge-7", "10.0.0.77", edge7)
			h.files[conf] = []byte(strings.Replace(string(h.files[conf]), `servers = ["10.0.0.1:4647", "10.0.0.9"]`, servers, 1))
			c.plan.Upgrade.HealthTimeout = 0
			h.before = func(cmd string) {
				if strings.Contains(cmd, "systemctl restart norca") {
					h.alone = true
				}
			}
			for range 3 {
				c.restarted("10.0.0.77")
				res, _, err := c.send()
				if err == nil || !strings.Contains(res.Machines[0].Detail, "did not come back") || len(res.Machines[0].Back) == 0 {
					t.Fatalf("got %+v, %v", res, err)
				}
				if n := c.restarted("10.0.0.77"); n != 1 {
					t.Errorf("the agent restarted %d times", n)
				}
			}
			// Somebody puts the old certificate back, so there is another change. The proof stays.
			h.files[joinedCert], h.files[joinedKey] = h.files[joinedCert+keptSuffix], h.files[joinedKey+keptSuffix]
			if res, _, err := c.send(); err == nil || !strings.Contains(res.Machines[0].Detail, "did not come back") {
				t.Errorf("got %+v, %v", res, err)
			}
			mark := h.files[nodeCAFile+openSuffix]
			if len(mark) == 0 {
				t.Error("the mark does not name the leader any more")
			}
			h.files[nodeCAFile+openSuffix] = []byte("10.9.9.9:4647")
			res, _, err := c.send()
			if err == nil || !strings.Contains(res.Machines[0].Detail, "a client of another cluster") || !strings.Contains(res.Machines[0].Detail, "nothing was changed there") {
				t.Errorf("the mark of another cluster: got %+v, %v", res, err)
			}
			h.files[nodeCAFile+openSuffix] = mark
			h.before, h.alone = nil, false
			c.mustSend("new")
			c.mustSend("has")
		})
	}
}

// The new key gets the rights of the old one. So the file has to be the one that the command read, and
// not one that somebody puts there meanwhile.
func TestSendCA_ClientKeyIsExchanged(t *testing.T) {
	c := newCACluster(t)
	h := c.joins("edge-7", "10.0.0.77", edge7)
	h.before = func(cmd string) {
		if strings.Contains(cmd, "\nnorca_kept ") {
			h.files[joinedKey] = []byte("a file that everybody can read")
		}
	}
	c.restarted("10.0.0.77")
	res, _, err := c.send()
	if err == nil || !strings.Contains(res.Machines[0].Detail, "somebody changed the file since it was read") || len(res.Machines[0].Back) == 0 {
		t.Errorf("got %+v, %v", res, err)
	}
	if string(h.files[joinedKey]) != "a file that everybody can read" || c.restarted("10.0.0.77") != 0 {
		t.Error("the client was changed")
	}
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
	h.files[nodeCAFile] = append(newTestCA(t, "other").CertPEM, good...) // somebody writes over the file meanwhile
	h.sick = false
	c.mustSend("new")
	if !bytes.Equal(h.files[nodeCAFile+keptSuffix], good) {
		t.Error("the kept file is not the one that the agent ran with")
	}
}

func TestSendCA_ClientRefuses(t *testing.T) {
	config := "/etc/norca.d/norca.hcl"
	for name, tt := range map[string]struct {
		change func(h *joinedHost)
		want   string
	}{
		"its agent is stopped":     {func(h *joinedHost) { h.silent, h.running = true, "" }, "Start it first"},
		"no servers":               {func(h *joinedHost) { h.alone = true }, "its CA file does not explain that"},
		"no leader":                {func(h *joinedHost) { h.leader = `""` }, "no connection to the servers now"},
		"no agent":                 {func(h *joinedHost) { h.services = nil }, "no service norca"},
		"no program":               {func(h *joinedHost) { delete(h.files, "/usr/local/bin/norca") }, "norca is not in"},
		"never joined":             {func(h *joinedHost) { delete(h.files, joinedKey) }, "client-key.pem is not there"},
		"no config":                {func(h *joinedHost) { delete(h.files, config) }, "set path, cert_path and key_path"},
		"no flag for a config":     {func(h *joinedHost) { h.command = "/n agent -dev" }, "no -config"},
		"a config without a place": {func(h *joinedHost) { h.command = "/n agent -config=norca.hcl" }, "whole path"},
		"no paths in the config":   {func(h *joinedHost) { h.files[config] = []byte(`region = "eu"` + "\n" + `tls { ca_file = "ca.pem" }`) }, "whole paths"},
		"a config with a secret":   {func(h *joinedHost) { h.files[config] = []byte(`encrypt = "s3cret`) }, "no configuration of an agent"},
		"another config since":     {func(h *joinedHost) { h.command += " -config=" + config }, "Restart it first"},
		"two agents":               {func(h *joinedHost) { h.others = "/b/norca agent -config=/b \n" }, "2 agents of Norca"},
		"another region":           {func(h *joinedHost) { h.files[config] = []byte(strings.Replace(joinedConfig, `"eu"`, `"us"`, 1)) }, `in the region "us"`},
		"no region":                {func(h *joinedHost) { h.files[config] = []byte(strings.Replace(joinedConfig, `region = "eu"`, "", 1)) }, `in the region "global"`},
		"a server by its config":   {func(h *joinedHost) { h.files[config] = append(h.files[config], "server { enabled = true }\n"...) }, "a server too"},
		"a server by its answer":   {func(h *joinedHost) { h.parts = `{"server":{"ok":true},"client":{"ok":true}}` }, "a server of Norca runs there"},
		"no client by its answer":  {func(h *joinedHost) { h.parts = `{}` }, "is no client"},
		"a key in the CA file":     {func(h *joinedHost) { h.files[nodeCAFile] = h.files[joinedKey] }, "it has a private key"},
		"a certificate and no CA":  {func(h *joinedHost) { h.files[nodeCAFile] = h.files[joinedCert] }, "not one of a CA"},
		"another cluster, alone": {func(h *joinedHost) {
			h.put(nodeCAFile, newTestCA(h.t, "staging"))
			h.alone = true
		}, "a client of another cluster"},
		"another cluster": {func(h *joinedHost) { h.put(nodeCAFile, newTestCA(h.t, "staging")) }, "a client of another cluster"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCACluster(t)
			h := c.joins("edge-7", "10.0.0.77", edge7)
			h.t = t
			tt.change(h)
			before := maps.Clone(h.files)
			c.restarted("10.0.0.77")
			res, out, err := c.send()
			if err == nil || states(res) != "failed" || !strings.Contains(res.Machines[0].Detail, tt.want) || len(res.Machines[0].Back) != 0 {
				t.Fatalf("got %+v, %v, want %q", res, err, tt.want)
			}
			if strings.Contains(out+err.Error(), "s3cret") {
				t.Error("a secret was printed")
			}
			if c.restarted("10.0.0.77") != 0 || !h.unchanged(before) {
				t.Error("the client was changed")
			}
		})
	}
}

// What counts is the configuration that the service loads: a directory, several files, and the
// flags before all of them.
func TestSendCA_ClientLoads(t *testing.T) {
	c := newCACluster(t)
	h := c.joins("edge-7", "10.0.0.77", edge7)
	conf := "/etc/norca.d/norca.hcl"
	h.files["/etc/norca.d/a.hcl"] = []byte(strings.ReplaceAll(joinedConfig, "/etc/norca.d/tls", "/old/tls"))
	h.files["/etc/norca.d/.#z.hcl"] = []byte(strings.ReplaceAll(joinedConfig, "/etc/norca.d/tls", "/editor/tls"))
	h.files["/etc/norca.d/z.hcl"] = []byte("region = \"us\"\nclient { state_dir = \"/state\" }\n")
	h.files["/state/client-id"] = h.files["/srv/norca/client/client-id"]
	delete(h.files, "/srv/norca/client/client-id")
	h.files[conf] = []byte(joinedConfig)
	h.command = "/usr/local/bin/norca agent -region=eu -config=/etc/norca.d"
	h.running = h.command
	c.mustSend("new")
	c.to(caTrust)
	c.mustSend("new")
	c.applied()
	c.want(caIssue)
}

// With the paths in the plan nobody needs the configuration.
func TestSendCA_ClientWithPaths(t *testing.T) {
	c := newCACluster(t)
	h := c.joins("edge-7", "10.0.0.77", edge7)
	m := &c.plan.Security.PKI.CACopies[0]
	m.Path, m.CertPath, m.KeyPath = nodeCAFile, joinedCert, joinedKey
	c.mustSend("new")
	c.mustSend("has")

	// A link leads to the file that the agent uses.
	h.links = map[string]string{"/link/ca.pem": nodeCAFile}
	m.Path = "/link/ca.pem"
	c.mustSend("has")

	// The agent uses other files than the plan says. Those of the plan are there all the same.
	for _, f := range []string{"ca.pem", "client.pem", "client-key.pem"} {
		h.files["/opt/norca/tls/"+f] = h.files["/etc/norca.d/tls/"+f]
	}
	m.Path, m.CertPath, m.KeyPath = "/opt/norca/tls/ca.pem", "/opt/norca/tls/client.pem", "/opt/norca/tls/client-key.pem"
	c.to(caTrust)
	before := maps.Clone(h.files)
	res, _, err := c.send()
	if err == nil || !strings.Contains(res.Machines[0].Detail, "its agent uses "+nodeCAFile+", and path in the plan is /opt/norca/tls/ca.pem") {
		t.Errorf("got %+v, %v", res, err)
	}
	if !h.unchanged(before) {
		t.Error("the client was changed")
	}
	c.applied()
	c.want(caTrust)
}

// Without a configuration that the deployer can read, the client gets the files of the plan. Nobody
// knows whether its agent uses them, so the rotation waits for a person, and each run says so.
func TestSendCA_ClientNotProven(t *testing.T) {
	c := newCACluster(t)
	h := c.joins("edge-7", "10.0.0.77", edge7)
	m := &c.plan.Security.PKI.CACopies[0]
	m.Path, m.CertPath, m.KeyPath = nodeCAFile, joinedCert, joinedKey
	h.command = "/usr/local/bin/norca agent -config=$NORCA_CONFIG"
	c.loads["10.0.0.77"] = func() (string, string) { return nodeCAFile, joinedCert }
	c.to(caTrust)
	for _, state := range []string{"new", "has"} {
		contains(t, c.mustSend(state), "[WARN] The rotation waits for it at the step \"trust\"", "nobody knows whether its agent uses the files", "--ca-rotation-confirm trust")
		c.applied()
		c.want(caTrust)
	}
	if res, err := c.show(); err != nil || len(res.Machines[0].Warnings) != 1 {
		t.Errorf("got %+v, %v", res, err)
	}
	contains(t, c.confirming(caTrust), `from the step "trust" to "issue"`)
}

func TestSendCA_ClientWithoutID(t *testing.T) {
	c := newCACluster(t)
	h := c.joins("edge-7", "10.0.0.77", edge7)
	delete(h.files, "/srv/norca/client/client-id")
	c.to(caTrust)
	for _, state := range []string{"new", "has"} {
		contains(t, c.mustSend(state), "[WARN] The rotation waits for it", "the ID of the client cannot be read", "--ca-rotation-confirm trust")
	}
	c.applied()
	c.want(caTrust)
}

// The agent is healthy after the restart, which a client is as soon as it knows the address of a
// server. That is no proof of a connection.
func TestSendCA_ClientLosesTheServers(t *testing.T) {
	c := newCACluster(t)
	c.plan.Upgrade.HealthTimeout = 0
	h := c.joins("edge-7", "10.0.0.77", edge7)
	c.to(caTrust)
	h.before = func(cmd string) {
		if strings.Contains(cmd, "systemctl restart norca") {
			h.alone = true
		}
	}
	res, _, err := c.send()
	if err == nil || states(res) != "failed" || !strings.Contains(res.Machines[0].Detail, "not connected to the servers") || len(res.Machines[0].Back) == 0 {
		t.Errorf("got %+v, %v", res, err)
	}
	c.applied()
	c.want(caTrust)
	h.before, h.alone = nil, false
	c.mustSend("new")
	c.applied()
	c.want(caIssue)
}

// After the restart the client has a leader, and it is one of another cluster.
func TestSendCA_ClientGetsAnotherCluster(t *testing.T) {
	c := newCACluster(t)
	c.plan.Upgrade.HealthTimeout = 0
	h := c.joins("edge-7", "10.0.0.77", edge7)
	h.before = func(cmd string) {
		if strings.Contains(cmd, "systemctl restart norca") {
			h.leader = `"10.9.9.9:4647"`
		}
	}
	res, _, err := c.send()
	if err == nil || states(res) != "failed" || !strings.Contains(res.Machines[0].Detail, "10.9.9.9:4647 is no server of its cluster") {
		t.Errorf("got %+v, %v", res, err)
	}
}

// The service gives the agent another configuration at the restart than it had a moment before.
func TestSendCA_ClientStartsWithAnother(t *testing.T) {
	c := newCACluster(t)
	h := c.joins("edge-7", "10.0.0.77", edge7)
	h.files["/etc/other.hcl"] = h.files["/etc/norca.d/norca.hcl"]
	c.to(caTrust)
	h.before = func(cmd string) {
		if strings.Contains(cmd, "systemctl restart norca") {
			h.command = "/usr/local/bin/norca agent -config=/etc/other.hcl"
		}
	}
	res, _, err := c.send()
	if err == nil || !strings.Contains(res.Machines[0].Detail, "another configuration than its service had before") {
		t.Errorf("got %+v, %v", res, err)
	}
	c.applied()
	c.want(caTrust)
}

// The way back is whole, however long the answer of the program is.
func TestSendCA_ClientWayBack(t *testing.T) {
	c := newCACluster(t)
	c.plan.Upgrade.HealthTimeout = 0
	h := c.joins("edge-7", "10.0.0.77", edge7)
	h.noise = strings.Repeat("connection refused ", 100)
	h.before = func(cmd string) { h.sick = h.sick || strings.Contains(cmd, "systemctl restart norca") }
	res, out, err := c.send()
	if err == nil || states(res) != "failed" {
		t.Fatalf("got %+v, %v", res, err)
	}
	if n := strings.Count(out, "connection refused"); n == 0 || n > 20 {
		t.Errorf("the cause is there %d times", n)
	}
	for _, file := range []string{nodeCAFile, joinedCert, joinedKey} {
		contains(t, out, "\n           cp '"+file+keptSuffix+"' '"+file+"'\n")
	}
	contains(t, out, "\n           systemctl restart norca\n", "journalctl -u norca")
}

// fullDisk fails when it gets a command with a text.
type fullDisk struct {
	connector.Connector
	text string
}

func (f fullDisk) ExecuteCommand(cmd string) (string, error) {
	if strings.Contains(cmd, f.text) {
		return "", errors.New("no space left on device")
	}
	return f.Connector.ExecuteCommand(cmd)
}

// A client with a part of the new files runs on, but does not start again after a reboot. So it is
// as bad as one that does not come back.
func TestSendCA_ClientGetsAPart(t *testing.T) {
	c := newCACluster(t)
	h := c.joins("edge-7", "10.0.0.77", edge7)
	second := c.joins("edge-8", "10.0.0.88", edge8)
	before := maps.Clone(second.files)
	r, out := c.newRun()
	connect := r.connect
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
		conn, err := connect(n)
		if n.Host == "10.0.0.77" {
			conn = fullDisk{conn, "norca_name='client.pem'"}
		}
		return conn, err
	}
	res, err := r.SendCA(t.Context(), nil)
	if err == nil || states(res) != "failed left" || !strings.Contains(res.Machines[0].Detail, "only a part of the new files") {
		t.Fatalf("got %+v, %v", res, err)
	}
	contains(t, out.String(), "cp '"+joinedKey+keptSuffix+"' '"+joinedKey+"'")
	if !second.unchanged(before) {
		t.Error("the second client was changed")
	}
	c.mustSend("new new")
	if !isKeyOf(h.files[joinedCert], h.files[joinedKey]) {
		t.Error("the key is not that of the certificate")
	}
}

// Files that go back to an older state take the note away before the next step begins. A client that
// does not answer keeps it.
func TestSendCA_ClientWentBack(t *testing.T) {
	c := newCACluster(t)
	h := c.joins("edge-7", "10.0.0.77", edge7)
	c.mustSend("new")
	old := h.files[nodeCAFile]
	c.to(caTrust)
	c.mustSend("new")
	h.files[nodeCAFile] = old
	notes := func() string {
		data, err := os.ReadFile(filepath.Join(c.plan.BaseDir(), "certs", "ca-rotation-eu.json"))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	noted := notes()
	contains(t, noted, edge7)
	warnings := c.planWarnings()
	contains(t, warnings, "edge-7 (10.0.0.77) does not have the files of the step \"trust\" any more")
	if notes() != noted || strings.Contains(warnings, "failed to save") {
		t.Errorf("a plan changed the notes, or tried to: %s", warnings)
	}
	contains(t, c.applied(), "edge-7 (10.0.0.77) does not have the files of the step \"trust\" any more", "1 (edge-7)")
	c.want(caTrust)
	if strings.Contains(notes(), edge7) {
		t.Error("the note is still there")
	}
	c.mustSend("new")
	c.down["10.0.0.77"] = true
	c.applied()
	c.want(caIssue)
}

// Two regions share the CA, and the other one began the step issue. The note about one client says
// nothing about the others, which lose the cluster with the next apply.
func TestSendCA_ClientHidesNobody(t *testing.T) {
	c := newCACluster(t)
	us := c.beside(caPlanUS)
	us.joins("edge-7", "10.1.0.77", edge7)
	c.rotate(RotateCAOptions{})
	us.applied()
	us.mustSend("new")
	us.applied()
	c.applied()
	c.applied()
	c.want(caIssue)
	us.machines.list = append(us.machines.list, joinedByHand("extra"))
	us.mustSend("new")
	contains(t, us.applied(), `The step "issue" began in another run, and it takes the cluster from 1 machine outside the plan: extra.`)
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
	if err == nil || !strings.Contains(res.Machines[0].Detail, "--lost-key") || !h.unchanged(before) {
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

func TestJoinedAgent_Add(t *testing.T) {
	all := joinedAgent{ca: "/etc/norca.d/tls/ca.pem", cert: "/etc/norca.d/tls/client.pem", key: "/etc/norca.d/tls/client-key.pem",
		region: "eu", dataDir: "/srv/norca", tls: true, servers: []string{"10.0.0.1:4647", "10.0.0.9"}}
	later := all
	later.region, later.port, later.stateDir, later.server = "us", 4000, "/s", true
	for name, tt := range map[string]struct {
		texts []string
		want  joinedAgent
	}{
		"all": {[]string{joinedConfig}, all},
		"a later file goes before": {[]string{joinedConfig, `region = "us"` + "\nports { http = 4000 }\nclient { state_dir = \"/s\" }\nserver { enabled = true }\ntls { http = false }"},
			later},
		"JSON": {[]string{`{"data_dir": "/d", "tls": {"http": true, "ca_file": "/a"}, "ports": {"http": 5}}`}, joinedAgent{ca: "/a", dataDir: "/d", port: 5, tls: true}},
		"servers": {[]string{`client { servers = ["a", "b"] }`, "client {\n  server_join {\n    retry_join = [\"c\"]\n    start_join = [\"d\"]\n  }\n}",
			`{"client": {"servers": ["e", "f"]}}`}, joinedAgent{servers: []string{"a", "b", "d", "c", "e", "f"}}},
		"nothing": {[]string{""}, joinedAgent{}},
	} {
		var got joinedAgent
		for _, text := range tt.texts {
			if err := got.add([]byte(text)); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: got %+v, want %+v", name, got, tt.want)
		}
	}
	for _, text := range []string{"tls {", `data_dir = "\400"`, "\x00", `tls = "x"`} {
		if err := (&joinedAgent{}).add([]byte(text)); err == nil {
			t.Errorf("%q: no error", text)
		}
	}
}

// losesServers gives the client files of an earlier CA of the cluster, which its agent runs with. No
// server trusts it, and it trusts none.
func (c *caCluster) losesServers(h *joinedHost, ca *pki.CertificateAuthority) {
	c.t.Helper()
	b, err := ca.IssueFor(pki.ClientIdentity(c.plan.Metadata.Region), day)
	if err != nil {
		c.t.Fatal(err)
	}
	h.files[nodeCAFile], h.files[joinedCert], h.files[joinedKey] = ca.CertPEM, b.CertPEM, b.KeyPEM
	cert, err := parseCertificatePEM(b.CertPEM)
	if err != nil {
		c.t.Fatal(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.agents["10.0.0.77"], c.apart["10.0.0.77"] = &caAgent{trusted: pemCertificates(ca.CertPEM), cert: cert}, true
}

// retires puts a CA where the restore puts the old one.
func (c *caCluster) retires(ca *pki.CertificateAuthority) {
	c.t.Helper()
	dir := filepath.Join(c.plan.BaseDir(), "certs", "retired")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		c.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "norca-ca-0123456789abcdef.pem"), ca.CertPEM, 0o600); err != nil {
		c.t.Fatal(err)
	}
}

// After a restore with a new CA, the client has only the old one, and that is why it has no leader.
func TestSendCA_ClientAfterARestore(t *testing.T) {
	c := newCACluster(t)
	h := c.joins("edge-7", "10.0.0.77", edge7)
	old := newTestCA(t, "prod")
	c.losesServers(h, old)
	// The CA of a backup store is none of the cluster, in the directory of the plan and on the machine.
	const storeCA = "/etc/norca.d/tls/backup-far-ca.pem"
	store := newTestCA(t, "store")
	h.files[storeCA] = store.CertPEM
	writeFiles(t, c.plan.BaseDir(), map[string]string{"certs/backup-far-ca.pem": string(store.CertPEM)})
	h.files[nodeCAFile] = append(h.files[nodeCAFile], store.CertPEM...)
	res, _, err := c.send()
	if err == nil || !strings.Contains(res.Machines[0].Detail, "no CA of this cluster that the directory of the plan knows") {
		t.Errorf("an old CA that nobody knows: got %+v, %v", res, err)
	}
	c.retires(old)
	c.restarted("10.0.0.77")
	out := c.mustSend("new")
	why := strings.Index(out, "edge-7 (10.0.0.77) has lost the servers. Of this cluster, its CA file has only "+describeCA(old.Certificate))
	if done := strings.Index(out, "edge-7 (10.0.0.77) has the CA now"); why < 0 || done < why {
		t.Errorf("the output does not say first why it goes on:\n%s", out)
	}
	h.wantCAs(t, nodeCAFile, store, c.now())
	if !bytes.Equal(h.files[storeCA], store.CertPEM) || !bytes.Equal(c.disk("certs/backup-far-ca.pem"), store.CertPEM) {
		t.Error("the CA of the backup store was changed")
	}
	if c.restarted("10.0.0.77") != 1 || !c.leads("10.0.0.77") {
		t.Error("the client does not have the servers again")
	}
	if strings.Contains(c.mustSend("has"), "has lost the servers") {
		t.Error("a client that has the servers again is lost")
	}
}

// Two clusters can have the same CA, now or from before a rotation. So the CA alone does not say
// that a client is one of this cluster, and a client of another one is refused before any change.
func TestSendCA_ClientOfAnotherCluster(t *testing.T) {
	const conf = "/etc/norca.d/norca.hcl"
	config := func(old, text string) func(*caCluster, *joinedHost) {
		return func(_ *caCluster, h *joinedHost) {
			h.files[conf] = []byte(strings.Replace(string(h.files[conf]), old, text, 1))
		}
	}
	const servers = `servers = ["10.0.0.1:4647", "10.0.0.9"]`
	unread := func(c *caCluster, h *joinedHost) {
		h.files[conf] = []byte("= no configuration")
		m := &c.plan.Security.PKI.CACopies[0]
		m.Path, m.CertPath, m.KeyPath = nodeCAFile, joinedCert, joinedKey
	}
	for name, tt := range map[string]struct {
		lost   bool // the client has no leader
		change func(c *caCluster, h *joinedHost)
		want   string // "" for a client that gets its files
	}{
		"its leader is another one": {false, func(_ *caCluster, h *joinedHost) { h.leader = `"10.9.9.9:4647"` }, "it sees the leader 10.9.9.9:4647, which is no server of this cluster"},
		"another leader, and the configuration cannot be read": {false, func(c *caCluster, h *joinedHost) {
			unread(c, h)
			h.leader = `"10.9.9.9:4647"`
		}, "it sees the leader 10.9.9.9:4647"},
		"a leader, and no server of the plan answers": {false, func(c *caCluster, _ *joinedHost) {
			c.down["10.0.0.2"], c.down["10.0.0.3"] = true, true
		}, "no server of the plan names a leader now"},
		"lost, with servers of another cluster":    {true, config(servers, `servers = ["10.9.9.9:4647"]`), "names the servers 10.9.9.9:4647, and none of them is one of this plan"},
		"lost, without servers":                    {true, config(servers, ""), "names no server"},
		"lost, found by the cloud":                 {true, config(servers, `server_join { retry_join = ["provider=aws tag_key=10.0.0.1"] }`), "none of them is one of this plan"},
		"lost, and the configuration is not clear": {true, unread, "nobody can read its configuration"},
		"lost since a run that did not end, with other servers": {true, func(c *caCluster, h *joinedHost) {
			config(servers, `servers = ["10.9.9.9:4647"]`)(c, h)
			h.files[nodeCAFile+openSuffix] = nil
		}, "none of them is one of this plan"},
		"lost, with server_join": {true, config(servers, `server_join { retry_join = ["10.0.0.3"] }`), ""},
		"lost, with start_join":  {true, config(servers, `server_join { start_join = ["[fd00::1]:4648", "S2:4648"] }`), ""},
		"lost, with a name of the certificates": {true, func(c *caCluster, h *joinedHost) {
			c.plan.Security.PKI.ServerAdditionalDNSSANs = []string{"norca.example.com"}
			config(servers, `servers = ["norca.example.com"]`)(c, h)
		}, ""},
		"lost, with a flag": {true, func(c *caCluster, h *joinedHost) {
			config(servers, "")(c, h)
			h.command = strings.Replace(h.command, " -config=", " -servers=10.9.9.9,10.0.0.2:4647 -config=", 1)
			h.running = h.command
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCACluster(t)
			c.plan.Upgrade.HealthTimeout = 0
			h := c.joins("edge-7", "10.0.0.77", edge7)
			if tt.lost {
				old := newTestCA(t, "prod")
				c.losesServers(h, old)
				c.retires(old)
			}
			tt.change(c, h)
			before := maps.Clone(h.files)
			c.restarted("10.0.0.77")
			res, _, err := c.send()
			if tt.want == "" {
				if err != nil {
					t.Errorf("got %+v, %v", res, err)
				}
				return
			}
			if err == nil || !strings.Contains(res.Machines[0].Detail, tt.want) || !strings.Contains(res.Machines[0].Detail, "nothing was changed there") {
				t.Errorf("got %+v, %v, want %q", res, err, tt.want)
			}
			if !h.unchanged(before) || c.restarted("10.0.0.77") != 0 {
				t.Error("the client was changed")
			}
		})
	}
}

// A key that a run left there when it was cut off is removed without a restart, and the rotation
// goes on meanwhile: the client has its files.
func TestSendCA_ClientWithLeftovers(t *testing.T) {
	c := newCACluster(t)
	h := c.joins("edge-7", "10.0.0.77", edge7)
	c.to(caTrust)
	c.mustSend("new")
	c.restarted("10.0.0.77")
	left := joinedKey + ".norca-0123456789abcdef"
	h.files[left], h.young = []byte("a key"), true
	for range 2 {
		res, out, err := c.send()
		if err == nil || states(res) != "behind" || !strings.Contains(res.Machines[0].Detail, "one can be a private key: "+left) || strings.Contains(out, "are gone") {
			t.Errorf("got %+v, %v", res, err)
		}
	}
	h.young = false
	contains(t, c.mustSend("has"), "The files that an earlier run left there when it was cut off are gone")
	if _, ok := h.file(left); ok {
		t.Error("the key is still there")
	}
	h.files[left] = []byte("a key")
	c.applied()
	c.want(caIssue)
	if n := c.restarted("10.0.0.77"); n != 0 {
		t.Errorf("the agent restarted %d times", n)
	}
}

func TestSendCA_ClientAfterAnImmediateRotation(t *testing.T) {
	c := newCACluster(t)
	h := c.joins("edge-7", "10.0.0.77", edge7)
	c.hurries()
	c.apart["10.0.0.77"] = true
	c.applied()
	c.want("")
	contains(t, c.mustSend("new"), "edge-7 (10.0.0.77) has lost the servers")
	h.wantCAs(t, nodeCAFile, c.now())
	if !c.leads("10.0.0.77") {
		t.Error("the client does not have the servers again")
	}
}

// What the CA file does not explain has another cause, and new files would hide it. A client that
// lost the servers needs the same proof as the others.
func TestSendCA_ClientStaysLost(t *testing.T) {
	for name, tt := range map[string]struct {
		change  func(c *caCluster, h *joinedHost)
		want    string
		changed bool
	}{
		"the old and the new CA": {func(c *caCluster, h *joinedHost) {
			h.files[nodeCAFile] = append(h.files[nodeCAFile], c.now().CertPEM...)
		}, "its CA file does not explain that", false},
		"no leader in the region": {func(c *caCluster, _ *joinedHost) {
			c.down["10.0.0.2"], c.down["10.0.0.3"] = true, true
		}, "no server of the plan names a leader now", false},
		"another cluster after the restart": {func(_ *caCluster, h *joinedHost) {
			h.before = func(cmd string) {
				if strings.Contains(cmd, "systemctl restart norca") {
					h.leader = `"10.9.9.9:4647"`
				}
			}
		}, "10.9.9.9:4647 is no server of its cluster", true},
		"no server after the restart": {func(_ *caCluster, h *joinedHost) { h.alone = true }, "not connected to the servers", true},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCACluster(t)
			c.plan.Upgrade.HealthTimeout = 0
			h := c.joins("edge-7", "10.0.0.77", edge7)
			old := newTestCA(t, "prod")
			c.losesServers(h, old)
			c.retires(old)
			tt.change(c, h)
			before := maps.Clone(h.files)
			res, out, err := c.send()
			if err == nil || states(res) != "failed" || !strings.Contains(res.Machines[0].Detail, tt.want) {
				t.Fatalf("got %+v, %v, want %q", res, err, tt.want)
			}
			if h.unchanged(before) == tt.changed || (len(res.Machines[0].Back) > 0) != tt.changed || strings.Contains(out, "has lost the servers. ") != tt.changed {
				t.Errorf("the client was changed: %t, want %t\n%s", !tt.changed, tt.changed, out)
			}
		})
	}
}

// The servers can know each other by other addresses than the plan.
func TestJoinedAgent_FitsPlan(t *testing.T) {
	a := joinedAgent{servers: []string{"192.0.2.7:4647"}}
	if err := a.fitsPlan(&config.DeploymentPlan{}, []string{"192.0.2.7:4648"}); err != nil {
		t.Errorf("an address that the servers have of each other: %v", err)
	}
	if err := a.fitsPlan(&config.DeploymentPlan{}, []string{"192.0.2.8:4647"}); err == nil {
		t.Error("another address: no error")
	}
}
