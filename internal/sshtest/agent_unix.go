// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package sshtest

import (
	"net"
	"syscall"
	"testing"
	"time"
)

// listenAgent listens at a Unix socket.
func listenAgent(t testing.TB) (ln net.Listener, addr string) {
	t.Helper()

	return ListenSocket(t)
}

// StartCrowdedAgent starts an agent whose socket has a queue of one connection, and that takes
// a new one only now and then: a connection to it often fails at once.
func StartCrowdedAgent(t testing.TB, privateKeys ...string) *Agent {
	t.Helper()

	ln, addr := ListenSocket(t)

	socket, ok := ln.(*net.UnixListener)
	if !ok {
		t.Fatalf("a listener of the type %T", ln)
	}

	raw, err := socket.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}

	var short error
	if err := raw.Control(func(fd uintptr) { short = syscall.Listen(int(fd), 1) }); err != nil || short != nil {
		t.Fatal(err, short)
	}

	return startAgent(t, slowListener{socket}, addr, privateKeys)
}

type slowListener struct{ net.Listener }

func (l slowListener) Accept() (net.Conn, error) {
	time.Sleep(2 * time.Millisecond)

	return l.Listener.Accept()
}

// listenWithoutAccept listens with a queue of one connection until the test ends.
func listenWithoutAccept(t testing.TB, addr string) {
	t.Helper()

	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = syscall.Close(fd) })

	if err := syscall.Bind(fd, &syscall.SockaddrUnix{Name: addr}); err != nil {
		t.Fatal(err)
	}

	if err := syscall.Listen(fd, 1); err != nil {
		t.Fatal(err)
	}
}
