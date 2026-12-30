// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// hasCards gives a machine network cards, each "ADDRESS NAME", in the order of its system.
func hasCards(h *previewHost, cards ...string) {
	answerFirst(h, func(cmd string) (string, error, bool) {
		var b strings.Builder
		for i, c := range cards {
			addr, name, _ := strings.Cut(c, " ")
			switch {
			case cmd == windowsCards && h.windows:
				fmt.Fprintf(&b, "%s %s\r\n", addr, base64.StdEncoding.EncodeToString([]byte(name)))
			case cmd == linuxCards || strings.HasPrefix(cmd, linuxCards+" dev '"+name+"' "):
				fmt.Fprintf(&b, "%d: %s    inet %s/24 brd 10.255.255.255 scope global %s\\       valid_lft forever preferred_lft forever\n", i+1, name, addr, name)
			}
		}
		return b.String(), nil, cmd == windowsCards || strings.HasPrefix(cmd, linuxCards)
	})
}

func TestReadCards(t *testing.T) {
	win := func(addr, name string) string {
		return addr + " " + base64.StdEncoding.EncodeToString([]byte(name)) + "\r\n"
	}
	for _, tt := range []struct {
		name    string
		windows bool
		out     string
		want    string
	}{
		{name: "Debian", out: "1: lo    inet 127.0.0.1/8 scope host lo\\       valid_lft forever preferred_lft forever\n" +
			"2: eth0    inet 10.0.0.1/24 brd 10.0.0.255 scope global dynamic eth0\\       valid_lft 80000sec preferred_lft 80000sec\n" +
			"2: eth0    inet 10.0.0.9/24 brd 10.0.0.255 scope global secondary eth0:1\\       valid_lft forever preferred_lft forever\n",
			want: "lo 127.0.0.1, eth0 10.0.0.1, eth0 10.0.0.9"},
		{name: "BusyBox", out: "1: lo    inet 127.0.0.1/8 scope host lo\\       valid_lft forever preferred_lft forever\n" +
			"5: wg0    inet 10.8.0.4/24 scope global wg0\\       valid_lft forever preferred_lft forever\n", want: "lo 127.0.0.1, wg0 10.8.0.4"},
		{name: "a container", out: "7: eth0@if5    inet 172.17.0.2/16 brd 172.17.255.255 scope global eth0\\       valid_lft forever preferred_lft forever\n",
			want: "eth0 172.17.0.2"},
		{name: "a tunnel to one address", out: "4: tun0    inet 10.8.0.6 peer 10.8.0.5/32 scope global tun0\\       valid_lft forever preferred_lft forever\n",
			want: "tun0 10.8.0.6"},
		{name: "a dot and a colon in the name", out: "4: eth0.100    inet 10.8.0.6/24 scope global eth0.100\n5: br:1    inet 10.9.0.6/24 scope global br:1\n",
			want: "eth0.100 10.8.0.6, br:1 10.9.0.6"},
		{name: "a zone, which can have any text", out: "4: wg0    inet6 fe80::1%x'y/64 scope link\n4: wg0    inet6 2001:db8::4/64 scope global\n",
			want: "wg0 2001:db8::4"},
		{name: "no address", out: ""},
		{name: "other lines", out: "sudo: unable to resolve host s1\n\n4: eth1    inet x/24\n"},
		{name: "Windows", windows: true, out: win("127.0.0.1", "Loopback Pseudo-Interface 1") + win("10.0.0.9", "Ethernet 2") + win("10.8.0.9", "Netzwerk äöü €") + "\r\n",
			want: "Loopback Pseudo-Interface 1 127.0.0.1, Ethernet 2 10.0.0.9, Netzwerk äöü € 10.8.0.9"},
		{name: "other lines on Windows", windows: true, out: "WARNING: x\r\n10.0.0.9\r\n10.0.0.9 %%%\r\nx " + base64.StdEncoding.EncodeToString([]byte("wg0")) + "\r\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			conn := connector.NewFakeConnector()
			question := linuxCards
			if tt.windows {
				question = windowsCards
			}
			conn.Responses[question] = tt.out
			cards, err := readCards(conn, tt.windows)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, c := range cards {
				got = append(got, c.card+" "+c.addr.String())
			}
			if strings.Join(got, ", ") != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// A command that fails is an error with its output, and not a machine without cards.
func TestReadCards_Fails(t *testing.T) {
	conn := connector.NewFakeConnector()
	conn.Handler = func(string) (string, error, bool) { return "sh: ip: not found\n", errors.New("exit status 127"), true }
	const want = "the addresses of its network cards cannot be read: exit status 127 (output: sh: ip: not found)"
	if _, err := readCards(conn, false); err == nil || err.Error() != want {
		t.Errorf("error %v, want %s", err, want)
	}

	// The output of another machine can have anything, and a lot of it.
	conn.Handler = func(string) (string, error, bool) {
		return "\x1b[2Jbad\nline " + strings.Repeat("x", 5000), errors.New("exit status 1"), true
	}
	_, err := readCards(conn, false)
	if err == nil || len(err.Error()) > 500 || !strings.Contains(err.Error(), `(output: \x1b[2Jbad\x0aline xxx`) || !strings.Contains(err.Error(), "more characters)") {
		t.Errorf("error %v", err)
	}
}

// The deployer takes the address that the template of the agent takes (discovery.cardTemplate).
func TestCardAddress(t *testing.T) {
	wg0 := config.Card{Name: "wg0"}
	inRange := func(network string) config.Card { return config.Card{Network: netip.MustParsePrefix(network)} }
	for _, tt := range []struct {
		name string
		card config.Card
		have string
		want string
	}{
		{"the order of the system counts, and not the size", wg0, "wg0 10.8.0.5, wg0 10.8.0.2", "10.8.0.5"},
		{"link-local first", wg0, "wg0 169.254.3.4, wg0 10.8.0.2", "10.8.0.2"},
		{"only link-local", wg0, "wg0 169.254.3.4", ""},
		{"only loopback", wg0, "wg0 127.0.0.2", ""},
		{"wg0 beside wg01", wg0, "wg01 10.9.0.2, wg0 10.8.0.2", "10.8.0.2"},
		{"another card", wg0, "eth0 10.1.0.2", ""},
		{"a prefix takes the first card", config.Card{Prefix: "wg"}, "lo 127.0.0.1, wg1 10.8.0.2, wg2 10.8.0.3", "10.8.0.2"},
		{"a prefix, and the first card has only a link-local one", config.Card{Prefix: "wg"}, "wg1 169.254.3.4, wg2 10.8.0.3", "10.8.0.3"},
		{"a suffix without the loopback", config.Card{Suffix: "0"}, "l0 127.0.0.1, wg0 10.8.0.3", "10.8.0.3"},
		{"no card", wg0, "", ""},
		{"the address of no machine", wg0, "wg0 0.0.0.0, wg0 10.8.0.2", "10.8.0.2"},
		{"the address of all machines", wg0, "wg0 255.255.255.255, wg0 10.8.0.2", "10.8.0.2"},
		{"the address of a group", wg0, "wg0 224.0.0.1, wg0 10.8.0.2", "10.8.0.2"},
		{"IPv6 first", wg0, "wg0 2001:db8::2, wg0 10.8.0.2", "10.8.0.2"},
		{"only IPv6", wg0, "wg0 2001:db8::2", ""},
		{"a range, and the name does not count", inRange("10.8.0.0/16"), "lo 127.0.0.1, eth0 10.0.0.2, enp7s0 10.8.0.2", "10.8.0.2"},
		{"a range, and the first address of the card", inRange("10.8.0.0/16"), "ens5 10.9.0.1, ens5 10.8.3.5, ens5 10.8.0.2", "10.8.3.5"},
		{"a range, and one card is outside", inRange("10.8.0.0/24"), "eth1 10.8.1.2, eth2 10.8.0.2", "10.8.0.2"},
		{"a range, and two cards", inRange("10.8.0.0/16"), "eth1 10.8.1.2, eth2 10.8.0.2", ""},
		{"a range, and two cards with the same address", inRange("10.8.0.0/16"), "eth1 10.8.0.2, br0 10.8.0.2", ""},
		{"a range, and nothing there", inRange("10.8.0.0/16"), "eth0 10.0.0.2", ""},
		{"a range without the bridges for containers", inRange("172.16.0.0/12"),
			"docker0 172.17.0.1, br-0123456789ab 172.18.0.1, docker_gwbridge 172.19.0.1, " + firewall.DefaultBridge + " 172.26.64.1, br-lan 172.20.0.2", "172.20.0.2"},
		{"a range with only a bridge for containers", inRange("172.16.0.0/12"), "docker0 172.17.0.1", ""},
		{"a bridge for containers by its name", config.Card{Name: "docker0"}, "eth0 172.20.0.2, docker0 172.17.0.1", "172.17.0.1"},
		{"a range with addresses that do not count", inRange("0.0.0.0/1"), "lo 127.0.0.1, eth0 10.0.0.2", "10.0.0.2"},
		{"a range with link-local addresses", inRange("160.0.0.0/3"), "eth0 169.254.3.4, eth1 172.16.0.2", "172.16.0.2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := addressOf(tt.card, cardsOf(t, tt.have)); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// The message about a card that is not there has some of the others, and no text that a terminal
// acts on.
func TestNoAddress_ManyCards(t *testing.T) {
	addr := func(i int) netip.Addr { return netip.AddrFrom4([4]byte{10, 1, byte(i / 256), byte(i)}) }
	var have []cardAddress
	for i := range 300 {
		have = append(have, cardAddress{"kube-ipvs0", addr(i)})
	}
	for i := range 40 {
		have = append(have, cardAddress{fmt.Sprintf("veth%d", i), addr(1000 + i)})
	}
	const want = "it has no network card wg0 with an IPv4 address. It has kube-ipvs0 (10.1.0.0, 10.1.0.1, 10.1.0.2 and 297 more), " +
		"veth0 (10.1.3.232), veth1 (10.1.3.233), veth2 (10.1.3.234), veth3 (10.1.3.235), veth4 (10.1.3.236), veth5 (10.1.3.237), " +
		"veth6 (10.1.3.238), veth7 (10.1.3.239), veth8 (10.1.3.240) and 31 more"
	if got := noAddress(config.Card{Name: "wg0"}, have); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	have = []cardAddress{{"x\x1b[2J\n", addr(1)}}
	if got, want := noAddress(config.Card{Name: "wg0"}, have), `It has x\x1b[2J\x0a (10.1.0.1)`; !strings.HasSuffix(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	have = nil
	for i := range 40 {
		have = append(have, cardAddress{"wg0", netip.AddrFrom4([4]byte{169, 254, 0, byte(i)})})
	}
	if got, want := noAddress(config.Card{Name: "wg0"}, have), "has only 169.254.0.0, 169.254.0.1, 169.254.0.2 and 37 more, which other machines cannot use"; !strings.HasSuffix(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// The message about a range says that the bridges for containers do not count, if one of them is in it.
func TestNoAddress_Bridges(t *testing.T) {
	card := config.Card{Network: netip.MustParsePrefix("172.16.0.0/12")}
	for have, want := range map[string]string{
		"eth0 10.0.0.1, docker0 172.17.0.1":                    "it has no address in 172.16.0.0/12, where the bridges for containers do not count. It has eth0 (10.0.0.1), docker0 (172.17.0.1)",
		"eth0 10.0.0.1, docker0 10.1.0.1":                      "it has no address in 172.16.0.0/12. It has eth0 (10.0.0.1), docker0 (10.1.0.1)",
		"eth0 172.16.0.2, docker0 172.17.0.1, eth1 172.16.0.3": "it has addresses in 172.16.0.0/12 on more than one network card: eth0 (172.16.0.2), eth1 (172.16.0.3)",
	} {
		if got := noAddress(card, cardsOf(t, have)); got != want {
			t.Errorf("%s:\ngot  %s\nwant %s", have, got, want)
		}
	}
}

// cardsOf reads "NAME ADDRESS, NAME ADDRESS".
func cardsOf(t *testing.T, text string) []cardAddress {
	t.Helper()
	conn := connector.NewFakeConnector()
	var b strings.Builder
	for i, c := range strings.Split(text, ", ") {
		if name, addr, ok := strings.Cut(c, " "); ok {
			fmt.Fprintf(&b, "%d: %s    inet %s/24 scope global %s\n", i+1, name, addr, name)
		}
	}
	conn.Responses[linuxCards] = b.String()
	res, err := readCards(conn, false)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// The nodes of cardPlan in both formats. The addresses of all are on the card wg0, and the
// address of the login is another one.
const (
	cardPlanYAML = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
security: {tls_enabled: true}
hosts: {servers: true}
tuning: {apply_firewall_rules: true}
libvirt: {migration: {enabled: true}}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1, cluster_interface: wg0}
    - {host: 10.0.0.2, hostname: s2, cluster_interface: wg0, client_settings: {node_pool: infra}}
  clients:
    - {host: 10.0.0.4, hostname: c1, cluster_interface: wg0}
    - {host: 10.0.0.5, hostname: c2, cluster_interface: wg0}
`
	cardPlanHCL = `
metadata {
  name   = "prod"
  region = "eu"
}
release {
  version = "v0.2.0"
}
security {
  tls_enabled = true
}
hosts {
  servers = true
}
tuning {
  apply_firewall_rules = true
}
libvirt {
  migration {
    enabled = true
  }
}
inventory {
  masters {
    host              = "10.0.0.1"
    hostname          = "s1"
    cluster_interface = "wg0"
  }
  masters {
    host              = "10.0.0.2"
    hostname          = "s2"
    cluster_interface = "wg0"
    client_settings {
      node_pool = "infra"
    }
  }
  clients {
    host              = "10.0.0.4"
    hostname          = "c1"
    cluster_interface = "wg0"
  }
  clients {
    host              = "10.0.0.5"
    hostname          = "c2"
    cluster_interface = "wg0"
  }
}
`
)

// cardCluster are the machines of a plan in the format of a file ending. The one with the host
// 10.0.0.N has the address 10.8.0.N on wg0, which is "Ethernet 2" on Windows.
func cardCluster(t *testing.T, ext, text string) *readCluster {
	t.Helper()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"plan." + ext: text})
	c := readClusterOf(t, loadPlanFile(t, filepath.Join(dir, "plan."+ext)))
	var peers []string
	for _, n := range c.plan.Inventory.Masters {
		peers = append(peers, fmt.Sprintf("%q", n.Hostname+":4647"))
	}
	for host, h := range c.hosts {
		agreeHost(h)
		if !h.windows {
			libvirtHost(h)
			for _, p := range []string{"/etc/libvirt/virtproxyd.conf", "/etc/conf.d/libvirtd"} { // of the packages
				h.files[p] = []byte("# libvirt\n")
			}
		}
		last := "." + host[len(host)-1:]
		card := "wg0"
		if h.windows {
			card = "Ethernet 2"
		}
		hasCards(h, "127.0.0.1 lo", host+" eth0", "10.8.0"+last+" "+card, "10.9.0"+last+" "+card, "172.17.0.1 docker0")
		answerFirst(h, func(cmd string) (string, error, bool) {
			switch {
			case strings.Contains(cmd, "/v1/status/peers"):
				return answer200 + "[" + strings.Join(peers, ",") + "]", nil, true
			case strings.Contains(cmd, "/v1/operator/raft/configuration"):
				return allVote(c.plan), nil, true
			}
			return "", nil, false
		})
	}
	return c
}

// fileOf is the file of a host whose path ends with name.
func fileOf(t *testing.T, h *previewHost, name string) string {
	t.Helper()
	for p, data := range h.files {
		if strings.HasSuffix(p, name) {
			return string(data)
		}
	}
	t.Fatalf("no file %s", name)
	return ""
}

// has says that a text has all of want and nothing of not.
func has(t *testing.T, where, text string, want, not []string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(text, s) {
			t.Errorf("%s does not have %q:\n%s", where, s, text)
		}
	}
	for _, s := range not {
		if strings.Contains(text, s) {
			t.Errorf("%s has %q:\n%s", where, s, text)
		}
	}
}

// Each place that has the address of a node gets the one of its card: for every family, and in
// both formats of a plan.
func TestApply_AddressOfCard(t *testing.T) {
	for _, family := range []struct {
		name, probe string
		windows     bool // c2 is a Windows machine
	}{
		{name: "debian", probe: debianProbe}, {name: "rhel", probe: rhelProbe}, {name: "alpine", probe: alpineProbe},
		{name: "windows", probe: debianProbe, windows: true},
	} {
		for ext, text := range map[string]string{"yaml": cardPlanYAML, "hcl": cardPlanHCL} {
			t.Run(family.name+" "+ext, func(t *testing.T) {
				if family.windows {
					text = strings.NewReplacer("hostname: c2, cluster_interface: wg0", `hostname: c2, platform: windows, cluster_interface: "Ethernet 2"`,
						"    hostname          = \"c2\"\n    cluster_interface = \"wg0\"\n",
						"    hostname          = \"c2\"\n    platform          = \"windows\"\n    cluster_interface = \"Ethernet 2\"\n").Replace(text)
				}
				c := cardCluster(t, ext, text)
				for _, h := range c.hosts {
					h.probe = family.probe
					if family.probe == debianProbe {
						continue
					}
					// Another group has the keys of qemu, and another unit listens.
					answerFirst(h, func(cmd string) (string, error, bool) {
						if strings.HasPrefix(cmd, "systemctl is-active --quiet 'virtproxyd-tls.socket'") {
							return "active\n", nil, true
						}
						return keyStat("qemu"), nil, strings.HasPrefix(cmd, "stat -c '%n %G %a' '/etc/pki/")
					})
				}
				var r *Runner
				out := captureStdout(t, func() {
					r = c.runner()
					if err := r.Apply(t.Context()); err != nil {
						t.Fatal(err)
					}
				})
				if strings.Contains(out, "had the address") {
					t.Errorf("the first apply tells of another address:\n%s", out)
				}
				for host, h := range c.hosts {
					last := "." + host[len(host)-1:]
					server := host == "10.0.0.1" || host == "10.0.0.2"

					// The agent: a template for its own address, and the addresses of all servers.
					own := `{{ with GetAllInterfaces | include \"name\" \"^wg0$\" | include \"type\" \"IPv4\" | exclude \"network\" \"127.0.0.0/8\" | ` +
						`exclude \"network\" \"169.254.0.0/16\" | limit 1 | attr \"address\" }}{{ . }}`
					none := `{{ else }}this machine has no address on the network card {{ \"wg0\" }}{{ end }}"`
					if h.windows {
						own, none = strings.Replace(own, "wg0", "Ethernet 2", 1), strings.Replace(none, "wg0", "Ethernet 2", 1)
					}
					want := []string{`http = "127.0.0.1 ` + own + none, `rpc  = "` + own + none, `serf = "` + own + `:4648` + none}
					if server {
						want = append(want, `"10.8.0.1:4648"`, `"10.8.0.2:4648"`)
					}
					if host != "10.0.0.1" { // the others run a client
						want = append(want, `"10.8.0.1:4647"`, `"10.8.0.2:4647"`)
					}
					has(t, host+": norca.hcl", fileOf(t, h, "norca.hcl"), want, []string{"10.0.0.", "10.9.0.", "172.17."})

					// The certificate of a server: host and the address.
					if server {
						cert, err := parseCertificatePEM([]byte(fileOf(t, h, "server.pem")))
						if err != nil {
							t.Fatal(err)
						}
						if got, want := fmt.Sprint(cert.IPAddresses), "[127.0.0.1 "+host+" 10.8.0"+last+"]"; got != want {
							t.Errorf("%s: the certificate is for %s, want %s", host, got, want)
						}
					}
					if h.windows {
						continue
					}

					// The names of the servers.
					has(t, host+": /etc/hosts", strings.Join(h.cmds, "\n"), []string{"10.8.0.1 s1", "10.8.0.2 s2"}, []string{"10.0.0.1 s1", "10.0.0.2 s2"})

					// The direct migration between the clients of Linux, and that of VMs.
					if host != "10.0.0.1" {
						from := []string{"10.8.0.2/32", "10.8.0.4/32", "10.8.0.5/32"}
						var not []string
						if family.windows {
							from, not = from[:2], from[2:]
						}
						has(t, host+": the firewall", string(h.files[firewall.NFTRulesetPath]), from, append(not, "10.0.0.", "10.8.0.1/32", "172.17.0.1/32"))
					}
				}
				wantVMs := map[string]string{"s2": "10.8.0.2", "c1": "10.8.0.4", "c2": "10.8.0.5"}
				if family.windows {
					delete(wantVMs, "c2")
				}
				if !maps.Equal(r.libvirtAddrs, wantVMs) {
					t.Errorf("the VMs migrate over %v, want %v", r.libvirtAddrs, wantVMs)
				}
				if got, want := deployerNodes(t, r), map[string]string{"s1": "10.8.0.1", "s2": "10.8.0.2", "c1": "10.8.0.4", "c2": "10.8.0.5"}; !maps.Equal(got, want) {
					t.Errorf("deployer_nodes has %v, want %v", got, want)
				}
				inst, err := state.OpenReadOnly(c.plan, nil).LoadInstalled("eu")
				if err != nil {
					t.Fatal(err)
				}
				for _, key := range inst.Keys() {
					if got, want := inst.Nodes[key].ClusterAddress, deployerNodes(t, r)[key]; got != want {
						t.Errorf("the list of installed nodes has %q for %s, want %q", got, key, want)
					}
				}

				// A plan after it finds nothing to do.
				for _, h := range c.hosts {
					h.fresh, h.writes = false, 0
				}
				for _, n := range c.preview(t) {
					if got := counted(n); len(got) != 0 || n.Restart || n.Error != "" {
						t.Errorf("%s after the apply: %q, restart %t, error %q", n.Host, got, n.Restart, n.Error)
					}
				}
			})
		}
	}
}

// deployerNodes are the addresses in the value of the Rigger stack.
func deployerNodes(t *testing.T, r *Runner) map[string]string {
	t.Helper()
	res := map[string]string{}
	captureStdout(t, func() {
		v, err := r.riggerNodes(&config.RiggerConfig{PassNodes: true})
		if err != nil {
			t.Fatal(err)
		}
		for name, n := range v.(map[string]any) {
			res[name] = n.(map[string]any)["address"].(string)
		}
	})
	return res
}

// appliedCardCluster is cardCluster after an apply.
func appliedCardCluster(t *testing.T, text string) *readCluster {
	t.Helper()
	c := cardCluster(t, "yaml", text)
	c.apply(t)
	return c
}

// A server whose card has another address gets a new certificate, and all agents the new list of
// the servers. A plan says so before, and nothing is refused.
func TestApply_ServerMoved(t *testing.T) {
	c := appliedCardCluster(t, cardPlanYAML)
	hasCards(c.hosts["10.0.0.1"], "10.0.0.1 eth0", "10.8.0.21 wg0")
	const says = "the server s1 had the address 10.8.0.1 before and has 10.8.0.21 (wg0) now: the lists of the servers change on all nodes, and their agents restart"

	r := c.runner()
	nodes, err := c.previewWith(t, r)
	if err != nil {
		t.Fatal(err)
	}
	if n := r.Notes(); len(n.Refusals) != 0 || !slices.Contains(n.Warnings, says) {
		t.Errorf("the plan says %+v, want the warning %q", n, says)
	}
	for _, n := range nodes {
		if !n.Restart || !slices.Contains(counted(n), "update /etc/norca.d/norca.hcl") {
			t.Errorf("%s: %q, restart %t", n.Host, counted(n), n.Restart)
		}
	}
	if out := c.applyKeep(t); strings.Count(out, "[WARN] "+says+"\n") != 1 {
		t.Errorf("the apply does not say it once:\n%s", out)
	}
	cert, err := parseCertificatePEM([]byte(fileOf(t, c.hosts["10.0.0.1"], "server.pem")))
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(cert.IPAddresses); got != "[127.0.0.1 10.0.0.1 10.8.0.21]" {
		t.Errorf("the certificate is for %s", got)
	}
	for host, h := range c.hosts {
		port := "4647"
		if host == "10.0.0.1" { // it runs no client
			port = "4648"
		}
		has(t, host, fileOf(t, h, "norca.hcl"), []string{`"10.8.0.21:` + port, `"10.8.0.2:` + port}, []string{"10.8.0.1:"})
	}
	if out := c.applyKeep(t); strings.Contains(out, "had the address") {
		t.Errorf("the next apply says it again:\n%s", out)
	}

	// A node that no apply finished had no address that the others use.
	c.changeList(t, func(nodes map[string]*state.InstalledNode) {
		nodes["s1"].State, nodes["s1"].ClusterAddress = state.StateInstalling, "10.8.0.1"
	})
	for _, h := range c.hosts {
		h.writes = 0
	}
	r = c.runner()
	if nodes, err = c.previewWith(t, r); err != nil {
		t.Fatal(err)
	}
	if n := r.Notes(); strings.Contains(strings.Join(n.Warnings, "\n"), "had the address") || nodes[0].AddressBefore != "" {
		t.Errorf("a node that was never installed: %q, %+v", n.Warnings, nodes[0])
	}
}

// What stops a run before its first change. A plan shows the same as a refusal. All nodes are in
// one error.
func TestApply_CardRefused(t *testing.T) {
	const head = "the addresses of these nodes in the cluster cannot be used (nothing was changed):\n - "
	byRange := strings.ReplaceAll(cardPlanYAML, "cluster_interface: wg0", "cluster_network: 10.8.0.0/16")
	withKeys := strings.NewReplacer(", cluster_interface: wg0", "", "hosts: {servers: true}", "network: {interface_prefix: wg}").Replace(cardPlanYAML)
	for _, tt := range []struct {
		name  string
		plan  string
		cards map[string][]string
		want  string
	}{
		{name: "cards that are not there", plan: cardPlanYAML, cards: map[string][]string{
			"10.0.0.1": {"127.0.0.1 lo", "10.0.0.1 eth0", "10.0.0.8 eth0", "10.8.0.1 wg01"}, "10.0.0.5": {}},
			want: "s1: it has no network card wg0 with an IPv4 address. It has eth0 (10.0.0.1, 10.0.0.8), wg01 (10.8.0.1). Set cluster_interface to the right card, cluster_network to the range of the cluster network, or cluster_address\n" +
				" - c2: it has no network card wg0 with an IPv4 address. It has no other one either. Set cluster_interface to the right card, cluster_network to the range of the cluster network, or cluster_address"},
		{name: "an address that does not count", plan: cardPlanYAML, cards: map[string][]string{"10.0.0.4": {"10.0.0.4 eth0", "169.254.7.7 wg0"}},
			want: "c1: its network card wg0 has only 169.254.7.7, which other machines cannot use. Set cluster_address"},
		{name: "the same address", plan: strings.ReplaceAll(cardPlanYAML, "wg0", "docker0"),
			want: "s1 (docker0), s2 (docker0), c1 (docker0) and c2 (docker0) have the same address 172.17.0.1. Set cluster_interface to the card of the cluster, cluster_network to its range, or cluster_address"},
		{name: "the address of a node whose plan tells it", plan: strings.Replace(cardPlanYAML, "hostname: s1, cluster_interface: wg0", "hostname: s1, cluster_address: 10.8.0.4", 1),
			want: "s1 (cluster_address) and c1 (wg0) have the same address 10.8.0.4. Set cluster_interface to the card of the cluster, cluster_network to its range, or cluster_address"},
		{name: "the same address on a card of network", plan: withKeys, cards: map[string][]string{"10.0.0.5": {"10.8.0.4 wg1"}},
			want: "c1 (wg*) and c2 (wg*) have the same address 10.8.0.4. Set cluster_interface to the card of the cluster, cluster_network to its range, or cluster_address"},
		{name: "nothing in the range", plan: byRange, cards: map[string][]string{"10.0.0.1": {"127.0.0.1 lo", "10.0.0.1 eth0", "10.9.0.1 enp7s0"}, "10.0.0.5": {}},
			want: "s1: it has no address in 10.8.0.0/16. It has eth0 (10.0.0.1), enp7s0 (10.9.0.1). Set cluster_network to the range of the cluster network, or cluster_address\n" +
				" - c2: it has no address in 10.8.0.0/16. It has no other one either. Set cluster_network to the range of the cluster network, or cluster_address"},
		{name: "two cards in the range", plan: byRange, cards: map[string][]string{"10.0.0.4": {"10.0.0.4 eth0", "10.8.0.4 eth1", "10.8.0.14 eth1", "10.8.9.1 virbr0"}},
			want: "c1: it has addresses in 10.8.0.0/16 on more than one network card: eth1 (10.8.0.4, 10.8.0.14), virbr0 (10.8.9.1). " +
				"Set cluster_network to a smaller range, cluster_interface to the right card, or cluster_address"},
		{name: "the same address in the range", plan: byRange, cards: map[string][]string{"10.0.0.5": {"10.8.0.4 enp7s\x1b0"}},
			want: "c1 (wg0) and c2 (enp7s\\x1b0) have the same address 10.8.0.4. Set cluster_interface to the card of the cluster, cluster_network to its range, or cluster_address"},
		// The names of the servers need an IP address, and host is a name.
		{name: "a card of network that has to be there", cards: map[string][]string{"10.0.0.1": {"10.0.0.1 eth0"}},
			plan: strings.NewReplacer("network: {interface_prefix: wg}", "network: {interface_prefix: wg}\nhosts: {servers: true}", "host: 10.0.0.1", "host: server-1").Replace(withKeys),
			want: "s1: it has no network card wg* with an IPv4 address. It has eth0 (10.0.0.1). Set cluster_interface to the right card, cluster_network to the range of the cluster network, or cluster_address"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := cardCluster(t, "yaml", strings.Replace(tt.plan, "libvirt: {migration: {enabled: true}}\n", "", 1))
			for host, cards := range tt.cards {
				h := c.hosts[host]
				if h == nil {
					h = c.hosts["server-1"]
				}
				hasCards(h, cards...)
			}
			run := c.limitedApply(t, nil)
			if run.err == nil || run.err.Error() != head+tt.want {
				t.Errorf("the apply ends with\n%v\nwant\n%s", run.err, head+tt.want)
			}
			for host := range c.hosts {
				if got := run.logs[host].changes(); len(got) > 0 {
					t.Errorf("%s was changed: %q", host, got)
				}
			}
			r := c.runner()
			nodes, err := c.previewWith(t, r)
			if err != nil {
				t.Fatal(err)
			}
			if got := r.Notes().Refusals; !slices.Equal(got, []Refusal{{head + tt.want}}) {
				t.Errorf("the plan refuses with\n%v\nwant\n%s", got, head+tt.want)
			}
			for _, n := range nodes { // they are compared all the same
				if n.Error != "" || len(n.Changes) == 0 {
					t.Errorf("%s: error %q, %d changes", n.Host, n.Error, len(n.Changes))
				}
			}
		})
	}
}

func TestStopsWithoutCard(t *testing.T) {
	names := &config.HostsConfig{Servers: true}
	for _, tt := range []struct {
		name     string
		host     string
		isMaster bool
		hosts    *config.HostsConfig
		card     config.Card
		want     bool
	}{
		{name: "the plan names the card of the node", host: "10.0.0.1", card: config.Card{Name: "wg0", Required: true}, want: true},
		{name: "a server with a name", host: "s1", isMaster: true, hosts: names, card: config.Card{Prefix: "wg"}, want: true},
		{name: "a server with an address", host: "10.0.0.1", isMaster: true, hosts: names, card: config.Card{Prefix: "wg"}},
		{name: "a client with a name", host: "c1", hosts: names, card: config.Card{Prefix: "wg"}},
		{name: "only names of the plan", host: "s1", isMaster: true, hosts: &config.HostsConfig{}, card: config.Card{Prefix: "wg"}},
		{name: "no names", host: "s1", isMaster: true, card: config.Card{Prefix: "wg"}},
	} {
		if got := stopsWithoutCard(&config.DeploymentPlan{Hosts: tt.hosts}, &config.NodeConfig{Host: tt.host}, tt.isMaster, tt.card); got != tt.want {
			t.Errorf("%s: %t, want %t", tt.name, got, tt.want)
		}
	}
}

// A card of the keys of network may come with the first apply, from a script of the plan. Until
// then the nodes use the address of the plan, and the run says so.
func TestApply_CardOfNetworkMissing(t *testing.T) {
	c := cardCluster(t, "yaml", strings.NewReplacer(", cluster_interface: wg0", "", "hosts: {servers: true}", "hosts: {servers: true}\nnetwork: {interface_suffix: g0}").Replace(cardPlanYAML))
	hasCards(c.hosts["10.0.0.1"], "127.0.0.1 lo", "10.0.0.1 eth0")
	hasCards(c.hosts["10.0.0.4"], "10.0.0.4 eth0", "169.254.1.1 wg0")
	out := c.applyKeep(t)
	const end = ". The other nodes get its host %s for now. If a script of the plan makes the card, the next apply changes their files again; cluster_address avoids that\n"
	for _, want := range []string{
		"    [WARN] [10.0.0.1] it has no network card *g0 with an IPv4 address. It has eth0 (10.0.0.1)" + fmt.Sprintf(end, "10.0.0.1"),
		"    [WARN] [10.0.0.4] its network card *g0 has only 169.254.1.1, which other machines cannot use" + fmt.Sprintf(end, "10.0.0.4"),
	} {
		if strings.Count(out, want) != 1 {
			t.Errorf("the apply does not say %q\n%s", want, out)
		}
	}
	for host, h := range c.hosts {
		port := "4647"
		if host == "10.0.0.1" { // it runs no client
			port = "4648"
		}
		has(t, host, fileOf(t, h, "norca.hcl"), []string{`\"g0$\"`, `"10.0.0.1:` + port, `"10.8.0.2:` + port}, []string{"10.8.0.1:"})
	}

	// The card is there now. The others get its address, and the plan says why.
	for _, h := range c.hosts {
		h.fresh, h.writes = false, 0
	}
	hasCards(c.hosts["10.0.0.1"], "10.0.0.1 eth0", "10.8.0.1 wg0")
	r := c.runner()
	if _, err := c.previewWith(t, r); err != nil {
		t.Fatal(err)
	}
	if n := r.Notes(); !slices.ContainsFunc(n.Warnings, func(w string) bool {
		return strings.HasPrefix(w, "the server s1 had the address 10.0.0.1 before and has 10.8.0.1 (*g0) now")
	}) {
		t.Errorf("the plan does not tell of the new address: %+v", n)
	}

	// The card is away again. The warning about the card says it all.
	c.applyKeep(t)
	hasCards(c.hosts["10.0.0.1"], "10.0.0.1 eth0")
	out = c.applyKeep(t)
	has(t, "the output", out, []string{"[10.0.0.1] it has no network card *g0"}, []string{"had the address"})
}

// A node whose cards cannot be read has an error of its own. A server stops the run.
func TestApply_CardsNotRead(t *testing.T) {
	for _, host := range []string{"10.0.0.1", "10.0.0.4"} {
		t.Run(host, func(t *testing.T) {
			c := appliedCardCluster(t, cardPlanYAML)
			answerFirst(c.hosts[host], func(cmd string) (string, error, bool) {
				return "sh: ip: not found", errors.New("exit status 127"), cmd == linuxCards
			})
			run := c.limitedApply(t, nil)
			const why = "the addresses of its network cards cannot be read: exit status 127 (output: sh: ip: not found)"
			if run.err == nil || strings.Count(run.err.Error(), "node ["+host+"]: "+why) != 1 {
				t.Fatalf("error %v", run.err)
			}
			if stopped := strings.Contains(run.err.Error(), "nothing was changed"); stopped != (host == "10.0.0.1") {
				t.Errorf("stopped before the first change: %t: %v", stopped, run.err)
			}
			// Its neighbours keep the rules for it: the list has its address.
			if host == "10.0.0.4" {
				has(t, "the firewall of c2", string(c.hosts["10.0.0.5"].files[firewall.NFTRulesetPath]), []string{"10.8.0.4/32"}, nil)
			}

			for _, h := range c.hosts {
				h.writes = 0
			}
			r := c.runner()
			nodes, err := c.previewWith(t, r)
			if err != nil {
				t.Fatal(err)
			}
			for _, n := range nodes {
				if got := counted(n); len(got) != 0 || (n.Error != "") != (n.Host == host) || n.Host == host && !strings.Contains(n.Error, why) {
					t.Errorf("%s: %q, error %q", n.Host, got, n.Error)
				}
			}
			if got := len(r.Notes().Refusals); (got > 0) != (host == "10.0.0.1") || got > 1 {
				t.Errorf("%d refusals: %v", got, r.Notes().Refusals)
			}
		})
	}
}

// A plan without a card has no new reason to stop a run. The validation compares the addresses as
// they are written.
func TestFillAddresses_NoCard(t *testing.T) {
	plan := &config.DeploymentPlan{Inventory: config.InventoryConfig{Masters: []config.NodeConfig{{Host: "fd00::1"}, {Host: "fd00:0::1"}}}}
	r := NewRunner(plan, nil)
	if got := r.fillAddresses(); len(got) != 0 {
		t.Errorf("refused: %q", got)
	}
	plan.Inventory.Masters[0].ClusterInterface = "wg0"
	r.addrs.found = map[string]string{"fd00::1": "10.8.0.1"}
	for _, form := range []string{"10.8.0.1", "::ffff:10.8.0.1"} { // both are one address
		plan.Inventory.Masters[1].ClusterAddress = form
		if got := r.fillAddresses(); len(got) != 1 {
			t.Errorf("%s: %d problems, want one: %q", form, len(got), got)
		}
	}
}

// The run says that a rule is missing only for a node whose address would be in one: not for a
// Windows client, and not when migrate_cidrs has the ranges of its own datacenter.
func TestApply_AddressForNoRule(t *testing.T) {
	const noRule = "their peers get no direct-migration rule for them"
	for _, tt := range []struct {
		name, tuning, client string
		want                 bool
	}{
		{"no ranges", "", "", true},
		{"ranges of its datacenter", ", firewall: {migrate_cidrs: {dc2: [10.8.0.0/24]}}", ", datacenter: dc2", false},
		{"ranges of another datacenter", ", firewall: {migrate_cidrs: {dc1: [10.8.0.0/24]}}", ", datacenter: dc2", true},
		{"Windows", "", ", platform: windows, connection: {ssh_user: Administrator}", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			text := strings.NewReplacer("apply_firewall_rules: true", "apply_firewall_rules: true"+tt.tuning,
				"region: eu}", "region: eu, datacenter: dc1}", "hostname: c2,", "hostname: c2"+tt.client+",").Replace(withoutVMs(cardPlanYAML))
			c := cardCluster(t, "yaml", text)
			c.hosts["10.0.0.5"] = nil
			run := c.limitedApply(t, nil)
			if run.err == nil || !strings.Contains(run.err.Error(), "no route to host") {
				t.Fatalf("error %v\n%s", run.err, run.out)
			}
			if got := strings.Contains(run.out, "10.0.0.5 not reached or not read: "+noRule); got != tt.want {
				t.Errorf("the line about the rule: %t, want %t\n%s", got, tt.want, run.out)
			}
		})
	}
}

// The others have the host of a client whose card is not there, and the list says so. So a later
// run knows the address when the client does not answer.
func TestApply_HostOfClientIsKnown(t *testing.T) {
	c := cardCluster(t, "yaml", strings.NewReplacer(", cluster_interface: wg0", "", "hosts: {servers: true}",
		"hosts: {servers: true}\nnetwork: {interface_prefix: wg}").Replace(withoutVMs(cardPlanYAML)))
	hasCards(c.hosts["10.0.0.5"], "10.0.0.5 eth0")
	c.applyKeep(t)
	c.noLongerNew()
	c.hosts["10.0.0.5"] = nil
	run := c.limitedApply(t, nil)
	if run.err == nil || !strings.Contains(run.err.Error(), "no route to host") {
		t.Fatalf("error %v\n%s", run.err, run.out)
	}
	has(t, "the output", run.out, nil, []string{"not reached or not read"})
	has(t, "the firewall of c1", string(c.hosts["10.0.0.4"].files[firewall.NFTRulesetPath]), []string{"10.0.0.5/32"}, nil)
}

// A node that was read and does not have its card is not one that nobody read.
func TestPreview_CardGone(t *testing.T) {
	c := appliedCardCluster(t, withoutVMs(cardPlanYAML))
	hasCards(c.hosts["10.0.0.4"], "10.0.0.4 eth0")
	c.changeList(t, func(nodes map[string]*state.InstalledNode) { nodes["c1"].ClusterAddress = "" })
	r := c.runner()
	if _, err := c.previewWith(t, r); err != nil {
		t.Fatal(err)
	}
	notes := r.Notes()
	if len(notes.Refusals) != 1 || !strings.Contains(notes.Refusals[0].Reason, "c1: it has no network card wg0") {
		t.Errorf("refusals %q", notes.Refusals)
	}
	if text := strings.Join(notes.Warnings, "\n"); strings.Contains(text, "not reached or not read") {
		t.Errorf("the plan says that c1 was not read:\n%s", text)
	}
}

// A client that does not answer keeps the address of its last apply, as long as no other node has
// it now.
func TestApply_ClientNotReached(t *testing.T) {
	const unread = "firewall: 10.0.0.5 not reached or not read: their peers get no direct-migration rule for them"
	for _, tt := range []struct {
		name   string
		change func(t *testing.T, c *readCluster)
		want   string // the address of c2, "" when nobody knows it
	}{
		{name: "from the list", want: "10.8.0.5"},
		{name: "another node has it now", change: func(_ *testing.T, c *readCluster) {
			hasCards(c.hosts["10.0.0.4"], "10.0.0.4 eth0", "10.8.0.5 wg0")
		}},
		{name: "the plan tells it for another node", change: func(_ *testing.T, c *readCluster) {
			n := &c.plan.Inventory.Clients[0]
			n.ClusterInterface, n.ClusterAddress = "", "10.8.0.5"
		}},
		{name: "a list without it", change: func(t *testing.T, c *readCluster) {
			c.changeList(t, func(nodes map[string]*state.InstalledNode) { nodes["c2"].ClusterAddress = "" })
		}},
		{name: "the plan told it at the last apply", want: "10.8.0.77", change: func(t *testing.T, c *readCluster) {
			c.changeList(t, func(nodes map[string]*state.InstalledNode) {
				nodes["c2"].ClusterAddress, nodes["c2"].Node.ClusterAddress = "", "10.8.0.77"
			})
		}},
		{name: "two nodes away that had the same", change: func(t *testing.T, c *readCluster) {
			c.hosts["10.0.0.4"] = nil
			c.changeList(t, func(nodes map[string]*state.InstalledNode) { nodes["c1"].ClusterAddress = "10.8.0.5" })
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := appliedCardCluster(t, strings.Replace(cardPlanYAML, "libvirt: {migration: {enabled: true}}\n", "", 1))
			if tt.change != nil {
				tt.change(t, c)
			}
			c.hosts["10.0.0.5"] = nil
			run := c.limitedApply(t, nil)
			if run.err == nil || !strings.Contains(run.err.Error(), "no route to host") {
				t.Fatalf("error %v\n%s", run.err, run.out)
			}
			has(t, "the output", run.out, nil, []string{"had the address"})
			rules := string(c.hosts["10.0.0.2"].files[firewall.NFTRulesetPath])
			own := strings.Contains(rules, "10.8.0.5/32") // c1 can have it
			switch tt.want {
			case "":
				if !strings.Contains(run.out, "[WARN] "+strings.Replace(unread, "10.0.0.5", "", 1)[:len("firewall: ")]) || !strings.Contains(run.out, "10.0.0.5 not reached or not read: their peers get no direct-migration rule") {
					t.Errorf("the apply does not say that it does not know the address:\n%s", run.out)
				}
				if c1 := c.plan.Inventory.Clients[0].Address() == "10.8.0.5"; own != c1 {
					t.Errorf("a rule for 10.8.0.5: %t, and c1 has the address: %t", own, c1)
				}
				if got := deployerNodes(t, run.Runner)["c2"]; got != "10.0.0.5" {
					t.Errorf("deployer_nodes has %s", got)
				}
			default:
				has(t, "the firewall of s2", rules, []string{tt.want + "/32"}, nil)
				has(t, "the output", run.out, nil, []string{"not reached or not read"})
				if got := deployerNodes(t, run.Runner)["c2"]; got != tt.want {
					t.Errorf("deployer_nodes has %s, want %s", got, tt.want)
				}
			}
			if strings.Contains(rules, "10.0.0.5/32") {
				t.Errorf("a rule for the address of the login:\n%s", rules)
			}
			if inst, err := state.New(c.plan, nil).LoadInstalled("eu"); err != nil || inst.Nodes["c2"].Moved {
				t.Errorf("the list marks c2 with another address, but nobody read it: %v", err)
			}
		})
	}
}

// The stack gets host for a node whose address nobody knows, and the run names the node once.
func TestRiggerNodes_AddressUnknown(t *testing.T) {
	c := appliedCardCluster(t, cardPlanYAML)
	c.changeList(t, olderList)
	c.hosts["10.0.0.5"] = nil
	r := c.limitedApply(t, nil).Runner
	out := captureStdout(t, func() {
		for range 2 {
			if _, err := r.riggerNodes(&config.RiggerConfig{PassNodes: true}); err != nil {
				t.Error(err)
			}
		}
	})
	if want := "    [WARN] rigger: the address of c2 (wg0) is not known, as it was not read: deployer_nodes has its host 10.0.0.5\n"; out != want {
		t.Errorf("printed %q, want %q", out, want)
	}
}

// A run about clients goes on without a server that does not answer, and takes the address of
// that server from the list. Without one the files of the clients would lack the server.
func TestApplyLimit_SilentServerOnCard(t *testing.T) {
	plan := strings.NewReplacer("libvirt: {migration: {enabled: true}}\n", "",
		"  clients:\n", "    - {host: 10.0.0.3, hostname: s3, cluster_interface: wg0, client_settings: {}}\n  clients:\n").Replace(cardPlanYAML)
	c := appliedCardCluster(t, plan)
	c.hosts["10.0.0.3"] = nil
	run := c.limitedApply(t, nil, "c1")
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	has(t, "norca.hcl of c1", fileOf(t, c.hosts["10.0.0.4"], "norca.hcl"), []string{`"10.8.0.1:4647"`, `"10.8.0.2:4647"`, `"10.8.0.3:4647"`}, []string{"10.0.0."})

	c.changeList(t, func(nodes map[string]*state.InstalledNode) { nodes["s3"].ClusterAddress = "" })
	run = c.limitedApply(t, nil, "c1")
	const want = "the addresses of these nodes in the cluster cannot be used (nothing was changed):\n" +
		" - s3: it does not answer, and no apply kept its address on its network card wg0. The files of the selected nodes have the addresses of all servers. Set cluster_address"
	if run.err == nil || run.err.Error() != want {
		t.Errorf("error %v\nwant %s", run.err, want)
	}
	has(t, "the output", run.out, nil, []string{"[WARN] firewall"}) // the run ends here
	if got := run.logs["10.0.0.4"].changes(); len(got) > 0 {
		t.Errorf("c1 was changed: %q", got)
	}
}

// The server that stops to answer at the question for its cards is one that does not answer.
func TestApplyLimit_ServerSilentAtCards(t *testing.T) {
	plan := strings.NewReplacer("libvirt: {migration: {enabled: true}}\n", "",
		"  clients:\n", "    - {host: 10.0.0.3, hostname: s3, cluster_interface: wg0}\n  clients:\n").Replace(cardPlanYAML)
	c := appliedCardCluster(t, plan)
	gone := &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")}
	silent := false
	answerFirst(c.hosts["10.0.0.3"], func(cmd string) (string, error, bool) {
		silent = silent || cmd == linuxCards
		return "", gone, silent
	})
	run := c.limitedApply(t, nil, "c1")
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	has(t, "the output", run.out, []string{"the server s3 does not answer, and the run goes on without it"}, nil)
	has(t, "norca.hcl of c1", fileOf(t, c.hosts["10.0.0.4"], "norca.hcl"), []string{`"10.8.0.3:4647"`}, []string{"10.0.0."})
}

// A node that a limited run leaves out is asked for its card only if a rule needs the address and
// the list does not have it.
func TestApplyLimit_LeftOutCard(t *testing.T) {
	for _, tt := range []struct {
		name, plan string
		list       func(map[string]*state.InstalledNode)
		cards      []string // of c2
		asked      bool
		err, out   string
	}{
		{name: "from the list", plan: cardPlanYAML},
		{name: "from the node", plan: cardPlanYAML, list: olderList, asked: true},
		{name: "only for the VMs", plan: strings.Replace(cardPlanYAML, "tuning: {apply_firewall_rules: true}",
			"tuning: {apply_firewall_rules: true, firewall: {migrate_cidrs: {dc1: [10.8.0.0/24]}}}", 1), list: olderList, asked: true},
		{name: "no rule needs it", plan: strings.Replace(cardPlanYAML, "tuning: {apply_firewall_rules: true}\n", "", 1), list: olderList},
		{name: "it has the address of a node of the run", plan: cardPlanYAML, list: olderList, cards: []string{"10.8.0.4 wg0"}, asked: true,
			err: "c1 (wg0) and c2 (wg0) have the same address 10.8.0.4"},
		{name: "it does not have the card", plan: cardPlanYAML, list: olderList, cards: []string{"10.0.0.5 eth0"}, asked: true,
			out: "firewall: the address of c2 is not known, as it was not read (it has no network card wg0 with an IPv4 address. It has eth0 (10.0.0.5). Set cluster_interface to the right card, cluster_network to the range of the cluster network, or cluster_address): " +
				"the nodes of this run get no rule for the migration of allocation data from it"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := appliedCardCluster(t, tt.plan)
			if tt.list != nil {
				c.changeList(t, tt.list)
			}
			if tt.cards != nil {
				hasCards(c.hosts["10.0.0.5"], tt.cards...)
			}
			run := c.limitedApply(t, nil, "c1")
			if tt.err == "" && run.err != nil || tt.err != "" && (run.err == nil || !strings.Contains(run.err.Error(), tt.err)) {
				t.Fatalf("error %v, want %q\n%s", run.err, tt.err, run.out)
			}
			questions := 0
			for _, l := range run.logs["10.0.0.5"].all() {
				if strings.HasPrefix(l, "$ "+linuxCards+" #") {
					questions++
				}
			}
			if asked := run.logs["10.0.0.5"] != nil; asked != tt.asked || asked && questions != 1 {
				t.Errorf("c2 was connected: %t, and asked %d times, want %t", asked, questions, tt.asked)
			}
			if tt.err != "" {
				return
			}
			if !strings.Contains(run.out, tt.out) || tt.out == "" && strings.Contains(run.out, "[WARN] firewall") {
				t.Errorf("the output, want %q:\n%s", tt.out, run.out)
			}
			if c.plan.Tuning.ApplyFirewallRules && tt.out == "" {
				has(t, "the firewall of c1", string(c.hosts["10.0.0.4"].files[firewall.NFTRulesetPath]), []string{"10.8.0.5/32"}, []string{"10.0.0."})
			}
		})
	}
}

// all are the lines of a log, none without one.
func (l *commandLog) all() []string {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.lines)
}

// The check of the daemon reads the cards again each time, on a plan of its own.
func TestNodeCheck_CardsAgain(t *testing.T) {
	c := appliedCardCluster(t, cardPlanYAML)
	for _, n := range planNodes(c.plan) {
		n.FoundAddress = "" // of the apply
	}
	nc := c.checker(nil)
	changed := func(want ...string) {
		t.Helper()
		var got []string
		res := c.check(t, nc)
		for _, n := range res.Nodes {
			if len(counted(n)) > 0 {
				got = append(got, n.Key)
			}
		}
		if len(res.Notes.Refusals) != 0 || !slices.Equal(got, want) {
			t.Errorf("%q differ, want %q; refusals %v", got, want, res.Notes.Refusals)
		}
	}
	changed()
	hasCards(c.hosts["10.0.0.2"], "10.8.0.22 wg0")
	changed("s1", "s2", "c1", "c2")
	hasCards(c.hosts["10.0.0.2"], "10.8.0.2 wg0")
	changed()

	// A client that stops answering has the address of the last check, and not that of the list.
	hasCards(c.hosts["10.0.0.5"], "10.8.0.55 wg0")
	changed("s2", "c1", "c2")
	away := c.hosts["10.0.0.5"]
	delete(c.hosts, "10.0.0.5")
	changed("s2", "c1")
	c.hosts["10.0.0.5"] = away
	hasCards(away, "10.8.0.5 wg0")
	changed()

	for _, n := range planNodes(c.plan) {
		if n.FoundAddress != "" {
			t.Errorf("the check wrote %s into the plan of the daemon", n.FoundAddress)
		}
	}
	// The card is away: an apply would stop, and nothing else is told of the others.
	hasCards(c.hosts["10.0.0.2"], "10.0.0.2 eth0")
	res := c.check(t, nc)
	if len(res.Notes.Refusals) != 1 || !strings.Contains(res.Notes.Refusals[0].Reason, "s2: it has no network card wg0") {
		t.Errorf("refusals %v", res.Notes.Refusals)
	}
	for _, n := range res.Nodes {
		if got := counted(n); len(got) > 0 {
			t.Errorf("%s: %q", n.Key, got)
		}
	}
}

// A server that leaves is found in the Raft configuration by the address that it had, also when
// only its card was in the plan.
func TestDecommission_ServerOnCard(t *testing.T) {
	for _, tt := range []struct {
		name string
		list string // the address in the list of installed nodes
		want string
	}{
		{"the list has the address", "10.9.0.3", "s1,s2"},
		{"the list has none", "", "s1,s2,s3"},
		{"another address", "10.9.0.7", "s1,s2,s3"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inst := installedWith(map[string]string{"s1": "master", "s2": "master", "s3": "master"})
			e := inst.Nodes["s3"]
			e.Node.Host, e.Node.ClusterInterface, e.ClusterAddress = "server-3", "wg0", tt.list
			plan := planWith([]string{"s1", "s2"}, nil, config.DecommissionNode{Hostname: "s3", Unreachable: true})
			api := &fakeAPI{servers: []string{"s1", "s2", "s3"}, unreachable: map[string]bool{"s3": true}, notInSerf: map[string]bool{"s3": true}}
			r, first, _ := decomRunner(t, plan, inst, api)
			if err := r.decommission(first, ""); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(api.servers, ","); got != tt.want {
				t.Errorf("the peers of Raft are %s, want %s", got, tt.want)
			}
		})
	}
}

// A node that leaves with the address of a node of the plan can be the same machine under
// another name, and the decommission would uninstall Norca from it.
func TestApply_LeavingNodeHasTheAddress(t *testing.T) {
	for _, tt := range []struct {
		name        string
		plan        string // of the node with the new name
		olderList   bool
		unreachable bool
		limit       []string
		refused     bool
	}{
		{name: "read on the card", plan: "cluster_interface: wg0", refused: true},
		{name: "told by the plan", plan: "cluster_address: 10.8.0.5", refused: true},
		{name: "a machine that is gone", plan: "cluster_interface: wg0", unreachable: true},
		{name: "only its host is known", plan: "cluster_interface: eth0", olderList: true, refused: true},
		{name: "a run that decommissions nothing", plan: "cluster_interface: wg0", limit: []string{"c1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := appliedCardCluster(t, cardPlanYAML)
			c.hosts["client-5"] = c.hosts["10.0.0.5"]
			hasCards(c.hosts["client-5"], "10.0.0.5 eth0", "10.8.0.5 wg0")
			if tt.olderList {
				c.changeList(t, olderList)
			}
			next := loadPlan(t, strings.Replace(cardPlanYAML, "host: 10.0.0.5, hostname: c2, cluster_interface: wg0", "host: client-5, hostname: new, "+tt.plan, 1)+
				fmt.Sprintf("  decommission:\n    - {hostname: c2, unreachable: %t}\n", tt.unreachable))
			c.plan.Inventory = next.Inventory
			run := c.limitedApply(t, nil, tt.limit...)
			if tt.limit != nil && run.err != nil {
				t.Errorf("the limited apply ends with %v", run.err)
			}
			if refused := run.err != nil && strings.Contains(run.err.Error(), "the decommission would uninstall Norca from it"); refused != tt.refused {
				t.Errorf("refused %t, want %t: %v", refused, tt.refused, run.err)
			}
		})
	}
}

// An installed node under another name is found by the address that its last apply read.
func TestCheckInventory_AddressOfCard(t *testing.T) {
	c := appliedCardCluster(t, cardPlanYAML)
	c.plan.Inventory = loadPlan(t, strings.Replace(cardPlanYAML, "host: 10.0.0.5, hostname: c2, cluster_interface: wg0",
		"host: client-5, hostname: new, cluster_address: 10.8.0.5", 1)).Inventory
	run := c.limitedApply(t, nil)
	const want = "installed nodes renamed on the same host: c2 (10.0.0.5, now new in the plan)"
	if run.err == nil || !strings.Contains(run.err.Error(), want) {
		t.Errorf("error %v, want %s", run.err, want)
	}
}

// The command node-scaling install-script connects to nothing. It has the servers from the list.
func TestLoadAddresses(t *testing.T) {
	c := appliedCardCluster(t, cardPlanYAML)
	var warned strings.Builder
	fresh := func(change func(*config.DeploymentPlan)) (string, error) {
		plan := *c.plan
		plan.Inventory.Masters = slices.Clone(plan.Inventory.Masters)
		for i := range plan.Inventory.Masters {
			plan.Inventory.Masters[i].FoundAddress = ""
		}
		if change != nil {
			change(&plan)
		}
		warned.Reset()
		err := LoadAddresses(&plan, nil, &warned)
		return strings.Join(plan.HostsLines(), ", "), err
	}
	if got, err := fresh(nil); err != nil || got != "10.8.0.1 s1, 10.8.0.2 s2" || warned.Len() > 0 {
		t.Errorf("the lines %q, %v, and it warns %q", got, err, warned.String())
	}
	c.changeList(t, func(nodes map[string]*state.InstalledNode) { delete(nodes, "s2") })
	const want = "hosts.servers: the address of the server s2 is on its network card wg0, and no apply has read it on this machine: run apply first, or set cluster_address"
	if _, err := fresh(nil); err == nil || err.Error() != want {
		t.Errorf("error %v, want %s", err, want)
	}
	const inRange = "hosts.servers: the address of the server s2 is in the network 10.8.0.0/16, and no apply has read it on this machine: run apply first, or set cluster_address"
	if _, err := fresh(func(p *config.DeploymentPlan) {
		p.Inventory.Masters[1].ClusterInterface, p.Inventory.Masters[1].ClusterNetwork = "", "10.8.0.0/16"
	}); err == nil || err.Error() != inRange {
		t.Errorf("error %v, want %s", err, inRange)
	}
	// Nobody needs the address, or the plan has another one for it.
	for name, change := range map[string]func(*config.DeploymentPlan){
		"without the names": func(p *config.DeploymentPlan) { p.Hosts = nil },
		"a card of network": func(p *config.DeploymentPlan) {
			p.Inventory.Masters[1].ClusterInterface, p.Network.InterfacePrefix = "", "wg"
		},
		"a cluster_address": func(p *config.DeploymentPlan) { p.Inventory.Masters[1].ClusterAddress = "10.8.0.2" },
	} {
		if _, err := fresh(change); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		// The one with a card gets host, as an apply does. Nobody sees that in the script.
		const says = "[WARN] hosts.servers: no apply has read the address of the server s2 on its network card wg* on this machine, " +
			"so its name gets the address 10.0.0.2 of host. Run apply first, or set cluster_address\n"
		if got := warned.String(); got != map[bool]string{true: says}[name == "a card of network"] {
			t.Errorf("%s: it warns %q", name, got)
		}
	}
}

// A plan has the address of each node with a card, where it is from, and the one of the last
// apply if that is another one.
func TestPreview_Addresses(t *testing.T) {
	noVMs := func(text string) string {
		return strings.Replace(text, "libvirt: {migration: {enabled: true}}\n", "", 1)
	}
	byPrefix := strings.NewReplacer(", cluster_interface: wg0", "", "hosts: {servers: true}", "hosts: {servers: true}\nnetwork: {interface_prefix: wg}").Replace(cardPlanYAML)
	byRange := strings.ReplaceAll(cardPlanYAML, "cluster_interface: wg0", "cluster_network: 10.8.0.0/16")
	type seen struct{ address, from, before string }
	for _, tt := range []struct {
		name, plan string
		change     func(c *readCluster)
		want       map[string]seen
	}{
		{name: "as at the last apply", plan: cardPlanYAML, want: map[string]seen{
			"s1": {"10.8.0.1", "wg0", ""}, "s2": {"10.8.0.2", "wg0", ""}, "c1": {"10.8.0.4", "wg0", ""}, "c2": {"10.8.0.5", "wg0", ""}}},
		{name: "a node without a card", plan: strings.Replace(cardPlanYAML, "hostname: c2, cluster_interface: wg0", "hostname: c2", 1),
			want: map[string]seen{"s1": {"10.8.0.1", "wg0", ""}, "s2": {"10.8.0.2", "wg0", ""}, "c1": {"10.8.0.4", "wg0", ""}, "c2": {}}},
		{name: "other addresses", plan: cardPlanYAML, change: func(c *readCluster) {
			hasCards(c.hosts["10.0.0.2"], "10.8.0.22 wg0")
			hasCards(c.hosts["10.0.0.4"], "10.8.0.24 wg0")
		}, want: map[string]seen{
			"s1": {"10.8.0.1", "wg0", ""}, "s2": {"10.8.0.22", "wg0", "10.8.0.2"}, "c1": {"10.8.0.24", "wg0", "10.8.0.4"}, "c2": {"10.8.0.5", "wg0", ""}}},
		{name: "nodes that do not answer", plan: cardPlanYAML, change: func(c *readCluster) {
			delete(c.hosts, "10.0.0.4")
			delete(c.hosts, "10.0.0.5")
			c.changeList(t, func(nodes map[string]*state.InstalledNode) { nodes["c2"].ClusterAddress = "" })
		}, want: map[string]seen{
			"s1": {"10.8.0.1", "wg0", ""}, "s2": {"10.8.0.2", "wg0", ""}, "c1": {"10.8.0.4", "wg0 at its last apply, as it was not read now", ""},
			"c2": {"", "wg0, but it was not read", ""}}},
		{name: "a card that is not there", plan: cardPlanYAML, change: func(c *readCluster) { hasCards(c.hosts["10.0.0.4"], "10.0.0.4 eth0") },
			want: map[string]seen{"s1": {"10.8.0.1", "wg0", ""}, "s2": {"10.8.0.2", "wg0", ""}, "c1": {"", "wg0, but it has no address there", ""}, "c2": {"10.8.0.5", "wg0", ""}}},
		{name: "a card of network that is not there", plan: byPrefix, change: func(c *readCluster) { hasCards(c.hosts["10.0.0.4"], "10.0.0.4 eth0") },
			want: map[string]seen{"s1": {"10.8.0.1", "wg*", ""}, "s2": {"10.8.0.2", "wg*", ""}, "c1": {"10.0.0.4", "host, as it has no address on wg*", "10.8.0.4"}, "c2": {"10.8.0.5", "wg*", ""}}},
		{name: "a range", plan: byRange, change: func(c *readCluster) {
			hasCards(c.hosts["10.0.0.1"], "10.0.0.1 eth0", "10.8.0.1 enp7s0")
			hasCards(c.hosts["10.0.0.2"], "10.8.0.22 x\x1b[2J")
			delete(c.hosts, "10.0.0.4")
			delete(c.hosts, "10.0.0.5")
			c.changeList(t, func(nodes map[string]*state.InstalledNode) { nodes["c2"].ClusterAddress = "" })
		}, want: map[string]seen{"s1": {"10.8.0.1", "enp7s0", ""}, "s2": {"10.8.0.22", `x\x1b[2J`, "10.8.0.2"},
			"c1": {"10.8.0.4", "10.8.0.0/16 at its last apply, as it was not read now", ""}, "c2": {"", "10.8.0.0/16, but it was not read", ""}}},
		{name: "nothing in the range, and two cards there", plan: byRange, change: func(c *readCluster) {
			hasCards(c.hosts["10.0.0.4"], "10.0.0.4 eth0")
			hasCards(c.hosts["10.0.0.5"], "10.8.0.5 eth0", "10.8.0.6 eth1")
		}, want: map[string]seen{"s1": {"10.8.0.1", "wg0", ""}, "s2": {"10.8.0.2", "wg0", ""},
			"c1": {"", "10.8.0.0/16, but no single card has an address there", ""}, "c2": {"", "10.8.0.0/16, but no single card has an address there", ""}}},
		{name: "a node that leaves", plan: byPrefix, change: func(c *readCluster) {
			inv := &c.plan.Inventory
			inv.Decommission = []config.DecommissionNode{{NodeConfig: inv.Clients[1], Role: config.RoleClient}}
			inv.Clients = inv.Clients[:1:1]
		}, want: map[string]seen{"s1": {"10.8.0.1", "wg*", ""}, "s2": {"10.8.0.2", "wg*", ""}, "c1": {"10.8.0.4", "wg*", ""}, "c2": {}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := appliedCardCluster(t, noVMs(tt.plan))
			if tt.change != nil {
				tt.change(c)
			}
			got := map[string]seen{}
			r := c.runner()
			nodes, err := c.previewWith(t, r)
			if err != nil {
				t.Fatal(err)
			}
			for _, leaving := range r.leavingTargets() {
				nodes = append(nodes, r.nodePlan(leaving).NodePlan)
			}
			for _, n := range nodes {
				got[n.Key] = seen{n.Address, n.AddressFrom, n.AddressBefore}
			}
			if !maps.Equal(got, tt.want) {
				t.Errorf("got\n%+v\nwant\n%+v", got, tt.want)
			}
		})
	}
}

// Status reads the cards, and finds the nodes in the answers of the servers by the addresses. It
// says why a node has none.
func TestStatus_Cards(t *testing.T) {
	c, f := newStatusCluster(t, dnsServers)
	f.dnsAnswers() // m1, m2 and m3 with 10.0.0.1 to 10.0.0.3, and w1
	f.clients[0].Address = "10.8.0.9"
	for host, h := range c.hosts {
		answerFirst(h, func(cmd string) (string, error, bool) {
			if cmd == linuxCards {
				t.Errorf("%s is asked for its cards, and the plan names none", host)
			}
			return "", nil, false
		})
	}
	c.status(t, c.runner())
	for i, name := range []string{"srv1", "srv2", "srv3", "work1"} {
		n := planNodes(c.plan)[i]
		n.ClusterInterface = "wg0"
		hasCards(c.hosts[name+".example.com"], "127.0.0.1 lo", []string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "10.8.0.9"}[i]+" wg0")
	}
	res := c.status(t, c.runner())
	sameLines(t, linesOf(res.Servers), []string{"ok leader: m1", "ok peers: 3, as in the plan", "ok autopilot: healthy, 1 server can fail",
		"ok srv1.example.com: leader, voter, not sealed", "ok srv2.example.com: voter, not sealed", "ok srv3.example.com: voter, not sealed"})
	sameLines(t, linesOf(res.Clients), []string{"ok work1.example.com: ready, eligible"})
	if res.Level != LevelOK || len(res.OtherNodes) != 0 {
		t.Errorf("level %s, %+v, %+v", res.Level, res.Nodes, res.OtherNodes)
	}

	// The servers know a node that does not answer by the address of its last apply.
	c.changeList(t, func(nodes map[string]*state.InstalledNode) { nodes["srv3.example.com"].ClusterAddress = "10.0.0.3" })
	r := c.runner()
	c.countConnections(r, "srv3.example.com")
	sameLines(t, linesOf(c.status(t, r).Servers)[5:], []string{"unknown srv3.example.com: the node was not reached; voter, not sealed"})
	// So they do when the card is gone.
	hasCards(c.hosts["srv3.example.com"], "10.1.0.3 eth0")
	sameLines(t, linesOf(c.status(t, c.runner()).Servers)[5:], []string{"ok srv3.example.com: voter, not sealed"})

	hasCards(c.hosts["srv2.example.com"], "10.1.0.2 eth0")
	hasCards(c.hosts["srv3.example.com"], "10.8.0.9 wg0")
	answerFirst(c.hosts["work1.example.com"], func(cmd string) (string, error, bool) { return "", errors.New("exit status 1"), cmd == linuxCards })
	res = c.status(t, c.runner())
	const agent = "version of the running agent: "
	sameLines(t, linesOf(res.Nodes)[1:], []string{
		"warn srv2.example.com: it has no network card wg0 with an IPv4 address. It has eth0 (10.1.0.2); " + agent + errNoName.Error() + "; running, v0.2.0",
		"warn srv3.example.com: " + agent + "the servers do not know the node; running, v0.2.0",
		"warn work1.example.com: the addresses of its network cards cannot be read: exit status 1; " + agent + errNoName.Error() + "; running, v0.2.0"})
}

// Status finds an address by its range too, and says why a node has none.
func TestStatus_Network(t *testing.T) {
	c := appliedCardCluster(t, withoutVMs(strings.ReplaceAll(cardPlanYAML, "cluster_interface: wg0", "cluster_network: 10.8.0.0/16")))
	hasCards(c.hosts["10.0.0.1"], "10.0.0.1 eth0")
	hasCards(c.hosts["10.0.0.2"], "10.8.0.2 eth1", "10.8.0.3 eth2")
	hasCards(c.hosts["10.0.0.4"], "10.8.0.5 ens4")
	var res *StatusReport
	captureStdout(t, func() {
		var err error
		if res, err = c.runner().Status(t.Context(), ""); err != nil {
			t.Fatal(err)
		}
	})
	got := strings.Join(linesOf(res.Nodes), "\n")
	has(t, "status", got, []string{
		"it has no address in 10.8.0.0/16. It has eth0 (10.0.0.1)",
		"it has addresses in 10.8.0.0/16 on more than one network card: eth1 (10.8.0.2), eth2 (10.8.0.3)",
		"warn addresses: an apply stops: c1 (ens4) and c2 (wg0) have the same address 10.8.0.5.",
	}, nil)
}

// A node that was lost during the questions did not say its cards to the end, so the address of its
// last apply counts, as for one that does not answer.
func TestStatus_LostDuringQuestions(t *testing.T) {
	c := appliedCardCluster(t, withoutVMs(cardPlanYAML))
	r := c.runner()
	var err error
	if r.installed, err = state.New(c.plan, nil).LoadInstalled("eu"); err != nil {
		t.Fatal(err)
	}
	n := &c.plan.Inventory.Clients[0]
	s := &statusRun{Runner: r}
	node := &nodeState{target: &target{node: n}, cards: []cardAddress{{"wg0", netip.MustParseAddr("10.8.0.99")}}}
	for _, node.asked = range []bool{true, false} {
		s.findAddresses([]*nodeState{node})
		want := "10.8.0.4"
		if node.asked {
			want = "10.8.0.99"
		}
		if n.FoundAddress != want {
			t.Errorf("asked to the end: %t, address %s, want %s", node.asked, n.FoundAddress, want)
		}
	}
}

// An address that two nodes have stops an apply, so status warns of it.
func TestStatus_SameAddress(t *testing.T) {
	c := cardCluster(t, "yaml", strings.Replace(cardPlanYAML, "wg0", "docker0", 2)) // of the servers
	var res *StatusReport
	captureStdout(t, func() {
		var err error
		if res, err = c.runner().Status(t.Context(), ""); err != nil {
			t.Fatal(err)
		}
	})
	const want = "warn addresses: an apply stops: s1 (docker0) and s2 (docker0) have the same address 172.17.0.1. " +
		"Set cluster_interface to the card of the cluster, cluster_network to its range, or cluster_address"
	if got := linesOf(res.Nodes); !slices.Contains(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// The name of a card is a text of the plan, so it goes through the redaction as the others do.
func TestCleanPlans_AddressFrom(t *testing.T) {
	r := NewRunner(loadPlan(t, strings.Replace(cardPlanYAML, "hostname: c1,", "hostname: c1, connection: {ssh_password: "+planSecretMark+"-card},", 1)), nil)
	got := r.cleanPlans([]nodeDraft{{AddressFrom: planSecretMark + "-card*"}})
	if strings.Contains(got[0].AddressFrom, planSecretMark) {
		t.Errorf("the plan shows %q", got[0].AddressFrom)
	}
}

// The certificate of a VM host is for its address in the cluster, also when the migration has a
// card of its own.
func TestLibvirtIdentity_AddressOfCard(t *testing.T) {
	n := &config.NodeConfig{Host: "10.0.0.4", FoundAddress: "10.8.0.4"}
	if got := fmt.Sprint(libvirtIdentity(&config.DeploymentPlan{}, n, "10.2.0.4").IPs); got != "[10.0.0.4 10.8.0.4 10.2.0.4 127.0.0.1]" {
		t.Errorf("the certificate is for %s", got)
	}
}
