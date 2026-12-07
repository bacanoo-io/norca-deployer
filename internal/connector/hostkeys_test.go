// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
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
