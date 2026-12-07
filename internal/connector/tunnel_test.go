// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"errors"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// A connection the bastion refuses (no route, a forwarding it does not
// allow) is a failure of that dial only: the session stays, and the other
// connections through it go on (doc/errors.md 5.1).
func TestTunnelKeepsTheSessionWhenTheBastionRefusesADial(t *testing.T) {
	srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, nil)
	tun, err := NewSSHTunnel(TunnelOptions{
		Host: srv.host, Port: srv.port, User: "deploy", Password: "x",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tun.Close() })

	first, err := tun.session(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, err = tun.DialContext(t.Context(), "tcp", "10.0.0.1:4646")
	var refused *ssh.OpenChannelError
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), "through the bastion") {
		t.Fatalf("DialContext = %v, want the refusal of the bastion", err)
	}
	tun.mu.Lock()
	same := tun.client == first
	tun.mu.Unlock()
	if !same {
		t.Fatal("the refused dial closed the session, and every connection through it")
	}
}
