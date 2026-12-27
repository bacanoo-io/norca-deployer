// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/hashicorp/hcl"

	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// norcaBlocksPlan sets every Norca section of the plan.
const norcaBlocksPlan = `
metadata: {name: prod, region: eu, datacenter: dc1}
release: {version: v0.2.0}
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
      ca_file: policy-ca.pem
      cert_file: norca.pem
      key_file: norca-key.pem
      tls_server_name: policy.internal
    - name: vars
      url: https://vars.internal/review
      resources: [variable]
      variable_paths: [apps/*]
      include_variable_items: true
autoscaler:
  enabled: true
  settle_timeout: 90s
  hold_warn: 20s
  rate_limit: 2.5
  eval_workers: 4
  plugin_dir: /opt/norca/plugins
  apms:
    - {name: prom, driver: prometheus, namespaces: [ops, team-*], config: {address: "http://prom:9090", "basic.user": norca}}
    - {name: norca, namespaces: [ops]}
  strategies:
    - {name: mine, args: [-v, -x]}
  node_scaling:
    expander: spread
    interval: 10s
    pools:
      - {name: workers, max_nodes: 20, max_nodes_counts: spec, balance: false}
      - {name: gpu, reserve_datacenter_loss: true}
rebalancer: {enabled: true, dry_run: true, interval: 2m, min_improvement: 0.05, max_score_loss: 0, node_pools: [web], scope: region}
native_service_discovery: {default_overflow_fraction: 0.25}
rigger:
  server: {evaluation_max_memory: 256MiB, evaluation_max_time: 20s, evaluation_max_steps: 2000000000}
secrets:
  server: {audit_file: /var/log/norca/secrets-audit.log, vault_fallback: false, operator_max_concurrent: 10, operator_timeout: 10s}
client_defaults:
  usage: {enabled: true, app_metrics: false, app_scrape_timeout: 3s}
  bus: {enabled: false}
  native_service_discovery: {default_healthy_only: true}
  dns: {enabled: true, bind: "0.0.0.0:53", domain: norca, consul_compat: true, recursors: [1.1.1.1], ttl: 10s, namespaces: [default, "team-*"]}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: m1}
  clients:
    - {host: 10.0.0.2, hostname: c1}
`

// The Norca blocks of norca.hcl as the agent reads them: the hcl tags of the
// agent configuration of Norca, with unusedKeys to catch a key it does not
// have.
type (
	readConfig struct {
		Server *readServer `hcl:"server"`
		Client *readClient `hcl:"client"`
	}
	readServer struct {
		MTLS       *readMTLS       `hcl:"mtls"`
		Keyring    *readKeyring    `hcl:"keyring"`
		Admission  *readAdmission  `hcl:"admission"`
		Autoscaler *readAutoscaler `hcl:"autoscaler"`
		Rebalancer *struct {
			Enabled                 *bool    `hcl:"enabled"`
			DryRun                  *bool    `hcl:"dry_run"`
			Interval                string   `hcl:"interval"`
			MinImprovement          *float64 `hcl:"min_improvement"`
			NodePools               []string `hcl:"node_pools"`
			Scope                   string   `hcl:"scope"`
			MaxConcurrentDrains     *int     `hcl:"max_concurrent_drains"`
			DrainTimeout            string   `hcl:"drain_timeout"`
			FragmentationThreshold  *float64 `hcl:"fragmentation_threshold"`
			MaxCandidateUtilization *float64 `hcl:"max_candidate_utilization"`
			MaxTargetUtilization    *float64 `hcl:"max_target_utilization"`
			MaxScoreLoss            *float64 `hcl:"max_score_loss"`
			NodeCooldown            string   `hcl:"node_cooldown"`
			MinPoolNodes            *int     `hcl:"min_pool_nodes"`
			CancelOnBlockedEvals    *bool    `hcl:"cancel_on_blocked_evals"`
			AfterDrain              string   `hcl:"after_drain"`
			Trigger                 string   `hcl:"trigger"`
			Unused                  []string `hcl:",unusedKeys"`
		} `hcl:"rebalancer"`
		Discovery *struct {
			DefaultOverflowFraction *float64 `hcl:"default_overflow_fraction"`
			Unused                  []string `hcl:",unusedKeys"`
		} `hcl:"native_service_discovery"`
		Rigger *struct {
			EvaluationMaxSteps  int      `hcl:"evaluation_max_steps"`
			EvaluationMaxMemory string   `hcl:"evaluation_max_memory"`
			EvaluationMaxTime   string   `hcl:"evaluation_max_time"`
			Unused              []string `hcl:",unusedKeys"`
		} `hcl:"rigger"`
		Secrets *struct {
			AuditFile             string   `hcl:"audit_file"`
			VaultFallback         *bool    `hcl:"vault_fallback"`
			OperatorMaxConcurrent int      `hcl:"operator_max_concurrent"`
			OperatorTimeout       string   `hcl:"operator_timeout"`
			Unused                []string `hcl:",unusedKeys"`
		} `hcl:"secrets"`
	}
	readMTLS struct {
		Enabled           *bool    `hcl:"enabled"`
		TrustDomain       string   `hcl:"trust_domain"`
		LeafCertTTL       string   `hcl:"leaf_cert_ttl"`
		CACertTTL         string   `hcl:"ca_cert_ttl"`
		CAActivationDelay string   `hcl:"ca_activation_delay"`
		Unused            []string `hcl:",unusedKeys"`
	}
	readKeyring struct {
		Seals []*struct {
			Type      string   `hcl:",key"`
			Threshold int      `hcl:"threshold"`
			Shares    int      `hcl:"shares"`
			Unused    []string `hcl:",unusedKeys"`
		} `hcl:"seal"`
	}
	readAdmission struct {
		Webhooks []*struct {
			Name                 string   `hcl:",key"`
			URL                  string   `hcl:"url"`
			Mode                 string   `hcl:"mode"`
			Timeout              string   `hcl:"timeout"`
			FailurePolicy        string   `hcl:"failure_policy"`
			Namespaces           []string `hcl:"namespaces"`
			ExcludeNamespaces    []string `hcl:"exclude_namespaces"`
			Resources            []string `hcl:"resources"`
			VariablePaths        []string `hcl:"variable_paths"`
			IncludeVariableItems bool     `hcl:"include_variable_items"`
			CAFile               string   `hcl:"ca_file"`
			CertFile             string   `hcl:"cert_file"`
			KeyFile              string   `hcl:"key_file"`
			TLSServerName        string   `hcl:"tls_server_name"`
			Unused               []string `hcl:",unusedKeys"`
		} `hcl:"webhook"`
	}
	readPlugin struct {
		Name   string         `hcl:",key"`
		Driver string         `hcl:"driver"`
		Args   []string       `hcl:"args"`
		Config map[string]any `hcl:"config"`

		Namespaces []string `hcl:"namespaces"`

		Unused []string `hcl:",unusedKeys"`
	}
	readAutoscaler struct {
		Enabled       *bool         `hcl:"enabled"`
		SettleTimeout string        `hcl:"settle_timeout"`
		HoldWarn      string        `hcl:"hold_warn"`
		PluginDir     string        `hcl:"plugin_dir"`
		EvalWorkers   int           `hcl:"eval_workers"`
		RateLimit     float64       `hcl:"rate_limit"`
		APMs          []*readPlugin `hcl:"apm"`
		Strategies    []*readPlugin `hcl:"strategy"`
		NodeScaling   *struct {
			Expander string `hcl:"expander"`
			Interval string `hcl:"interval"`
			Pools    []*struct {
				Name                  string   `hcl:",key"`
				MaxNodes              int      `hcl:"max_nodes"`
				MaxNodesCounts        string   `hcl:"max_nodes_counts"`
				Balance               *bool    `hcl:"balance"`
				ReserveDatacenterLoss bool     `hcl:"reserve_datacenter_loss"`
				Unused                []string `hcl:",unusedKeys"`
			} `hcl:"pool"`
			Unused []string `hcl:",unusedKeys"`
		} `hcl:"node_scaling"`
		Unused []string `hcl:",unusedKeys"`
	}
	readClient struct {
		Discovery *struct {
			DefaultHealthyOnly *bool    `hcl:"default_healthy_only"`
			Unused             []string `hcl:",unusedKeys"`
		} `hcl:"native_service_discovery"`
		Usage *struct {
			Enabled          *bool    `hcl:"enabled"`
			AppMetrics       *bool    `hcl:"app_metrics"`
			AppScrapeTimeout string   `hcl:"app_scrape_timeout"`
			Unused           []string `hcl:",unusedKeys"`
		} `hcl:"usage"`
		Bus *struct {
			Enabled *bool    `hcl:"enabled"`
			Unused  []string `hcl:",unusedKeys"`
		} `hcl:"bus"`
		DNS *struct {
			Enabled      *bool    `hcl:"enabled"`
			Bind         string   `hcl:"bind"`
			Domain       string   `hcl:"domain"`
			ConsulCompat *bool    `hcl:"consul_compat"`
			Recursors    []string `hcl:"recursors"`
			TTL          string   `hcl:"ttl"`
			Namespaces   []string `hcl:"namespaces"`
			Unused       []string `hcl:",unusedKeys"`
		} `hcl:"dns"`
	}
)

// generateFor generates norca.hcl of a node of the plan.
func generateFor(plan *config.DeploymentPlan, node *config.NodeConfig, master bool) string {
	return GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), master, GenOptions{})
}

// noUnused fails for the keys a block of the read configuration did not
// know, at any depth.
func noUnused(t *testing.T, v reflect.Value, where string) {
	t.Helper()
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			noUnused(t, v.Elem(), where)
		}
	case reflect.Slice:
		for i := range v.Len() {
			noUnused(t, v.Index(i), where)
		}
	case reflect.Struct:
		for i := range v.NumField() {
			f := v.Type().Field(i)
			if f.Name == "Unused" {
				if keys := v.Field(i).Interface().([]string); len(keys) > 0 {
					t.Errorf("%s: keys Norca does not have: %v", where+"."+v.Type().Name(), keys)
				}
				continue
			}
			noUnused(t, v.Field(i), where+"."+f.Name)
		}
	}
}

// The configuration of a server and of a client with every Norca section
// reads back with the keys and the values of the plan.
func TestGenerateNorcaBlocksReadsBack(t *testing.T) {
	plan := loadPlan(t, norcaBlocksPlan)
	server := generateFor(plan, &plan.Inventory.Masters[0], true)
	var got readConfig
	if err := hcl.Decode(&got, server); err != nil {
		t.Fatalf("the configuration of the server is not HCL: %v\n%s", err, server)
	}
	noUnused(t, reflect.ValueOf(got), "server")
	s := got.Server
	if s == nil || s.MTLS == nil || s.Keyring == nil || s.Admission == nil || s.Autoscaler == nil ||
		s.Rebalancer == nil || s.Discovery == nil || s.Rigger == nil || s.Secrets == nil {
		t.Fatalf("a block is missing:\n%s", server)
	}
	if m := s.MTLS; !*m.Enabled || m.TrustDomain != "prod.example" || m.LeafCertTTL != "12h" || m.CACertTTL != "8760h" ||
		m.CAActivationDelay != "168h" {
		t.Errorf("mtls = %+v", m)
	}
	if k := s.Keyring.Seals; len(k) != 1 || k[0].Type != "shares" || k[0].Shares != 5 || k[0].Threshold != 3 {
		t.Errorf("keyring = %+v", k)
	}
	tls := plan.Paths.Linux.TLSDir
	if w := s.Admission.Webhooks; len(w) != 2 || w[0].Name != "policy" || w[0].Mode != "mutate" || w[0].Timeout != "3s" ||
		w[0].FailurePolicy != "ignore" || !reflect.DeepEqual(w[0].Namespaces, []string{"apps-*"}) ||
		w[0].CAFile != tls+"/admission-policy-ca.pem" || w[0].CertFile != tls+"/admission-policy.pem" ||
		w[0].KeyFile != tls+"/admission-policy-key.pem" || w[0].TLSServerName != "policy.internal" ||
		w[1].Name != "vars" || !w[1].IncludeVariableItems || w[1].CAFile != "" || w[1].Mode != "" ||
		!reflect.DeepEqual(w[1].VariablePaths, []string{"apps/*"}) {
		t.Errorf("admission = %+v\n%s", w, server)
	}
	a := s.Autoscaler
	if !*a.Enabled || a.SettleTimeout != "90s" || a.HoldWarn != "20s" || a.RateLimit != 2.5 || a.EvalWorkers != 4 ||
		a.PluginDir != "/opt/norca/plugins" {
		t.Errorf("autoscaler = %+v", a)
	}
	if len(a.APMs) != 2 || a.APMs[0].Name != "prom" || a.APMs[0].Driver != "prometheus" ||
		!reflect.DeepEqual(a.APMs[0].Config, map[string]any{"address": "http://prom:9090", "basic.user": "norca"}) ||
		!reflect.DeepEqual(a.APMs[0].Namespaces, []string{"ops", "team-*"}) || a.APMs[1].Name != "norca" ||
		!reflect.DeepEqual(a.APMs[1].Namespaces, []string{"ops"}) {
		t.Errorf("apm = %+v", a.APMs)
	}
	if len(a.Strategies) != 1 || a.Strategies[0].Name != "mine" || !reflect.DeepEqual(a.Strategies[0].Args, []string{"-v", "-x"}) {
		t.Errorf("strategy = %+v", a.Strategies)
	}
	if ns := a.NodeScaling; ns == nil || ns.Expander != "spread" || ns.Interval != "10s" || len(ns.Pools) != 2 ||
		ns.Pools[0].Name != "workers" || ns.Pools[0].MaxNodes != 20 || ns.Pools[0].MaxNodesCounts != "spec" ||
		*ns.Pools[0].Balance || ns.Pools[1].Balance != nil || !ns.Pools[1].ReserveDatacenterLoss {
		t.Errorf("node_scaling = %+v", ns)
	}
	if r := s.Rebalancer; !*r.Enabled || !*r.DryRun || r.Interval != "2m" || *r.MinImprovement != 0.05 ||
		!reflect.DeepEqual(r.NodePools, []string{"web"}) || r.Scope != "region" || r.MaxScoreLoss == nil || *r.MaxScoreLoss != 0 || r.MaxConcurrentDrains != nil ||
		r.DrainTimeout != "" || r.AfterDrain != "" || r.Trigger != "" || r.NodeCooldown != "" {
		t.Errorf("rebalancer = %+v\n%s", r, server)
	}
	if *s.Discovery.DefaultOverflowFraction != 0.25 {
		t.Errorf("native_service_discovery = %+v", s.Discovery)
	}
	if r := s.Rigger; r.EvaluationMaxSteps != 2000000000 || r.EvaluationMaxMemory != "256MiB" || r.EvaluationMaxTime != "20s" {
		t.Errorf("rigger = %+v", r)
	}
	if sc := s.Secrets; sc.AuditFile != "/var/log/norca/secrets-audit.log" || *sc.VaultFallback || sc.OperatorMaxConcurrent != 10 ||
		sc.OperatorTimeout != "10s" {
		t.Errorf("secrets = %+v", sc)
	}

	client := generateFor(plan, &plan.Inventory.Clients[0], false)
	got = readConfig{}
	if err := hcl.Decode(&got, client); err != nil {
		t.Fatalf("the configuration of the client is not HCL: %v\n%s", err, client)
	}
	noUnused(t, reflect.ValueOf(got), "client")
	if got.Server != nil {
		t.Errorf("the client has a server block:\n%s", client)
	}
	c := got.Client
	if c == nil || c.Discovery == nil || c.Usage == nil || c.Bus == nil || c.DNS == nil {
		t.Fatalf("a block of the client is missing:\n%s", client)
	}
	if !*c.Discovery.DefaultHealthyOnly || !*c.Usage.Enabled || *c.Usage.AppMetrics || c.Usage.AppScrapeTimeout != "3s" || *c.Bus.Enabled {
		t.Errorf("client blocks = %+v %+v %+v", c.Discovery, c.Usage, c.Bus)
	}
	if d := c.DNS; !*d.Enabled || d.Bind != "0.0.0.0:53" || d.Domain != "norca" || !*d.ConsulCompat || d.TTL != "10s" ||
		!reflect.DeepEqual(d.Recursors, []string{"1.1.1.1"}) || !reflect.DeepEqual(d.Namespaces, []string{"default", "team-*"}) {
		t.Errorf("dns = %+v", d)
	}
	// The blocks of the servers are not written into the client.
	for _, unwanted := range []string{"mtls {", "keyring {", "admission {", "autoscaler {", "default_overflow_fraction"} {
		if strings.Contains(client, unwanted) {
			t.Errorf("the client has %q:\n%s", unwanted, client)
		}
	}
}

// The blocks are written in the server block, lined up as hclfmt lines
// them up.
func TestGenerateNorcaServerBlocks(t *testing.T) {
	plan := loadPlan(t, norcaBlocksPlan)
	server := generateFor(plan, &plan.Inventory.Masters[0], true)
	block := server[strings.Index(server, "server {"):]
	block = block[:strings.Index(block, "\n}\n")+1]
	for _, want := range []string{
		"\n  mtls {\n    enabled             = true\n    trust_domain        = \"prod.example\"\n" +
			"    leaf_cert_ttl       = \"12h\"\n    ca_cert_ttl         = \"8760h\"\n    ca_activation_delay = \"168h\"\n  }\n",
		"\n  keyring {\n    seal \"shares\" {\n      shares    = 5\n      threshold = 3\n    }\n  }\n",
		"\n  rebalancer {\n    enabled         = true\n    dry_run         = true\n    interval        = \"2m\"\n    min_improvement = 0.05\n    max_score_loss  = 0\n    node_pools      = [\"web\"]\n    scope           = \"region\"\n  }\n",
		"\n  native_service_discovery {\n    default_overflow_fraction = 0.25\n  }\n",
		"    webhook \"vars\" {\n      url                    = \"https://vars.internal/review\"\n",
		"\n    apm \"prom\" {\n      driver     = \"prometheus\"\n      namespaces = [\"ops\", \"team-*\"]\n      config {\n        \"address\"    = \"http://prom:9090\"\n" +
			"        \"basic.user\" = \"norca\"\n      }\n    }\n",
		"\n      pool \"gpu\" {\n        reserve_datacenter_loss = true\n      }\n",
		"\n  rigger {\n    evaluation_max_steps  = 2000000000\n",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("the server block lacks\n%s\nin\n%s", want, block)
		}
	}
	// The extra of the server comes after the blocks of the plan.
	plan.Inventory.Masters[0].ServerSettings.Extra = "heartbeat_grace = \"60s\""
	server = generateFor(plan, &plan.Inventory.Masters[0], true)
	if strings.Index(server, "heartbeat_grace") < strings.Index(server, "  secrets {") {
		t.Errorf("extra comes before the blocks of the plan:\n%s", server)
	}
}

// max_score_loss comes after max_target_utilization, as in Norca.
func TestWriteRebalancerMaxScoreLoss(t *testing.T) {
	target, loss := 0.9, 10.0
	var sb strings.Builder
	writeRebalancer(&sb, &config.RebalancerConfig{MaxTargetUtilization: &target, MaxScoreLoss: &loss, NodeCooldown: "1h"})
	want := "max_target_utilization = 0.9\n    max_score_loss         = 10\n    node_cooldown          = \"1h\"\n"
	if got := sb.String(); !strings.Contains(got, want) {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// trigger comes last, as in Norca, and only when the plan has it: without it
// the default of the agent holds.
func TestGenerateNorcaRebalancerTrigger(t *testing.T) {
	const text = `
metadata: {name: prod, region: eu, datacenter: dc1}
release: {version: v0.2.0}
rebalancer: {enabled: true, scope: region%s}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: m1}
`
	for key, want := range map[string]string{
		"":                         "\n  rebalancer {\n    enabled = true\n    scope   = \"region\"\n  }\n",
		", trigger: blocked":       "\n  rebalancer {\n    enabled = true\n    scope   = \"region\"\n    trigger = \"blocked\"\n  }\n",
		", trigger: fragmentation": "\n  rebalancer {\n    enabled = true\n    scope   = \"region\"\n    trigger = \"fragmentation\"\n  }\n",
	} {
		plan := loadPlan(t, fmt.Sprintf(text, key))
		server := generateFor(plan, &plan.Inventory.Masters[0], true)
		if !strings.Contains(server, want) {
			t.Errorf("%q: the server lacks\n%s\nin\n%s", key, want, server)
		}
		var got readConfig
		if err := hcl.Decode(&got, server); err != nil {
			t.Fatalf("%q: the configuration of the server is not HCL: %v", key, err)
		}
		noUnused(t, reflect.ValueOf(got), "server")
	}
}

// A section the plan does not set, or sets empty, writes no block.
func TestGenerateNorcaBlocksUnset(t *testing.T) {
	plan := loadPlan(t, `
metadata: {name: prod, region: eu, datacenter: dc1}
release: {version: v0.2.0}
mtls: {}
keyring: {}
admission: {webhooks: []}
autoscaler: {}
rebalancer: {}
native_service_discovery: {}
rigger: {server: {}, gitops: {enabled: false}}
secrets: {server: {}}
client_defaults: {drivers: [exec]}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: m1, client_settings: {}}
`)
	hcl := generateFor(plan, &plan.Inventory.Masters[0], true)
	for _, unwanted := range []string{"mtls", "keyring", "admission", "autoscaler", "native_service_discovery",
		"rebalancer",
		"rigger", "secrets {", "usage", "dns {", "\n  bus {", "app_metrics"} {
		if strings.Contains(hcl, unwanted) {
			t.Errorf("an unset section wrote %q:\n%s", unwanted, hcl)
		}
	}
}

// A scaled node gets the Norca blocks of its client settings, as an
// inventory client.
func TestGenerateNodeTemplateNorcaBlocks(t *testing.T) {
	plan := loadPlan(t, strings.Replace(nodeScalingPlan, "client_defaults:\n",
		"client_defaults:\n  dns: {enabled: true}\n  usage: {app_scrape_timeout: 3s}\n", 1))
	cfg := renderTemplate(t, GenerateNodeTemplate(plan), nodeData(""))
	var got readConfig
	if err := hcl.Decode(&got, cfg); err != nil {
		t.Fatalf("the rendered configuration is not HCL: %v\n%s", err, cfg)
	}
	if got.Client == nil || got.Client.DNS == nil || !*got.Client.DNS.Enabled || got.Client.Usage.AppScrapeTimeout != "3s" {
		t.Errorf("the scaled node lacks the dns and usage blocks:\n%s", cfg)
	}
}
