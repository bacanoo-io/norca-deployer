// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package netpath

import (
	"encoding/pem"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
)

// A proxy of the type ssh has the logins of a bastion.
func TestNew_AgentAndCertificate(t *testing.T) {
	srv, tlsCfg := endpoint(t)
	ca, key := sshtest.NewKey(t), sshtest.NewPrivateKey(t)
	public := sshtest.PublicKeyOf(t, key)
	dir := t.TempDir()
	write := func(name, text string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	certificate := func(name, user string, end time.Time, change ...func(*ssh.Certificate)) string {
		change = append(change, sshtest.ValidFor(end.Add(-24*time.Hour), end))
		return write(name, sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, public, user, change...)))
	}
	keyFile, publicFile := write("key", key), write("key.pub", sshtest.PublicKeyFile(public))
	soon, ended := time.Now().Add(5*time.Minute), time.Now().Add(-time.Minute)
	good := certificate("good", "deploy", time.Now().Add(time.Hour))
	root := certificate("root", "root", time.Now().Add(time.Hour))
	noForwarding := certificate("no-forwarding", "deploy", time.Now().Add(time.Hour), func(c *ssh.Certificate) { delete(c.Extensions, "permit-port-forwarding") })
	raw, err := ssh.ParseRawPrivateKey([]byte(key))
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(raw, "", []byte("the-passphrase"))
	if err != nil {
		t.Fatal(err)
	}
	locked := write("locked", string(pem.EncodeToMemory(block)))
	agent := sshtest.StartAgent(t, sshtest.NewPrivateKey(t), key)
	none := filepath.Join(dir, "none")

	for _, tt := range []struct {
		name      string
		login     Profile
		agent     string
		want      string // of the error of New
		wantWarns string
	}{
		{"the agent", Profile{SSHAgent: true}, agent.Addr, "", ""},
		{"a key of the agent", Profile{SSHAgent: true, SSHKeyPath: publicFile}, agent.Addr, "", ""},
		{"a certificate of a key", Profile{SSHKeyPath: keyFile, SSHCertificatePath: good}, none, "", ""},
		{"a certificate of the agent", Profile{SSHAgent: true, SSHCertificatePath: good}, agent.Addr, "", ""},
		{"a certificate that ends soon", Profile{SSHKeyPath: keyFile, SSHCertificatePath: certificate("soon", "deploy", soon)}, none, "",
			"proxy jump: ssh_certificate_path (" + filepath.Join(dir, "soon") + "): it ends at " + soon.UTC().Format(time.RFC3339)},
		{"a certificate of a key with a passphrase", Profile{SSHKeyPath: locked, SSHPassphrase: "the-passphrase", SSHCertificatePath: good}, none, "", ""},
		{"a certificate of another user, which the proxy maps", Profile{SSHKeyPath: keyFile, SSHCertificatePath: root}, none, "",
			"proxy jump: ssh_certificate_path (" + root + `): it is for "root", and not the ssh_user "deploy"`},
		{"a certificate without port forwarding", Profile{SSHKeyPath: keyFile, SSHCertificatePath: noForwarding}, none, "",
			"proxy jump: ssh_certificate_path (" + noForwarding + "): it has no extension permit-port-forwarding"},

		{"no agent", Profile{SSHAgent: true}, none, "proxy jump: no SSH agent", ""},
		{"a certificate that ended", Profile{SSHKeyPath: keyFile, SSHCertificatePath: certificate("ended", "deploy", ended)}, none, "it ended at " + ended.UTC().Format(time.RFC3339), ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("SSH_AUTH_SOCK", tt.agent)
			opts := sshtest.Options{Key: public, Forward: func(string) (string, error) { return srv.Listener.Addr().String(), nil }}
			if tt.login.SSHCertificatePath != "" {
				opts.Key, opts.UserCA = nil, ca.PublicKey()
			}
			if tt.login.SSHCertificatePath == root {
				opts.Principal = "root"
			}
			bastion := sshtest.Start(t, opts)
			p := tt.login
			p.Name, p.Type, p.Host, p.SSHPort, p.SSHUser, p.HostKeyChecking = "jump", TypeSSH, bastion.Host, bastion.Port, "deploy", "off"
			path, err := New(&p)
			if tt.want != "" {
				if err == nil || !strings.Contains(err.Error(), tt.want) || !strings.HasPrefix(err.Error(), "proxy jump: ") {
					t.Errorf("got %v, want %q", err, tt.want)
				}
				if n := bastion.Accepted.Load(); n != 0 {
					t.Errorf("%d connections to the bastion", n)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer path.Close()
			if body, err := get(t, path, tlsCfg, srv.URL); err != nil || body != "hello /v1/agent/self" {
				t.Errorf("got %q, %v", body, err)
			}
			if tt.wantWarns == "" && len(path.Warnings) != 0 || tt.wantWarns != "" && !slices.ContainsFunc(path.Warnings, func(w string) bool { return strings.HasPrefix(w, tt.wantWarns) }) {
				t.Errorf("warnings %q, want %q", path.Warnings, tt.wantWarns)
			}
		})
	}
}

// A proxy that refuses a certificate of another user says why, at the first connection.
func TestNew_CertificateOfAnotherUser(t *testing.T) {
	srv, tlsCfg := endpoint(t)
	ca, key := sshtest.NewKey(t), sshtest.NewPrivateKey(t)
	dir := t.TempDir()
	keyFile, certFile := filepath.Join(dir, "key"), filepath.Join(dir, "cert")
	for path, text := range map[string]string{keyFile: key, certFile: sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, sshtest.PublicKeyOf(t, key), "root"))} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bastion := sshtest.Start(t, sshtest.Options{UserCA: ca.PublicKey()})
	path, err := New(&Profile{Name: "jump", Type: TypeSSH, Host: bastion.Host, SSHPort: bastion.Port, SSHUser: "deploy", HostKeyChecking: "off",
		SSHKeyPath: keyFile, SSHCertificatePath: certFile})
	if err != nil {
		t.Fatal(err)
	}
	defer path.Close()
	if _, err := get(t, path, tlsCfg, srv.URL); err == nil || !strings.Contains(err.Error(), `it is for "root", and not the ssh_user "deploy"`) {
		t.Errorf("got %v", err)
	}
}
