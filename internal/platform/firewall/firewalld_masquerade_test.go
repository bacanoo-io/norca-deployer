// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package firewall

import (
	"errors"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// The masquerade of a firewalld zone applies to traffic leaving through its
// interfaces: on the trusted zone of the bridge it rewrote the source of
// every connection into an allocation to the bridge's address. The CNI
// bridge masquerades the traffic of the allocations itself, so the
// deployer sets none, and removes the one earlier versions set
// (doc/errors.md 7.4).
func TestFirewalldNoMasqueradeIntoTheBridge(t *testing.T) {
	for _, set := range []bool{true, false} {
		c := connector.NewFakeConnector()
		c.Handler = func(cmd string) (string, error, bool) {
			switch {
			case strings.HasPrefix(cmd, "command -v ufw"):
				return "", errors.New("not found"), true
			case strings.HasPrefix(cmd, "command -v firewall-cmd"):
				return "running", nil, true
			case cmd == "firewall-cmd --permanent --zone=trusted --query-masquerade":
				if set {
					return "yes", nil, true
				}
				return "no", errors.New("exit status 1"), true
			}
			return "", nil, false
		}
		s := Spec{Ports: ports, Client: true, OpenEphemeral: true, SSHPorts: []int{22}, ClusterCIDRs: []string{"10.77.0.0/16"}}
		if _, err := Configure(c, s); err != nil {
			t.Fatal(err)
		}
		cmds := strings.Join(c.Commands, "\n")
		if strings.Contains(cmds, "--add-masquerade") {
			t.Fatalf("masquerade on the trusted zone:\n%s", cmds)
		}
		if removed := strings.Contains(cmds, "firewall-cmd --permanent --zone=trusted --remove-masquerade"); removed != set {
			t.Fatalf("set %t: removed %t:\n%s", set, removed, cmds)
		}
	}
}
