// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package firewall

import (
	"strings"
	"testing"
)

// A static port of extra_ports reaches a workload in bridge mode too: the
// bridge filter drops new connections into the bridge from other sources
// than ephemeral_cidrs, so the table lets in those of extra_ports to their
// port before the CNI mapping changed it (doc/errors.md 7.4), and not to
// the other ports of the bridge.
func TestExtraPortsReachTheBridge(t *testing.T) {
	s := Spec{
		Ports: ports, Client: true, OpenEphemeral: true, DefaultDeny: true, SSHPorts: []int{22},
		ClusterCIDRs: []string{"10.77.0.0/16"},
		Extra:        []Extra{{Port: "4222", Proto: "tcp", Sources: []string{"10.8.0.0/24"}}, {Port: "7422:7423", Proto: "udp"}},
	}
	want := []string{
		`oifname "nomad" ip saddr 10.8.0.0/24 meta l4proto tcp ct original proto-dst 4222 accept comment "norca:fwd:4222/tcp:10.8.0.0/24"`,
		`oifname "nomad" meta l4proto udp ct original proto-dst 7422-7423 accept comment "norca:fwd:7422:7423/udp:any"`,
	}
	for name, render := range map[string]func(Spec) (string, error){"nftables": RenderNFTables, "bridge filter": RenderNFTablesBridgeFilter} {
		got, err := render(s)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range want {
			i := strings.Index(got, w)
			if i < 0 || i > strings.Index(got, `oifname "nomad" ct state new drop`) {
				t.Errorf("%s: no %q before the drop in:\n%s", name, w, got)
			}
		}
	}
}
