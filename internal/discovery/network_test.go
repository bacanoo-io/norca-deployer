// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package discovery

import (
	"strings"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

func TestResolveAdvertiseAddress(t *testing.T) {
	cases := map[string]struct {
		cfg  config.NetworkConfig
		want string
	}{
		"prefix": {config.NetworkConfig{InterfacePrefix: "wg"},
			`{{ GetAllInterfaces | include "name" "^wg" | include "type" "IPv4" | exclude "flags" "loopback" | limit 1 | attr "address" }}:4647`},
		"suffix": {config.NetworkConfig{InterfaceSuffix: ".vpn"},
			`{{ GetAllInterfaces | include "name" "\\.vpn$" | include "type" "IPv4" | exclude "flags" "loopback" | limit 1 | attr "address" }}:4647`},
		"exact": {config.NetworkConfig{VPN: &config.VPNConfig{Enabled: true, InterfaceName: "wg0"}},
			`{{ GetInterfaceIP "wg0" }}:4647`},
		"fallback": {config.NetworkConfig{}, "10.0.0.1:4647"},
	}
	for name, tc := range cases {
		got := ResolveAdvertiseAddress(&tc.cfg, "10.0.0.1", 4647)
		if got != tc.want {
			t.Errorf("%s:\n got  %s\n want %s", name, got, tc.want)
		}
		// GetInterfaceIP takes an exact name; a glob never matches.
		if strings.Contains(got, `GetInterfaceIP "wg*"`) {
			t.Errorf("%s: glob passed to GetInterfaceIP", name)
		}
	}
}

// An IPv6 cluster address is bracketed before its port: "fd00::10:4647"
// is another address (doc/errors.md 3.7).
func TestResolveAdvertiseAddressIPv6(t *testing.T) {
	if got := ResolveAdvertiseAddress(&config.NetworkConfig{}, "fd00::10", 4647); got != "[fd00::10]:4647" {
		t.Fatalf("got %s", got)
	}
}
