// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
	"github.com/bacanoo-io/norca-deployer/internal/tree"
)

// The commands say why a login with the agent or a certificate cannot work, before they
// connect a node, and warn about a certificate that ends soon.
func TestCommands_AgentAndCertificate(t *testing.T) {
	for command, c := range map[string]*fakeCluster{"plan": appliedPlan(t, 1), "status": newStatusCluster(t, 1).fakeCluster} {
		t.Run(command, func(t *testing.T) {
			ca, key := sshtest.NewKey(t), sshtest.NewPrivateKey(t)
			certificate := func(end time.Time) {
				c.write("cert.pub", sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, sshtest.PublicKeyOf(t, key), "root", sshtest.ValidFor(time.Now().Add(-time.Hour), end))))
			}
			c.write("key", key)
			c.changePlan("ssh_password: fake-login", "ssh_password: fake-login, ssh_key_path: key, ssh_certificate_path: cert.pub")
			connections := func() int32 { return c.nodes["s1"].Accepted.Load() + c.nodes["c1"].Accepted.Load() }
			soon, ended := time.Now().Add(5*time.Minute), time.Now().Add(-time.Minute)

			certificate(soon)
			for _, args := range [][]string{nil, {"-o", "json"}} {
				code, stdout, stderr := c.read(command, args...)
				if code != exitOK || stdout == "" || !strings.HasPrefix(stderr, "[WARN] node s1: ssh_certificate_path (") || strings.Count(stderr, "\n") != 1 ||
					!strings.Contains(stderr, "it ends at "+soon.UTC().Format(time.RFC3339)) {
					t.Errorf("%q, it ends soon: exit code %d, stderr %q\n%s", args, code, stderr, stdout)
				}
			}

			before := connections()
			refused := func(what, want string) {
				t.Helper()
				if code, _, stderr := c.read(command); code != exitError || !strings.HasPrefix(stderr, "[ERROR] "+want) {
					t.Errorf("%s: exit code %d, stderr %q", what, code, stderr)
				}
				if code, _, stderr := execute(t, "apply", "-c", c.plan); code != exitError || !strings.Contains(stderr, "SSH login (nothing was changed): "+want) {
					t.Errorf("%s, apply: exit code %d, stderr %q", what, code, stderr)
				}
				if n := connections(); n != before {
					t.Errorf("%s: %d connections", what, n-before)
				}
			}
			certificate(ended)
			refused("a certificate that ended", "node s1: ssh_certificate_path ("+filepath.Join(c.dir, "cert.pub")+"): it ended at "+ended.UTC().Format(time.RFC3339))

			t.Setenv("SSH_AUTH_SOCK", filepath.Join(t.TempDir(), "none"))
			c.changePlan("ssh_key_path: key, ssh_certificate_path: cert.pub", "ssh_agent: true")
			refused("no agent", "node s1: no SSH agent at SSH_AUTH_SOCK (")
		})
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
