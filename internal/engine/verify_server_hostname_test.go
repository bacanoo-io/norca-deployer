// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
)

const verifyHostnamePlan = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
security:
  tls_enabled: true%s
inventory:
  masters:
    - host: 10.0.0.1
      hostname: s1
  clients:
    - host: 10.0.0.2
      hostname: w1
`

// The agents check the role names of the RPC certificates unless the plan
// turns it off, on the servers and on the clients.
func TestGenerateVerifyServerHostname(t *testing.T) {
	for _, tc := range []struct {
		name, setting, want string
	}{
		{"unset", "", "verify_server_hostname = true"},
		{"true", "\n  verify_server_hostname: true", "verify_server_hostname = true"},
		{"false", "\n  verify_server_hostname: false", "verify_server_hostname = false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := loadPlan(t, strings.Replace(verifyHostnamePlan, "%s", tc.setting, 1))
			server := &plan.Inventory.Masters[0]
			client := &plan.Inventory.Clients[0]
			for _, cfg := range []string{
				GenerateNorcaConfig(server, plan, storage.ResolveNodePaths(server, plan), true, GenOptions{}),
				GenerateNorcaConfig(client, plan, storage.ResolveNodePaths(client, plan), false, GenOptions{}),
			} {
				if !strings.Contains(cfg, tc.want) {
					t.Fatalf("the configuration has no %q:\n%s", tc.want, cfg)
				}
			}
		})
	}
}
