// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package connector

import (
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
)

func TestDialAgent_NoVariable(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	if _, err := (Login{User: "deploy", Agent: true}).Check(t.Context(), time.Now()); err == nil || !strings.Contains(err.Error(), "SSH_AUTH_SOCK is not set") {
		t.Errorf("got %v", err)
	}
}

// More logins at the same time than the socket of the agent takes: the connections that fail are
// tried again.
func TestLogin_CrowdedAgent(t *testing.T) {
	noGoroutinesLeft(t)
	keys := newKeys(t, 200)
	a := sshtest.StartCrowdedAgent(t, keys...)
	t.Setenv("SSH_AUTH_SOCK", a.Addr)
	loginAtOnce(t, time.Minute, keys)
	waitClosed(t, a)
}
