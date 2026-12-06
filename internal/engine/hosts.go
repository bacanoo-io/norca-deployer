// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"

	"github.com/bacanoo-io/norca-deployer/internal/platform/hosts"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
)

// configureHosts makes the section of the deployer in /etc/hosts of a Linux
// node the lines of the hosts section of the plan, or removes it when the
// plan has none. It runs first on a node, so that the names are there for
// the scripts and the package repositories. It marks nothing for a
// restart: the agent does not read the file. Windows nodes are left out.
func (r *Runner) configureHosts(t *target) error {
	lines := r.plan.HostsLines()
	if t.isWindows() {
		if len(lines) > 0 {
			fmt.Printf("    [WARN] [%s] hosts skipped on a Windows node\n", t.node.Host)
		}
		return nil
	}
	wrote := t.wrote
	t.wrote = false
	err := r.runSteps(t, "hosts", []step.Step{hosts.Step(lines)})
	if t.wrote {
		if len(lines) > 0 {
			fmt.Printf("    [OK] [%s] /etc/hosts: %d line(s) of the plan\n", t.node.Host, len(lines))
		} else {
			fmt.Printf("    [OK] [%s] /etc/hosts: the section of the deployer removed\n", t.node.Host)
		}
	}
	t.wrote = t.wrote || wrote
	return err
}
