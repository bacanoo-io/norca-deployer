// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"fmt"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/host"
)

// A service that is not of the deployer, by its name from the plan. The name is data and quoted.

type namedCommands struct{ exists, restart string }

func commandsOf(init host.Init, name string) (namedCommands, error) {
	q, ps := connector.ShellQuote(name), connector.PSQuote(name)
	switch init {
	case host.InitSystemd:
		return namedCommands{"systemctl cat -- " + q + " >/dev/null 2>&1", "systemctl try-restart -- " + q}, nil
	case host.InitOpenRC:
		return namedCommands{"rc-service --exists " + q, "rc-service --ifstarted " + q + " restart"}, nil
	case host.InitWindows:
		find := "$svc = Get-Service | Where-Object { $_.Name -eq " + ps + " }"
		return namedCommands{
			"$ErrorActionPreference='Stop'; " + find + "; if ($svc) { 'norca yes' } else { 'norca no' }",
			"$ErrorActionPreference='Stop'; " + find + "; if (-not $svc) { throw 'there is no such service' }; if ($svc.Status -eq 'Running') { $svc | Restart-Service }",
		}, nil
	}
	return namedCommands{}, fmt.Errorf("the deployer cannot restart a service there: the init system is neither systemd nor OpenRC")
}

// NamedExists says whether a machine has the service.
func NamedExists(conn connector.Connector, init host.Init, name string) (bool, error) {
	cmds, err := commandsOf(init, name)
	if err != nil {
		return false, err
	}
	if init != host.InitWindows {
		return connector.Holds(conn, cmds.exists)
	}
	out, err := connector.Query(conn, cmds.exists)
	switch answer := strings.TrimSpace(out); {
	case err != nil:
		return false, fmt.Errorf("the service %s: %w (output: %s)", name, err, answer)
	case answer == "norca yes" || answer == "norca no":
		return answer == "norca yes", nil
	default:
		return false, fmt.Errorf("the service %s: the machine gave no answer", name)
	}
}

// RestartNamed restarts the service if it runs. One that is stopped reads its files at its next
// start.
func RestartNamed(conn connector.Connector, init host.Init, name string) error {
	cmds, err := commandsOf(init, name)
	if err != nil {
		return err
	}
	if out, err := connector.Change(conn, "the service "+name+" restarts", cmds.restart); err != nil {
		return fmt.Errorf("the service %s did not restart: %w (output: %s)", name, err, strings.TrimSpace(out))
	}
	return nil
}
