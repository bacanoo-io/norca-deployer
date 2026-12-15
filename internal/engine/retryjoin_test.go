// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"strings"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The addresses to join are the servers of the plan, its own region, as
// host:port with an IPv6 host bracketed (doc/errors.md 3.7).
func TestRetryJoinBracketsIPv6(t *testing.T) {
	plan := &config.DeploymentPlan{
		Inventory: config.InventoryConfig{Masters: []config.NodeConfig{{Host: "fd00::10"}, {Host: "10.0.0.2"}}},
	}
	var sb strings.Builder
	retryJoin(&sb, plan, 4648)
	want := "  server_join {\n    retry_join = [\n      \"[fd00::10]:4648\",\n      \"10.0.0.2:4648\",\n    ]\n  }\n"
	if sb.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", sb.String(), want)
	}
}
