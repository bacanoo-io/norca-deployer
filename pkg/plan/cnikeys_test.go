// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"slices"
	"strings"
	"testing"
)

// cni_subnet and cni_plugins are read and applied nowhere: every place that
// sets one is refused, and only that place (the nodes that client_defaults are
// merged into do not set it).
func TestValidateUnappliedCNIKeys(t *testing.T) {
	_, err := Parse([]byte(`
metadata:
  name: test
client_defaults:
  cni_subnet: 172.30.0.0/20
  cni_plugins: [bridge]
node_scaling:
  client:
    cni_subnet: 172.31.0.0/20
    cni_plugins: [bridge]
inventory:
  masters:
    - host: 10.0.0.1
      client_settings:
        cni_subnet: 172.26.16.0/20
  clients:
    - host: 10.0.0.2
    - host: 10.0.0.3
      client_settings:
        cni_plugins: [bridge]
  decommission:
    - host: 10.0.0.4
      role: client
      client_settings:
        cni_subnet: 172.26.32.0/20
        cni_plugins: [bridge]
`), FormatYAML, "")
	if err == nil {
		t.Fatal("a plan that sets cni_subnet and cni_plugins was accepted")
	}

	var want []string
	for _, key := range []string{
		"client_defaults.cni_subnet",
		"client_defaults.cni_plugins",
		"node_scaling.client.cni_subnet",
		"node_scaling.client.cni_plugins",
		"inventory.masters[0].client_settings.cni_subnet",
		"inventory.clients[1].client_settings.cni_plugins",
		"inventory.decommission[0].client_settings.cni_subnet",
		"inventory.decommission[0].client_settings.cni_plugins",
	} {
		want = append(want, key+" is not supported yet: the deployer does not apply it")
	}
	got := strings.Split(strings.TrimPrefix(err.Error(), "configuration validation error: "), "\n")
	if !slices.Equal(got, want) {
		t.Errorf("errors:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
