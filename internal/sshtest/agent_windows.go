// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package sshtest

import (
	"crypto/rand"
	"net"
	"testing"

	"github.com/Microsoft/go-winio"
)

// NewPipeName is the name of a pipe that nobody has.
func NewPipeName() string { return `\\.\pipe\norca-deployer-test-` + rand.Text() }

// listenAgent listens at a named pipe.
func listenAgent(t testing.TB) (ln net.Listener, addr string) {
	t.Helper()

	addr = NewPipeName()

	ln, err := winio.ListenPipe(addr, nil)
	if err != nil {
		t.Fatal(err)
	}

	return ln, addr
}
