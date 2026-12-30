// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"slices"
	"strings"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

// withCert gives a node a certificate of a CA, as the deployer makes it, with more names.
func withCert(t *testing.T, ca *pki.CertificateAuthority, n Node, spiffe string, dns, ips []string) Node {
	t.Helper()
	id := pki.ClientIdentity("eu")
	if n.Role == RoleServer {
		id = pki.ServerIdentity("eu", append([]string{n.Address}, ips...), nil)
	}
	id.DNS = append(id.DNS, dns...)
	if spiffe != "" {
		domain, path, _ := strings.Cut(spiffe, "/")
		td, err := pki.TrustDomain(domain)
		if err != nil {
			t.Fatal(err)
		}
		if id.SPIFFE, err = pki.SPIFFEID(td, strings.Split(path, "/")...); err != nil {
			t.Fatal(err)
		}
	}
	bundle, err := ca.Issue(id, 1)
	if err != nil {
		t.Fatal(err)
	}
	n.Cert, n.CA = string(bundle.CertPEM), string(ca.CertPEM)
	return n
}

// Without the key of the CA, no node can get an ID that it does not have.
func TestWrite_SpiffeWithoutTheKey(t *testing.T) {
	ca := testCA(t)
	server := func(name, address, id string) Node {
		return withCert(t, ca, aNode(name, RoleServer, address, aServer+serverTLS), id, nil, nil)
	}
	client := func(id string) Node {
		return withCert(t, ca, aNode("c1", RoleClient, "10.0.0.21", clientTLS), id, nil, nil)
	}
	const s1, c1 = "prod.norca/norca/eu/server/s1", "prod.norca/norca/eu/client/c1"
	silent := Node{Name: "c2", Role: RoleClient, Error: "no answer"}
	for name, test := range map[string]struct {
		nodes []Node
		key   bool
		want  []string // the IDs that go, nil when spiffe stays
	}{
		"all have it":              {[]Node{server("s1", "10.0.0.11", s1), client(c1), silent}, false, nil},
		"a client without":         {[]Node{server("s1", "10.0.0.11", s1), client("")}, false, []string{s1}},
		"a server without":         {[]Node{server("s1", "10.0.0.11", s1), server("s2", "10.0.0.12", ""), client(c1)}, false, []string{s1, c1}},
		"a client without, a key":  {[]Node{server("s1", "10.0.0.11", s1), client("")}, true, nil},
		"a client that is another": {[]Node{server("s1", "10.0.0.11", s1), client("prod.norca/norca/eu/client/c9")}, false, []string{s1, "prod.norca/norca/eu/client/c9"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, o := importable(t)
			o.CACert, o.CAKey = nil, nil
			if test.key {
				o.CAKey = ca.KeyPEM
			}
			c := asked(t, &Cluster{Region: "eu", Connection: config.ConnectionConfig{Mode: "ssh", SSHUser: "root", SSHAgent: true}, Nodes: test.nodes})
			if _, err := Write(c, o); err != nil {
				t.Fatal(err)
			}
			files := filesOf(t, o.Dir)
			if strings.Contains(files[PlanFile], "spiffe") != (test.want == nil) {
				t.Errorf("%s", files[PlanFile])
			}
			for _, id := range []string{s1, c1, "prod.norca/norca/eu/client/c9"} {
				if strings.Contains(files[ReportFile], "- name spiffe://"+id+" of the certificate on ") != slices.Contains(test.want, id) {
					t.Errorf("%s: %s", id, files[ReportFile])
				}
			}
		})
	}
}

const (
	serverTLS = "tls {\n http = true\n rpc = true\n verify_server_hostname = true\n ca_file = \"/etc/norca.d/tls/ca.pem\"\n cert_file = \"/etc/norca.d/tls/server.pem\"\n key_file = \"/etc/norca.d/tls/server-key.pem\"\n}\n"
	clientTLS = "client {\n enabled = true\n}\ntls {\n http = true\n rpc = true\n verify_server_hostname = true\n ca_file = \"/etc/norca.d/tls/ca.pem\"\n cert_file = \"/etc/norca.d/tls/client.pem\"\n key_file = \"/etc/norca.d/tls/client-key.pem\"\n}\n"
)

func TestMap_CertificateNames(t *testing.T) {
	ca := testCA(t)
	server := func(name, address, spiffe string, dns, ips []string) Node {
		return withCert(t, ca, aNode(name, RoleServer, address, "server {\n enabled = true\n bootstrap_expect = 2\n}\n"+serverTLS), spiffe, dns, ips)
	}
	client := func(name, spiffe string, dns ...string) Node {
		return withCert(t, ca, aNode(name, RoleClient, "10.0.0.21", clientTLS), spiffe, dns, nil)
	}
	line := func(node, name string) string {
		return node + " the name " + name + " of the certificate ="
	}
	on := func(domain string) *config.PKIConfig {
		return &config.PKIConfig{SPIFFE: &config.SPIFFEConfig{Enabled: true, TrustDomain: domain}}
	}
	for name, test := range map[string]struct {
		nodes []Node
		want  *config.PKIConfig
		rest  []string
	}{
		"those of the deployer": {[]Node{server("s1", "10.0.0.11", "", []string{"s1.eu.norca", "client.eu.norca"}, []string{"127.0.0.1"}), client("c1", "", "c1.client.eu.norca")}, nil, nil},
		"more names": {[]Node{server("s1", "10.0.0.11", "", []string{"api.example.com", "*.x.example.com"}, []string{"192.0.2.1", "fd00::1"}),
			server("s2", "10.0.0.12", "", []string{"api.example.com", "s2"}, nil), client("c1", "", "c1.example.com")},
			&config.PKIConfig{ServerAdditionalDNSSANs: []string{"api.example.com", "*.x.example.com", "s2"}, ServerAdditionalIPSANs: []string{"192.0.2.1", "fd00::1"}},
			[]string{line("c1", "c1.example.com")}},
		"SPIFFE":                       {[]Node{server("s1", "10.0.0.11", "prod.norca/norca/eu/server/s1", nil, nil), client("c1", "prod.norca/norca/eu/client/c1")}, on("prod.norca"), nil},
		"SPIFFE on one node":           {[]Node{server("s1", "10.0.0.11", "", nil, nil), client("c1", "prod.norca/norca/eu/client/c1")}, on("prod.norca"), nil},
		"an ID that nobody makes":      {[]Node{server("s1", "10.0.0.11", "prod.norca/other/s1", nil, nil)}, nil, []string{line("s1", "spiffe://prod.norca/other/s1")}},
		"two domains":                  {[]Node{server("s1", "10.0.0.11", "a/norca/eu/server/s1", nil, nil), client("c1", "b/norca/eu/client/c1")}, on("a"), []string{line("c1", "spiffe://b/norca/eu/client/c1")}},
		"a name that no ID can have":   {[]Node{server("s1", "10.0.0.11", "a/norca/eu/server/s1", nil, nil), client("c 1", "")}, nil, []string{line("s1", "spiffe://a/norca/eu/server/s1")}},
		"without TLS":                  {[]Node{withCert(t, ca, aNode("s1", RoleServer, "10.0.0.11", aServer), "a/norca/eu/server/s1", []string{"x"}, nil)}, nil, nil},
		"no certificate that is known": {[]Node{aNode("s1", RoleServer, "10.0.0.11", aServer+serverTLS)}, nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			p, rest := mapNodes(t, test.nodes...)
			sameLines(t, slices.DeleteFunc(restOf(rest), func(l string) bool { return l == "s1 server.bootstrap_expect = 2" }), test.rest)
			got, want := p.Security.PKI, test.want
			if (got == nil) != (want == nil) {
				t.Fatalf("got %+v", got)
			}
			if got != nil && (!slices.Equal(got.ServerAdditionalDNSSANs, want.ServerAdditionalDNSSANs) || !slices.Equal(got.ServerAdditionalIPSANs, want.ServerAdditionalIPSANs) ||
				(got.SPIFFE == nil) != (want.SPIFFE == nil) || got.SPIFFE != nil && *got.SPIFFE != *want.SPIFFE) {
				t.Errorf("got %+v", got)
			}
		})
	}
}

// Without the key of the CA no server can get a name that it does not have, and an apply would
// stop at each of them.
func TestWrite_NamesWithoutTheKey(t *testing.T) {
	ca := testCA(t)
	for _, key := range []bool{true, false} {
		for _, all := range []string{"api.example.com", "localhost"} {
			ips := map[string][]string{"api.example.com": {"192.0.2.7"}}
			c := &Cluster{Region: "eu", Connection: config.ConnectionConfig{Mode: "ssh", SSHUser: "root", SSHAgent: true}}
			for i, dns := range [][]string{{all, "s1.example.com"}, {all}} {
				name, address := []string{"s1", "s2"}[i], []string{"10.0.0.11", "10.0.0.12"}[i]
				c.Nodes = append(c.Nodes, withCert(t, ca, aNode(name, RoleServer, address, "server {\n enabled = true\n bootstrap_expect = 2\n}\n"+serverTLS), "", dns, ips[all]))
			}
			c.Nodes = append(c.Nodes, withCert(t, ca, aNode("c1", RoleClient, "10.0.0.21", clientTLS), "", nil, nil))
			_, o := importable(t)
			if o.CACert, o.CAKey = nil, nil; key {
				o.CAKey = ca.KeyPEM
			}
			if _, err := Write(c, o); err != nil {
				t.Fatal(err)
			}
			files := filesOf(t, o.Dir)
			if inPlan, inReport := strings.Contains(files[PlanFile], "s1.example.com"), strings.Contains(files[ReportFile], "s1.example.com"); inPlan != key || inReport == key || strings.Contains(files[PlanFile], "\"api.example.com\"") != (all != "localhost") || strings.Contains(files[PlanFile], "\"192.0.2.7\"") != (all != "localhost") ||
				strings.Contains(files[PlanFile], "pki {") != (key || all != "localhost") {
				t.Errorf("with the key %t: %s\n%s", key, files[PlanFile], files[ReportFile])
			}
		}
	}
}
