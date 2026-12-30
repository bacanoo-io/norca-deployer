// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const caPlanEU = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
security: {tls_enabled: true}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1}
    - {host: 10.0.0.2, hostname: s2}
    - {host: 10.0.0.3, hostname: s3}
  clients:
    - {host: 10.0.0.11, hostname: c1}
    - {host: 10.0.0.12, hostname: c2}
`

const caPlanUS = `
metadata: {name: prod, region: us}
release: {version: v0.2.0}
security: {tls_enabled: true}
inventory:
  masters:
    - {host: 10.1.0.1, hostname: u1}
  clients:
    - {host: 10.1.0.11, hostname: d1}
`

// caCluster is a region whose agents run with the CAs and the certificate that they had at their
// last start. A server is healthy when it reaches more than half of the servers, so an order of
// steps that cuts the cluster is an error of the test.
type caCluster struct {
	*readCluster
	t     *testing.T
	vault *crypto.Vault

	mu     sync.Mutex
	agents map[string]*caAgent
	// apart are nodes that may have no connection to the others.
	apart map[string]bool
	// down are hosts that nobody reaches.
	down map[string]bool
	// sealed are servers whose shares nobody entered. seals says that a restart seals a server.
	sealed map[string]bool
	seals  bool
	// kill, when set, ends the run before a change.
	kill *killer
	// starts are the hosts whose agents started, in this order.
	starts []string
	// machines are those outside the plan. Their agents are in agents, by their name.
	machines *fakeMachines
	// flags, when set, gives the next runs their flags.
	flags func(*Runner)
	// loads, by host, says which CA file and certificate an agent loads that is no node of the plan.
	loads map[string]func() (ca, cert string)
	// follows: the machines of node scaling follow the Variable between two runs.
	follows bool
}

type caAgent struct {
	trusted []*x509.Certificate
	cert    *x509.Certificate
}

func (a *caAgent) trusts(b *caAgent) bool {
	return slices.ContainsFunc(a.trusted, func(ca *x509.Certificate) bool { return b.cert.CheckSignatureFrom(ca) == nil })
}

func caClusterOf(t *testing.T, plan *config.DeploymentPlan) *caCluster {
	t.Helper()
	c := &caCluster{readCluster: readClusterOf(t, plan), t: t, agents: map[string]*caAgent{}, apart: map[string]bool{},
		down: map[string]bool{}, sealed: map[string]bool{}, machines: newFakeMachines()}
	for host := range c.hosts {
		c.answers(host)
	}
	return c
}

func (c *caCluster) answers(host string) {
	h := c.hosts[host]
	h.answer = func(cmd string) (string, error, bool) { return c.answer(host, h, cmd) }
}

// newCACluster is a region that an apply set up.
func newCACluster(t *testing.T) *caCluster {
	t.Helper()
	c := caClusterOf(t, loadPlan(t, caPlanEU))
	c.applied()
	return c
}

// beside is another region in the same directory.
func (c *caCluster) beside(text string) *caCluster {
	c.t.Helper()
	path := filepath.Join(c.plan.BaseDir(), "other.yaml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		c.t.Fatal(err)
	}
	res := caClusterOf(c.t, loadPlanFile(c.t, path))
	res.vault = c.vault
	res.applied()
	return res
}

// addNode puts a new client into the plan, on a new machine.
func (c *caCluster) addNode(host, name string) {
	c.addClient(host, name)
	h := newPreviewHost(c.plan, "amd64", debianProbe)
	h.fresh = true
	c.hosts[host] = h
	c.answers(host)
}

func (c *caCluster) isServer(host string) bool {
	return slices.ContainsFunc(c.plan.Inventory.Masters, func(n config.NodeConfig) bool { return n.Host == host })
}

func (c *caCluster) answer(host string, h *previewHost, cmd string) (string, error, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	agent := c.agents[host]
	switch {
	case strings.Contains(cmd, "systemctl restart norca"):
		c.start(host, h)
	case strings.HasPrefix(cmd, "systemctl is-active --quiet norca") && agent == nil:
		return "", errors.New("exit status 3"), true
	case strings.Contains(cmd, "'operator' 'api'") && agent == nil:
		return "connection refused", errors.New("exit status 1"), true
	case strings.Contains(cmd, "/v1/status/leader"):
		if !c.leads(host) {
			return answer200 + `""`, nil, true
		}
	case strings.Contains(cmd, "/v1/status/peers"):
		return answer200 + `["` + strings.Repeat(`x","`, len(c.plan.Inventory.Masters)-1) + `x"]`, nil, true
	case strings.Contains(cmd, raftConfigurationPath):
		if !c.leads(host) {
			return "< HTTP/1.1 500 Internal Server Error\nNo cluster leader", nil, true
		}
		return allVote(c.plan), nil, true
	case strings.Contains(cmd, sealPath):
		return answer200 + fmt.Sprintf(`{"Servers":[{"Sealed":%t,"Initialized":true}]}`, c.sealed[host]), nil, true
	}
	if strings.Contains(cmd, "'operator' 'api'") { // the command removes its private files itself
		defer func() {
			h.remove(callFile(cmd, "env"))
			h.remove(callFile(cmd, "body"))
		}()
	}
	if out, err, ok := c.machines.answer(cmd, func() []byte { data, _ := h.file(callFile(cmd, "body")); return data }); ok {
		return out, err, ok
	}
	return healthyAgent(cmd)
}

// started says whether an agent started in this run.
func (c *caCluster) started() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.starts) > 0
}

// start starts the agent of a host with the files that are there. The caller has mu.
func (c *caCluster) start(host string, h *previewHost) {
	name := "client.pem"
	if c.isServer(host) {
		name = "server.pem"
	}
	caFile, certFile := nodeCAFile, strings.Replace(nodeCAFile, "ca.pem", name, 1)
	if loads := c.loads[host]; loads != nil {
		caFile, certFile = loads()
	}
	trusted, _ := h.file(caFile)
	data, _ := h.file(certFile)
	cert, err := parseCertificatePEM(data)
	if err != nil {
		c.t.Errorf("%s starts without a certificate: %v", host, err)
		return
	}
	c.agents[host] = &caAgent{trusted: pemCertificates(trusted), cert: cert}
	c.starts = append(c.starts, host)
	delete(c.apart, host)
	if c.isServer(host) && c.seals {
		c.sealed[host] = true
	}
	c.connected(host)
}

// connected checks that all agents trust each other after a start. The caller has mu.
func (c *caCluster) connected(host string) {
	for a, x := range c.agents {
		for b, y := range c.agents {
			if a != b && !c.apart[a] && !c.apart[b] && !x.trusts(y) {
				c.t.Errorf("after the start of %s: %s does not trust %s", host, a, b)
			}
		}
	}
}

// leads says whether a server has a connection to more than half of the servers.
func (c *caCluster) leads(host string) bool {
	n, me := 0, c.agents[host]
	for _, m := range c.plan.Inventory.Masters {
		if o := c.agents[m.Host]; o != nil && !c.down[m.Host] && me.trusts(o) && o.trusts(me) {
			n++
		}
	}
	return 2*n > len(c.plan.Inventory.Masters)
}

// killer ends a run: it lets left changes happen, on the nodes and on the disk of the deployer.
// Without all, only the starts of agents and the changes of the rotation count.
type killer struct {
	all   bool
	abort context.CancelFunc // what waits then ends too

	mu   sync.Mutex
	left int
	over bool
}

func (k *killer) stop(counts bool) error {
	if k == nil {
		return nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if counts || k.all {
		k.left--
	}
	if k.left < 0 {
		k.over = true
		k.abort()
		return errStopped
	}
	return nil
}

// killedConn is the connection of a run that ends. Its commands do nothing then.
type killedConn struct {
	connector.Connector

	kill *killer
}

func (c killedConn) ended() bool {
	if c.kill == nil {
		return false
	}
	c.kill.mu.Lock()
	defer c.kill.mu.Unlock()
	return c.kill.over
}

func (c killedConn) ExecuteCommand(cmd string) (string, error) {
	if c.ended() {
		return "", errStopped
	}
	if changing.MatchString("$ " + cmd) {
		if err := c.kill.stop(strings.Contains(cmd, "systemctl restart norca")); err != nil {
			return "", err
		}
	}
	return c.Connector.ExecuteCommand(cmd)
}

func (c killedConn) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	if err := c.kill.stop(false); err != nil {
		return err
	}
	return c.Connector.CopyFile(src, dest, mode)
}

func (c killedConn) ReadFile(path string) ([]byte, error) {
	if c.ended() {
		return nil, errStopped
	}
	return c.Connector.ReadFile(path)
}

func (c killedConn) FileExists(path string) (bool, error) {
	if c.ended() {
		return false, errStopped
	}
	return c.Connector.FileExists(path)
}

// killedDisk is the disk of a run that ends.
type killedDisk struct {
	caDisk

	kill *killer
}

func (d killedDisk) write(path string, data []byte, perm os.FileMode) error {
	if err := d.kill.stop(true); err != nil {
		return err
	}
	return d.caDisk.write(path, data, perm)
}

func (d killedDisk) writeKey(path string, key []byte) error {
	if err := d.kill.stop(true); err != nil {
		return err
	}
	return d.caDisk.writeKey(path, key)
}

func (d killedDisk) rename(from, to string) error {
	if err := d.kill.stop(true); err != nil {
		return err
	}
	return d.caDisk.rename(from, to)
}

func (d killedDisk) remove(path string) error {
	if err := d.kill.stop(true); err != nil {
		return err
	}
	return d.caDisk.remove(path)
}

// newRun is a runner of the region with what it prints.
func (c *caCluster) newRun() (*Runner, *strings.Builder) {
	r, out := NewRunner(c.plan, c.vault), &strings.Builder{}
	r.Out = out
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.down[n.Host] {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("no route to host")}
		}
		return killedConn{c.hosts[n.Host], c.kill}, nil
	}
	if c.kill != nil {
		r.caDisk = killedDisk{localCADisk{state.New(c.plan, c.vault)}, c.kill}
		r.Abort, c.kill.abort = context.WithCancel(c.t.Context())
	}
	return r, out
}

// run is an apply. It returns what the apply printed.
func (c *caCluster) run(limit ...string) (string, error) { return c.runUntil(c.t.Context(), limit...) }

func (c *caCluster) runUntil(ctx context.Context, limit ...string) (string, error) {
	c.mu.Lock()
	c.starts = nil
	c.mu.Unlock()
	r, out := c.newRun()
	r.AcceptRelease = true
	if len(limit) > 0 {
		r.Selection = selected(c.t, c.plan, limit...)
	}
	if c.flags != nil {
		c.flags(r)
	}
	err := r.Apply(ctx)
	if c.follows {
		c.operate()
	}
	return out.String(), err
}

// scalingCluster is a region with node scaling. Its operator made a machine, and one with
// norca-join.
func scalingCluster(t *testing.T) *caCluster {
	t.Helper()
	c := newCACluster(t)
	if _, err := IssueNodeCA(c.plan, NodeCAOptions{Vault: c.vault}); err != nil {
		t.Fatal(err)
	}
	c.plan.NodeScaling = &config.NodeScalingConfig{Enabled: true}
	c.applied()
	c.machines.list = []*fakeMachine{scaledAt("scaled", c.machines.now), joinedAt("joined", c.machines.now, time.Time{}, c.machines.now)}
	c.operate()
	return c
}

// operate is the operator of node scaling, an hour later: a new machine in place of the one with
// the CAs of an older Variable, and a new certificate for the one with norca-join.
func (c *caCluster) operate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	f := c.machines
	f.now = f.now.Add(time.Hour)
	cert, err := parseCertificatePEM([]byte(f.bootstrap["node_ca"]))
	if err != nil {
		c.t.Error(err)
		return
	}
	now := f.now.Format(time.RFC3339)
	for _, m := range f.list {
		// The certificate of the machine comes with the node CA, so the nodes trust it as that.
		c.agents[m.Name] = &caAgent{trusted: pemCertificates([]byte(f.bootstrap["ca"])), cert: cert}
		if m.record != nil {
			m.record["renewed"], m.changed = now, f.now
		} else {
			m.ID, m.meta["norca.created_at"] = "id-"+m.Name+"-"+now, now
		}
		c.connected(m.Name)
	}
}

func (c *caCluster) applied(limit ...string) string {
	c.t.Helper()
	out, err := c.run(limit...)
	if err != nil {
		c.t.Fatalf("apply: %v\n%s", err, out)
	}
	for host, h := range c.hosts {
		if c.agents[host] != nil {
			h.fresh = false
		}
	}
	return out
}

// confirming applies with --ca-rotation-confirm.
func (c *caCluster) confirming(step caStep) string {
	c.t.Helper()
	c.flags = func(r *Runner) { r.ConfirmCAStep = string(step) }
	defer func() { c.flags = nil }()
	return c.applied()
}

// copies gives a machine outside the plan the files that a client of the plan has.
func (c *caCluster) copies(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	agent := *c.agents["10.0.0.11"]
	c.agents[name] = &agent
}

func (c *caCluster) rotate(o RotateCAOptions) {
	c.t.Helper()
	r, _ := c.newRun()
	if _, err := r.RotateCA(c.t.Context(), o, time.Now(), func([]string, string) bool { return o.Yes }); err != nil {
		c.t.Fatal(err)
	}
}

// cancel gives the rotation up. The command must not ask when the nodes answer and the directory
// has one region.
func (c *caCluster) cancel() {
	c.t.Helper()
	r, _ := c.newRun()
	regions, err := newCARotationFiles(c.plan, state.OpenReadOnly(c.plan, c.vault), true).regionNames()
	if err != nil {
		c.t.Fatal(err)
	}
	if _, err := r.CancelCARotation(c.t.Context(), func(found []string, question string) bool {
		if len(regions) == 1 && question != "" {
			c.t.Errorf("it asks, and found %q", found)
		}
		return true
	}); err != nil {
		c.t.Fatal(err)
	}
}

// step is the step on the disk, "" without a rotation.
func (c *caCluster) step() caStep {
	c.t.Helper()
	rot, err := newCARotationFiles(c.plan, state.OpenReadOnly(c.plan, c.vault), true).readEnded()
	if err != nil {
		c.t.Fatal(err)
	}
	if rot == nil {
		return ""
	}
	return rot.Step
}

// want checks the step on the disk.
func (c *caCluster) want(step caStep) {
	c.t.Helper()
	if got := c.step(); got != step {
		c.t.Fatalf("the step is %q, want %q", got, step)
	}
}

// to brings the region to a step by its applies.
func (c *caCluster) to(step caStep) {
	c.t.Helper()
	if c.step() == "" {
		c.rotate(RotateCAOptions{})
	}
	for range 4 {
		if c.step() == step {
			return
		}
		c.applied()
	}
	c.want(step)
}

// caFiles are the CA files of the nodes.
func (c *caCluster) caFiles() map[string]string {
	res := map[string]string{}
	for host, h := range c.hosts {
		data, _ := h.file(nodeCAFile)
		res[host] = string(data)
	}
	return res
}

// allHave checks that every node runs with one CA file.
func (c *caCluster) allHave(what string, pem ...[]byte) {
	c.t.Helper()
	want := string(slices.Concat(pem...))
	for host, got := range c.caFiles() {
		c.mu.Lock()
		agent := c.agents[host]
		c.mu.Unlock()
		if got != want {
			c.t.Errorf("%s: %s has another CA file", what, host)
		} else if agent == nil || !slices.EqualFunc(agent.trusted, pemCertificates([]byte(got)), (*x509.Certificate).Equal) {
			c.t.Errorf("%s: the agent of %s does not run with its CA file", what, host)
		}
	}
}

// saved is what a machine has on its disk, for a restore of it. Its agent runs with that again.
func (c *caCluster) saved(host string) (restore func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	h := c.hosts[host]
	h.mu.Lock()
	defer h.mu.Unlock()
	files, agent := maps.Clone(h.files), c.agents[host]
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		h.mu.Lock()
		defer h.mu.Unlock()
		h.files = maps.Clone(files)
		c.agents[host], c.apart[host] = agent, true
	}
}

// contains checks a text of the program.
func contains(t *testing.T, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("%s\nwants %q", text, w)
		}
	}
}
