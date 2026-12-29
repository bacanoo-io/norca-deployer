// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package connector

import (
	"context"
	"errors"
	"net"
	"os"
	"syscall"
)

// The errors of a socket whose queue is full, and of one that refuses. On macOS both are the
// second one.
const (
	errnoFull    = syscall.EAGAIN
	errnoRefused = syscall.ECONNREFUSED
)

// dialAgent connects to the SSH agent of this machine.
func dialAgent(ctx context.Context) (net.Conn, error) {
	path := os.Getenv("SSH_AUTH_SOCK")
	if path == "" {
		return nil, errors.New("no SSH agent: SSH_AUTH_SOCK is not set")
	}

	return dialSocket(ctx, path)
}
