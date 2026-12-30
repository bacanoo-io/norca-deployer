// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// Machines logs in to machines that no plan has yet, as a run logs in to its nodes: through
// the bastions, with the host keys and with a limit for each answer.
type Machines struct {
	runner *Runner
	dir    string // for the host keys of the first contacts
}

// NewMachines checks the login, as a run does before its first connection, and connects
// nothing. servers are the addresses that it is for. The end of ctx ends the connections. The
// caller has to call Close when they are closed.
func NewMachines(ctx context.Context, login config.ConnectionConfig, bastions []config.BastionConfig, servers []string) (m *Machines, warnings []string, err error) {
	dir, err := os.MkdirTemp("", "norca-deployer-import-*")
	if err != nil {
		return nil, nil, fmt.Errorf("a temporary directory for the host keys: %w", err)
	}
	plan := &config.DeploymentPlan{Inventory: config.InventoryConfig{Bastions: bastions}}
	for _, s := range servers {
		plan.Inventory.Masters = append(plan.Inventory.Masters, config.NodeConfig{Host: s, Connection: login})
	}
	plan.SetDefaults()

	m = &Machines{runner: NewRunner(plan, nil), dir: dir}
	m.runner.Abort = ctx
	m.runner.Selection = &Selection{} // it changes no machine, so each answer has a limit
	m.runner.store = state.At(dir, nil)
	if warnings, err = m.runner.checkLogins(ctx); err != nil {
		m.Close()
		return nil, warnings, err
	}
	return m, warnings, nil
}

// Connect logs in to the machine of a node, which has an address, a platform and a connection.
func (m *Machines) Connect(_ context.Context, node *config.NodeConfig) (connector.Connector, error) {
	one := &config.DeploymentPlan{Inventory: config.InventoryConfig{Masters: []config.NodeConfig{*node}}}
	one.SetDefaults()
	return m.runner.createConnector(&one.Inventory.Masters[0])
}

// KnownHosts are the host keys of the first contacts, in the form of a known_hosts file.
func (m *Machines) KnownHosts() ([]byte, error) {
	data, err := os.ReadFile(m.runner.store.KnownHostsPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// Close ends the sessions with the bastions.
func (m *Machines) Close() {
	m.runner.bastions.close()
	_ = os.RemoveAll(m.dir)
}
