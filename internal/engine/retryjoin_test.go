// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"strings"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The addresses to join are host:port with an IPv6 host bracketed, the
// servers of the plan and those of federation.join; a join address with
// its own port keeps it (doc/errors.md 3.7).
func TestRetryJoinBracketsIPv6(t *testing.T) {
	plan := &config.DeploymentPlan{
		Inventory:  config.InventoryConfig{Masters: []config.NodeConfig{{Host: "fd00::10"}, {Host: "10.0.0.2"}}},
		Federation: &config.Federation{Join: []string{"fd00::20", "[fd00::21]", "[fd00::22]:5000", "eu.example:4648", "us.example"}},
	}
	var sb strings.Builder
	retryJoin(&sb, plan, 4648, true)
	for _, want := range []string{`"[fd00::10]:4648"`, `"10.0.0.2:4648"`, `"[fd00::20]:4648"`, `"[fd00::21]:4648"`, `"[fd00::22]:5000"`, `"eu.example:4648"`, `"us.example:4648"`} {
		if !strings.Contains(sb.String(), want) {
			t.Errorf("no %s in:\n%s", want, sb.String())
		}
	}
}
