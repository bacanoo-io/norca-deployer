// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	"github.com/bacanoo-io/norca-deployer/internal/platform/libvirt"
	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The rules of a run that only reads that no other test holds.

// refusals are the reasons for which an apply would refuse.
func refusals(r *Runner) string {
	var res []string
	for _, n := range r.Notes().Refusals {
		res = append(res, n.Reason)
	}
	return strings.Join(res, "\n")
}

// Every connection is closed at the end of the run, once.
func TestReadOnly_ClosesConnections(t *testing.T) {
	c := newReadCluster(t, twoClientsPlan)
	c.preview(t)
	for host, h := range c.hosts {
		if n := h.closed.Load(); n != 1 {
			t.Errorf("%s: closed %d times", host, n)
		}
	}
}

// The session with a bastion ends with the run too.
func TestReadOnly_ClosesBastions(t *testing.T) {
	node := startNode(t, "n", "node-pw")
	bastion := sshtest.Start(t, sshtest.Options{Password: "bastion-pw", Forward: forwardTo(map[string]*sshtest.Server{"10.9.0.1:22": node})})
	r := bastionRunner(t, nil, bastionPlan(bastion, ", ssh_user: b, ssh_password: bastion-pw, host_key_checking: \"off\"",
		`{host: 10.9.0.1, hostname: s1, connection: {bastion: us-east, ssh_user: u, ssh_password: node-pw, host_key_checking: "off"}}`))
	if err := r.openReadOnly(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.openBastions(r.reading.ctx)
	_, err := r.openConn(&r.plan.Inventory.Masters[0])
	open := bastion.Open()
	r.closeReadOnly()
	if err != nil || open != 1 {
		t.Fatalf("%d sessions with the bastion, %v", open, err)
	}
	for end := time.Now().Add(5 * time.Second); bastion.Open() > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the session with the bastion is open after the run")
		}
	}
}

// A run that only reads does not say that it trusts a new key, of a node or of a
// bastion, because it records none: its notes have the key. An apply says so.
func TestReadOnly_NewHostKeysInSilence(t *testing.T) {
	node := startNode(t, "n", "node-pw")
	bastion := sshtest.Start(t, sshtest.Options{Password: "bastion-pw", Forward: forwardTo(map[string]*sshtest.Server{"10.9.0.1:22": node})})
	plan := bastionPlan(bastion, ", ssh_user: b, ssh_password: bastion-pw, host_key_checking: tofu",
		`{host: 10.9.0.1, hostname: s1, connection: {bastion: us-east, ssh_user: u, ssh_password: node-pw, host_key_checking: tofu}}`)
	r := bastionRunner(t, nil, plan)
	connect := func(ctx context.Context) string {
		return captureFile(t, &os.Stderr, func() {
			r.openBastions(ctx)
			conn, err := r.openConn(&r.plan.Inventory.Masters[0])
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
		})
	}
	if err := r.openReadOnly(t.Context()); err != nil {
		t.Fatal(err)
	}
	said := connect(r.reading.ctx)
	r.closeReadOnly()
	if keys := r.Notes().NewHostKeys; said != "" || len(keys) != 2 {
		t.Errorf("a run that only reads: standard error %q, new keys %+v", said, keys)
	}

	r = bastionRunner(t, nil, plan)
	if said := connect(t.Context()); strings.Count(said, "[TOFU] Trusting host key of ") != 2 {
		t.Errorf("an apply: standard error %q", said)
	}
}

// A node whose login hangs costs the limit, and the others are compared.
func TestPreviewNodes_ConnectHangs(t *testing.T) {
	c := appliedCluster(t, twoClientsPlan)
	setReadLimit(t, 200*time.Millisecond)
	end := make(chan struct{})
	defer close(end)
	r := c.runner()
	connect := r.connect
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
		if n.Host == "10.0.0.2" {
			<-end
		}
		return connect(n)
	}
	type result struct {
		nodes []NodePlan
		err   error
	}
	done := make(chan result, 1)
	go func() {
		nodes, err := r.previewNodes(t.Context())
		done <- result{nodes, err}
	}()
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatal(res.err)
		}
		if n := nodeOf(t, res.nodes, "10.0.0.2"); n.Error != "not reached: connection error: the node gave no answer within 200ms" {
			t.Errorf("error %q", n.Error)
		}
		if n := nodeOf(t, res.nodes, "10.0.0.3"); n.Error != "" {
			t.Errorf("another node: %q", n.Error)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the login holds the run up")
	}
}

// Two nodes that a mistake gave the same address: the second one is checked
// against the new key of the first, as in an apply.
func TestReadOnly_SecondHostKey(t *testing.T) {
	r := NewRunner(loadPlan(t, twoClientsPlan), nil)
	if err := r.openReadOnly(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer r.closeReadOnly()
	login := func() error {
		check, err := r.hostKeys("tofu", "", false).Callback()
		if err != nil {
			t.Fatal(err)
		}
		return check("10.0.0.1:22", &net.TCPAddr{}, sshtest.NewKey(t).PublicKey())
	}
	if err := login(); err != nil {
		t.Fatal(err)
	}
	if err := login(); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Errorf("another key for the same address: %v", err)
	}
	if n := r.Notes().NewHostKeys; len(n) != 1 {
		t.Errorf("new host keys %+v", n)
	}
}

// The downloads say what they do where the runner does.
func TestRunner_OutOfDownloads(t *testing.T) {
	c := newReadCluster(t, twoClientsPlan)
	c.downloads(t)
	var out bytes.Buffer
	r := c.runner()
	r.Out = &out
	var err error
	if printed := captureStdout(t, func() { err = r.Apply(t.Context()) }); err != nil || printed != "" {
		t.Fatalf("%v, on the standard output: %q", err, printed)
	}
	if !strings.Contains(out.String(), "    Downloading ") {
		t.Errorf("no download in:\n%s", out.String())
	}
}

// Each check before the first change of an apply is one of the plan too, and
// refuses there with the same words.
func TestPreviewNodes_Checks(t *testing.T) {
	for name, tt := range map[string]struct {
		plan string
		want string
	}{
		"the facts of the nodes": {
			plan: strings.Replace(twoClientsPlan, "security:", "host_packages:\n  dnf:\n    install: [{name: jq}]\nsecurity:", 1),
			want: "the plan does not fit the nodes (nothing was changed):\n - node [10.0.0.1]: ",
		},
		"the migration addresses": {
			plan: strings.Replace(readOnlyPlan, "migration: {enabled: true}", "migration: {enabled: true, interface: eth9}", 1),
			want: "node [10.0.0.4]: libvirt migration interface eth9 has no IPv4 address (nothing was changed)",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newReadCluster(t, tt.plan)
			r := c.runner()
			if _, err := c.previewWith(t, r); err != nil {
				t.Fatal(err)
			}
			got := refusals(r)
			if !strings.Contains(got, tt.want) {
				t.Errorf("refusals:\n%s\nwant %q", got, tt.want)
			}
			var err error
			captureStdout(t, func() { err = c.runner().Apply(t.Context()) })
			if err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(got, err.Error()) {
				t.Errorf("the apply: %v\nthe plan:\n%s", err, got)
			}
			for host, h := range c.hosts {
				if h.writes > 0 {
					t.Errorf("%s was written", host)
				}
			}
		})
	}
}

// The addresses of an interface template are read before the nodes are prepared,
// so the firewall of a client lets the others in.
func TestApply_InterfaceAddresses(t *testing.T) {
	c := newReadCluster(t, allocMigrateVPNPlan+"tuning: {apply_firewall_rules: true}\n")
	for host, h := range c.hosts {
		answerFirst(h, func(cmd string) (string, error, bool) {
			last := host[strings.LastIndex(host, ".")+1:]
			return "4: wg0    inet 10.8.0." + last + "/24 scope global wg0\n", nil, strings.HasPrefix(cmd, "ip -4 -o addr show")
		})
	}
	c.applyKeep(t)
	rules := string(c.hosts["10.1.0.11"].files[firewall.NFTRulesetPath])
	for _, peer := range []string{"10.8.0.12", "10.8.0.13"} {
		if !strings.Contains(rules, peer) {
			t.Errorf("no rule for %s in:\n%s", peer, rules)
		}
	}
}

// Another CA than that of the nodes is the reason to stop, before a certificate
// that nobody can issue: that one is due only because of the wrong CA.
func TestChecks_ClusterCAFirst(t *testing.T) {
	c := appliedCluster(t, twoClientsPlan)
	caCert, caKey, _ := caPaths(c.plan)
	other := newReadCluster(t, twoClientsPlan)
	other.apply(t)
	otherCert, _, _ := caPaths(other.plan)
	data, err := os.ReadFile(otherCert)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.WriteFile(caCert, data, 0o600), os.Remove(caKey)); err != nil {
		t.Fatal(err)
	}
	r := c.runner()
	if _, err := c.previewWith(t, r); err != nil {
		t.Fatal(err)
	}
	n := r.Notes().Refusals
	if len(n) != 2 || !strings.Contains(n[0].Reason, " holds ") || !strings.Contains(n[1].Reason, errNoCAKey.Error()) {
		t.Errorf("refusals %q", n)
	}
	captureStdout(t, func() { err = c.runner().Apply(t.Context()) })
	if err == nil || errors.Is(err, errNoCAKey) || len(n) == 0 || err.Error() != n[0].Reason {
		t.Errorf("the apply: %v", err)
	}
}

// The files that the agent reads when it starts are a reason of their own, as the
// configuration names only their paths.
func TestPreviewNodes_RestartForFiles(t *testing.T) {
	admission, _, ca, _ := admissionFixture(t, false)
	signing, _ := backupSigningFixture(t, nil)
	for _, tt := range []struct {
		plan             *config.DeploymentPlan
		file, node, text string
		reason           string
	}{
		{admission, "certs/policy-ca.pem", "admission-policy-ca.pem", string(ca.CertPEM) + string(ca.CertPEM), "the files of the admission webhooks change"},
		{signing, "keys/backup.pem", backupSigningKeyFile, pkcs8PEM(t, ecKey(t)), "the key that signs the backups changes"},
	} {
		t.Run(tt.file, func(t *testing.T) {
			c := readClusterOf(t, tt.plan)
			c.apply(t)
			if err := os.WriteFile(filepath.Join(tt.plan.BaseDir(), tt.file), []byte(tt.text), 0o600); err != nil {
				t.Fatal(err)
			}
			n := nodeOf(t, c.preview(t), "10.0.0.1")
			got := counted(n)
			if n.Error != "" || !n.Restart || n.Reason != tt.reason || len(got) != 1 || !strings.HasSuffix(got[0], "/"+tt.node) {
				t.Errorf("restart %t for %q, changes %q, error %q", n.Restart, n.Reason, got, n.Error)
			}
		})
	}
}

// The files of a CA that no apply made yet say so.
func TestPreviewNodes_FirstCA(t *testing.T) {
	c := newReadCluster(t, readOnlyPlan)
	details := map[string]string{}
	for _, ch := range nodeOf(t, c.preview(t), "10.0.0.4").Changes {
		details[ch.What] = ch.Detail
	}
	for _, p := range append([]string{"/etc/norca.d/tls/ca.pem"}, libvirt.CACopyPaths()...) {
		if details[p] != "made by the first apply" {
			t.Errorf("%s: %q", p, details[p])
		}
	}
}

// A node that answered the login and not the probe was reached.
func TestPreviewNodes_ProbeFails(t *testing.T) {
	c := appliedCluster(t, twoClientsPlan)
	c.hosts["10.0.0.2"].fail = "/etc/os-release"
	if n := nodeOf(t, c.preview(t), "10.0.0.2"); !strings.HasPrefix(n.Error, "not compared: ") {
		t.Errorf("error %q", n.Error)
	}
}

// What a change says beside its path.
func TestPlanChange_Words(t *testing.T) {
	r := NewRunner(loadPlan(t, twoClientsPlan), nil)
	tg := &target{node: &r.plan.Inventory.Masters[0]}
	for _, tt := range []struct {
		change connector.NodeChange
		want   PlanChange
	}{
		{connector.NodeChange{Kind: connector.ChangeMode, What: "/etc/x", BeforeMode: 0o644, AfterMode: 0o600},
			PlanChange{Kind: "mode", What: "/etc/x", Detail: "mode 0644 becomes 0600"}},
		{connector.NodeChange{Kind: connector.ChangeRun, What: "firewall rules", DependsOn: "package nftables 1.0.6 is installed"},
			PlanChange{Kind: "run", What: "firewall rules", DependsOn: "package nftables 1.0.6 is installed"}},
	} {
		if got := r.planChange(tg, tt.change, r.redactor()); fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", tt.want) {
			t.Errorf("got %+v, want %+v", got, tt.want)
		}
	}
}

// A file of the plan that cannot be read is the error of the command. It is no
// refusal: nothing was compared.
func TestPreviewNodes_LocalFileMissing(t *testing.T) {
	c := newReadCluster(t, twoClientsPlan+"consul: {token_file: consul.token}\n")
	r := c.runner()
	nodes, err := c.previewWith(t, r)
	if err == nil || !strings.Contains(err.Error(), "consul.token not found") || len(nodes) != 0 || len(r.Notes().Refusals) != 0 {
		t.Errorf("%d nodes, refusals %q, error %v", len(nodes), refusals(r), err)
	}
	for host, h := range c.hosts {
		if len(h.cmds) > 0 {
			t.Errorf("%s was asked", host)
		}
	}
}

// The nodes are connected side by side, so their keys come in any order.
func TestNotes_HostKeysInOrder(t *testing.T) {
	r := newReadCluster(t, twoClientsPlan).runner()
	r.reading = &reading{}
	for _, host := range []string{"10.0.0.3:22", "10.0.0.1:22", "10.0.0.2:22"} {
		r.reading.newHostKey(host, "SHA256:"+host)
	}
	want := []NewHostKey{{"10.0.0.1:22", "SHA256:10.0.0.1:22"}, {"10.0.0.2:22", "SHA256:10.0.0.2:22"}, {"10.0.0.3:22", "SHA256:10.0.0.3:22"}}
	if got := r.Notes().NewHostKeys; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A warning that many nodes have is one line, with their number and the first of them in
// the order of the plan.
func TestNotes_WarningsOfManyNodes(t *testing.T) {
	c := newReadCluster(t, twoClientsPlan+"    - {host: 10.0.0.4, hostname: c3}\n  decommission:\n    - {host: 10.0.0.5, hostname: old, role: client, connection: {ssh_user: root}}\n")
	r := c.runner()
	r.decom = []*config.DecommissionNode{&c.plan.Inventory.Decommission[0]}
	r.reading = &reading{}
	for _, line := range []string{
		"[10.0.0.5] everybody", "[10.0.0.3] some", "[10.0.0.4] everybody", "[10.0.0.3] everybody", "[10.0.0.1] everybody", "[10.0.0.2] everybody", "[10.0.0.2] everybody",
		"[10.0.0.4] one", "no node", "no node", "[10.0.0.2] some", "[elsewhere] some", "[10.0.0.1]",
	} {
		fmt.Fprintf(r.reading, "    [WARN] %s\n", line)
	}
	want := []string{"everybody (5 nodes: s1, c1, c2 and 2 more)", "some (2 nodes: c1, c2)", "[10.0.0.4] one", "no node", "[elsewhere] some", "[10.0.0.1]"}
	if got := r.Notes().Warnings; !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
