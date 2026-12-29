// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"math"
	"reflect"
	"strings"
	"testing"
)

func TestValidateServerDiscovery(t *testing.T) {
	for _, f := range []float64{0, 0.2, 1} {
		p := validPlan()
		p.NativeServiceDiscovery = &ServerDiscoveryConfig{DefaultOverflowFraction: &f}
		if err := p.Validate(); err != nil {
			t.Errorf("%v: %v", f, err)
		}
	}
	for _, f := range []float64{-0.1, 1.5, math.NaN()} {
		p := validPlan()
		p.NativeServiceDiscovery = &ServerDiscoveryConfig{DefaultOverflowFraction: &f}
		if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "native_service_discovery.default_overflow_fraction must be between 0 and 1") {
			t.Errorf("%v: got %v", f, err)
		}
	}
}

func TestValidateRiggerServer(t *testing.T) {
	for _, r := range []*RiggerServerConfig{
		{},
		{EvaluationMaxMemory: "256MiB", EvaluationMaxTime: "20s", EvaluationMaxSteps: 2000000000},
		{FetchTreeMaxBytes: "1GiB", FetchFileMaxBytes: "128MiB", FetchTreeMaxFiles: 100000, FetchMirrorMaxBytes: "2GB"},
	} {
		p := validPlan()
		// The block of the servers needs no stack.
		p.Rigger = &RiggerConfig{Server: r}
		if err := p.Validate(); err != nil {
			t.Errorf("%+v: %v", r, err)
		}
	}
	for want, r := range map[string]*RiggerServerConfig{
		`rigger.server.evaluation_max_memory: "lots" is not a size`:    {EvaluationMaxMemory: "lots"},
		`rigger.server.fetch_tree_max_bytes: "-1GiB" is not a size`:    {FetchTreeMaxBytes: "-1GiB"},
		"fetch_tree_max_files and evaluation_max_steps must not be":    {EvaluationMaxSteps: -1},
		`rigger.server.evaluation_max_time "20" must be a Go duration`: {EvaluationMaxTime: "20"},
	} {
		p := validPlan()
		p.Rigger = &RiggerConfig{Server: r}
		if err := p.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: got %v, want an error with %q", r, err, want)
		}
	}
	// A setting of a stack still needs the stack.
	p := validPlan()
	p.Rigger = &RiggerConfig{Server: &RiggerServerConfig{EvaluationMaxTime: "20s"}, Prune: true}
	if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "rigger: stack or stack_dir is required") {
		t.Errorf("prune without a stack: got %v", err)
	}
	if (&DeploymentPlan{Rigger: &RiggerConfig{Server: &RiggerServerConfig{}}}).RiggerServer() != nil {
		t.Error("an empty rigger.server is a block")
	}
}

func TestValidateSecretsServer(t *testing.T) {
	no := false
	for _, s := range []*SecretsServerConfig{
		{},
		{OperatorMaxConcurrent: 10, OperatorTimeout: "10s"},
		{AuditFile: "/var/log/norca/secrets-audit.log", AuditRotateBytes: 104857600, AuditRotateDuration: "24h", AuditRotateMaxFiles: 30},
		{AuditFile: `C:\norca\audit.log`, VaultFallback: &no, ExpiryWarning: "168h"},
	} {
		p := validPlan()
		p.Secrets = &SecretsConfig{Server: s}
		p.SetDefaults()
		if err := p.Validate(); err != nil {
			t.Errorf("%+v: %v", s, err)
		}
	}
	for want, s := range map[string]*SecretsServerConfig{
		`secrets.server.audit_file "audit.log" must be an absolute path`:             {AuditFile: "audit.log"},
		"the audit_rotate keys need audit_file":                                      {AuditRotateMaxFiles: 3},
		"audit_rotate_bytes, audit_rotate_max_files and operator_max":                {AuditFile: "/a", AuditRotateBytes: -1},
		`secrets.server.operator_timeout "500ms" must be a Go duration, at least 1s`: {OperatorTimeout: "500ms"},
		`secrets.server.expiry_warning "0s" must be a Go duration, positive`:         {ExpiryWarning: "0s"},
		`secrets.server.audit_rotate_duration "-1h" must be a Go duration`:           {AuditFile: "/a", AuditRotateDuration: "-1h"},
		"operator_max_concurrent must not be negative":                               {OperatorMaxConcurrent: -1},
	} {
		p := validPlan()
		p.Secrets = &SecretsConfig{Server: s}
		p.SetDefaults()
		if err := p.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: got %v, want an error with %q", s, err, want)
		}
	}
}

func TestValidateClientBlocks(t *testing.T) {
	yes := true
	for name, cs := range map[string]*ClientSettings{
		"usage":     {Usage: &ClientUsageConfig{Enabled: &yes, AppScrapeTimeout: "2s"}},
		"discovery": {NativeServiceDiscovery: &ClientDiscoveryConfig{DefaultHealthyOnly: &yes}},
		"bus":       {Bus: &ClientBusConfig{Enabled: &yes}},
		"dns": {DNS: &ClientDNSConfig{Enabled: &yes, Bind: "0.0.0.0:53", Domain: "norca.", ConsulCompat: &yes,
			Recursors: []string{"1.1.1.1", "[::1]:53"}, TTL: "0s", Namespaces: []string{"default", "team-*"}}},
	} {
		p := validPlan()
		p.ClientDefaults = cs
		p.SetDefaults()
		if err := p.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for want, cs := range map[string]*ClientSettings{
		`client_defaults: usage.app_scrape_timeout "0s" must be a positive`: {Usage: &ClientUsageConfig{AppScrapeTimeout: "0s"}},
		`client_defaults: dns.bind "127.0.0.1" must be host:port`:           {DNS: &ClientDNSConfig{Bind: "127.0.0.1"}},
		`dns.ttl "5" must be a Go duration`:                                 {DNS: &ClientDNSConfig{TTL: "5"}},
		`dns.domain "a..b" is not a domain`:                                 {DNS: &ClientDNSConfig{Domain: "a..b"}},
		"dns.consul_compat cannot be used with the domain consul":           {DNS: &ClientDNSConfig{Domain: "Consul", ConsulCompat: &yes}},
		`the first one ("team-*") is the namespace of names without one`:    {DNS: &ClientDNSConfig{Namespaces: []string{"team-*"}}},
		"dns.namespaces: an empty namespace":                                {DNS: &ClientDNSConfig{Namespaces: []string{"default", ""}}},
		`dns.namespaces: "[a" is not a pattern`:                             {DNS: &ClientDNSConfig{Namespaces: []string{"default", "[a"}}},
		"dns.recursors: an empty address":                                   {DNS: &ClientDNSConfig{Recursors: []string{""}}},
	} {
		p := validPlan()
		p.ClientDefaults = cs
		p.SetDefaults()
		if err := p.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: got %v, want an error with %q", cs, err, want)
		}
	}
}

// A node's own client blocks win over client_defaults, block by block.
func TestClientBlocksMerge(t *testing.T) {
	yes, no := true, false
	d := &ClientSettings{Usage: &ClientUsageConfig{Enabled: &no}, DNS: &ClientDNSConfig{Enabled: &yes},
		Bus: &ClientBusConfig{Enabled: &no}, NativeServiceDiscovery: &ClientDiscoveryConfig{DefaultHealthyOnly: &yes}}
	n := &ClientSettings{DNS: &ClientDNSConfig{Bind: "0.0.0.0:53"}}
	got := mergeClientSettings(d, n)
	if got.DNS != n.DNS || got.Usage != d.Usage || got.Bus != d.Bus || got.NativeServiceDiscovery != d.NativeServiceDiscovery {
		t.Errorf("merged = %+v", got)
	}
}

// norcaBlocksYAML and norcaBlocksHCL set every key of the Norca sections in
// both formats.
const norcaBlocksYAML = `
mtls:
  enabled: true
  trust_domain: prod.example
  leaf_cert_ttl: 12h
  ca_cert_ttl: 8760h
  ca_activation_delay: 168h
keyring: {seal: shares, shares: 5, threshold: 3}
admission:
  webhooks:
    - name: policy
      url: https://policy.internal:8443/review
      mode: mutate
      timeout: 3s
      failure_policy: ignore
      namespaces: [apps-*]
      exclude_namespaces: [policy]
      resources: [job]
      ca_file: certs/policy-ca.pem
      cert_file: certs/norca.pem
      key_file: certs/norca-key.pem
      tls_server_name: policy.internal
autoscaler:
  enabled: true
  settle_timeout: 90s
  rate_limit: 2.5
  apms:
    - {name: prom, driver: prometheus, namespaces: [ops, team-*], config: {address: "http://prom:9090"}}
  strategies:
    - {name: mine, args: [-v]}
  plugin_dir: /opt/norca/plugins
  node_scaling:
    expander: spread
    interval: 10s
    pools:
      - {name: workers, max_nodes: 20, balance: false}
native_service_discovery: {default_overflow_fraction: 0.25}
rigger:
  server: {evaluation_max_memory: 256MiB, evaluation_max_time: 20s}
secrets:
  server: {operator_max_concurrent: 10, operator_timeout: 10s}
client_defaults:
  usage: {app_scrape_timeout: 3s}
  bus: {enabled: true}
  native_service_discovery: {default_healthy_only: true}
  dns: {enabled: true, recursors: [1.1.1.1], namespaces: [default, "team-*"]}
`

const norcaBlocksHCL = `
mtls {
  enabled             = true
  trust_domain        = "prod.example"
  leaf_cert_ttl       = "12h"
  ca_cert_ttl         = "8760h"
  ca_activation_delay = "168h"
}
keyring {
  seal      = "shares"
  shares    = 5
  threshold = 3
}
admission {
  webhooks {
    name               = "policy"
    url                = "https://policy.internal:8443/review"
    mode               = "mutate"
    timeout            = "3s"
    failure_policy     = "ignore"
    namespaces         = ["apps-*"]
    exclude_namespaces = ["policy"]
    resources          = ["job"]
    ca_file            = "certs/policy-ca.pem"
    cert_file          = "certs/norca.pem"
    key_file           = "certs/norca-key.pem"
    tls_server_name    = "policy.internal"
  }
}
autoscaler {
  enabled        = true
  settle_timeout = "90s"
  rate_limit     = 2.5
  apms {
    name       = "prom"
    driver     = "prometheus"
    namespaces = ["ops", "team-*"]
    config {
      address = "http://prom:9090"
    }
  }
  strategies {
    name = "mine"
    args = ["-v"]
  }
  plugin_dir = "/opt/norca/plugins"
  node_scaling {
    expander = "spread"
    interval = "10s"
    pools {
      name      = "workers"
      max_nodes = 20
      balance   = false
    }
  }
}
native_service_discovery {
  default_overflow_fraction = 0.25
}
rigger {
  server {
    evaluation_max_memory = "256MiB"
    evaluation_max_time   = "20s"
  }
}
secrets {
  server {
    operator_max_concurrent = 10
    operator_timeout        = "10s"
  }
}
client_defaults {
  usage {
    app_scrape_timeout = "3s"
  }
  bus {
    enabled = true
  }
  native_service_discovery {
    default_healthy_only = true
  }
  dns {
    enabled    = true
    recursors  = ["1.1.1.1"]
    namespaces = ["default", "team-*"]
  }
}
`

// The Norca sections read the same from YAML and HCL, and every key is
// read (a key of the wrong name would be an error of the decoder).
func TestDecodeNorcaBlocks(t *testing.T) {
	var fromYAML, fromHCL DeploymentPlan
	if err := decodeYAML([]byte(norcaBlocksYAML), &fromYAML); err != nil {
		t.Fatal(err)
	}
	if err := decodeHCL([]byte(norcaBlocksHCL), "plan.hcl", &fromHCL); err != nil {
		t.Fatal(err)
	}
	fromHCL.vars = nil // as after loading
	if !reflect.DeepEqual(fromYAML, fromHCL) {
		t.Errorf("YAML and HCL differ:\n%+v\n%+v", fromYAML, fromHCL)
	}
	p := &fromYAML
	if p.MTLS.LeafCertTTL != "12h" || p.Keyring.Threshold != 3 || p.Admission.Webhooks[0].KeyFile != "certs/norca-key.pem" ||
		p.Autoscaler.APMs[0].Config["address"] != "http://prom:9090" || p.Autoscaler.APMs[0].Namespaces[1] != "team-*" || *p.Autoscaler.NodeScaling.Pools[0].Balance ||
		*p.NativeServiceDiscovery.DefaultOverflowFraction != 0.25 || p.RiggerServer().EvaluationMaxTime != "20s" ||
		p.SecretsServer().OperatorTimeout != "10s" || p.ClientDefaults.DNS.Namespaces[1] != "team-*" ||
		!*p.ClientDefaults.NativeServiceDiscovery.DefaultHealthyOnly {
		t.Errorf("a key was not read: %+v", p)
	}
	p.Inventory.Masters = []NodeConfig{{Host: "10.0.0.1"}}
	p.SetDefaults()
	if err := p.Validate(); err != nil {
		t.Errorf("the plan is not valid: %v", err)
	}
	// A misspelled key is refused, not dropped.
	if err := decodeYAML([]byte("rigger:\n  server: {evaluation_max_tim: 20s}\n"), &DeploymentPlan{}); err == nil {
		t.Error("an unknown key of rigger.server was accepted")
	}
}

// An empty list of namespaces stays one when it is read, so that it is refused
// and does not open the source to every namespace.
func TestDecodeAutoscaler_EmptyNamespaces(t *testing.T) {
	var fromYAML, fromHCL DeploymentPlan
	if err := decodeYAML([]byte("autoscaler:\n  apms:\n    - {name: prometheus, namespaces: []}\n"), &fromYAML); err != nil {
		t.Fatal(err)
	}
	if err := decodeHCL([]byte("autoscaler {\n  apms {\n    name = \"prometheus\"\n    namespaces = []\n  }\n}\n"), "plan.hcl", &fromHCL); err != nil {
		t.Fatal(err)
	}
	for name, read := range map[string]*DeploymentPlan{"yaml": &fromYAML, "hcl": &fromHCL} {
		p := validPlan()
		p.Autoscaler = read.Autoscaler
		if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "namespaces must not be empty") {
			t.Errorf("%s: got %v, want an error about the empty list", name, err)
		}
	}
}
