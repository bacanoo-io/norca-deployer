// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package sshtest

import (
	"net"
	"testing"
)

// listenAgent listens at a Unix socket.
func listenAgent(t testing.TB) (ln net.Listener, addr string) {
	t.Helper()

	return ListenSocket(t)
}
