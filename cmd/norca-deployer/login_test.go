// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
	"github.com/bacanoo-io/norca-deployer/internal/tree"
)

// The commands say why a login with the agent or a certificate cannot work, and warn about a
// certificate that ends soon. Before the first connection it is the error of a plan and of an
// apply. A status says it at the node, which it does not connect, and shows the others.
func TestCommands_AgentAndCertificate(t *testing.T) {
	for command, c := range map[string]*fakeCluster{"plan": appliedPlan(t, 1), "status": newStatusCluster(t, 1).fakeCluster} {
		t.Run(command, func(t *testing.T) {
			ca, key := sshtest.NewKey(t), sshtest.NewPrivateKey(t)
			certificate := func(end time.Time) {
				c.write("cert.pub", sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, sshtest.PublicKeyOf(t, key), "root", sshtest.ValidFor(time.Now().Add(-time.Hour), end))))
			}
			c.write("key", key)
			c.changePlan("ssh_password: fake-login", "ssh_password: fake-login, ssh_key_path: key, ssh_certificate_path: cert.pub")
			connections := func(name string) int32 { return c.nodes[name].Accepted.Load() }
			soon, ended := time.Now().Add(5*time.Minute), time.Now().Add(-time.Minute)

			certificate(soon)
			for _, args := range [][]string{nil, {"-o", "json"}} {
				code, stdout, stderr := c.read(command, args...)
				if code != exitOK || stdout == "" || !strings.HasPrefix(stderr, "[WARN] node s1: ssh_certificate_path (") || strings.Count(stderr, "\n") != 1 ||
					!strings.Contains(stderr, "it ends at "+soon.UTC().Format(time.RFC3339)) {
					t.Errorf("%q, it ends soon: exit code %d, stderr %q\n%s", args, code, stderr, stdout)
				}
			}

			refused := func(what, want string) {
				t.Helper()
				server, client := connections("s1"), connections("c1")
				if code, _, stderr := execute(t, "apply", "-c", c.plan); code != exitError || !strings.Contains(stderr, "SSH login (nothing was changed): node s1: "+want) {
					t.Errorf("%s, apply: exit code %d, stderr %q", what, code, stderr)
				}
				if command == "status" {
					statusWithoutLogin(t, c, what, want)
				} else if code, _, stderr := c.read(command); code != exitError || !strings.HasPrefix(stderr, "[ERROR] node s1: "+want) {
					t.Errorf("%s: exit code %d, stderr %q", what, code, stderr)
				}
				if n := connections("s1") - server; n != 0 {
					t.Errorf("%s: %d connections to the node", what, n)
				}
				if n := connections("c1") - client; (n > 0) != (command == "status") {
					t.Errorf("%s: %d connections to the other node", what, n)
				}
			}
			certificate(ended)
			refused("a certificate that ended", "ssh_certificate_path ("+filepath.Join(c.dir, "cert.pub")+"): it ended at "+ended.UTC().Format(time.RFC3339))

			t.Setenv("SSH_AUTH_SOCK", filepath.Join(t.TempDir(), "none"))
			c.changePlan("ssh_key_path: key, ssh_certificate_path: cert.pub", "ssh_agent: true")
			refused("no agent", "no SSH agent at SSH_AUTH_SOCK (")
		})
	}
}

// statusWithoutLogin is a status when the login to s1 cannot work, for the reason want.
func statusWithoutLogin(t *testing.T, c *fakeCluster, what, want string) {
	t.Helper()
	code, stdout, stderr := c.read("status")
	if code != exitChanges || stderr != "" || strings.Count(stdout, want) != 1 || !strings.Contains(stdout, "not reached: connection error: "+want) {
		t.Errorf("%s: exit code %d, stderr %q\n%s", what, code, stderr, stdout)
	}
	code, stdout, stderr = c.read("status", "-o", "json")
	type line struct {
		Name, Level, Detail string
		Reached             *bool
	}
	var res struct {
		Level          string
		Nodes, Servers []line
	}
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("%s: %v\n%s", what, err, stdout)
	}
	if code != exitChanges || stderr != "" || res.Level != "error" || len(res.Nodes) != 2 {
		t.Fatalf("%s: exit code %d, stderr %q\n%s", what, code, stderr, stdout)
	}
	if n := res.Nodes[0]; n.Name != "s1" || n.Level != "error" || n.Reached == nil || *n.Reached || !strings.HasPrefix(n.Detail, "not reached: connection error: "+want) {
		t.Errorf("%s: %+v", what, n)
	}
	if n := res.Nodes[1]; n.Name != "c1" || n.Reached == nil || !*n.Reached || strings.Contains(n.Detail, want) {
		t.Errorf("%s: %+v", what, n)
	}
	if !slices.Contains(res.Servers, line{Name: "s1", Level: "unknown", Detail: "the node was not reached"}) {
		t.Errorf("%s: servers %+v", what, res.Servers)
	}
}

// The daemon starts when a login cannot work now, as its bindings need none: it warns in its log
// and on the standard error. The check of the nodes says which one it does not reach.
func TestGitOpsDaemon_LoginThatCanComeBack(t *testing.T) {
	c := appliedPlan(t, 1)
	c.watchNodes(startHooks(t))
	ca, key := sshtest.NewKey(t), sshtest.NewPrivateKey(t)
	ended := time.Now().Add(-time.Minute)
	c.write("key", key)
	c.write("cert.pub", sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, sshtest.PublicKeyOf(t, key), "root", sshtest.ValidFor(ended.Add(-time.Hour), ended))))
	c.changePlan("ssh_password: fake-login", "ssh_password: fake-login, ssh_key_path: key, ssh_certificate_path: cert.pub")
	d := startDaemon(t, c)
	waitFor(t, "check", func() bool { return len(d.entries()) > 1 })
	entries := d.entries()
	d.stop()
	why := "ssh_certificate_path (" + filepath.Join(c.dir, "cert.pub") + "): it ended at " + ended.UTC().Format(time.RFC3339)
	warning := "node s1: " + why + ": until that changes, the check does not reach the nodes with this login"
	if entries[0].Phase != "WARN" || entries[0].Details != "node_drift_interval: "+warning {
		t.Errorf("the first entry is %+v", entries[0])
	}
	if got := d.stderr.String(); strings.Count(got, "[WARN] node_drift_interval: "+warning+"\n") != 1 {
		t.Errorf("stderr %q", got)
	}
	if e := entries[1]; e.Phase != gitops.PhaseNodes || !strings.Contains(e.Details, "1 not reached") || !strings.Contains(e.Details, "Not reached: s1 (connection error: "+why) {
		t.Errorf("the check: %+v", e)
	}
}

// The commands of a workbook take the login of a proxy, and say on the standard error that
// its certificate ends soon. One that ended is an error before the connection.
func TestCommands_ProxyWithACertificate(t *testing.T) {
	c, server := newObjectCluster(t, map[string]any{"workbook": map[string]any{}},
		map[string]any{"binding": "norca-system.wb", "phase": "InSync", "lastAppliedCommit": "abcdef0123456789"})
	c.obj["Namespace"], c.obj["Name"] = "norca-system", "wb"
	ca, key := sshtest.NewKey(t), sshtest.NewPrivateKey(t)
	bastion := sshtest.Start(t, sshtest.Options{UserCA: ca.PublicKey(), Forward: func(addr string) (string, error) { return addr, nil }})
	t.Setenv("NORCA_ADDR", server)
	t.Setenv("NORCA_TOKEN", "wrong-token")
	t.Setenv("WB_OBJECT_TOKEN", "region-token")

	dir := t.TempDir()
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	certificate := func(end time.Time) {
		write("cert.pub", sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, sshtest.PublicKeyOf(t, key), "deploy", sshtest.ValidFor(time.Now().Add(-time.Hour), end))))
	}
	write("key", key)
	write("region.hcl", fmt.Sprintf(`proxy "jump" {
  type                 = "ssh"
  host                 = %q
  ssh_port             = %d
  ssh_user             = "deploy"
  ssh_key_path         = "key"
  ssh_certificate_path = "cert.pub"
  host_key_checking    = "off"
}

region "eu-1" {
  address   = %q
  token_env = "WB_OBJECT_TOKEN"

  placement {
    type  = "proxy"
    proxy = "jump"
  }
}
`, bastion.Host, bastion.Port, server))
	status := []string{"workbook", "status", "--object", "norca-system/wb", "--config", filepath.Join(dir, "region.hcl")}
	probe := []string{"workbook", "connect", "test", "--no-cache", "--wait", "1s", "--config", filepath.Join(dir, "region.hcl")}

	soon, ended := time.Now().Add(5*time.Minute), time.Now().Add(-time.Minute)
	certificate(time.Now().Add(time.Hour))
	if code, stdout, stderr := execute(t, status...); code != exitOK || strings.Contains(stderr, "WARN") || bastion.Forwarded.Load() == 0 {
		t.Errorf("exit code %d, %d connections forwarded\n%s%s", code, bastion.Forwarded.Load(), stdout, stderr)
	}
	certificate(soon)
	want := "[WARN] proxy jump: ssh_certificate_path (" + filepath.Join(dir, "cert.pub") + "): it ends at " + soon.UTC().Format(time.RFC3339)
	for _, args := range [][]string{status, probe} {
		if _, _, stderr := execute(t, args...); strings.Count(stderr, want) != 1 {
			t.Errorf("%s: stderr %q, want %q", args[1], stderr, want)
		}
	}
	certificate(ended)
	before := bastion.Accepted.Load()
	for _, args := range [][]string{status, probe} {
		if code, _, stderr := execute(t, args...); code == exitOK || !strings.Contains(stderr, "it ended at "+ended.UTC().Format(time.RFC3339)) {
			t.Errorf("%s: exit code %d, stderr %q", args[1], code, stderr)
		}
	}
	if n := bastion.Accepted.Load(); n != before {
		t.Errorf("%d connections with a certificate that ended", n-before)
	}
}

// The gitops commands with a startup configuration warn too, about the way to the cluster and
// the way to the Git servers.
func TestGitOpsCommands_CertificateEndsSoon(t *testing.T) {
	ca, key, dir := sshtest.NewKey(t), sshtest.NewPrivateKey(t), t.TempDir()
	soon := time.Now().Add(5 * time.Minute)
	for name, text := range map[string]string{
		"key": key,
		"cert.pub": sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, sshtest.PublicKeyOf(t, key), "deploy",
			sshtest.ValidFor(time.Now().Add(-time.Hour), soon))),
		"startup.hcl": `
placement {
  type  = "proxy"
  proxy = "jump"
}

git {
  proxy = "jump"
}

proxy "jump" {
  type                 = "ssh"
  host                 = "bastion"
  ssh_user             = "deploy"
  ssh_key_path         = "key"
  ssh_certificate_path = "cert.pub"
  host_key_checking    = "off"
}
`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, _, err := tree.LoadConfig(filepath.Join(dir, "startup.hcl"), "")
	if err != nil {
		t.Fatal(err)
	}
	var f clusterFlags
	for name, way := range map[string]func(*cobra.Command) error{
		"cluster": func(cmd *cobra.Command) error { f.register(cmd); _, err := f.clientOver(cfg); return err },
		"git":     func(cmd *cobra.Command) error { _, err := gitPath(cmd, cfg); return err },
	} {
		var stderr strings.Builder
		cmd := &cobra.Command{}
		cmd.SetErr(&stderr)
		if err := way(cmd); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if got := stderr.String(); !strings.HasPrefix(got, "[WARN] proxy jump: ssh_certificate_path (") || !strings.Contains(got, soon.UTC().Format(time.RFC3339)) {
			t.Errorf("%s: %q", name, got)
		}
	}
}
