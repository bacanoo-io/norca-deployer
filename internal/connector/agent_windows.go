// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/Microsoft/go-winio"
)

const pipePrefix = `\\.\pipe\`

// agentPipe is the pipe of the agent of OpenSSH for Windows.
var agentPipe = pipePrefix + "openssh-ssh-agent"

// dialAgent connects to the SSH agent of this machine: the one of SSH_AUTH_SOCK, a pipe or a
// Unix socket, and without the variable the one of OpenSSH for Windows.
func dialAgent(ctx context.Context) (net.Conn, error) {
	path := os.Getenv("SSH_AUTH_SOCK")
	if path == "" {
		conn, err := winio.DialPipeContext(ctx, agentPipe)
		if err != nil {
			return nil, fmt.Errorf(`no SSH agent at the pipe %s: %w: start the Windows service "OpenSSH Authentication Agent", or set SSH_AUTH_SOCK`, agentPipe, err)
		}

		return conn, nil
	}

	// A shell often turns the pipe around: //./pipe/name.
	pipe := strings.ReplaceAll(path, "/", `\`)
	if len(pipe) < len(pipePrefix) || !strings.EqualFold(pipe[:len(pipePrefix)], pipePrefix) {
		return dialSocket(ctx, path)
	}

	conn, err := winio.DialPipeContext(ctx, pipe)
	if err != nil {
		return nil, fmt.Errorf("no SSH agent at SSH_AUTH_SOCK (%s): %w", path, err)
	}

	return conn, nil
}
