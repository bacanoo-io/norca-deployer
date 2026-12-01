// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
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
	conn, err := srv.dial(false, cb)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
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
