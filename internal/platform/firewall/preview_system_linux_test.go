// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package firewall

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// The previews against the real programs: a preview, an apply and a preview
// again on this machine, which must be a container that nothing else uses. A
// preview may write no file, and the one after an apply must be empty.
//
//	GOOS=linux CGO_ENABLED=0 go test -c -o DIR/firewall.test ./internal/platform/firewall
//	docker run --rm --init --cap-add NET_ADMIN -v DIR:/w:ro debian:12 sh -c '
//	  apt-get update && apt-get install -y nftables netbase
//	  NORCA_TEST_NFT=1 /w/firewall.test -test.v -test.run NFTables'
//
// and with openrc on Alpine (mkdir /run/openrc) also the service for the boot.
// For firewalld (NORCA_TEST_FIREWALLD=1, -test.run FirewalldPreviewOnThisSystem)
// dbus, firewalld and sshd must run in the container (--cap-add NET_ADMIN too):
//
//	dnf install -y firewalld dbus-daemon nftables iproute openssh-server
//	ssh-keygen -A && /usr/sbin/sshd
//	sed -i s/^IPv6_rpfilter=.*/IPv6_rpfilter=no/ /etc/firewalld/firewalld.conf
//	mkdir -p /run/dbus && dbus-daemon --system --fork && firewalld
//
// IPv6_rpfilter needs the fib expression of nftables, which the kernel of WSL2
// does not have.

// tree lists every file of this machine with its content and its times.
func tree(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	skip := []string{"/proc", "/sys", "/dev", "/w", "/src", "/go", "/usr/share"}
	err := filepath.WalkDir("/", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if slices.Contains(skip, p) {
			return fs.SkipDir
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("%s: no stat", p)
		}
		files[p] = fmt.Sprintf("%v size %d mtime %d.%09d ctime %d.%09d", info.Mode(), info.Size(), st.Mtim.Sec, st.Mtim.Nsec, st.Ctim.Sec, st.Ctim.Nsec)
		if info.Mode().IsRegular() && !strings.HasPrefix(p, "/usr/") {
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			files[p] += fmt.Sprintf(" sha256 %x", sha256.Sum256(data))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// sysPreview returns the changes of a preview on this machine.
func sysPreview(t *testing.T, s Spec, backend string) []string {
	t.Helper()
	before := tree(t)
	p := connector.Preview(connector.NewLocalConnector(t.Context()))
	res, err := Configure(p, s)
	if err != nil || res.Backend != backend {
		t.Fatalf("the preview: %+v, %v", res, err)
	}
	after := tree(t)
	for f, a := range after {
		if b := before[f]; a != b {
			t.Errorf("the preview writes %s\n    was %s\n    is  %s", f, b, a)
		}
	}
	for f := range before {
		if _, ok := after[f]; !ok {
			t.Errorf("the preview deletes %s", f)
		}
	}
	var lines []string
	for _, c := range p.Changes() {
		if !c.EveryTime {
			lines = append(lines, string(c.Kind)+": "+c.What)
		}
	}
	return lines
}

func wantSysPreview(t *testing.T, when string, s Spec, backend string, want ...string) {
	t.Helper()
	if got := sysPreview(t, s, backend); !slices.Equal(got, want) {
		t.Errorf("%s:\n got %q\nwant %q", when, got, want)
	}
}

func sysApply(t *testing.T, s Spec, backend string) *Result {
	t.Helper()
	res, err := Configure(connector.NewLocalConnector(t.Context()), s)
	if err != nil || res.Backend != backend {
		t.Fatalf("the apply: %+v, %v", res, err)
	}
	return res
}

// sh runs a command of the test itself.
func sh(t *testing.T, script string) string {
	t.Helper()
	out, err := exec.Command("sh", "-euc", script).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", script, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestNFTablesPreviewOnThisSystem(t *testing.T) {
	if os.Getenv("NORCA_TEST_NFT") != "1" {
		t.Skip("NORCA_TEST_NFT is not set (a container with CAP_NET_ADMIN and nft)")
	}
	t.Logf("%s, /etc/protocols: %s", sh(t, "nft --version"), sh(t, "ls -l /etc/protocols 2>&1 || true"))
	conn := connector.NewLocalConnector(t.Context())
	t.Cleanup(func() { _, _ = conn.ExecuteCommand(RemoveNFTablesCommand) })

	// The forms of a source that a list writes in its own way.
	sources := nftSpec()
	sources.ClusterCIDRs = []string{"10.77.0.0/16", "192.0.2.7/32", "fd00:77::/64", "fd00:78::1/128", "10.78.1.2/24"}
	sources.Extra = append(sources.Extra, Extra{Port: "22", Proto: "tcp", Sources: []string{"0.0.0.0/0", "::/0"}}, Extra{Port: "53", Proto: "udp"})
	open := nftSpec()
	open.DefaultDeny = false
	specs := []struct {
		name string
		spec Spec
	}{{"default_deny", nftSpec()}, {"without default_deny", open}, {"every form of a source", sources}, {"a server", Spec{Ports: ports, Server: true}}}

	rules := func(t *testing.T) {
		const again = "run: firewall: the nftables table inet norca is loaded again, as it is not the one of its file"
		for _, tt := range specs {
			t.Run(tt.name, func(t *testing.T) {
				_, _ = conn.ExecuteCommand(RemoveNFTablesCommand)
				if got := sysPreview(t, tt.spec, "nftables"); !slices.Contains(got, "create: "+NFTRulesetPath) {
					t.Errorf("a new node: %q", got)
				}
				res := sysApply(t, tt.spec, "nftables")
				for _, w := range res.Warnings {
					if strings.Contains(w, "failed") {
						t.Fatalf("the apply: %s", w)
					}
				}
				loaded := sh(t, "nft list table inet norca")
				t.Logf("loaded:\n%s", loaded)
				if tt.spec.DefaultDeny && !strings.Contains(loaded, "icmp") && !strings.Contains(loaded, "{ 1, 58 }") {
					t.Errorf("no rule for ICMP")
				}
				wantSysPreview(t, "after the apply", tt.spec, "nftables")

				for name, change := range map[string]string{
					"a rule less":     `h=$(nft -a list chain inet norca input | sed -n 's/.*dport 4647 .*# handle //p' | head -n 1); nft delete rule inet norca input handle $h`,
					"a rule more":     `nft add rule inet norca input tcp dport 8080 accept`,
					"another source":  `h=$(nft -a list chain inet norca input | sed -n 's/.*dport 4648 .*# handle //p' | head -n 1); nft replace rule inet norca input handle $h ip saddr 10.99.0.0/16 tcp dport 4648 accept`,
					"another policy":  `nft list table inet norca | sed 's/policy drop/policy X/;s/policy accept/policy drop/;s/policy X/policy accept/' >"$TMPDIR/t"; nft delete table inet norca; nft -f "$TMPDIR/t"; rm "$TMPDIR/t"`,
					"no rules at all": `nft flush table inet norca`,
					"no table":        `nft delete table inet norca`,
				} {
					sh(t, `TMPDIR=${TMPDIR:-/tmp}; `+change)
					wantSysPreview(t, name, tt.spec, "nftables", again)
					sysApply(t, tt.spec, "nftables")
					wantSysPreview(t, name+", after the repair", tt.spec, "nftables")
					if now := sh(t, "nft list table inet norca"); now != loaded {
						t.Errorf("%s, after the repair:\n%s", name, now)
					}
				}

				// A rule of the form that the deployer cannot read is no reason to be silent.
				sh(t, "nft add rule inet norca input meta mark 1 counter accept")
				if got := sysPreview(t, tt.spec, "nftables"); len(got) != 1 || !strings.Contains(got[0], "is loaded again") {
					t.Errorf("a rule of an unknown form: %q", got)
				}
			})
		}
	}
	const protocols = "/etc/protocols" // of the package netbase, or setup
	data, err := os.ReadFile(protocols)
	if err != nil {
		t.Run("without the names of protocols", rules)
		return
	}
	t.Run("with the names of protocols", rules)
	t.Cleanup(func() { _ = os.WriteFile(protocols, data, 0o644) })
	if err := os.Remove(protocols); err != nil {
		t.Fatal(err)
	}
	t.Run("without the names of protocols", rules)
}

func TestFirewalldPreviewOnThisSystem(t *testing.T) {
	if os.Getenv("NORCA_TEST_FIREWALLD") != "1" {
		t.Skip("NORCA_TEST_FIREWALLD is not set (a running firewalld)")
	}
	t.Logf("firewalld %s, %s", sh(t, "firewall-cmd --version"), sh(t, "grep ^FirewallBackend= /etc/firewalld/firewalld.conf"))
	conn := connector.NewLocalConnector(t.Context())
	if ports, warning := detectSSHPorts(conn); !slices.Equal(mergePorts(nil, ports), []int{22}) || warning != "" {
		t.Fatalf("sshd must listen on port 22: found %v %s", ports, warning)
	}
	reset := func(t *testing.T) {
		t.Helper()
		_, _ = conn.ExecuteCommand(RemoveNFTablesCommand)
		sh(t, "rm -f /etc/firewalld/zones/*.xml "+FirewalldRecord+"; firewall-cmd --reload >/dev/null")
	}
	t.Cleanup(func() { reset(t) })
	const load = "run: firewall: firewalld loads its rules again, as the running ones are others"
	ofProto := func(list []string, proto string) []string {
		return slices.DeleteFunc(slices.Clone(list), func(p string) bool { return !strings.HasSuffix(p, "/"+proto) })
	}
	// open are the ports that the kernel lets in from any source.
	open := func(t *testing.T) portSet {
		t.Helper()
		var ports []string
		for line := range strings.SplitSeq(sh(t, "nft list chain inet firewalld filter_IN_public_allow"), "\n") {
			if f := strings.Fields(line); len(f) >= 4 && f[1] == "dport" && f[len(f)-1] == "accept" {
				ports = append(ports, f[2]+"/"+f[0])
			}
		}
		return newPortSet(ports...)
	}

	for _, tt := range changedPorts {
		t.Run(tt.name, func(t *testing.T) {
			reset(t)
			services := open(t) // ssh and what else the zone has of itself
			for p := range strings.FieldsSeq(tt.admin) {
				sh(t, "firewall-cmd --permanent --add-port="+p+"; firewall-cmd --reload")
			}
			sysApply(t, tt.old, "firewalld")
			wantSysPreview(t, "after the first apply", tt.old, "firewalld")
			var got []string
			for _, c := range sysPreview(t, tt.now, "firewalld") {
				if strings.Contains(c, "/tcp") {
					got = append(got, strings.Replace(c, " firewall:", "", 1))
				}
			}
			if !slices.Equal(got, tt.preview) {
				t.Errorf("preview:\n got %q\nwant %q", got, tt.preview)
			}
			if res := sysApply(t, tt.now, "firewalld"); slices.ContainsFunc(res.Warnings, func(w string) bool { return strings.Contains(w, "firewall-cmd") }) {
				t.Errorf("the apply warns: %q", res.Warnings)
			}

			want := strings.Fields(tt.want)
			for _, r := range tt.now.Rules() {
				if r.Source == "" && !r.Forward && r.Proto == "udp" {
					want = append(want, strings.Replace(r.Port, ":", "-", 1)+"/udp")
				}
			}
			for _, cmd := range []string{"firewall-cmd --list-ports", "firewall-cmd --permanent --list-ports"} {
				list := strings.Fields(sh(t, cmd))
				if !newPortSet(list...).equal(newPortSet(want...)) {
					t.Errorf("%s: %q, want %q", cmd, list, want)
				}
				t.Logf("%s: tcp %q, udp %q", cmd, ofProto(list, "tcp"), ofProto(list, "udp"))
			}
			if got, want := open(t), newPortSet(append(want, services.list()...)...); !got.equal(want) {
				t.Errorf("the kernel lets in %q, want %q", got.list(), want.list())
			}
			wantSysPreview(t, "after the apply", tt.now, "firewalld")
		})
	}

	t.Run("rules with a source", func(t *testing.T) {
		reset(t)
		s := previewSpec
		s.APICIDRs = append(s.APICIDRs, "fd00:77::/64")
		first := sysPreview(t, s, "firewalld")
		for _, want := range []string{"create: firewall: 4646/tcp from 10.1.0.0/16", "create: firewall: 4646/tcp from fd00:77::/64",
			"create: firewall: 4647/tcp from any source", "create: firewall: the bridge nomad in the zone trusted", "create: " + NFTRulesetPath} {
			if !slices.Contains(first, want) {
				t.Errorf("a new node: no %q in %q", want, first)
			}
		}
		t.Logf("warnings: %q", sysApply(t, s, "firewalld").Warnings)
		wantSysPreview(t, "after the apply", s, "firewalld")

		// Changes by hand.
		for _, tt := range []struct{ name, change, want string }{
			{"a rule less", `firewall-cmd --permanent --remove-rich-rule='rule family="ipv4" source address="10.1.0.0/16" port port="4646" protocol="tcp" accept'; firewall-cmd --reload`,
				"create: firewall: 4646/tcp from 10.1.0.0/16"},
			{"a port less", "firewall-cmd --permanent --remove-port=4647/tcp; firewall-cmd --reload", "create: firewall: 4647/tcp from any source"},
			{"a port that is closed until the next start", "firewall-cmd --remove-port=4647/tcp", load},
			{"a rule less until the next start", `firewall-cmd --remove-rich-rule='rule family="ipv6" source address="fd00:77::/64" port port="4646" protocol="tcp" accept'`, load},
			{"the bridge in no zone", "firewall-cmd --permanent --zone=trusted --remove-interface=nomad", "create: firewall: the bridge nomad in the zone trusted"},
			{"the masquerade of an earlier version", "firewall-cmd --permanent --zone=trusted --add-masquerade", "delete: firewall: the masquerade of the zone trusted"},
			{"the bridge of an earlier version", "firewall-cmd --permanent --zone=trusted --add-interface=" + staleBridge, "delete: firewall: the bridge " + staleBridge + " in the zone trusted"},
			{"no bridge filter", "nft delete table inet norca", "run: firewall: the nftables table inet norca is loaded again, as it is not the one of its file"},
		} {
			sh(t, tt.change)
			wantSysPreview(t, tt.name, s, "firewalld", tt.want)
			sysApply(t, s, "firewalld")
			wantSysPreview(t, tt.name+", after the repair", s, "firewalld")
		}

		// A source that the plan drops.
		s.APICIDRs = s.APICIDRs[:1]
		wantSysPreview(t, "a source less", s, "firewalld",
			`delete: firewall: the rule rule family="ipv6" source address="fd00:77::/64" port port="4646" protocol="tcp" accept`)
		sysApply(t, s, "firewalld")
		wantSysPreview(t, "after the apply", s, "firewalld")
		if rich := sh(t, "firewall-cmd --list-rich-rules"); strings.Contains(rich, "fd00:77::") || !strings.Contains(rich, "10.1.0.0/16") {
			t.Errorf("the rules:\n%s", rich)
		}
	})
}
