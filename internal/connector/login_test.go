// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
)

// eachMachine runs a test for the login to a node and for the login to a bastion. login logs
// in once, and again with the same login after the first one.
func eachMachine(t *testing.T, test func(t *testing.T, login func(*sshtest.Server, Login) error)) {
	t.Run("node", func(t *testing.T) {
		test(t, func(srv *sshtest.Server, l Login) error {
			conn, err := NewSSHConnector(nodeOptions(srv, l))
			if err == nil {
				_ = conn.Close()
			}
			return err
		})
	})
	t.Run("bastion", func(t *testing.T) {
		var tun *SSHTunnel
		test(t, func(srv *sshtest.Server, l Login) error {
			if tun == nil || tun.opts.Port != srv.Port {
				var err error
				if tun, err = NewSSHTunnel(bastionOptions(srv, l)); err != nil {
					return err
				}
				t.Cleanup(func() { _ = tun.Close() })
			}
			err := tun.Open(t.Context())
			tun.drop(tun.current()) // the next login is a new one
			return err
		})
	})
}

func nodeOptions(srv *sshtest.Server, l Login) SSHOptions {
	return SSHOptions{Host: srv.Host, Port: srv.Port, User: l.User, Password: l.Password, KeyPath: l.KeyPath, KeyPassphrase: l.KeyPassphrase,
		PrivateKeyData: l.KeyData, Agent: l.Agent, CertificatePath: l.CertificatePath,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second}
}

func bastionOptions(srv *sshtest.Server, l Login) TunnelOptions {
	return TunnelOptions{Name: "us-east", Host: srv.Host, Port: srv.Port, User: l.User, Password: l.Password, KeyPath: l.KeyPath, KeyPassphrase: l.KeyPassphrase,
		PrivateKeyData: l.KeyData, Agent: l.Agent, CertificatePath: l.CertificatePath,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second}
}

// testFile writes a file for a login and returns its path.
func testFile(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// useAgent starts an agent with the keys, and it is the one of this machine for the test.
func useAgent(t *testing.T, privateKeys ...string) *sshtest.Agent {
	t.Helper()
	a := sshtest.StartAgent(t, privateKeys...)
	t.Setenv("SSH_AUTH_SOCK", a.Addr)
	return a
}

// newKeys makes private keys.
func newKeys(t *testing.T, count int) []string {
	t.Helper()
	keys := make([]string, 0, count)
	for range count {
		keys = append(keys, sshtest.NewPrivateKey(t))
	}
	return keys
}

func newRSAKey(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(block))
}

func TestLogin_KeysAndCertificates(t *testing.T) {
	eachMachine(t, func(t *testing.T, login func(*sshtest.Server, Login) error) {
		ca := sshtest.NewKey(t)
		for _, kind := range []struct {
			name string
			key  string
		}{{"ed25519", sshtest.NewPrivateKey(t)}, {"rsa", newRSAKey(t)}} {
			key, public := kind.key, sshtest.PublicKeyOf(t, kind.key)
			cert := sshtest.NewCertificate(t, ca, public, "deploy")
			keyFile, publicFile, certFile := testFile(t, key), testFile(t, sshtest.PublicKeyFile(public)), testFile(t, sshtest.PublicKeyFile(cert))
			for _, tt := range []struct {
				name     string
				certOnly bool // the server takes only certificates
				agent    func(*sshtest.Agent)
				login    Login
			}{
				{"a key of the agent", false, func(a *sshtest.Agent) { a.Add(t, key, nil) }, Login{Agent: true}},
				{"a selected key of the agent", false, func(a *sshtest.Agent) { a.Add(t, key, nil) }, Login{Agent: true, KeyPath: publicFile}},
				{"a certificate of a key file", true, nil, Login{KeyPath: keyFile, CertificatePath: certFile}},
				{"a certificate of a key in the plan", true, nil, Login{KeyData: []byte(key), CertificatePath: certFile}},
				{"a certificate of a key of the agent", true, func(a *sshtest.Agent) { a.Add(t, key, nil) }, Login{Agent: true, CertificatePath: certFile}},
				{"a certificate of a selected key", true, func(a *sshtest.Agent) { a.Add(t, key, nil) }, Login{Agent: true, KeyPath: publicFile, CertificatePath: certFile}},
				{"a certificate in the agent", true, func(a *sshtest.Agent) { a.Add(t, key, cert) }, Login{Agent: true}},
				{"a certificate in the agent, by its key", true, func(a *sshtest.Agent) { a.Add(t, key, cert) }, Login{Agent: true, KeyPath: publicFile}},
			} {
				t.Run(kind.name+": "+tt.name, func(t *testing.T) {
					noGoroutinesLeft(t)
					t.Setenv("SSH_AUTH_SOCK", filepath.Join(t.TempDir(), "none"))
					if tt.agent != nil {
						tt.agent(useAgent(t))
					}
					opts := sshtest.Options{Key: public}
					if tt.certOnly {
						opts = sshtest.Options{UserCA: ca.PublicKey()}
					}
					tt.login.User = "deploy"
					if warnings, err := tt.login.Check(t.Context(), time.Now()); err != nil || len(warnings) != 0 {
						t.Errorf("Check: %q, %v", warnings, err)
					}
					if err := login(sshtest.Start(t, opts), tt.login); err != nil {
						t.Error(err)
					}
				})
			}
		}
	})
}

// The order of the methods, and which keys of the agent are tried.
func TestLogin_Order(t *testing.T) {
	eachMachine(t, func(t *testing.T, login func(*sshtest.Server, Login) error) {
		ca := sshtest.NewKey(t)
		keys := newKeys(t, 11)
		own, inAgent := keys[0], keys[1:]
		cert := sshtest.NewCertificate(t, ca, sshtest.PublicKeyOf(t, own), "deploy")
		agentCert := sshtest.NewCertificate(t, ca, sshtest.PublicKeyOf(t, inAgent[7]), "deploy")
		useAgent(t, inAgent...).Add(t, inAgent[7], agentCert)

		id := func(k ssh.PublicKey) string { return ssh.FingerprintSHA256(k) }
		var all []string
		for _, k := range inAgent {
			all = append(all, id(sshtest.PublicKeyOf(t, k)))
		}
		all = append(all, id(agentCert))
		ownID := id(sshtest.PublicKeyOf(t, own))
		public := func(k string) string { return testFile(t, sshtest.PublicKeyFile(sshtest.PublicKeyOf(t, k))) }

		for _, tt := range []struct {
			name  string
			login Login
			want  []string
		}{
			{"everything", Login{KeyPath: testFile(t, own), CertificatePath: testFile(t, sshtest.PublicKeyFile(cert)), Agent: true},
				slices.Concat([]string{id(cert), ownID}, all)},
			{"all keys of the agent", Login{Agent: true}, all},
			{"one key of the agent", Login{KeyPath: public(inAgent[3]), Agent: true}, all[3:4]},
			{"one key of the agent with its certificate there", Login{KeyPath: public(inAgent[7]), Agent: true}, []string{all[7], id(agentCert)}},
			{"a key in the plan, and one of the agent", Login{KeyData: []byte(own), KeyPath: public(inAgent[3]), Agent: true}, []string{ownID, all[3]}},
			{"a key in the plan wins over a private key in a file", Login{KeyData: []byte(own), KeyPath: testFile(t, inAgent[3]), Agent: true}, slices.Concat([]string{ownID}, all)},
		} {
			t.Run(tt.name, func(t *testing.T) {
				noGoroutinesLeft(t)
				srv := sshtest.Start(t, sshtest.Options{Key: sshtest.NewKey(t).PublicKey(), Password: "the-password", MaxAuthTries: 50})
				tt.login.User, tt.login.Password = "deploy", "the-password"
				if err := login(srv, tt.login); err != nil {
					t.Fatal(err)
				}
				if want := append(slices.Clone(tt.want), "password"); !slices.Equal(srv.Tried(), want) {
					t.Errorf("tried\n%q\nwant\n%q", srv.Tried(), want)
				}
			})
		}
	})
}

// A server ends the connection after some wrong keys, so an agent with many of them needs a
// selection. The error says so.
func TestLogin_TooManyKeys(t *testing.T) {
	eachMachine(t, func(t *testing.T, login func(*sshtest.Server, Login) error) {
		keys := newKeys(t, 11)
		right := keys[10]
		useAgent(t, keys...)
		options := sshtest.Options{Key: sshtest.PublicKeyOf(t, right), MaxAuthTries: 3} // six wrong keys
		if err := login(sshtest.Start(t, options), Login{User: "deploy", KeyPath: testFile(t, sshtest.PublicKeyFile(sshtest.PublicKeyOf(t, right))), Agent: true}); err != nil {
			t.Errorf("the right key is selected: %v", err)
		}
		err := login(sshtest.Start(t, options), Login{User: "deploy", Agent: true})
		if err == nil || !strings.Contains(err.Error(), "6 of the 11 keys of the SSH agent were tried") || !strings.Contains(err.Error(), "ssh_key_path") {
			t.Errorf("without a selection: %v", err)
		}
		useAgent(t, right)
		options.MaxAuthTries, options.Key = 0, sshtest.NewKey(t).PublicKey()
		err = login(sshtest.Start(t, options), Login{User: "deploy", Agent: true})
		if err == nil || !strings.Contains(err.Error(), "the only key of the SSH agent was tried") || strings.Contains(err.Error(), "ssh_key_path") {
			t.Errorf("an agent with one key: %v", err)
		}
		err = login(sshtest.Start(t, options), Login{User: "deploy", KeyPath: testFile(t, sshtest.PublicKeyFile(sshtest.PublicKeyOf(t, right))), Agent: true})
		if err == nil || strings.Contains(err.Error(), "of the SSH agent") {
			t.Errorf("a selected key that is wrong: %v", err)
		}
	})
}

// The certificate is read again at each login, and the error of a login that failed says what
// is wrong with it.
func TestLogin_RenewedCertificate(t *testing.T) {
	eachMachine(t, func(t *testing.T, login func(*sshtest.Server, Login) error) {
		noGoroutinesLeft(t)
		ca, key := sshtest.NewKey(t), sshtest.NewPrivateKey(t)
		public := sshtest.PublicKeyOf(t, key)
		srv := sshtest.Start(t, sshtest.Options{UserCA: ca.PublicKey()})
		path := testFile(t, "")
		l := Login{User: "deploy", KeyPath: testFile(t, key), CertificatePath: path}
		write := func(text string) {
			t.Helper()
			if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		valid := sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, public, "deploy"))
		ended := time.Now().Add(-time.Minute)

		write(valid)
		if err := login(srv, l); err != nil {
			t.Fatal(err)
		}
		for _, tt := range []struct{ name, text, want string }{
			{"ended", sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, public, "deploy", sshtest.ValidFor(ended.Add(-time.Hour), ended))),
				"it ended at " + ended.UTC().Format(time.RFC3339)},
			{"of another user", sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, public, "root")), `not the ssh_user "deploy"`},
			{"half a file", valid[:40], "no certificate"},
			{"of another key", sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, sshtest.NewKey(t).PublicKey(), "deploy")), "it belongs to the key SHA256:"},
		} {
			write(tt.text)
			if err := login(srv, l); err == nil || !strings.Contains(err.Error(), "ssh_certificate_path ("+path+")") || !strings.Contains(err.Error(), tt.want) ||
				strings.Count(err.Error(), "ssh_certificate_path") != 1 {
				t.Errorf("%s: %v", tt.name, err)
			}
		}
		write(valid)
		if err := login(srv, l); err != nil {
			t.Errorf("renewed: %v", err)
		}
	})
}

// A certificate that ended in the agent is named too.
func TestLogin_EndedCertificateInTheAgent(t *testing.T) {
	eachMachine(t, func(t *testing.T, login func(*sshtest.Server, Login) error) {
		ca, key := sshtest.NewKey(t), sshtest.NewPrivateKey(t)
		ended := time.Now().Add(-time.Minute)
		cert := sshtest.NewCertificate(t, ca, sshtest.PublicKeyOf(t, key), "deploy", sshtest.ValidFor(ended.Add(-time.Hour), ended),
			func(c *ssh.Certificate) { c.KeyId = "deploy\nlaptop" })
		useAgent(t).Add(t, key, cert)
		err := login(sshtest.Start(t, sshtest.Options{UserCA: ca.PublicKey()}), Login{User: "deploy", Agent: true})
		if want := `the certificate "deploy\nlaptop" in the SSH agent: it ended at ` + ended.UTC().Format(time.RFC3339); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want %q", err, want)
		}
	})
}

// What was asked for and is not there at the login does not stop another method, and the error
// names it when none is left.
func TestLogin_AgentIsGone(t *testing.T) {
	eachMachine(t, func(t *testing.T, login func(*sshtest.Server, Login) error) {
		noGoroutinesLeft(t)
		none := filepath.Join(t.TempDir(), "none")
		t.Setenv("SSH_AUTH_SOCK", none)
		key := sshtest.NewPrivateKey(t)
		if err := login(sshtest.Start(t, sshtest.Options{Key: sshtest.PublicKeyOf(t, key)}), Login{User: "deploy", KeyPath: testFile(t, key), Agent: true}); err != nil {
			t.Errorf("a key: %v", err)
		}
		if err := login(sshtest.Start(t, sshtest.Options{Password: "right"}), Login{User: "deploy", Agent: true, Password: "right"}); err != nil {
			t.Errorf("a password: %v", err)
		}
		for name, l := range map[string]Login{"nothing": {}, "a wrong password": {Password: "wrong-secret"}, "a wrong key": {KeyData: []byte(sshtest.NewPrivateKey(t))}} {
			l.User, l.Agent = "deploy", true
			err := login(sshtest.Start(t, sshtest.Options{Key: sshtest.PublicKeyOf(t, key), Password: "right"}), l)
			if err == nil || strings.Count(err.Error(), "SSH_AUTH_SOCK") != 1 || !strings.Contains(err.Error(), "no SSH agent at SSH_AUTH_SOCK ("+none+")") || strings.Contains(err.Error(), "wrong-secret") {
				t.Errorf("%s: %v", name, err)
			}
		}

		useAgent(t)
		err := login(sshtest.Start(t, sshtest.Options{Key: sshtest.PublicKeyOf(t, key)}), Login{User: "deploy", Agent: true})
		if err == nil || !strings.Contains(err.Error(), "the SSH agent has no key") {
			t.Errorf("an empty agent: %v", err)
		}
	})
}

// An agent that does not answer, or a token that waits for a touch, holds a login no longer
// than its time limit, and an abort ends it at once.
func TestLogin_AgentDoesNotAnswer(t *testing.T) {
	srv := sshtest.Start(t, sshtest.Options{Key: sshtest.NewKey(t).PublicKey()})
	for name, open := range map[string]func(context.Context, time.Duration) error{
		"node": func(ctx context.Context, limit time.Duration) error {
			opts := nodeOptions(srv, Login{User: "deploy", Agent: true, Password: "x"})
			opts.Context, opts.Timeout = ctx, limit
			_, err := NewSSHConnector(opts)
			return err
		},
		"bastion": func(ctx context.Context, limit time.Duration) error {
			opts := bastionOptions(srv, Login{User: "deploy", Agent: true, Password: "x"})
			opts.Timeout = limit
			tun, err := NewSSHTunnel(opts)
			if err != nil {
				return err
			}
			defer tun.Close()
			return tun.Open(ctx)
		},
		"check": func(ctx context.Context, limit time.Duration) error {
			ctx, cancel := context.WithTimeout(ctx, limit)
			defer cancel()
			_, err := Login{User: "deploy", Agent: true}.Check(ctx, time.Now())
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			noGoroutinesLeft(t)
			a := sshtest.StartSilentAgent(t)
			t.Setenv("SSH_AUTH_SOCK", a.Addr)
			err := within(t, 10*time.Second, func() error { return open(t.Context(), 300*time.Millisecond) })
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "the SSH agent did not answer") {
				t.Errorf("the limit: %v", err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			before := a.Accepted.Load()
			go func() {
				for a.Accepted.Load() == before {
					time.Sleep(time.Millisecond)
				}
				cancel()
			}()
			if err := within(t, 10*time.Second, func() error { return open(ctx, time.Minute) }); !errors.Is(err, context.Canceled) {
				t.Errorf("an abort: %v", err)
			}
			waitClosed(t, a)
		})
	}
}

// A signature that waits for a touch ends with the time limit of the login too, and the error
// says what the login waited for.
func TestLogin_NobodyTouchesTheToken(t *testing.T) {
	noGoroutinesLeft(t)
	key := sshtest.NewPrivateKey(t)
	useAgent(t, key).WaitForTouch(t)
	srv := sshtest.Start(t, sshtest.Options{Key: sshtest.PublicKeyOf(t, key)})
	opts := nodeOptions(srv, Login{User: "deploy", Agent: true})
	opts.Timeout = 300 * time.Millisecond
	err := within(t, 10*time.Second, func() error { _, err := NewSSHConnector(opts); return err })
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "waits for a touch") {
		t.Errorf("got %v", err)
	}
	// A node that is slow itself is no fault of the agent.
	opts = nodeOptions(srv, Login{User: "deploy", Agent: true, KeyData: []byte(key)})
	opts.Timeout = 300 * time.Millisecond
	opts.HostKeyCallback = func(string, net.Addr, ssh.PublicKey) error { time.Sleep(time.Second); return nil }
	err = within(t, 10*time.Second, func() error { _, err := NewSSHConnector(opts); return err })
	if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "agent") {
		t.Errorf("a slow node: %v", err)
	}
}

// An agent that does not sign is named, and the login goes on with the password.
func TestLogin_AgentRefusesToSign(t *testing.T) {
	eachMachine(t, func(t *testing.T, login func(*sshtest.Server, Login) error) {
		noGoroutinesLeft(t)
		ca, key := sshtest.NewKey(t), sshtest.NewPrivateKey(t)
		public := sshtest.PublicKeyOf(t, key)
		useAgent(t, key).RefuseToSign()
		cert := testFile(t, sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, public, "deploy")))
		for name, tt := range map[string]struct {
			server sshtest.Options
			login  Login
		}{
			"a key":         {sshtest.Options{Key: public}, Login{User: "deploy", Agent: true}},
			"a certificate": {sshtest.Options{UserCA: ca.PublicKey()}, Login{User: "deploy", Agent: true, CertificatePath: cert}},
		} {
			if err := login(sshtest.Start(t, tt.server), tt.login); err == nil || !strings.Contains(err.Error(), "the SSH agent did not sign") {
				t.Errorf("%s: %v", name, err)
			}
			tt.server.Password, tt.login.Password = "right", "right"
			if err := login(sshtest.Start(t, tt.server), tt.login); err != nil {
				t.Errorf("%s, and a password: %v", name, err)
			}
		}
	})
}

// A key that the agent does not sign with, as its token is not there, does not hide the next
// one. The error of a login that fails after that names it.
func TestLogin_GoesOnAfterARefusal(t *testing.T) {
	eachMachine(t, func(t *testing.T, login func(*sshtest.Server, Login) error) {
		noGoroutinesLeft(t)
		ca, keys := sshtest.NewKey(t), newKeys(t, 4)
		var public []ssh.PublicKey
		var ids []string
		for _, k := range keys {
			public = append(public, sshtest.PublicKeyOf(t, k))
			ids = append(ids, ssh.FingerprintSHA256(sshtest.PublicKeyOf(t, k)))
		}
		cert := sshtest.NewCertificate(t, ca, public[0], "deploy")
		certFile, certID := testFile(t, sshtest.PublicKeyFile(cert)), ssh.FingerprintSHA256(cert)
		const refusal = "the SSH agent did not sign with the key "
		for _, tt := range []struct {
			name    string
			agent   []string
			refused []ssh.PublicKey
			server  sshtest.Options
			login   Login
			tried   []string
			want    []string // of the error; nil for none
		}{
			{"a certificate, and then a key", keys[:2], public[:1], sshtest.Options{UserCA: ca.PublicKey(), Key: public[1]},
				Login{CertificatePath: certFile}, []string{certID, ids[0], ids[1]}, nil},
			{"a certificate, and later another key", keys[:2], public[:2], sshtest.Options{UserCA: ca.PublicKey(), Key: public[1]},
				Login{CertificatePath: certFile}, []string{certID, ids[0], ids[1]}, []string{refusal + ids[0], refusal + ids[1]}},
			{"two keys, and then a password", keys[:2], public[:2], sshtest.Options{Keys: public[:2], Password: "right"},
				Login{Password: "right"}, []string{ids[0], ids[1], "password"}, nil},
			{"the keys before are not offered again", keys, public[2:3], sshtest.Options{Keys: public[2:4]},
				Login{}, []string{ids[0], ids[1], ids[2], ids[3]}, nil},
			{"the last key", keys[:2], public[1:2], sshtest.Options{Key: public[1]},
				Login{}, []string{ids[0], ids[1]}, []string{refusal + ids[1]}},
			{"a refusal, and then a key that the server does not take", keys[:2], public[:1], sshtest.Options{Key: public[0]},
				Login{}, []string{ids[0], ids[1]}, []string{refusal + ids[0], "2 of the 2 keys"}},
			{"two refusals, and a wrong password", keys[:2], public[:2], sshtest.Options{Keys: public[:2], Password: "right"},
				Login{Password: "wrong"}, []string{ids[0], ids[1], "password"}, []string{refusal + ids[0], refusal + ids[1]}},
		} {
			t.Run(tt.name, func(t *testing.T) {
				useAgent(t, tt.agent...).RefuseToSign(tt.refused...)
				srv := sshtest.Start(t, tt.server)
				tt.login.User, tt.login.Agent = "deploy", true
				err := login(srv, tt.login)
				if (err != nil) != (tt.want != nil) {
					t.Errorf("got %v", err)
				}
				for _, want := range tt.want {
					if err == nil || strings.Count(err.Error(), want) != 1 {
						t.Errorf("got %v, want %q once", err, want)
					}
				}
				if !slices.Equal(srv.Tried(), tt.tried) {
					t.Errorf("tried\n%q\nwant\n%q", srv.Tried(), tt.tried)
				}
			})
		}
	})
}

// An empty key file beside a password is no key at a bastion, as before the new logins, and the
// check knows that. At a node it always was an error. With nothing else, or with the new
// logins, it is one at a bastion too.
func TestSSHTunnel_EmptyKeyFile(t *testing.T) {
	useAgent(t, sshtest.NewPrivateKey(t))
	empty, blank := testFile(t, ""), testFile(t, "\n")
	for _, tt := range []struct {
		name  string
		login Login
		works bool
	}{
		{"with a password", Login{KeyPath: empty, Password: "right"}, true},
		{"alone", Login{KeyPath: empty}, false},
		{"with a certificate", Login{KeyPath: empty, Password: "right", CertificatePath: empty}, false},
		{"with the agent", Login{KeyPath: empty, Password: "right", Agent: true}, false},
		{"a file that is not empty", Login{KeyPath: blank, Password: "right"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := sshtest.Start(t, sshtest.Options{Password: "right"})
			tt.login.User = "deploy"
			tun, err := NewSSHTunnel(bastionOptions(srv, tt.login))
			if err == nil {
				defer tun.Close()
				err = tun.Open(t.Context())
			}
			if (err == nil) != tt.works {
				t.Errorf("the bastion: %v", err)
			}
			tt.login.Forwards = true
			if _, err := tt.login.Check(t.Context(), time.Now()); (err == nil) != tt.works {
				t.Errorf("the check: %v", err)
			}
			if conn, err := NewSSHConnector(nodeOptions(srv, tt.login)); err == nil {
				_ = conn.Close()
				t.Error("a node took the login")
			}
		})
	}
}

func waitClosed(t *testing.T, a *sshtest.Agent) {
	t.Helper()
	for range 500 {
		if a.Open.Load() == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("%d connections to the agent are open", a.Open.Load())
}

// A bastion that refused a certificate is not asked again in the run, and the error says what
// to do. What failed on this machine is no refusal.
func TestSSHTunnel_RefusedCertificate(t *testing.T) {
	const again = "a new certificate needs a new run"
	ca, key := sshtest.NewKey(t), sshtest.NewPrivateKey(t)
	public := sshtest.PublicKeyOf(t, key)
	ended := time.Now().Add(-time.Minute)
	old := sshtest.NewCertificate(t, ca, public, "deploy", sshtest.ValidFor(ended.Add(-time.Hour), ended))
	valid := sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, public, "deploy"))
	open := func(t *testing.T, srv *sshtest.Server, l Login, keep bool) (func() error, *SSHTunnel) {
		t.Helper()
		l.User = "deploy"
		opts := bastionOptions(srv, l)
		opts.KeepRefusal = keep
		tun, err := NewSSHTunnel(opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tun.Close() })
		return func() error { return tun.Open(t.Context()) }, tun
	}

	t.Run("a certificate from a file", func(t *testing.T) {
		srv := sshtest.Start(t, sshtest.Options{UserCA: ca.PublicKey()})
		path := testFile(t, sshtest.PublicKeyFile(old))
		login, _ := open(t, srv, Login{KeyData: []byte(key), CertificatePath: path}, true)
		first := login()
		if first == nil || !strings.Contains(first.Error(), again) || !strings.Contains(first.Error(), "it ended at") {
			t.Fatalf("got %v", first)
		}
		if err := os.WriteFile(path, []byte(valid), 0o600); err != nil {
			t.Fatal(err)
		}
		tries := srv.Logins.Load()
		if err := login(); err == nil || err.Error() != first.Error() || srv.Logins.Load() != tries {
			t.Errorf("the bastion was asked again: %v", err)
		}
	})
	t.Run("a certificate in the agent", func(t *testing.T) {
		useAgent(t).Add(t, key, old)
		login, _ := open(t, sshtest.Start(t, sshtest.Options{UserCA: ca.PublicKey()}), Login{Agent: true}, true)
		if err := login(); err == nil || !strings.Contains(err.Error(), again) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("the host key was refused", func(t *testing.T) {
		srv := sshtest.Start(t, sshtest.Options{UserCA: ca.PublicKey()})
		login, tun := open(t, srv, Login{KeyData: []byte(key), CertificatePath: testFile(t, valid), Password: "x"}, true)
		tun.config.HostKeyCallback = func(string, net.Addr, ssh.PublicKey) error { return errors.New("the host key changed") }
		first := login()
		if first == nil || !strings.Contains(first.Error(), "the host key changed") || strings.Contains(first.Error(), "certificate") {
			t.Errorf("got %v", first)
		}
		if err := login(); err == nil || err.Error() != first.Error() || srv.Accepted.Load() != 1 {
			t.Errorf("the bastion was asked again: %v", err)
		}
	})
	t.Run("a login that can be tried again", func(t *testing.T) {
		login, _ := open(t, sshtest.Start(t, sshtest.Options{UserCA: ca.PublicKey()}),
			Login{KeyData: []byte(key), CertificatePath: testFile(t, sshtest.PublicKeyFile(old))}, false)
		if err := login(); err == nil || strings.Contains(err.Error(), again) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("no certificate", func(t *testing.T) {
		login, _ := open(t, sshtest.Start(t, sshtest.Options{UserCA: ca.PublicKey()}), Login{KeyData: []byte(key)}, true)
		if err := login(); err == nil || strings.Contains(err.Error(), "certificate") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("the agent was away", func(t *testing.T) {
		srv := sshtest.Start(t, sshtest.Options{Key: public})
		t.Setenv("SSH_AUTH_SOCK", filepath.Join(t.TempDir(), "none"))
		login, _ := open(t, srv, Login{Agent: true}, true)
		if err := login(); err == nil {
			t.Fatal("logged in without a key")
		}
		useAgent(t, key)
		if err := login(); err != nil {
			t.Errorf("the agent is back: %v", err)
		}
	})
	t.Run("the agent had no key", func(t *testing.T) {
		agent := useAgent(t)
		login, _ := open(t, sshtest.Start(t, sshtest.Options{Key: public}), Login{Agent: true}, true)
		if err := login(); err == nil {
			t.Fatal("logged in without a key")
		}
		agent.Add(t, key, nil)
		if err := login(); err != nil {
			t.Errorf("the agent has the key now: %v", err)
		}
	})
	t.Run("the password was refused, and the agent was away", func(t *testing.T) {
		srv := sshtest.Start(t, sshtest.Options{Password: "right", Key: public}) // it asks for a key first
		t.Setenv("SSH_AUTH_SOCK", filepath.Join(t.TempDir(), "none"))
		login, _ := open(t, srv, Login{Agent: true, Password: "wrong"}, true)
		for range 2 {
			if err := login(); err == nil {
				t.Fatal("logged in with a wrong password")
			}
		}
		if n := srv.Logins.Load(); n != 1 {
			t.Errorf("the bastion saw the password %d times", n)
		}
	})
	t.Run("the certificate was being written", func(t *testing.T) {
		path := testFile(t, "")
		useAgent(t, key)
		login, _ := open(t, sshtest.Start(t, sshtest.Options{UserCA: ca.PublicKey()}), Login{Agent: true, KeyPath: testFile(t, sshtest.PublicKeyFile(public)), CertificatePath: path}, true)
		if err := login(); err == nil || !strings.Contains(err.Error(), again) {
			t.Errorf("the key alone was refused: %v", err) // the bastion saw a key, and counts it
		}
	})
}

// Each fault has a message of its own, before any connection.
func TestLogin_Check(t *testing.T) {
	now := time.Now()
	ca := sshtest.NewKey(t)
	keys := newKeys(t, 3)
	key, other := keys[0], keys[1]
	public := sshtest.PublicKeyOf(t, key)
	keyFile, publicFile := testFile(t, key), testFile(t, sshtest.PublicKeyFile(public))
	none := filepath.Join(t.TempDir(), "none")
	certificate := func(change ...func(*ssh.Certificate)) string {
		t.Helper()
		return testFile(t, sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, public, "deploy", change...)))
	}
	hostCert := certificate(func(c *ssh.Certificate) { c.CertType = ssh.HostCert })
	ended, starts := now.Add(-time.Minute), now.Add(time.Minute)
	endedCert, futureCert := certificate(sshtest.ValidFor(ended.Add(-time.Hour), ended)), certificate(sshtest.ValidFor(starts, starts.Add(time.Hour)))
	rootCert := certificate(func(c *ssh.Certificate) { c.ValidPrincipals = []string{"root", "admin"} })
	endless := certificate(func(c *ssh.Certificate) { c.ValidAfter, c.ValidBefore = 0, ssh.CertTimeInfinity })
	soon := now.Add(9 * time.Minute)
	endsSoon, endsLater := certificate(sshtest.ValidFor(ended, soon)), certificate(sshtest.ValidFor(ended, now.Add(11*time.Minute)))
	noForwarding := certificate(func(c *ssh.Certificate) { delete(c.Extensions, "permit-port-forwarding") })
	anybody := sshtest.NewCertificate(t, ca, public, "deploy")
	anybody.ValidPrincipals = nil // the library signs no such certificate, and other CAs do
	anybodyCert := testFile(t, sshtest.PublicKeyFile(anybody))
	locked := testFile(t, encryptedKey(t, "the-passphrase"))
	token, lockedToken := testFile(t, tokenKey(t, "none")), testFile(t, tokenKey(t, "aes256-ctr"))
	tokenAdvice := func(path string) string {
		return "failed to parse private key (" + path + "): it is the key of a token, which only the SSH agent can use: set ssh_agent = true, and name the file of its public key in ssh_key_path (" + path + ".pub)"
	}

	for _, tt := range []struct {
		name  string
		keys  []string // of the agent; nil without an agent
		login Login
		want  string // of the error, "" for none
		warn  string
	}{
		{"a password", nil, Login{Password: "x"}, "", ""},
		{"nothing", nil, Login{}, "no valid authentication method", ""},
		{"no key file", nil, Login{KeyPath: none}, "failed to read private key file (" + none + ")", ""},
		{"no key in the file", nil, Login{KeyPath: testFile(t, "a-secret-text")}, "failed to parse private key (", ""},
		{"no key in the plan", nil, Login{KeyData: []byte("a-secret-text")}, "failed to parse private key: ", ""},
		{"a passphrase that does not fit", nil, Login{KeyPath: locked, KeyPassphrase: "a-secret-text"}, "failed to parse private key (" + locked + ")", ""},
		{"no passphrase", nil, Login{KeyPath: locked}, "failed to parse private key (" + locked + ")", ""},
		{"no passphrase, and the agent may have the key", keys, Login{KeyPath: locked, Agent: true}, "set ssh_key_passphrase, or name the file of its public key", ""},
		{"the key of a token", nil, Login{KeyPath: token}, tokenAdvice(token), ""},
		{"the key of a token, and the agent", keys, Login{KeyPath: token, Agent: true}, tokenAdvice(token), ""},
		{"the key of a token with a passphrase, and the agent", keys, Login{KeyPath: lockedToken, Agent: true}, tokenAdvice(lockedToken), ""},
		{"the key of a token in the plan", nil, Login{KeyData: []byte(tokenKey(t, "none"))}, "failed to parse private key: it is the key of a token, which only the SSH agent can use: set ssh_agent = true", ""},
		{"a key of a type that nobody knows", nil, Login{KeyPath: testFile(t, opensshKey(t, "none", "key-of-tomorrow@example.com"))}, "failed to parse private key (", ""},
		{"a public key without the agent", nil, Login{KeyPath: publicFile}, "ssh_key_path (" + publicFile + ") is a public key: name the private key, or set ssh_agent", ""},
		{"a certificate as the key", keys, Login{KeyPath: endless, Agent: true}, "ssh_key_path (" + endless + ") is a certificate: name it in ssh_certificate_path", ""},
		{"no file of the selected key", keys, Login{KeyPath: none, Agent: true}, "failed to read key file (" + none + ")", ""},

		{"no agent", nil, Login{Agent: true}, "SSH_AUTH_SOCK", ""},
		{"no agent, with a key", nil, Login{Agent: true, KeyPath: keyFile}, "SSH_AUTH_SOCK", ""},
		{"an agent without a key", []string{}, Login{Agent: true}, "the SSH agent has no key, or it is locked", ""},
		{"an agent without a key, and a password", []string{}, Login{Agent: true, Password: "x"}, "", ""},
		{"the selected key is not in the agent", []string{other}, Login{Agent: true, KeyPath: publicFile},
			"the SSH agent does not have the key of ssh_key_path (" + publicFile + ", " + ssh.FingerprintSHA256(public) + ")", ""},

		{"a certificate without a key", nil, Login{CertificatePath: endless, Password: "x"}, "ssh_certificate_path needs the key of the certificate", ""},
		{"no file of the certificate", nil, Login{KeyPath: keyFile, CertificatePath: none}, "ssh_certificate_path (" + none + "): ", ""},
		{"no certificate in the file", nil, Login{KeyPath: keyFile, CertificatePath: publicFile}, "it is a public key, and no certificate", ""},
		{"a private key as the certificate", nil, Login{KeyPath: keyFile, CertificatePath: keyFile}, "it is no certificate", ""},
		{"a certificate of another key", nil, Login{KeyData: []byte(other), CertificatePath: endless},
			"it belongs to the key " + ssh.FingerprintSHA256(public) + ", which this login does not have", ""},
		{"a certificate of a key that the agent does not have", []string{other}, Login{Agent: true, CertificatePath: endless},
			"it belongs to the key " + ssh.FingerprintSHA256(public) + ", which this login does not have", ""},
		{"a certificate of another key than the selected one", keys, Login{Agent: true, KeyPath: testFile(t, sshtest.PublicKeyFile(sshtest.PublicKeyOf(t, other))), CertificatePath: endless},
			"it belongs to the key " + ssh.FingerprintSHA256(public), ""},
		{"a host certificate", nil, Login{KeyPath: keyFile, CertificatePath: hostCert}, "it is a host certificate, and a login needs a user certificate", ""},
		{"neither a user nor a host certificate", nil, Login{KeyPath: keyFile, CertificatePath: certificate(func(c *ssh.Certificate) { c.CertType = 3 })}, "it is no user certificate", ""},
		{"not valid yet, by the clock of this machine", nil, Login{KeyPath: keyFile, CertificatePath: futureCert}, "",
			"ssh_certificate_path (" + futureCert + "): it is not valid before " + starts.UTC().Format(time.RFC3339) + ", and the clock of this machine says " + now.UTC().Format(time.RFC3339)},
		{"ended", nil, Login{KeyPath: keyFile, CertificatePath: endedCert}, "it ended at " + ended.UTC().Format(time.RFC3339), ""},
		{"ended, with a key of the agent", keys, Login{Agent: true, CertificatePath: endedCert}, "it ended at ", ""},
		{"another principal, which the server can map", nil, Login{KeyPath: keyFile, CertificatePath: rootCert}, "",
			"ssh_certificate_path (" + rootCert + `): it is for "root", "admin", and not the ssh_user "deploy", so a machine refuses it unless it maps a name to this user`},
		{"ended, and another principal", nil, Login{KeyPath: keyFile, CertificatePath: certificate(sshtest.ValidFor(ended.Add(-time.Hour), ended), func(c *ssh.Certificate) { c.ValidPrincipals = []string{"root"} })},
			"it ended at ", ""},
		{"without port forwarding", nil, Login{KeyPath: keyFile, CertificatePath: noForwarding}, "", ""},
		{"without port forwarding, for a bastion", nil, Login{KeyPath: keyFile, CertificatePath: noForwarding, Forwards: true}, "",
			"ssh_certificate_path (" + noForwarding + "): it has no extension permit-port-forwarding, and a bastion forwards no connection without it"},
		{"with port forwarding, for a bastion", nil, Login{KeyPath: keyFile, CertificatePath: endless, Forwards: true}, "", ""},
		{"no principal: the server decides", nil, Login{KeyPath: keyFile, CertificatePath: anybodyCert}, "", ""},
		{"a certificate without an end", nil, Login{KeyPath: keyFile, CertificatePath: endless}, "", ""},
		{"it ends soon", nil, Login{KeyPath: keyFile, CertificatePath: endsSoon}, "", "ssh_certificate_path (" + endsSoon + "): it ends at " + soon.UTC().Format(time.RFC3339)},
		{"it ends later", nil, Login{KeyPath: keyFile, CertificatePath: endsLater}, "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			noGoroutinesLeft(t)
			t.Setenv("SSH_AUTH_SOCK", none)
			if tt.keys != nil {
				useAgent(t, tt.keys...)
			}
			tt.login.User = "deploy"
			warnings, err := tt.login.Check(t.Context(), now)
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Errorf("got %v, want %q", err, tt.want)
			}
			if err != nil && (strings.Contains(err.Error(), "a-secret-text") || strings.Contains(err.Error(), "PRIVATE KEY") || strings.Contains(err.Error(), "\n")) {
				t.Errorf("the error has a secret, or more than a line: %v", err)
			}
			if tt.warn == "" && len(warnings) != 0 || tt.warn != "" && (len(warnings) != 1 || !strings.Contains(warnings[0], tt.warn)) {
				t.Errorf("warnings %q, want %q", warnings, tt.warn)
			}
		})
	}

	t.Run("a locked agent", func(t *testing.T) {
		useAgent(t, key).Lock(t)
		if _, err := (Login{User: "deploy", Agent: true}).Check(t.Context(), now); err == nil || !strings.Contains(err.Error(), "or it is locked") {
			t.Errorf("got %v", err)
		}
	})
}

// A file with a private key is taken as before there was a login with the agent, whatever else
// is in it.
func TestLogin_KeyFileWithMore(t *testing.T) {
	eachMachine(t, func(t *testing.T, login func(*sshtest.Server, Login) error) {
		noAgent := filepath.Join(t.TempDir(), "none")
		key, locked := sshtest.NewPrivateKey(t), encryptedKey(t, "the-passphrase")
		signer, err := parseSigner([]byte(locked), "the-passphrase")
		if err != nil {
			t.Fatal(err)
		}
		other := sshtest.PublicKeyFile(sshtest.NewKey(t).PublicKey())
		public := sshtest.PublicKeyOf(t, key)
		cert := sshtest.PublicKeyFile(sshtest.NewCertificate(t, sshtest.NewKey(t), public, "deploy"))
		for _, tt := range []struct {
			name, text, passphrase string
			public                 ssh.PublicKey
		}{
			{"its public key behind it", key + sshtest.PublicKeyFile(public), "", public},
			{"its public key before it", sshtest.PublicKeyFile(public) + key, "", public},
			{"a certificate behind it", key + cert, "", public},
			{"another public key", other + key, "", public},
			{"a passphrase, and a public key", other + locked, "the-passphrase", signer.PublicKey()},
		} {
			for _, agent := range []bool{false, true} {
				t.Setenv("SSH_AUTH_SOCK", noAgent)
				if agent {
					useAgent(t, sshtest.NewPrivateKey(t))
				}
				l := Login{User: "deploy", KeyPath: testFile(t, tt.text), KeyPassphrase: tt.passphrase, Agent: agent}
				if err := login(sshtest.Start(t, sshtest.Options{Key: tt.public}), l); err != nil {
					t.Errorf("%s, agent %t: %v", tt.name, agent, err)
				}
			}
		}
	})
}

// A name of a certificate need not be the user: the machine can map it. Then the check only
// warns, and the login works. The same is true for a clock that is behind.
func TestLogin_MappedPrincipal(t *testing.T) {
	eachMachine(t, func(t *testing.T, login func(*sshtest.Server, Login) error) {
		ca, key := sshtest.NewKey(t), sshtest.NewPrivateKey(t)
		cert := testFile(t, sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, sshtest.PublicKeyOf(t, key), "ops-team")))
		l := Login{User: "deploy", KeyData: []byte(key), CertificatePath: cert}
		early := time.Now().Add(-2 * time.Hour) // the certificate begins an hour ago
		if warnings, err := l.Check(t.Context(), early); err != nil || len(warnings) != 2 {
			t.Errorf("got %q, %v, want two warnings", warnings, err)
		}
		if err := login(sshtest.Start(t, sshtest.Options{UserCA: ca.PublicKey(), Principal: "ops-team"}), l); err != nil {
			t.Error(err)
		}
		err := login(sshtest.Start(t, sshtest.Options{UserCA: ca.PublicKey()}), l)
		if want := "ssh_certificate_path (" + cert + `): it is for "ops-team", and not the ssh_user "deploy"`; err == nil || strings.Count(err.Error(), want) != 1 {
			t.Errorf("a server that does not map the name: %v", err)
		}
	})
}

// The second at which a certificate begins, ends, and gives a warning.
func TestLogin_CertificateTimes(t *testing.T) {
	ca, key := sshtest.NewKey(t), sshtest.NewPrivateKey(t)
	from, until := time.Unix(1_800_000_000, 0), time.Unix(1_800_036_000, 0)
	cert := sshtest.NewCertificate(t, ca, sshtest.PublicKeyOf(t, key), "deploy", sshtest.ValidFor(from, until))
	l := Login{User: "deploy", KeyData: []byte(key), CertificatePath: testFile(t, sshtest.PublicKeyFile(cert))}
	for _, tt := range []struct {
		name      string
		now       time.Time
		warn, err string
	}{
		{"before it begins", from.Add(-time.Second), "it is not valid before 2027-01-15T08:00:00Z", ""},
		{"it begins", from, "", ""},
		{"ten minutes before the end", until.Add(-10 * time.Minute), "", ""},
		{"less than ten minutes before the end", until.Add(-10*time.Minute + time.Second), "it ends at 2027-01-15T18:00:00Z", ""},
		{"before the end", until.Add(-time.Second), "it ends at 2027-01-15T18:00:00Z", ""},
		{"it ends", until, "", "it ended at 2027-01-15T18:00:00Z"},
	} {
		warnings, err := l.Check(t.Context(), tt.now)
		if text := strings.Join(warnings, "\n"); !strings.Contains(text, tt.warn) || tt.warn == "" && text != "" || (err != nil) != (tt.err != "") || err != nil && !strings.Contains(err.Error(), tt.err) {
			t.Errorf("%s: %q, %v", tt.name, warnings, err)
		}
	}

	// Another case is another user, and a time that no text can have is the last one that can.
	l.User = "Deploy"
	if warnings, err := l.Check(t.Context(), from); err != nil || len(warnings) != 1 || !strings.Contains(warnings[0], `it is for "deploy", and not the ssh_user "Deploy"`) {
		t.Errorf("got %q, %v", warnings, err)
	}
	far := sshtest.NewCertificate(t, ca, sshtest.PublicKeyOf(t, key), "deploy", func(c *ssh.Certificate) { c.ValidAfter, c.ValidBefore = 1<<62, ssh.CertTimeInfinity })
	l = Login{User: "deploy", KeyData: []byte(key), CertificatePath: testFile(t, sshtest.PublicKeyFile(far))}
	if warnings, err := l.Check(t.Context(), from); err != nil || len(warnings) != 1 || !strings.Contains(warnings[0], "it is not valid before 9999-12-31T23:59:59Z") {
		t.Errorf("got %q, %v", warnings, err)
	}
}

// One check asks the agent once, however many logins it has, and keeps the keys apart that each
// of them selects.
func TestLoginCheck_AsksTheAgentOnce(t *testing.T) {
	keys := newKeys(t, 3)
	a := useAgent(t, keys...)
	check := NewLoginCheck(t.Context(), time.Now())
	for i := range 20 {
		public := sshtest.PublicKeyOf(t, keys[i%3])
		if _, err := check.Login(Login{User: "deploy", Agent: true, KeyPath: testFile(t, sshtest.PublicKeyFile(public))}); err != nil {
			t.Errorf("login %d: %v", i, err)
		}
	}
	if _, err := check.Login(Login{User: "deploy", Agent: true}); err != nil {
		t.Error(err)
	}
	if n := a.Accepted.Load(); n != 1 {
		t.Errorf("the agent was asked %d times", n)
	}
	check = NewLoginCheck(t.Context(), time.Now())
	if _, err := check.Login(Login{User: "deploy", Password: "x"}); err != nil || a.Accepted.Load() != 1 {
		t.Errorf("a login without the agent: %v, asked %d times", err, a.Accepted.Load())
	}
}

// A fault that goes away by itself, or with a tool that renews the certificate, is a
// PassingError. One in the plan or in a file is none.
func TestLoginCheck_PassingError(t *testing.T) {
	keys := newKeys(t, 2)
	key, public := keys[0], sshtest.PublicKeyOf(t, keys[0])
	ca, ended := sshtest.NewKey(t), time.Now().Add(-time.Minute)
	publicFile, otherFile := testFile(t, sshtest.PublicKeyFile(public)), testFile(t, sshtest.PublicKeyFile(sshtest.PublicKeyOf(t, keys[1])))
	cert := testFile(t, sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, public, "deploy")))
	old := testFile(t, sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, public, "deploy", sshtest.ValidFor(ended.Add(-time.Hour), ended))))
	host := testFile(t, sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, public, "deploy", func(c *ssh.Certificate) { c.CertType = ssh.HostCert })))
	none := filepath.Join(t.TempDir(), "none")
	for _, tt := range []struct {
		name  string
		agent []string // nil without an agent
		login Login
		want  bool
	}{
		{"no agent", nil, Login{Agent: true}, true},
		{"an agent without a key", []string{}, Login{Agent: true}, true},
		{"the selected key is not in the agent", keys[1:], Login{Agent: true, KeyPath: publicFile}, true},
		{"the key of the certificate is not in the agent", keys[1:], Login{Agent: true, CertificatePath: cert}, true},
		{"a certificate that ended", nil, Login{KeyData: []byte(key), CertificatePath: old}, true},
		{"a certificate that ended, with the agent", keys, Login{Agent: true, CertificatePath: old}, true},

		{"a certificate of another key", nil, Login{KeyData: []byte(keys[1]), CertificatePath: cert}, false},
		{"a host certificate", nil, Login{KeyData: []byte(key), CertificatePath: host}, false},
		{"no file of the certificate", keys, Login{Agent: true, CertificatePath: none}, false},
		{"no certificate in the file", keys, Login{Agent: true, CertificatePath: publicFile}, false},
		{"no key file", keys, Login{Agent: true, KeyPath: none}, false},
		{"a public key without the agent", nil, Login{KeyPath: publicFile}, false},
		{"nothing", nil, Login{}, false},

		// An agent that is away does not hide what stays when it comes back.
		{"no agent, and no file of the certificate", nil, Login{Agent: true, CertificatePath: none}, false},
		{"no agent, and no certificate in the file", nil, Login{Agent: true, CertificatePath: publicFile}, false},
		{"no agent, and a host certificate", nil, Login{Agent: true, CertificatePath: host}, false},
		{"no agent, and a certificate of another key than the selected one", nil, Login{Agent: true, KeyPath: otherFile, CertificatePath: cert}, false},
		{"the selected key, and a certificate of another one", keys, Login{Agent: true, KeyPath: otherFile, CertificatePath: cert}, false},
		{"a certificate that ended, of another key", nil, Login{KeyData: []byte(keys[1]), CertificatePath: old}, false},
		{"no agent, and a certificate that ended", nil, Login{Agent: true, CertificatePath: old}, true},
	} {
		t.Setenv("SSH_AUTH_SOCK", none)
		if tt.agent != nil {
			useAgent(t, tt.agent...)
		}
		tt.login.User = "deploy"
		_, err := tt.login.Check(t.Context(), time.Now())
		if _, passes := errors.AsType[*PassingError](err); err == nil || passes != tt.want {
			t.Errorf("%s: %v, passes %t, want %t", tt.name, err, passes, tt.want)
		}
	}
}

// opensshKey is the file of a private key as OpenSSH writes it, with a public key of a type and
// without the private part.
func opensshKey(t *testing.T, cipher, keyType string) string {
	t.Helper()
	private, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	public := ssh.Marshal(struct{ Type, Key, Application string }{keyType, string(private), "ssh:"})
	return string(pem.EncodeToMemory(&pem.Block{Type: "OPENSSH PRIVATE KEY", Bytes: append([]byte("openssh-key-v1\x00"), ssh.Marshal(struct {
		Cipher, KDF, KDFOptions string
		Keys                    uint32
		Public, Private         []byte
	}{cipher, "none", "", 1, public, []byte("the private part")})...)}))
}

// tokenKey is the file that ssh-keygen writes for the key of a token.
func tokenKey(t *testing.T, cipher string) string {
	t.Helper()
	return opensshKey(t, cipher, ssh.KeyAlgoSKED25519)
}

// encryptedKey makes a private key with a passphrase.
func encryptedKey(t *testing.T, passphrase string) string {
	t.Helper()
	key, err := ssh.ParseRawPrivateKey([]byte(sshtest.NewPrivateKey(t)))
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(key, "", []byte(passphrase))
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(block))
}
