// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"text/template"

	"github.com/bacanoo-io/norca-deployer/internal/discovery"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/hashicorp/hcl"
)

// loadPlanErr loads a plan and returns the error of the checks.
func loadPlanErr(path string) (*config.DeploymentPlan, error) { return config.LoadFromFile(path) }

const nodeScalingPlan = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
security:
  tls_enabled: true
  acl: {enabled: true}
  pki:
    spiffe: {enabled: true, trust_domain: prod.example}
tuning:
  firewall:
    cluster_cidrs: [10.0.0.0/16, 10.1.0.0/16]
    api_cidrs: [192.168.1.0/24]
client_defaults:
  drivers: [raw_exec, exec]
  enable_raw_exec: true
  meta: {rack: r1}
node_scaling:
  enabled: true
  validity: 30d
inventory:
  masters:
    - host: 10.0.0.1
      hostname: s1
    - host: 10.0.0.2
      hostname: s2
  clients:
    - host: 10.0.0.9
      hostname: w1
`

// renderTemplate renders the agent configuration template as the operator
// does (norca-platform, package bootstrap): hcl quotes a string.
func renderTemplate(t *testing.T, tmpl string, data map[string]any) string {
	t.Helper()
	tp, err := template.New("agent").Option("missingkey=error").Funcs(template.FuncMap{
		"hcl": strconv.Quote,
		"hclmap": func(m map[string]string) string {
			var b strings.Builder
			b.WriteString("{\n")
			for _, k := range slices.Sorted(maps.Keys(m)) {
				b.WriteString(strconv.Quote(k) + " = " + strconv.Quote(m[k]) + "\n")
			}
			return b.String() + "}"
		},
	}).Parse(tmpl)
	if err != nil {
		t.Fatalf("the template does not parse: %v\n%s", err, tmpl)
	}
	var b strings.Builder
	if err := tp.Execute(&b, data); err != nil {
		t.Fatalf("the template does not render: %v", err)
	}
	return b.String()
}

func nodeData(class string) map[string]any {
	return map[string]any{
		"Name": "eu-workers-dc1-3-1", "Region": "eu", "Datacenter": "dc1", "Pool": "workers", "Class": class,
		"Meta":   map[string]string{"norca.instance": "eu-workers-dc1-3-1", "norca.node_group": "workers-dc1"},
		"CAFile": "/etc/norca/tls/ca.pem", "CertFile": "/etc/norca/tls/client.pem", "KeyFile": "/etc/norca/tls/client-key.pem",
	}
}

func TestGenerateNodeTemplate(t *testing.T) {
	plan := loadPlan(t, nodeScalingPlan)
	tmpl := GenerateNodeTemplate(plan)

	cfg := renderTemplate(t, tmpl, nodeData("gpu"))
	var parsed map[string]any
	if err := hcl.Decode(&parsed, cfg); err != nil {
		t.Fatalf("the rendered configuration is not HCL: %v\n%s", err, cfg)
	}
	for _, want := range []string{
		`name       = "eu-workers-dc1-3-1"`, `region     = "eu"`, `datacenter = "dc1"`,
		`node_pool  = "workers"`, `node_class = "gpu"`,
		`cert_file = "/etc/norca/tls/client.pem"`, `verify_server_hostname = true`,
		`"10.0.0.1:4647"`, `"10.0.0.2:4647"`,
		`"norca.instance" = "eu-workers-dc1-3-1"`, `"norca.node_group" = "workers-dc1"`,
		`"driver.allowlist" = "raw_exec,exec"`, `plugin "raw_exec"`, "acl {",
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("the configuration has no %s", want)
		}
	}
	// Nothing of one node of the plan: no address, no meta of the plan, no
	// server.
	for _, unwanted := range []string{"advertise {", "addresses {", "10.0.0.9", "rack", "server {", "bootstrap_expect"} {
		if strings.Contains(cfg, unwanted) {
			t.Errorf("the configuration has %q:\n%s", unwanted, cfg)
		}
	}

	// Without a class there is no node_class line.
	if cfg := renderTemplate(t, tmpl, nodeData("")); strings.Contains(cfg, "node_class") {
		t.Errorf("an empty class is written:\n%s", cfg)
	}
}

// A scaled machine cannot be asked for its address before it exists. With a range for all nodes its agent
// looks for the address itself. The operator renders the file as a template of its own, and the template of
// the agent comes through that as it is.
func TestGenerateNodeTemplate_ClusterNetwork(t *testing.T) {
	plan := loadPlan(t, "network: {cluster_network: 10.8.0.0/16}\n"+nodeScalingPlan)
	cfg := renderTemplate(t, GenerateNodeTemplate(plan), nodeData(""))
	var parsed struct {
		Advertise []map[string]string `hcl:"advertise"`
	}
	if err := hcl.Decode(&parsed, cfg); err != nil {
		t.Fatalf("the rendered configuration is not HCL: %v\n%s", err, cfg)
	}
	node := &config.NodeConfig{ClusterNetwork: "10.8.0.0/16"}
	want := map[string]string{"http": discovery.ResolveAdvertiseAddress(plan, node, 4646), "rpc": discovery.ResolveAdvertiseAddress(plan, node, 4647)}
	got := map[string]string{}
	for _, m := range parsed.Advertise {
		maps.Copy(got, m)
	}
	if !maps.Equal(got, want) {
		t.Errorf("the agent tells the addresses\n%v\nwant\n%v", got, want)
	}
	// A card by its name can come later, for example a tunnel. Then the agent finds its address as before.
	plan = loadPlan(t, "network: {interface_prefix: wg}\n"+nodeScalingPlan)
	if cfg := GenerateNodeTemplate(plan); strings.Contains(cfg, "advertise {") {
		t.Errorf("the file has an address:\n%s", cfg)
	}
}

// nodeScalingVolumesPlan is nodeScalingPlan with host volumes in
// client_defaults and the log rotation of the agent.
func nodeScalingVolumesPlan() string {
	plan := strings.Replace(nodeScalingPlan, "client_defaults:\n",
		"client_defaults:\n  native_app_volumes: {enable_defaults: true}\n"+
			"  custom_host_volumes:\n    - {name: shared, path: /srv/shared, read_only: true, mode: \"0750\", owner: \"1000:1000\"}\n", 1)
	return strings.Replace(plan, "tuning:\n", "tuning:\n  setup_logrotate: true\n", 1)
}

// A scaled node has the host volumes and the log settings of an inventory
// client with the same client settings (review 2026-11-28 S8.5: they were
// merged into the settings and then dropped).
func TestGenerateNodeTemplateVolumesAndLog(t *testing.T) {
	plan := loadPlan(t, nodeScalingVolumesPlan())
	cfg := renderTemplate(t, GenerateNodeTemplate(plan), nodeData(""))
	var parsed map[string]any
	if err := hcl.Decode(&parsed, cfg); err != nil {
		t.Fatalf("the rendered configuration is not HCL: %v\n%s", err, cfg)
	}
	for _, want := range []string{
		`host_volume "shared"`, `path      = "/srv/shared"`, `read_only = true`,
		`host_volume "native-apps-bin"`, `host_volume "native-apps-data"`,
		`log_file   = "`, "log_rotate_bytes", "log_rotate_max_files",
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("the configuration has no %s:\n%s", want, cfg)
		}
	}
}

func TestNodeScalingBootstrap(t *testing.T) {
	plan := loadPlan(t, nodeScalingPlan)
	r := storeRunner(plan, nil)
	if err := r.initPKI(); err != nil {
		t.Fatal(err)
	}
	// Without a node CA the bootstrap says how to make one.
	if _, err := nodeScalingBootstrap(plan, nil); err == nil || !strings.Contains(err.Error(), "pki issue-node-ca") {
		t.Fatalf("want a missing node CA, got %v", err)
	}
	files, err := IssueNodeCA(plan, NodeCAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	items, err := r.nodeScalingBootstrapItems()
	if err != nil {
		t.Fatal(err)
	}
	nodeCA, _ := os.ReadFile(files[0])
	nodeKey, _ := os.ReadFile(files[1])
	caCert, _, _ := caPaths(plan)
	ca, _ := os.ReadFile(caCert)
	for item, want := range map[string]string{
		"ca": string(ca), "node_ca": string(nodeCA), "node_ca_key": string(nodeKey),
		"trust_domain": "prod.example", "validity": "30d", "service": "norca",
	} {
		if items[item] != want {
			t.Errorf("item %s = %q", item, items[item])
		}
	}
	if !strings.Contains(items["agent_config"], "{{hcl .Name}}") || items["tls_dir"] == "" ||
		!strings.HasSuffix(items["config_file"], "/norca.hcl") {
		t.Errorf("items: tls_dir %q config_file %q", items["tls_dir"], items["config_file"])
	}

	network := nodeScalingNetwork(plan)
	if network["cluster_cidrs"] != "10.0.0.0/16,10.1.0.0/16" || network["api_cidrs"] != "192.168.1.0/24" {
		t.Fatalf("network: %v", network)
	}
}

// During a rotation the machines get the CAs that the nodes get, also when the plan names the CA.
func TestNodeScalingBootstrap_Rotation(t *testing.T) {
	for _, configured := range []bool{false, true} {
		for step, want := range map[caStep]string{caPrepared: "old", caTrust: "old next", caIssue: "next old", caDrop: "next", caCancel: "old"} {
			c := newRotationCase(t, nil, configured).at(t, step)
			c.plan.NodeScaling = &config.NodeScalingConfig{Enabled: true}
			if _, err := IssueNodeCA(c.plan, NodeCAOptions{}); err != nil {
				t.Fatal(err)
			}
			items, err := c.loaded(t).nodeScalingBootstrapItems()
			if err != nil {
				t.Fatal(err)
			}
			if got := c.names([]byte(items["ca"])); got != want {
				t.Errorf("%s, configured %t: the machines get %q, want %q", step, configured, got, want)
			}
		}
	}
}

// An error of the server about a node scaling Variable keeps its text; only
// the secret item, the key of the node CA, is no part of it. The others, as
// the service "norca", are no secrets.
func TestPublishNodeScalingErrorIsReadable(t *testing.T) {
	r, first, api := bootstrapRunner(t, nodeScalingPlan)
	if err := r.initPKI(); err != nil {
		t.Fatal(err)
	}
	if _, err := IssueNodeCA(r.plan, NodeCAOptions{}); err != nil {
		t.Fatal(err)
	}
	const text = `namespace "norca-system" not found`
	api.answers["PUT /v1/var/"+nodeScalingBootstrapPath("eu")] = answerOf("404 Not Found", text, len(text))

	if err := r.publishNodeScaling(first, "token"); err == nil || !strings.Contains(err.Error(), "HTTP 404: "+text) {
		t.Errorf("the error of the server was rewritten: %v", err)
	}
}

func TestNodeScalingPlanChecks(t *testing.T) {
	for name, bad := range map[string]string{
		"a bad validity": strings.Replace(nodeScalingPlan, "validity: 30d", "validity: soon", 1),
		"no TLS":         strings.Replace(nodeScalingPlan, "tls_enabled: true", "tls_enabled: false", 1),
	} {
		path := t.TempDir() + "/plan.yaml"
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadPlanErr(path); err == nil || !strings.Contains(err.Error(), "node_scaling") {
			t.Errorf("%s: want a node_scaling error, got %v", name, err)
		}
	}
}

func TestPublishNodeScalingNamespace(t *testing.T) {
	for name, tc := range map[string]struct{ plan, want string }{
		"default": {nodeScalingPlan, "PUT /v1/var/nodescaler/network/eu?namespace=norca-system"},
		"set":     {strings.Replace(nodeScalingPlan, "validity: 30d", "validity: 30d\n  namespace: ops", 1), "PUT /v1/var/nodescaler/network/eu?namespace=ops"},
	} {
		t.Run(name, func(t *testing.T) {
			r, first, api := bootstrapRunner(t, tc.plan)
			if err := r.initPKI(); err != nil {
				t.Fatal(err)
			}
			// Without a node CA only the network Variable is written.
			if err := r.publishNodeScaling(first, "token"); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(api.calls, " | "); got != tc.want {
				t.Fatalf("calls: %s", got)
			}
		})
	}
}

// Only a missing node CA (not made yet) is a warning; any other error of the
// bootstrap Variable (here the key of the node CA is gone; also a failed
// download for the install script) fails the apply instead of leaving the
// Variable missing or old behind a [SUCCESS].
func TestPublishNodeScalingBootstrapErrors(t *testing.T) {
	r, first, _ := bootstrapRunner(t, nodeScalingPlan)
	if err := r.initPKI(); err != nil {
		t.Fatal(err)
	}
	files, err := IssueNodeCA(r.plan, NodeCAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(files[1]); err != nil {
		t.Fatal(err)
	}
	if err := r.publishNodeScaling(first, "token"); err == nil || !strings.Contains(err.Error(), "key of the node CA") {
		t.Fatalf("err = %v, want the unreadable key of the node CA", err)
	}
}

// An error answer with the key of the node CA in it is not shown at all.
func TestPublishNodeScalingErrorWithTheKey(t *testing.T) {
	r, first, api := bootstrapRunner(t, nodeScalingPlan)
	if err := r.initPKI(); err != nil {
		t.Fatal(err)
	}
	files, err := IssueNodeCA(r.plan, NodeCAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	key, _ := os.ReadFile(files[1])
	inJSON, err := json.Marshal(map[string]string{"node_ca_key": string(key)})
	if err != nil {
		t.Fatal(err)
	}
	api.answers["PUT /v1/var/"+nodeScalingBootstrapPath("eu")] = "< HTTP/1.1 404 Not Found\n" +
		`namespace "norca-system" not found; body: ` + string(key) + string(inJSON)

	err = r.publishNodeScaling(first, "token")
	if err == nil || !strings.Contains(err.Error(), "HTTP 404 (the text is not shown") {
		t.Fatalf("err = %v, want only the status", err)
	}
	if strings.Contains(err.Error(), "PRIVATE KEY") {
		t.Fatalf("the key of the node CA is in the error: %v", err)
	}
}

// The node scaling Variables hold the certificate of the CA and the node CA with
// its key, not the key of the CA: they are written without it.
func TestPublishNodeScalingWithoutTheCAKey(t *testing.T) {
	r, first, api := bootstrapRunner(t, nodeScalingPlan)
	if err := r.initPKI(); err != nil {
		t.Fatal(err)
	}
	if _, err := IssueNodeCA(r.plan, NodeCAOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(caKeyFile(r.plan)); err != nil {
		t.Fatal(err)
	}
	if err := r.publishNodeScaling(first, "token"); err != nil {
		t.Fatal(err)
	}
	if calls := strings.Join(api.calls, " | "); !strings.Contains(calls, "PUT /v1/var/"+nodeScalingBootstrapPath("eu")) {
		t.Errorf("the bootstrap Variable was not written: %s", calls)
	}
}

// A node scaling Variable over Norca's limit (64 KiB of keys and values)
// stops the apply before it is sent, and says what to do: the install
// script of install = boot is the large item (doc/errors.md 1.11).
func TestPublishNodeScalingRefusesAVariableOverTheLimit(t *testing.T) {
	r, first, api := bootstrapRunner(t, nodeScalingPlan)
	if err := r.initPKI(); err != nil {
		t.Fatal(err)
	}
	if _, err := IssueNodeCA(r.plan, NodeCAOptions{}); err != nil {
		t.Fatal(err)
	}
	cidrs := make([]string, 5000)
	for i := range cidrs {
		cidrs[i] = fmt.Sprintf("10.%d.%d.0/24", i/256, i%256)
	}
	r.plan.Tuning.Firewall = &config.FirewallConfig{ClusterCIDRs: cidrs}

	err := r.publishNodeScaling(first, "token")
	if err == nil || !strings.Contains(err.Error(), "64 KiB") {
		t.Fatalf("err = %v, want the limit", err)
	}
	if strings.Contains(strings.Join(api.calls, " | "), "PUT /v1/var/nodescaler/network") {
		t.Fatalf("sent: %s", strings.Join(api.calls, " | "))
	}
}
