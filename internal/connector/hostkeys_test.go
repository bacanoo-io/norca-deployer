// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
)

func writeKnownHosts(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// The node has an ECDSA and an Ed25519 host key, known_hosts only the
// Ed25519 one (ssh-keyscan -t ed25519, a first OpenSSH login): the
// connection asks for the known key type and succeeds, instead of being
// shown the ECDSA key and refusing it as "changed".
func TestHostKeyOfAnotherKnownType(t *testing.T) {
	ed := hostKey(t, "ed25519")
	srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ecdsa"), ed}, func(string, []byte) (string, string, uint32) {
		return "ok\n", "", 0
	})
	known := writeKnownHosts(t, srv.knownHostsLine(ed.PublicKey()))
	for _, mode := range []string{"strict", "tofu"} {
		t.Run(mode, func(t *testing.T) {
			tofu := filepath.Join(t.TempDir(), "tofu_known_hosts")
			cb, err := HostKeyCallback(mode, known, tofu)
			if err != nil {
				t.Fatal(err)
			}
			conn, err := srv.dial(false, cb)
			if err != nil {
				t.Fatalf("connect: %v", err)
			}
			_ = conn.Close()
			if _, err := os.Stat(tofu); err == nil {
				t.Fatal("a known host was recorded as new")
			}
		})
	}
}

// A key that really changed is still refused.
func TestHostKeyChanged(t *testing.T) {
	srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, func(string, []byte) (string, string, uint32) {
		return "", "", 0
	})
	known := writeKnownHosts(t, srv.knownHostsLine(hostKey(t, "ed25519").PublicKey()))
	cb, err := HostKeyCallback("tofu", known, filepath.Join(t.TempDir(), "tofu"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.dial(false, cb); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("err = %v, want a changed host key", err)
	}
}

// A revoked key is reported as revoked, not as changed.
func TestHostKeyRevoked(t *testing.T) {
	ed := hostKey(t, "ed25519")
	srv := startSSHServer(t, []ssh.Signer{ed}, func(string, []byte) (string, string, uint32) {
		return "", "", 0
	})
	known := writeKnownHosts(t, "@revoked "+srv.knownHostsLine(ed.PublicKey()))
	cb, err := HostKeyCallback("strict", known, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = srv.dial(false, cb)
	if err == nil || !strings.Contains(err.Error(), "revoked") || strings.Contains(err.Error(), "changed") {
		t.Fatalf("err = %v, want a revoked host key", err)
	}
}

// An unknown host on tofu: any key type is accepted and recorded.
func TestHostKeyTOFURecordsAnUnknownHost(t *testing.T) {
	srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ecdsa"), hostKey(t, "ed25519")}, func(string, []byte) (string, string, uint32) {
		return "", "", 0
	})
	tofu := filepath.Join(t.TempDir(), "tofu")
	cb, err := HostKeyCallback("tofu", "", tofu)
	if err != nil {
		t.Fatal(err)
	}
	// The notice of the trust goes to standard error: standard output is
	// the JSON of --format json (doc/errors.md 5.5).
	var conn *SSHConnector
	stdout, stderr := captureStd(t, func() {
		if conn, err = srv.dial(false, cb); err != nil {
			t.Fatal(err)
		}
	})
	_ = conn.Close()
	if stdout != "" || !strings.Contains(stderr, "[TOFU] Trusting host key") {
		t.Fatalf("stdout %q, stderr %q", stdout, stderr)
	}
	data, err := os.ReadFile(tofu)
	if err != nil || strings.Count(string(data), "\n") != 1 {
		t.Fatalf("tofu file %q, %v", data, err)
	}
	// The second connection checks the recorded key.
	conn, err = srv.dial(false, cb)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
}

// hostCert signs the public key of host with ca as a host certificate for
// principal, and returns the signer the server shows it with.
func hostCert(t *testing.T, ca, host ssh.Signer, principal string) ssh.Signer {
	t.Helper()
	cert := &ssh.Certificate{
		Key:             host.PublicKey(),
		CertType:        ssh.HostCert,
		KeyId:           "node",
		ValidPrincipals: []string{principal},
		ValidAfter:      0,
		ValidBefore:     ssh.CertTimeInfinity,
	}
	if err := cert.SignCert(rand.Reader, ca); err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewCertSigner(cert, host)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

// A node with a host certificate, known by its authority alone
// (@cert-authority): the connection asks for the certificate and checks it
// against the authority, in strict and tofu mode (doc/errors.md 5.3).
func TestHostKeyCertificateOfAKnownAuthority(t *testing.T) {
	ca, host := hostKey(t, "ed25519"), hostKey(t, "ed25519")
	srv := startSSHServer(t, []ssh.Signer{hostCert(t, ca, host, "127.0.0.1"), host}, func(string, []byte) (string, string, uint32) {
		return "", "", 0
	})
	known := writeKnownHosts(t, "@cert-authority "+srv.knownHostsLine(ca.PublicKey()))
	for _, mode := range []string{"strict", "tofu"} {
		t.Run(mode, func(t *testing.T) {
			tofu := filepath.Join(t.TempDir(), "tofu")
			cb, err := HostKeyCallback(mode, known, tofu)
			if err != nil {
				t.Fatal(err)
			}
			conn, err := srv.dial(false, cb)
			if err != nil {
				t.Fatalf("connect: %v", err)
			}
			_ = conn.Close()
			if _, err := os.Stat(tofu); err == nil {
				t.Fatal("a host its authority vouches for was recorded as new")
			}
		})
	}

	// A certificate of another authority is refused.
	other := startSSHServer(t, []ssh.Signer{hostCert(t, hostKey(t, "ed25519"), host, "127.0.0.1")}, func(string, []byte) (string, string, uint32) {
		return "", "", 0
	})
	cb, err := HostKeyCallback("strict", writeKnownHosts(t, "@cert-authority "+other.knownHostsLine(ca.PublicKey())), "")
	if err != nil {
		t.Fatal(err)
	}
	if conn, err := other.dial(false, cb); err == nil {
		_ = conn.Close()
		t.Fatal("a certificate of another authority was taken")
	}
}

// tofu on a node with a host certificate and no known authority: the key
// of the certificate is recorded, not the certificate, so the next
// connection, which asks for that key's type, finds it.
func TestHostKeyTOFURecordsTheKeyOfACertificate(t *testing.T) {
	host := hostKey(t, "ed25519")
	srv := startSSHServer(t, []ssh.Signer{hostCert(t, hostKey(t, "ed25519"), host, "127.0.0.1"), host}, func(string, []byte) (string, string, uint32) {
		return "", "", 0
	})
	// A known_hosts of another host, so that the check reads files.
	known := writeKnownHosts(t, "other.example "+string(ssh.MarshalAuthorizedKey(hostKey(t, "ed25519").PublicKey())))
	tofu := filepath.Join(t.TempDir(), "tofu")
	cb, err := HostKeyCallback("tofu", known, tofu)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		conn, err := srv.dial(false, cb)
		if err != nil {
			t.Fatalf("connection %d: %v", i+1, err)
		}
		_ = conn.Close()
	}
	data, _ := os.ReadFile(tofu)
	if strings.Contains(string(data), "cert") || !strings.Contains(string(data), string(ssh.MarshalAuthorizedKey(host.PublicKey()))[:40]) {
		t.Fatalf("tofu file %q, want the plain key of the host", data)
	}
}

// captureStd runs fn with the standard output and error of the process
// read into the strings it returns.
func captureStd(t *testing.T, fn func()) (stdout, stderr string) {
	t.Helper()
	pipe := func(f **os.File) func() string {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		old := *f
		*f = w
		done := make(chan string)
		go func() {
			data, _ := io.ReadAll(r)
			done <- string(data)
		}()
		return func() string {
			*f = old
			_ = w.Close()
			return <-done
		}
	}
	endOut := pipe(&os.Stdout)
	endErr := pipe(&os.Stderr)
	fn()
	return endOut(), endErr()
}

// checkKey asks a check about the key that a host shows, as a connection
// does.
func checkKey(check ssh.HostKeyCallback, host string, key ssh.PublicKey) error {
	return check(host, &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 2201}, key)
}

// Two regions behind bastions have the same private address, and their plans
// share a directory, so also the file of tofu. The second region is refused,
// unless its own file has the key (doc/multi-region.md).
func TestHostKeyCallback_SameAddressInTwoRegions(t *testing.T) {
	const at = "10.0.0.11:22"
	first, second := hostKey(t, "ed25519").PublicKey(), hostKey(t, "ed25519").PublicKey()
	tofu := writeKnownHosts(t, sshtest.KnownHostsLine("10.0.0.11", first))
	for _, mode := range []string{"strict", "tofu"} {
		for file, ok := range map[string]bool{"": false, writeKnownHosts(t, sshtest.KnownHostsLine("10.0.0.11", second)): true} {
			check, err := HostKeyCallback(mode, file, tofu)
			if err != nil {
				t.Fatal(err)
			}
			err = checkKey(check, at, second)
			if ok && err != nil || !ok && (err == nil || !strings.Contains(err.Error(), "changed")) {
				t.Errorf("%s, own file %t: %v", mode, ok, err)
			}
		}
	}
}

// Behind a forwarded port a mistyped number leads to another machine, whose
// key is known: it is refused with the address that has it. The key of the
// node itself is accepted, as often as it comes.
func TestForwardedHostKeyCallback(t *testing.T) {
	node, other, third := hostKey(t, "ed25519").PublicKey(), hostKey(t, "ed25519").PublicKey(), hostKey(t, "ed25519").PublicKey()
	const at = "10.1.0.21:22"
	hashed := knownhosts.HashHostname("10.1.0.22")

	tests := []struct {
		name  string
		known []string
		key   ssh.PublicKey
		want  string // in strict and in tofu; "" for accepted
		tofu  string // where tofu differs; "ok" for accepted
	}{
		{"nobody is known", nil, node, "unknown host key", "ok"},
		{"the node is known", []string{sshtest.KnownHostsLine("10.1.0.21", node)}, node, "", ""},
		{"the node is known with others", []string{sshtest.KnownHostsLine("web1,10.1.0.21", node), sshtest.KnownHostsLine("10.1.0.22", other)}, node, "", ""},
		{"the node is known under two names", []string{sshtest.KnownHostsLine("web1", node), sshtest.KnownHostsLine("10.1.0.21", node)}, node, "", ""},
		{"a new node beside others", []string{sshtest.KnownHostsLine("10.1.0.22", other)}, node, "unknown host key", "ok"},
		{"the key of another node", []string{sshtest.KnownHostsLine("10.1.0.22", other)}, other, "10.1.0.22", ""},
		{"the key of another node, with a port", []string{sshtest.KnownHostsLine("[10.1.0.22]:2222", other)}, other, "[10.1.0.22]:2222", ""},
		{"the key of a hashed address", []string{sshtest.KnownHostsLine(hashed, other)}, other, "line 1", ""},
		{"another key, that of another node", []string{sshtest.KnownHostsLine("10.1.0.21", node), sshtest.KnownHostsLine("10.1.0.22", other)}, other, "10.1.0.22", ""},
		{"another key, that of nobody", []string{sshtest.KnownHostsLine("10.1.0.21", node), sshtest.KnownHostsLine("10.1.0.22", other)}, third, "changed", ""},
		{"the same machine on another port", []string{sshtest.KnownHostsLine("[10.1.0.21]:2222", node)}, node, "unknown host key", "ok"},
		{"a revoked key", []string{"@revoked " + sshtest.KnownHostsLine("10.1.0.22", other)}, other, "revoked", ""},
		{"the key of an authority is no host key", []string{"@cert-authority " + sshtest.KnownHostsLine("*.example.com", other)}, other, "unknown host key", "ok"},
	}
	for _, tt := range tests {
		for _, mode := range []string{"strict", "tofu"} {
			for _, place := range []string{"known_hosts", "tofu file"} {
				t.Run(tt.name+", "+mode+", "+place, func(t *testing.T) {
					file, tofu := writeKnownHosts(t, tt.known...), filepath.Join(t.TempDir(), "tofu")
					if place == "tofu file" {
						file, tofu = "", file
					}
					check, err := ForwardedHostKeyCallback(mode, file, tofu)
					if err != nil {
						t.Fatal(err)
					}
					want := tt.want
					if mode == "tofu" && tt.tofu != "" {
						want = strings.TrimPrefix(tt.tofu, "ok")
					}
					before, _ := os.ReadFile(tofu)
					for range 2 {
						err := checkKey(check, at, tt.key)
						if want == "" && err != nil {
							t.Fatalf("refused: %v", err)
						}
						if want != "" && (err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), at)) {
							t.Fatalf("got %v, want %q", err, want)
						}
					}
					if after, _ := os.ReadFile(tofu); want != "" && string(after) != string(before) {
						t.Errorf("a refused key was recorded:\n%s", after)
					}
				})
			}
		}
	}
	t.Run("off", func(t *testing.T) {
		check, err := ForwardedHostKeyCallback("off", writeKnownHosts(t, sshtest.KnownHostsLine("10.1.0.22", other)), "")
		if err != nil {
			t.Fatal(err)
		}
		if err := checkKey(check, at, other); err != nil {
			t.Error(err)
		}
	})
	t.Run("a direct node may share its key", func(t *testing.T) {
		check, err := HostKeyCallback("tofu", writeKnownHosts(t, sshtest.KnownHostsLine("10.1.0.22", other)), filepath.Join(t.TempDir(), "tofu"))
		if err != nil {
			t.Fatal(err)
		}
		if err := checkKey(check, at, other); err != nil {
			t.Error(err)
		}
	})
}

// The wrong port is contacted first, and its machine is trusted as the node.
// The machine itself comes later, in this run or in another one: it is refused
// then, or two nodes would be one machine from there on.
func TestHostKeyCallback_KeyOfAForwardedNode(t *testing.T) {
	key, other := hostKey(t, "ed25519").PublicKey(), hostKey(t, "ed25519").PublicKey()
	tofu := filepath.Join(t.TempDir(), "tofu")
	check := func(forwarded bool, mode, known, host string, key ssh.PublicKey) error {
		callback := HostKeyCallback
		if forwarded {
			callback = ForwardedHostKeyCallback
		}
		c, err := callback(mode, known, tofu)
		if err != nil {
			t.Fatal(err)
		}
		return checkKey(c, host, key)
	}
	if err := check(true, "tofu", "", "10.1.0.22:22", key); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(tofu)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"tofu", "strict"} {
		err := check(false, mode, "", "10.1.0.21:22", key)
		if err == nil || !strings.Contains(err.Error(), "10.1.0.21:22") || !strings.Contains(err.Error(), "known for 10.1.0.22") || !strings.Contains(err.Error(), "line 1") {
			t.Errorf("%s: %v", mode, err)
		}
	}
	if after, _ := os.ReadFile(tofu); !bytes.Equal(before, after) {
		t.Errorf("the refused key was recorded:\n%s", after)
	}
	// The node itself, also when it is reached directly now or on another
	// port, a machine of its own, and one that the user has vouched for.
	if err := check(false, "strict", "", "10.1.0.22:22", key); err != nil {
		t.Errorf("the node itself: %v", err)
	}
	if err := check(false, "tofu", "", "10.1.0.22:2222", key); err != nil {
		t.Errorf("the node on another port: %v", err)
	}
	if err := check(false, "tofu", "", "10.1.0.23:22", other); err != nil {
		t.Errorf("another machine: %v", err)
	}
	if err := check(false, "tofu", writeKnownHosts(t, sshtest.KnownHostsLine("10.1.0.21", key)), "10.1.0.21:22", key); err != nil {
		t.Errorf("one machine with two addresses: %v", err)
	}
}

// Ten forwarded ports that lead to one machine, contacted at the same time
// for the first time: one of them is trusted.
func TestForwardedHostKeyCallback_FirstContactOfMany(t *testing.T) {
	key := hostKey(t, "ed25519").PublicKey()
	tofu := filepath.Join(t.TempDir(), "tofu")
	var wg sync.WaitGroup
	var trusted atomic.Int32
	for i := range 10 {
		check, err := ForwardedHostKeyCallback("tofu", "", tofu)
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			if checkKey(check, fmt.Sprintf("10.1.0.%d:22", 20+i), key) == nil {
				trusted.Add(1)
			}
		})
	}
	wg.Wait()
	if n := trusted.Load(); n != 1 {
		t.Errorf("%d nodes were trusted, want 1", n)
	}
}

// A machine has keys of several types, and shows one of them. A node that is
// not known is asked for each type that the files have: with the preferred
// type of the client alone the machine would show a key that no file has, and
// would be trusted as a new one.
func TestForwardedHostKeyCallback_KeyTypes(t *testing.T) {
	ed, ec := hostKey(t, "ed25519"), hostKey(t, "ecdsa")
	wrong := sshtest.Start(t, sshtest.Options{HostKeys: []ssh.Signer{ec, ed}})
	connect := func(known string) error {
		check, err := ForwardedHostKeyCallback("tofu", known, filepath.Join(t.TempDir(), "tofu"))
		if err != nil {
			t.Fatal(err)
		}
		conn, err := NewSSHConnector(SSHOptions{Host: "10.1.0.21", User: "root", Password: "x", HostKeyCallback: check, Timeout: 10 * time.Second,
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, wrong.Addr())
			}})
		if err == nil {
			_ = conn.Close()
		}
		return err
	}
	if err := connect(writeKnownHosts(t, sshtest.KnownHostsLine("10.1.0.22", ed.PublicKey()))); err == nil || !strings.Contains(err.Error(), "10.1.0.22") {
		t.Errorf("the machine of 10.1.0.22: %v", err)
	}
	// A machine that has only one type of key, before the ordinary one that
	// is recorded with its other type: the order of the lines does not matter.
	hardened := sshtest.KnownHostsLine("10.1.0.23", hostKey(t, "ed25519").PublicKey())
	ordinary := sshtest.KnownHostsLine("10.1.0.22", ec.PublicKey())
	for _, lines := range [][]string{{hardened, ordinary}, {ordinary, hardened}} {
		if err := connect(writeKnownHosts(t, lines...)); err == nil || !strings.Contains(err.Error(), "10.1.0.22") {
			t.Errorf("the machine of 10.1.0.22, with %q: %v", lines, err)
		}
	}
	if n := wrong.Logins.Load(); n != 0 {
		t.Errorf("%d logins at the wrong machine", n)
	}
	// A type that this program cannot ask for stands in no way.
	token, err := ssh.ParsePublicKey(ssh.Marshal(struct {
		Name        string
		Key         []byte
		Application string
	}{ssh.KeyAlgoSKED25519, make([]byte, 32), "ssh:"}))
	if err != nil {
		t.Fatal(err)
	}
	right := wrong
	wrong = sshtest.Start(t, sshtest.Options{})
	if err := connect(writeKnownHosts(t, sshtest.KnownHostsLine("10.1.0.24", token))); err != nil {
		t.Errorf("a new node beside a security key: %v", err)
	}
	wrong = right
	// A new node without a key of the known type is still reached.
	onlyEC := sshtest.Start(t, sshtest.Options{HostKeys: []ssh.Signer{ec}})
	wrong = onlyEC
	if err := connect(writeKnownHosts(t, sshtest.KnownHostsLine("10.1.0.22", hostKey(t, "ed25519").PublicKey()))); err != nil {
		t.Errorf("a new node with another type of key: %v", err)
	}
}

// The connections that look at the other keys of an unknown node behind a
// forwarded port find a revoked one, whatever type it has and whether a known
// machine has a key of that type: the node is refused, not trusted by the key
// that the login shows.
func TestForwardedHostKeyCallback_RevokedKeyOfAnyType(t *testing.T) {
	ed, ec := hostKey(t, "ed25519"), hostKey(t, "ecdsa")
	node := sshtest.Start(t, sshtest.Options{HostKeys: []ssh.Signer{ec, ed}})
	other := func(keyType string) string {
		return sshtest.KnownHostsLine("10.1.0.22", hostKey(t, keyType).PublicKey())
	}
	revoked := func(key ssh.Signer) string { return "@revoked " + sshtest.KnownHostsLine("*", key.PublicKey()) }
	tests := []struct {
		name  string
		lines []string
		ok    bool
	}{
		{"Ed25519, a machine with that type", []string{other("ed25519"), revoked(ed)}, false},
		{"Ed25519, a machine with another type", []string{other("ecdsa"), revoked(ed)}, false},
		{"Ed25519, no other line", []string{revoked(ed)}, false},
		{"ECDSA, no other line", []string{revoked(ec)}, false},
		{"the key of another machine", []string{revoked(hostKey(t, "ed25519"))}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := node.Logins.Load()
			tofu := filepath.Join(t.TempDir(), "tofu")
			check, err := ForwardedHostKeyCallback("tofu", writeKnownHosts(t, tt.lines...), tofu)
			if err != nil {
				t.Fatal(err)
			}
			conn, err := NewSSHConnector(SSHOptions{Host: "10.1.0.21", User: "root", Password: "x", HostKeyCallback: check, Timeout: 10 * time.Second,
				Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, node.Addr())
				}})
			if tt.ok {
				if err != nil {
					t.Fatal(err)
				}
				_ = conn.Close()
				return
			}
			if err == nil {
				_ = conn.Close()
			}
			if err == nil || !strings.Contains(err.Error(), "revoked") {
				t.Errorf("got %v", err)
			}
			if n := node.Logins.Load() - before; n != 0 {
				t.Errorf("%d logins at the node", n)
			}
			if data, err := os.ReadFile(tofu); err == nil {
				t.Errorf("a key was recorded: %s", data)
			}
		})
	}
}

// A run that only reads trusts a new host as tofu does, says so through OnNew
// and records the key in a file of its own. The file of the plan is read: a key
// that it has is known, and another one is refused.
func TestHostKeys_ReadOnly(t *testing.T) {
	ed := hostKey(t, "ed25519")
	srv := startSSHServer(t, []ssh.Signer{ed}, func(string, []byte) (string, string, uint32) { return "", "", 0 })
	dial := func(t *testing.T, plan, record string) ([]string, error) {
		t.Helper()
		var seen []string
		cb, err := HostKeys{Mode: "tofu", Files: []string{"", plan}, Record: record,
			OnNew: func(host, fingerprint string) { seen = append(seen, host+" "+fingerprint) }}.Callback()
		if err != nil {
			t.Fatal(err)
		}
		var conn *SSHConnector
		stdout, stderr := captureStd(t, func() { conn, err = srv.dial(false, cb) })
		if stdout+stderr != "" {
			t.Errorf("stdout %q, stderr %q", stdout, stderr)
		}
		if err == nil {
			_ = conn.Close()
		}
		return seen, err
	}

	plan, record := filepath.Join(t.TempDir(), "state", "known_hosts"), filepath.Join(t.TempDir(), "known_hosts")
	seen, err := dial(t, plan, record)
	if want := ssh.FingerprintSHA256(ed.PublicKey()); err != nil || len(seen) != 1 || !strings.HasSuffix(seen[0], " "+want) {
		t.Fatalf("a new host: %q, %v, want one with %s", seen, err, want)
	}
	if _, err := os.Stat(filepath.Dir(plan)); err == nil {
		t.Error("the directory of the plan was written")
	}
	if seen, err := dial(t, plan, record); err != nil || len(seen) != 0 {
		t.Errorf("the second connection of the run: %q, %v", seen, err)
	}

	known := writeKnownHosts(t, srv.knownHostsLine(ed.PublicKey()))
	record = filepath.Join(t.TempDir(), "known_hosts")
	if seen, err := dial(t, known, record); err != nil || len(seen) != 0 {
		t.Errorf("a host of the plan: %q, %v", seen, err)
	}
	other := writeKnownHosts(t, srv.knownHostsLine(hostKey(t, "ed25519").PublicKey()))
	if seen, err := dial(t, other, record); err == nil || !strings.Contains(err.Error(), "changed") || len(seen) != 0 {
		t.Errorf("another key than that of the plan: %q, %v", seen, err)
	}
	if _, err := os.Stat(record); err == nil {
		t.Error("a key that is known or refused was recorded")
	}
}

// A machine that was built again has another key, also of another type. The record gets it only
// with AcceptChanged, and a file that only the user writes stays as it is.
func TestHostKeys_AcceptChanged(t *testing.T) {
	now, before := hostKey(t, "ecdsa"), hostKey(t, "ed25519")
	srv := startSSHServer(t, []ssh.Signer{now}, func(string, []byte) (string, string, uint32) { return "", "", 0 })
	other := sshtest.KnownHostsLine("10.1.0.99", before.PublicKey())
	record := writeKnownHosts(t, other, srv.knownHostsLine(before.PublicKey()))
	dial := func(k HostKeys) (seen []string, err error) {
		t.Helper()
		k.OnNew = func(_, fingerprint string) { seen = append(seen, fingerprint) }
		cb, err := k.Callback()
		if err != nil {
			t.Fatal(err)
		}
		conn, err := srv.dial(false, cb)
		if err == nil {
			_ = conn.Close()
		}
		return seen, err
	}
	fingerprint := ssh.FingerprintSHA256(now.PublicKey())

	for _, mode := range []string{"strict", "tofu"} {
		file := writeKnownHosts(t, other, srv.knownHostsLine(now.PublicKey()))
		_, err := dial(HostKeys{Mode: mode, Files: []string{writeKnownHosts(t, srv.knownHostsLine(hostKey(t, "ecdsa").PublicKey()))}, Record: record})
		if changed, ok := errors.AsType[*ChangedHostKeyError](err); !ok || changed.Fingerprint != fingerprint {
			t.Errorf("%s: %v", mode, err)
		}
		refuse := HostKeys{Mode: mode, Record: writeKnownHosts(t, other, srv.knownHostsLine(hostKey(t, "ecdsa").PublicKey()))}
		was, _ := os.ReadFile(refuse.Record)
		_, err = dial(refuse)
		if changed, ok := errors.AsType[*ChangedHostKeyError](err); !ok || changed.Fingerprint != fingerprint {
			t.Errorf("%s, a recorded key: %v", mode, err)
		}
		if is, _ := os.ReadFile(refuse.Record); !bytes.Equal(is, was) {
			t.Errorf("%s: the key was replaced without a word of the user", mode)
		}
		accept := HostKeys{Mode: mode, Record: writeKnownHosts(t, other, srv.knownHostsLine(before.PublicKey())), AcceptChanged: true}
		if seen, err := dial(accept); err != nil || len(seen) != 1 || seen[0] != fingerprint {
			t.Errorf("%s, accepted: %q, %v", mode, seen, err)
		}
		got, _ := os.ReadFile(accept.Record)
		if want, _ := os.ReadFile(file); !bytes.Equal(got, want) {
			t.Errorf("%s: the record is\n%s\nwant\n%s", mode, got, want)
		}
		if seen, err := dial(accept); err != nil || len(seen) != 0 {
			t.Errorf("%s, the next time: %q, %v", mode, seen, err)
		}
	}

	file := writeKnownHosts(t, srv.knownHostsLine(before.PublicKey()))
	was, _ := os.ReadFile(file)
	_, err := dial(HostKeys{Mode: "tofu", Files: []string{file}, Record: record, AcceptChanged: true})
	if err == nil || !strings.Contains(err.Error(), "line 1 of "+file) {
		t.Errorf("a key of a file of the user: %v", err)
	}
	if is, _ := os.ReadFile(file); !bytes.Equal(is, was) {
		t.Error("the file of the user was written")
	}
}
