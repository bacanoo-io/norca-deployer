// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package sshtest

import (
	"crypto/rand"
	"net"
	"syscall"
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

// listenWithoutAccept listens with a queue of one connection until the test ends.
func listenWithoutAccept(t testing.TB, addr string) {
	t.Helper()

	socket, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = syscall.Closesocket(socket) })

	if err := syscall.Bind(socket, &syscall.SockaddrUnix{Name: addr}); err != nil {
		t.Fatal(err)
	}

	if err := syscall.Listen(socket, 1); err != nil {
		t.Fatal(err)
	}
}
