// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const agreeLibvirtPlan = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
security: {tls_enabled: true, gossip_encryption_key: AUTO_GENERATE}
tuning: {apply_sysctl: true, apply_firewall_rules: true}
libvirt:
  migration: {enabled: true}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1}
  clients:
    - {host: 10.0.0.4, hostname: vm-01, cluster_address: 10.1.0.4}
    - {host: 10.0.0.5, hostname: vm-02, cluster_address: 10.1.0.5}
`

// planChanges are changes of a plan, one after the other on the same cluster. What an
// apply leaves alone from then on is nothing to do on any node.
var planChanges = []struct {
	name    string
	do      func(p *config.DeploymentPlan)
	nothing bool
}{
	{name: "new cluster", do: func(*config.DeploymentPlan) {}},
	{name: "meta", do: func(p *config.DeploymentPlan) {
		for i := range p.Inventory.Clients {
			n := &p.Inventory.Clients[i]
			if n.ClientSettings == nil {
				n.ClientSettings = &config.ClientSettings{}
			}
			n.ClientSettings.Meta = map[string]string{"rack": "r1"}
		}
	}},
	{name: "spiffe", do: func(p *config.DeploymentPlan) {
		p.Security.PKI = &config.PKIConfig{SPIFFE: &config.SPIFFEConfig{Enabled: true, TrustDomain: "prod.example"}}
	}},
	{name: "verify https", do: func(p *config.DeploymentPlan) { p.Security.VerifyHTTPSClient = true }},
	{name: "no server hostname", do: func(p *config.DeploymentPlan) { p.Security.VerifyServerHostname = new(false) }},
	{name: "firewall off", do: func(p *config.DeploymentPlan) { p.Tuning.ApplyFirewallRules = false }, nothing: true},
	{name: "firewall on", do: func(p *config.DeploymentPlan) { p.Tuning.ApplyFirewallRules = true }},
	{name: "sysctl off", do: func(p *config.DeploymentPlan) { p.Tuning.ApplySysctl = false }, nothing: true},
	{name: "file limit", do: func(p *config.DeploymentPlan) { p.Tuning.FileDescriptorLimit = 200000 }},
	{name: "logrotate", do: func(p *config.DeploymentPlan) { p.Tuning.SetupLogrotate = !p.Tuning.SetupLogrotate }},
	{name: "libvirt migration off", do: func(p *config.DeploymentPlan) {
		if p.Libvirt != nil {
			p.Libvirt.Migration = nil
		}
	}},
	{name: "libvirt off", do: func(p *config.DeploymentPlan) { p.Libvirt = nil }, nothing: true},
	{name: "cni off", do: func(p *config.DeploymentPlan) {
		if p.CNI != nil {
			p.CNI.Install = new(false)
		}
	}, nothing: true},
	{name: "gossip off", do: func(p *config.DeploymentPlan) { p.Security.GossipEncryptionKey = "" }},
	{name: "tls off", do: func(p *config.DeploymentPlan) {
		p.Security.TLSEnabled, p.Security.VerifyHTTPSClient = false, false
	}},
}

// What a plan tells of a cluster that is there is what the apply then does, and after it
// nothing is left: for one change of the plan after the other, on each family.
func TestPreview_AgreesWithChanges(t *testing.T) {
	ran, tells := 0, map[string]bool{}
	families := []struct{ name, plan, probe string }{
		{"debian", agreePlan(machinePlan(officialRelease, joinMachine)), debianProbe},
		{"rhel", agreePlan(rhelMachinePlan()), rhelProbe},
		{"alpine", agreePlan(alpineMachinePlan()), alpineProbe},
		{"windows", windowsClientPlan, debianProbe},
		{"libvirt", agreeLibvirtPlan, debianProbe},
	}
	for _, tt := range families {
		t.Run(tt.name, func(t *testing.T) {
			c := newReadCluster(t, tt.plan)
			for _, h := range c.hosts {
				h.probe = tt.probe
				agreeHost(h)
				libvirtHost(h)
			}
			for _, change := range planChanges {
				t.Run(change.name, func(t *testing.T) {
					ran++
					change.do(c.plan)
					before, asked := map[string]hostState{}, map[string][]string{}
					for host, h := range c.hosts {
						h.cmds, h.writes = nil, 0
						before[host] = h.state()
					}
					first := c.preview(t)
					for host, h := range c.hosts {
						asked[host], h.cmds = h.cmds, nil
					}
					c.applyKeep(t)
					for _, n := range first {
						if n.Error != "" {
							t.Errorf("%s: %s", n.Host, n.Error)
						}
						agreesPaths(t, n, before[n.Host], asked[n.Host], c.hosts[n.Host])
						if len(counted(n)) > 0 {
							tells[change.name] = true
						}
					}
					for _, h := range c.hosts {
						h.fresh, h.writes = false, 0
					}
					for _, n := range c.preview(t) {
						if got := counted(n); len(got) != 0 || n.Restart || n.Error != "" {
							t.Errorf("%s after the apply: %q, restart %t (%s), error %q", n.Host, got, n.Restart, n.Reason, n.Error)
						}
					}
				})
			}
		})
	}
	for _, change := range planChanges {
		if ran == len(families)*len(planChanges) && tells[change.name] == change.nothing {
			t.Errorf("%q: a family has something to do: %t", change.name, !change.nothing)
		}
	}
}

// libvirtHost answers for libvirt as a VM host with systemd does: which files are there,
// the modes of the keys, and the socket of the TLS listener.
func libvirtHost(h *previewHost) {
	var listens atomic.Bool
	answerFirst(h, func(cmd string) (string, error, bool) {
		var b strings.Builder
		const tls = "'libvirtd-tls.socket'"
		switch {
		case strings.HasPrefix(cmd, "# find: "), strings.HasPrefix(cmd, "# remove: "):
			for _, m := range quotedRe.FindAllStringSubmatch(cmd, -1) {
				if _, ok := h.file(m[1]); !ok {
					continue
				}
				if strings.HasPrefix(cmd, "# find: ") {
					b.WriteString("norca-found " + m[1] + "\n")
					continue
				}
				h.remove(m[1])
				b.WriteString("norca-removed " + m[1] + "\n")
			}
		case strings.HasPrefix(cmd, "stat -c '%n %G %a' '/etc/pki/"):
			for _, p := range libvirtHostKeyCopies {
				mode := " root 600\n"
				if strings.HasPrefix(p, "/etc/pki/qemu") {
					mode = " libvirt-qemu 640\n"
				}
				b.WriteString(p + mode)
			}
		case strings.HasPrefix(cmd, "systemctl is-active --quiet "+tls):
			if listens.Load() {
				b.WriteString("active\n")
			}
		case strings.Contains(cmd, "systemctl start "+tls):
			listens.Store(true)
		default:
			return "", nil, false
		}
		h.record(cmd)
		return b.String(), nil, true
	})
}

// breaker breaks the connection to a host before an operation, counted from 1. All that
// come later fail too. With 0 it breaks nothing, and notes what the host had before each.
type breaker struct {
	at int
	// lost: the operation runs on the host, and only its answer is lost.
	lost bool

	mu     sync.Mutex
	n      int
	last   string // the first operation that failed
	states []string
}

func (b *breaker) before(h *previewHost, operation string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.n++
	if b.at == 0 {
		b.states = append(b.states, hostPrint(h))
	}
	if b.at == 0 || b.n < b.at {
		return nil
	}
	b.last = cmp.Or(b.last, operation)
	return errors.New("connection lost")
}

// after is before for a connection that breaks: do is the operation, which runs all the
// same if only its answer is lost.
func (b *breaker) after(h *previewHost, operation string, do func()) error {
	err := b.before(h, operation)
	b.mu.Lock()
	runs := err != nil && b.lost && b.n == b.at
	b.mu.Unlock()
	if runs {
		do()
	}
	return err
}

// hostPrint differs after each operation that changes something on the host.
func hostPrint(h *previewHost) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	d := sha256.New()
	for _, p := range slices.Sorted(maps.Keys(h.files)) {
		fmt.Fprintf(d, "%q %q\n", p, h.files[p])
	}
	fmt.Fprintf(d, "%q %q\n", slices.Sorted(maps.Keys(h.dirs)), h.table)
	for _, cmd := range h.cmds {
		if slices.ContainsFunc(applyCommands, func(k applyCommand) bool { return k.what != "" && k.re.MatchString(cmd) }) {
			fmt.Fprintf(d, "%q\n", cmd)
		}
	}
	return hex.EncodeToString(d.Sum(nil))
}

type breakingConn struct {
	*previewHost
	b *breaker
}

func (c breakingConn) ExecuteCommand(cmd string) (string, error) {
	if err := c.b.after(c.previewHost, cmd, func() { _, _ = c.previewHost.ExecuteCommand(cmd) }); err != nil {
		return "", err
	}
	return c.previewHost.ExecuteCommand(cmd)
}

func (c breakingConn) ReadFile(p string) ([]byte, error) {
	if err := c.b.before(c.previewHost, "read "+p); err != nil {
		return nil, err
	}
	return c.previewHost.ReadFile(p)
}

func (c breakingConn) FileExists(p string) (bool, error) {
	if err := c.b.before(c.previewHost, "look for "+p); err != nil {
		return false, err
	}
	return c.previewHost.FileExists(p)
}

func (c breakingConn) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	if err := c.b.after(c.previewHost, "write "+dest, func() { _ = c.previewHost.CopyFile(src, dest, mode) }); err != nil {
		return err
	}
	return c.previewHost.CopyFile(src, dest, mode)
}

func (c breakingConn) MkdirAll(p string, mode os.FileMode) error {
	if err := c.b.before(c.previewHost, "make "+p); err != nil {
		return err
	}
	return c.previewHost.MkdirAll(p, mode)
}

// After an apply whose connection to a client broke, a plan tells what the next apply does
// there, which then leaves nothing: for a break at each operation that changes something,
// on a new client and on one that an apply set up.
func TestPreview_AgreesAfterABreak(t *testing.T) {
	const client = "10.0.0.4"
	old := healthPollInterval
	healthPollInterval = time.Millisecond
	t.Cleanup(func() { healthPollInterval = old })
	start := func(t *testing.T, isNew bool) *readCluster {
		c := newReadCluster(t, agreePlan(machinePlan(officialRelease, joinMachine)))
		c.plan.Upgrade.HealthTimeout = 0 // nobody waits for the answers after a break
		for _, h := range c.hosts {
			agreeHost(h)
		}
		if !isNew {
			c.apply(t)
			c.plan.Inventory.Clients[0].ClientSettings.Meta = map[string]string{"rack": "r1"}
			c.plan.Security.PKI = &config.PKIConfig{SPIFFE: &config.SPIFFEConfig{Enabled: true, TrustDomain: "prod.example"}}
			c.plan.Tuning.FileDescriptorLimit = 200000
			c.plan.Tuning.OpenEphemeralPorts = true
		}
		return c
	}
	apply := func(t *testing.T, c *readCluster, b *breaker) error {
		r := c.runner()
		connect := r.connect
		r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
			if n.Host == client {
				return breakingConn{c.hosts[client], b}, nil
			}
			return connect(n)
		}
		var err error
		captureStdout(t, func() { err = r.Apply(t.Context()) })
		return err
	}
	for name, isNew := range map[string]bool{"a new client": true, "a changed client": false} {
		t.Run(name, func(t *testing.T) {
			whole := &breaker{}
			if err := apply(t, start(t, isNew), whole); err != nil {
				t.Fatal(err)
			}
			breaks, restarts := 0, 0
			for i, print := range whole.states {
				if i > 0 && print == whole.states[i-1] {
					continue // the host has the same as at the break before
				}
				breaks++
				c, b := start(t, isNew), &breaker{at: i + 1}
				h := c.hosts[client]
				if err := apply(t, c, b); err == nil || b.last == "" {
					t.Fatalf("no break at operation %d: %v", i+1, err)
				}
				at := fmt.Sprintf("a break before %.80q", b.last)
				if _, ok := h.files["/usr/local/bin/norca"]; ok {
					h.fresh = false // its steps are done
				}
				h.cmds, h.writes = nil, 0
				for _, other := range c.hosts {
					other.writes = 0
				}
				before := h.state()
				n := nodeOf(t, c.preview(t), client)
				asked := h.cmds
				h.cmds = nil
				c.applyKeep(t)
				if n.Error != "" {
					t.Errorf("%s: %s", at, n.Error)
				}
				agreesPaths(t, n, before, asked, h)
				if n.Restart {
					restarts++
				}
				for _, h := range c.hosts {
					h.fresh, h.writes = false, 0
				}
				for _, n := range c.preview(t) {
					if got := counted(n); len(got) != 0 || n.Restart || n.Error != "" {
						t.Errorf("%s, %s after the whole apply: %q, restart %t (%s), error %q", at, n.Host, got, n.Restart, n.Reason, n.Error)
					}
				}
				if t.Failed() {
					t.Fatal(at)
				}
			}
			if breaks < 10 || restarts < 10 {
				t.Errorf("only %d breaks in %d operations, %d with a restart", breaks, len(whole.states), restarts)
			}
		})
	}
}
