// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// loadHostsPlan writes a plan into a directory of its own and loads it.
func loadHostsPlan(t *testing.T, name, text string) (*DeploymentPlan, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadFromFile(path)
}

func TestHostsLines(t *testing.T) {
	yamlPlan, err := loadHostsPlan(t, "plan.yaml", `
hosts:
  servers: true
  entries:
    - {address: 10.0.5.20, names: [db-1, db-1.example.internal]}
    - {address: "fd00::20", names: [cache-1]}
inventory:
  masters:
    - {host: 203.0.113.10, hostname: server-1, cluster_address: 10.8.0.10}
    - {host: 10.0.0.2, hostname: server-2}
  clients:
    - {host: 10.0.0.9, hostname: client-1}
`)
	if err != nil {
		t.Fatal(err)
	}
	hclPlan, err := loadHostsPlan(t, "plan.hcl", `
hosts {
  servers = true
  entries {
    address = "10.0.5.20"
    names   = ["db-1", "db-1.example.internal"]
  }
  entries {
    address = "fd00::20"
    names   = ["cache-1"]
  }
}

inventory {
  masters {
    host            = "203.0.113.10"
    hostname        = "server-1"
    cluster_address = "10.8.0.10"
  }
  masters {
    host     = "10.0.0.2"
    hostname = "server-2"
  }
  clients {
    host     = "10.0.0.9"
    hostname = "client-1"
  }
}
`)
	if err != nil {
		t.Fatal(err)
	}
	// The servers at the address the other nodes reach them on, the
	// clients not, then the entries in the order of the plan.
	want := []string{
		"10.8.0.10 server-1",
		"10.0.0.2 server-2",
		"10.0.5.20 db-1 db-1.example.internal",
		"fd00::20 cache-1",
	}
	for name, p := range map[string]*DeploymentPlan{"yaml": yamlPlan, "hcl": hclPlan} {
		if err := p.Validate(); err != nil {
			t.Fatalf("%s: validate: %v", name, err)
		}
		if got := p.HostsLines(); !slices.Equal(got, want) {
			t.Errorf("%s: lines %q, want %q", name, got, want)
		}
	}

	// Without the servers: the entries alone; without the section: none.
	yamlPlan.Hosts.Servers = false
	if got := yamlPlan.HostsLines(); !slices.Equal(got, want[2:]) {
		t.Errorf("entries only: %q", got)
	}
	yamlPlan.Hosts = nil
	if got := yamlPlan.HostsLines(); len(got) != 0 {
		t.Errorf("no section: %q", got)
	}
}

func TestHostsValidation(t *testing.T) {
	const masters = `
inventory:
  masters:
    - {host: 10.0.0.1, hostname: server-1}
`
	for name, tc := range map[string]struct {
		plan string
		err  string
	}{
		"empty section": {
			plan: "hosts: {}\n" + masters,
			err:  "hosts: set servers or entries",
		},
		"address that is a name": {
			plan: "hosts:\n  entries:\n    - {address: db.example.com, names: [db-1]}\n" + masters,
			err:  `hosts.entries[0]: address "db.example.com" is not an IP address`,
		},
		"entry without names": {
			plan: "hosts:\n  entries:\n    - {address: 10.0.5.20}\n" + masters,
			err:  "hosts.entries[0] (10.0.5.20): names is empty",
		},
		"name that is no host name": {
			plan: "hosts:\n  entries:\n    - {address: 10.0.5.20, names: [db_1]}\n" + masters,
			err:  `hosts.entries[0] (10.0.5.20): "db_1" is not a host name`,
		},
		"name given twice": {
			plan: "hosts:\n  entries:\n    - {address: 10.0.5.20, names: [db-1]}\n    - {address: 10.0.5.21, names: [DB-1]}\n" + masters,
			err:  `hosts.entries[1] (10.0.5.21): the name "DB-1" is given twice`,
		},
		"entry with the name of a server": {
			plan: "hosts:\n  servers: true\n  entries:\n    - {address: 10.0.5.20, names: [server-1]}\n" + masters,
			err:  `hosts.entries[0] (10.0.5.20): the name "server-1" is given twice`,
		},
		// The address of the agent comes from the interface on the node,
		// which the plan does not know.
		"server reached by a name": {
			plan: "hosts: {servers: true}\nnetwork: {bind_address: 0.0.0.0}\ninventory:\n  masters:\n    - {host: server-1.example.com, hostname: server-1}\n",
			err:  "hosts.servers: master server-1.example.com is reached by a name, not an IP address: give it cluster_address",
		},
		"server without a hostname": {
			plan: "hosts: {servers: true}\ninventory:\n  masters:\n    - {host: 10.0.0.1}\n",
			err:  "hosts.servers: master 10.0.0.1 has no hostname",
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := loadHostsPlan(t, "plan.yaml", tc.plan)
			if err == nil {
				err = p.Validate()
			}
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("got %v, want an error containing %q", err, tc.err)
			}
		})
	}
}
