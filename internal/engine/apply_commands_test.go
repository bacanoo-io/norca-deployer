// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// commandLog notes what is sent to a node, in its order.
type commandLog struct {
	connector.Connector
	mu    sync.Mutex
	lines []string
}

func (c *commandLog) note(format string, args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, fmt.Sprintf(format, args...))
}

// randomRe finds what is another one in each apply: the names of the private files of a
// call, and the digests, as those of the certificates.
var randomRe = regexp.MustCompile(`cli-[0-9a-f]{16}|\b[0-9a-f]{64}\b`)

func (c *commandLog) ExecuteCommand(cmd string) (string, error) {
	same := randomRe.ReplaceAllString(cmd, "X")
	first, _, _ := strings.Cut(same, "\n")
	c.note("$ %.90s #%.4x", first, sha256.Sum256([]byte(same)))
	return c.Connector.ExecuteCommand(cmd)
}

func (c *commandLog) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	data, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	content := "random"
	if !strings.HasSuffix(dest, ".pem") && !strings.HasSuffix(dest, ".body") { // a body has a made password
		content = fmt.Sprintf("#%.4x", sha256.Sum256(randomRe.ReplaceAll(data, []byte("X"))))
	}
	c.note("> %s %04o %s", randomRe.ReplaceAllString(dest, "X"), mode.Perm(), content)
	return c.Connector.CopyFile(bytes.NewReader(data), dest, mode)
}

func (c *commandLog) ReadFile(path string) ([]byte, error) {
	c.note("< %s", path)
	return c.Connector.ReadFile(path)
}

func (c *commandLog) FileExists(path string) (bool, error) {
	c.note("? %s", path)
	return c.Connector.FileExists(path)
}

func (c *commandLog) MkdirAll(path string, mode os.FileMode) error {
	c.note("> %s/ %04o", path, mode.Perm())
	return c.Connector.MkdirAll(path, mode)
}

// threeServersPlan is a cluster of three servers, one of which runs a client, in which the
// nodes have rules for each other.
var threeServersPlan = strings.NewReplacer(
	"inventory:\n", "network: {interface_prefix: eth}\ntuning: {apply_firewall_rules: true, apply_sysctl: true}\n"+
		"libvirt:\n  migration: {enabled: true, interface: eth1}\ninventory:\n",
	"release: {version: v0.2.0}\nsecurity:\n", "release: {version: v0.2.0}\nsecurity:\n  tls_enabled: true\n",
	"    - {host: 10.0.0.1, hostname: s1}\n", "    - {host: 10.0.0.1, hostname: s1}\n    - {host: 10.0.0.2, hostname: s2}\n"+
		"    - {host: 10.0.0.3, hostname: s3, client_settings: {node_pool: infra}}\n",
	"    - {host: 10.0.0.4, hostname: c1}\n", "    - {host: 10.0.0.4, hostname: c1, cluster_address: 10.1.0.4}\n    - {host: 10.0.0.5, hostname: c2}\n",
).Replace(clusterPlan)

// threeServersOnCards is threeServersPlan with the addresses of all nodes on their cards.
var threeServersOnCards = strings.Replace(threeServersPlan, ", cluster_address: 10.1.0.4", "", 1)

// allVote is the Raft configuration in which all servers vote, with the addresses of the plan and of
// the cards.
func allVote(plan *config.DeploymentPlan) string {
	var servers []string
	for i := range plan.Inventory.Masters {
		m := &plan.Inventory.Masters[i]
		name := cmp.Or(m.Hostname, fmt.Sprintf("machine-%d", i+1)) + "." + plan.Metadata.Region
		servers = append(servers, fmt.Sprintf(`{"Node":%q,"Address":"%s:4647","Voter":true}`, name, m.Address()))
	}
	return answer200 + `{"Servers":[` + strings.Join(servers, ",") + `]}`
}

// newThreeServers are the nodes of threeServersPlan before the first apply. The peers of
// Raft are the servers that run.
func newThreeServers(t *testing.T, text string) (*readCluster, *clusterAPI) {
	t.Helper()
	c, f := newClusterRead(t, text)
	for host, h := range c.hosts {
		// The packages of libvirt are there.
		h.files["/etc/libvirt/libvirtd.conf"], h.files["/etc/libvirt/qemu.conf"] = nil, nil
		answerFirst(h, func(cmd string) (string, error, bool) {
			switch {
			case strings.HasPrefix(cmd, "ip -4 -o addr show"):
				last := host[strings.LastIndex(host, ".")+1:]
				if strings.Contains(cmd, "eth1") {
					return "3: eth1    inet 10.2.0." + last + "/24 brd 10.2.0.255 scope global eth1\\\n", nil, true
				}
				return "2: eth0    inet " + host + "/24 brd 10.0.0.255 scope global eth0\\\n" +
					"3: eth1    inet 10.2.0." + last + "/24 brd 10.2.0.255 scope global eth1\\\n", nil, true
			case strings.HasPrefix(cmd, "stat -c '%n %G %a' "):
				return keyStat("libvirt-qemu"), nil, true
			case strings.Contains(cmd, "/v1/operator/raft/configuration"):
				return allVote(c.plan), nil, true
			case strings.Contains(cmd, "/v1/status/peers"):
				return answer200 + `["10.0.0.1:4647","10.0.0.2:4647","10.0.0.3:4647"]`, nil, true
			}
			return "", nil, false
		})
	}
	return c, f
}

// An apply of the whole plan sends the same to each node as it always did: a new cluster,
// a cluster without a change, and one with another configuration, whose servers restart one
// after the other. testdata has the digests of what the nodes got, which -update writes
// after a change that is meant.
func TestApply_Commands(t *testing.T) {
	testApplyCommands(t, threeServersPlan, "apply_commands.golden")
}

// The same cluster, whose plan names no network card: the nodes are asked for none, and all
// addresses are those of the plan.
func TestApply_CommandsWithoutCard(t *testing.T) {
	const card = "network: {interface_prefix: eth}\n"
	if !strings.Contains(threeServersPlan, card) {
		t.Fatal("the plan has no card to take out")
	}
	testApplyCommands(t, strings.Replace(threeServersPlan, card, "", 1), "apply_commands_no_card.golden")
}

func testApplyCommands(t *testing.T, plan, golden string) {
	t.Helper()
	c, f := newThreeServers(t, plan)
	f.applies = true
	var got []string
	sent := map[string][]string{} // by the line of the digest
	apply := func(name string) {
		t.Helper()
		r := c.runner()
		logs := map[string]*commandLog{}
		for host, h := range c.hosts {
			logs[host] = &commandLog{Connector: h}
		}
		r.connect = func(n *config.NodeConfig) (connector.Connector, error) { return logs[n.Host], nil }
		var err error
		if out := captureStdout(t, func() { err = r.Apply(t.Context()) }); err != nil {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
		for _, host := range slices.Sorted(maps.Keys(logs)) {
			lines := logs[host].lines
			line := fmt.Sprintf("%x %d %s, %s", sha256.Sum256([]byte(strings.Join(lines, "\n"))), len(lines), name, host)
			got = append(got, line)
			sent[line] = lines
		}
	}
	apply("a new cluster")
	for _, h := range c.hosts {
		h.fresh = false
	}
	apply("no change")
	c.plan.Metadata.Datacenter = "dc9"
	apply("another configuration")

	file := filepath.Join("testdata", golden)
	if *update {
		if err := os.WriteFile(file, []byte(strings.Join(got, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	for _, line := range got {
		if !slices.Contains(want, line) {
			t.Errorf("an apply sends something else now. Digest, number and node:\n%s\nwant:\n%s\nIt sent\n%s",
				line, strings.Join(want, "\n"), strings.Join(sent[line], "\n"))
			return // the others mostly have the same cause
		}
	}
	if len(got) != len(want) {
		t.Errorf("%d nodes, want %d", len(got), len(want))
	}
}
