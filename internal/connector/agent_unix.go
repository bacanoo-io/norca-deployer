// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package connector

import (
	"context"
	"errors"
	"net"
	"os"
)

// dialAgent connects to the SSH agent of this machine.
func dialAgent(ctx context.Context) (net.Conn, error) {
	path := os.Getenv("SSH_AUTH_SOCK")
	if path == "" {
		return nil, errors.New("no SSH agent: SSH_AUTH_SOCK is not set")
	}

	return dialSocket(ctx, path)
}
