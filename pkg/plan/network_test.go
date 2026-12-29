// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"strings"
	"testing"
)

// Every source list of tuning.firewall is checked: leafnode_cidrs goes into
// the firewall rules as a source like the others.
func TestFirewallSourceLists(t *testing.T) {
	for _, key := range []string{"cluster_cidrs", "api_cidrs", "leafnode_cidrs", "ephemeral_cidrs"} {
		t.Run(key, func(t *testing.T) {
			p := validPlan()
			p.Tuning.ApplyFirewallRules = true
			p.Tuning.Firewall = &FirewallConfig{}
			list := []string{"10.0.0.0/8", "not a cidr"}
			switch key {
			case "cluster_cidrs":
				p.Tuning.Firewall.ClusterCIDRs = list
			case "api_cidrs":
				p.Tuning.Firewall.APICIDRs = list
			case "leafnode_cidrs":
				p.Tuning.Firewall.LeafNodeCIDRs = list
			case "ephemeral_cidrs":
				p.Tuning.Firewall.EphemeralCIDRs = list
			}
			err := p.Validate()
			if err == nil || !strings.Contains(err.Error(), "tuning.firewall."+key+`: "not a cidr"`) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

// Ports are 1 to 65535, a range goes up, and two services of the agent do
// not share a port.
func TestPortRanges(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(p *DeploymentPlan)
		err    string
	}{
		{"extra port too high", func(p *DeploymentPlan) { p.Tuning.Firewall.ExtraPorts = []FirewallPort{{Port: "99999"}} }, "extra_ports[0]"},
		{"extra range down", func(p *DeploymentPlan) { p.Tuning.Firewall.ExtraPorts = []FirewallPort{{Port: "5000-4000"}} }, "extra_ports[0]"},
		{"extra range", func(p *DeploymentPlan) {
			p.Tuning.Firewall.ExtraPorts = []FirewallPort{{Port: "4222-4223"}, {Port: "65535"}}
		}, ""},
		{"http too high", func(p *DeploymentPlan) { p.Network.Ports.HTTP = 70000 }, "network.ports.http"},
		{"rpc negative", func(p *DeploymentPlan) { p.Network.Ports.RPC = -5 }, "network.ports.rpc"},
		{"bus too high", func(p *DeploymentPlan) { p.Network.Ports.Bus = 65536 }, "network.ports.bus"},
		{"two services on one port", func(p *DeploymentPlan) { p.Network.Ports.Serf = 4646 }, "network.ports.serf"},
		{"bus on the http port", func(p *DeploymentPlan) { p.Network.Ports.BusCluster = 4646 }, "network.ports.bus_cluster"},
		{"leaf node port without leaf nodes", func(p *DeploymentPlan) { p.Network.Ports.BusLeafNode = 4646 }, ""},
		{"leaf node port", func(p *DeploymentPlan) {
			p.Bus = &BusConfig{LeafNodes: true}
			p.Network.Ports.BusLeafNode = 4647
		}, "network.ports.bus_leafnode"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := validPlan()
			p.Tuning.ApplyFirewallRules = true
			p.Tuning.Firewall = &FirewallConfig{}
			tt.mutate(p)
			err := p.Validate()
			if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Fatalf("got %v, want %q", err, tt.err)
			}
		})
	}
}

// A trust domain that the plan does not set comes from metadata.name: an
// invalid one names that key, not a key the user did not write.
func TestDerivedTrustDomainError(t *testing.T) {
	head := "inventory:\n  masters:\n    - host: 10.0.0.1\nsecurity:\n  tls_enabled: true\n  pki:\n    spiffe:\n      enabled: true\n"
	_, err := Parse([]byte("metadata: {name: My Cluster}\n"+head), FormatYAML, "")
	if err == nil || !strings.Contains(err.Error(), "metadata.name") || !strings.Contains(err.Error(), "security.pki.spiffe.trust_domain") {
		t.Fatalf("got %v", err)
	}
	_, err = Parse([]byte(head+"      trust_domain: my cluster\n"), FormatYAML, "")
	if err == nil || strings.Contains(err.Error(), "metadata.name") || !strings.Contains(err.Error(), "security.pki.spiffe.trust_domain") {
		t.Fatalf("a trust domain of the plan: %v", err)
	}
}

// ca_cert_path and ca_key_path name one CA together: with only one of them
// the engine ignored the setting and generated a new CA, although the docs
// promise that apply fails (review 2026-11-28 S4).
func TestValidateCAPathsGoTogether(t *testing.T) {
	tests := []struct {
		name       string
		cert, key  string
		wantErrStr string // "" is valid
	}{
		{"neither", "", "", ""},
		{"both", "corp-ca.pem", "corp-ca-key.pem", ""},
		{"only the certificate", "corp-ca.pem", "", "ca_cert_path and ca_key_path go together"},
		{"only the key", "", "corp-ca-key.pem", "ca_cert_path and ca_key_path go together"},
		{"the text of the certificate", testKeyText, "corp-ca-key.pem", "security.pki.ca_cert_path takes the path"},
		{"the text of the key", "corp-ca.pem", testKeyText, "security.pki.ca_key_path takes the path"},
		{"the text of the key alone", "", testKeyText, "security.pki.ca_key_path takes the path"},
		{"a key in one line", "corp-ca.pem", "-----BEGIN PRIVATE KEY----- c2VjcmV0", "security.pki.ca_key_path takes the path"},
		{"an encrypted key in two lines", "corp-ca.pem", "c2Vj\ncmV0", "security.pki.ca_key_path takes the path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := validPlan()
			p.Security.TLSEnabled = true
			p.Security.PKI = &PKIConfig{CACertPath: tt.cert, CAKeyPath: tt.key}
			err := p.Validate()
			switch {
			case tt.wantErrStr == "" && err != nil:
				t.Fatalf("valid plan rejected: %v", err)
			case tt.wantErrStr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErrStr)):
				t.Fatalf("got %v, want an error with %q", err, tt.wantErrStr)
			case err != nil && strings.Contains(err.Error(), "c2Vj"):
				t.Fatalf("the error shows the value: %v", err)
			}
		})
	}
}

// testKeyText is what a file with a key has, for a plan that has it in the place of the path.
const testKeyText = "-----BEGIN PRIVATE KEY-----\nc2VjcmV0\n-----END PRIVATE KEY-----\n"
