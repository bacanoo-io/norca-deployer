// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// hclAttr is an attribute of a block of norca.hcl: its key and its value,
// already HCL.
type hclAttr struct{ key, value string }

// attrs collects the attributes of a block, the ones that are set.
type attrs []hclAttr

func (a *attrs) str(key, value string) {
	if value != "" {
		*a = append(*a, hclAttr{key, strconv.Quote(value)})
	}
}

func (a *attrs) boolPtr(key string, value *bool) {
	if value != nil {
		*a = append(*a, hclAttr{key, strconv.FormatBool(*value)})
	}
}

func (a *attrs) boolTrue(key string, value bool) {
	if value {
		*a = append(*a, hclAttr{key, "true"})
	}
}

func (a *attrs) int(key string, value int) {
	if value != 0 {
		*a = append(*a, hclAttr{key, strconv.Itoa(value)})
	}
}

func (a *attrs) float(key string, value float64) {
	if value != 0 {
		*a = append(*a, hclAttr{key, strconv.FormatFloat(value, 'g', -1, 64)})
	}
}

func (a *attrs) floatPtr(key string, value *float64) {
	if value != nil {
		*a = append(*a, hclAttr{key, strconv.FormatFloat(*value, 'g', -1, 64)})
	}
}

func (a *attrs) list(key string, values []string) {
	if len(values) > 0 {
		*a = append(*a, hclAttr{key, hclList(values)})
	}
}

// setList writes a list that is set, an empty one too: for Norca it is
// another value than none.
func (a *attrs) setList(key string, values []string) {
	if values != nil {
		*a = append(*a, hclAttr{key, hclList(values)})
	}
}

// hclList writes a list of strings.
func hclList(values []string) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = strconv.Quote(v)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// write writes the attributes at indent, their values lined up as hclfmt
// lines them up.
func (a attrs) write(sb *strings.Builder, indent string) {
	width := 0
	for _, at := range a {
		width = max(width, len(at.key))
	}
	for _, at := range a {
		fmt.Fprintf(sb, "%s%-*s = %s\n", indent, width, at.key, at.value)
	}
}

// writeInnerBlock writes a block inside the server or the client block: an
// empty line, the header and the attributes. A block without attributes is
// not written.
func writeInnerBlock(sb *strings.Builder, header string, a attrs) {
	if len(a) == 0 {
		return
	}
	sb.WriteString("\n  " + header + " {\n")
	a.write(sb, "    ")
	sb.WriteString("  }\n")
}

// writeNorcaServerBlocks writes the Norca blocks of the plan into the server
// block of a server: mtls, keyring, admission, autoscaler,
// native_service_discovery, rigger and secrets. A section the plan does not
// set writes nothing: the defaults of Norca apply.
func writeNorcaServerBlocks(sb *strings.Builder, plan *config.DeploymentPlan, paths *storage.ResolvedPaths) {
	writeMTLS(sb, plan.MTLS)
	writeKeyring(sb, plan.Keyring)
	writeAdmission(sb, plan.Admission, paths)
	writeAutoscaler(sb, plan.Autoscaler)
	writeRebalancer(sb, plan.Rebalancer)
	if d := plan.NativeServiceDiscovery; !d.Empty() {
		var a attrs
		a.floatPtr("default_overflow_fraction", d.DefaultOverflowFraction)
		writeInnerBlock(sb, "native_service_discovery", a)
	}
	if r := plan.RiggerServer(); r != nil {
		var a attrs
		a.str("fetch_tree_max_bytes", r.FetchTreeMaxBytes)
		a.str("fetch_file_max_bytes", r.FetchFileMaxBytes)
		a.int("fetch_tree_max_files", r.FetchTreeMaxFiles)
		a.str("fetch_mirror_max_bytes", r.FetchMirrorMaxBytes)
		a.int("evaluation_max_steps", r.EvaluationMaxSteps)
		a.str("evaluation_max_memory", r.EvaluationMaxMemory)
		a.str("evaluation_max_time", r.EvaluationMaxTime)
		writeInnerBlock(sb, "rigger", a)
	}
	if s := plan.SecretsServer(); s != nil {
		var a attrs
		a.str("audit_file", s.AuditFile)
		a.int("audit_rotate_bytes", s.AuditRotateBytes)
		a.str("audit_rotate_duration", s.AuditRotateDuration)
		a.int("audit_rotate_max_files", s.AuditRotateMaxFiles)
		a.boolPtr("vault_fallback", s.VaultFallback)
		a.str("expiry_warning", s.ExpiryWarning)
		a.int("operator_max_concurrent", s.OperatorMaxConcurrent)
		a.str("operator_timeout", s.OperatorTimeout)
		writeInnerBlock(sb, "secrets", a)
	}
}

// writeMTLS writes the mtls block of a server.
func writeMTLS(sb *strings.Builder, m *config.MTLSConfig) {
	if m.Empty() {
		return
	}
	var a attrs
	a.boolPtr("enabled", m.Enabled)
	a.str("trust_domain", m.TrustDomain)
	a.str("leaf_cert_ttl", m.LeafCertTTL)
	a.str("ca_cert_ttl", m.CACertTTL)
	a.str("ca_activation_delay", m.CAActivationDelay)
	writeInnerBlock(sb, "mtls", a)
}

// writeKeyring writes the keyring block of a server: one seal block.
func writeKeyring(sb *strings.Builder, k *config.KeyringConfig) {
	if k.Empty() {
		return
	}
	var a attrs
	a.int("shares", k.Shares)
	a.int("threshold", k.Threshold)
	sb.WriteString("\n  keyring {\n")
	if len(a) == 0 {
		fmt.Fprintf(sb, "    seal %q {}\n", k.Seal)
	} else {
		fmt.Fprintf(sb, "    seal %q {\n", k.Seal)
		a.write(sb, "      ")
		sb.WriteString("    }\n")
	}
	sb.WriteString("  }\n")
}

// The kinds of the files of an admission webhook on the servers.
const (
	admissionCA   = "ca"
	admissionCert = "cert"
	admissionKey  = "key"
)

// admissionFileName is the name of a file of an admission webhook in the
// TLS directory of the servers.
func admissionFileName(webhook, kind string) string {
	switch kind {
	case admissionCA:
		return "admission-" + webhook + "-ca.pem"
	case admissionKey:
		return "admission-" + webhook + "-key.pem"
	default:
		return "admission-" + webhook + ".pem"
	}
}

// writeAdmission writes the admission block of a server; its files are the
// ones apply uploads into the TLS directory (syncAdmissionFiles).
func writeAdmission(sb *strings.Builder, ad *config.AdmissionConfig, paths *storage.ResolvedPaths) {
	if ad.Empty() {
		return
	}
	sb.WriteString("\n  admission {\n")
	for i, w := range ad.Webhooks {
		if i > 0 {
			sb.WriteString("\n")
		}
		var a attrs
		a.str("url", w.URL)
		a.str("mode", w.Mode)
		a.str("timeout", w.Timeout)
		a.str("failure_policy", w.FailurePolicy)
		a.list("namespaces", w.Namespaces)
		a.list("exclude_namespaces", w.ExcludeNamespaces)
		a.list("resources", w.Resources)
		a.list("variable_paths", w.VariablePaths)
		a.boolTrue("include_variable_items", w.IncludeVariableItems)
		if w.CAFile != "" {
			a.str("ca_file", joinPath(paths, paths.TLSDir, admissionFileName(w.Name, admissionCA)))
		}
		if w.CertFile != "" {
			a.str("cert_file", joinPath(paths, paths.TLSDir, admissionFileName(w.Name, admissionCert)))
			a.str("key_file", joinPath(paths, paths.TLSDir, admissionFileName(w.Name, admissionKey)))
		}
		a.str("tls_server_name", w.TLSServerName)
		fmt.Fprintf(sb, "    webhook %q {\n", w.Name)
		a.write(sb, "      ")
		sb.WriteString("    }\n")
	}
	sb.WriteString("  }\n")
}

// writeAutoscaler writes the autoscaler block of a server.
func writeAutoscaler(sb *strings.Builder, as *config.AutoscalerConfig) {
	if as.Empty() {
		return
	}
	var a attrs
	a.boolPtr("enabled", as.Enabled)
	a.str("default_engine", as.DefaultEngine)
	a.str("min_eval_interval", as.MinEvalInterval)
	a.str("min_cooldown", as.MinCooldown)
	a.str("default_evaluation_interval", as.DefaultEvaluationInterval)
	a.str("default_cooldown", as.DefaultCooldown)
	a.str("settle_timeout", as.SettleTimeout)
	a.str("hold_warn", as.HoldWarn)
	a.str("metrics_window", as.MetricsWindow)
	a.str("client_metrics_interval", as.ClientMetricsInterval)
	a.str("reported_ttl_max", as.ReportedTTLMax)
	a.str("plugin_dir", as.PluginDir)
	a.int("eval_workers", as.EvalWorkers)
	a.float("rate_limit", as.RateLimit)
	a.int("rate_limit_burst", as.RateLimitBurst)

	sb.WriteString("\n  autoscaler {\n")
	a.write(sb, "    ")
	for _, p := range as.APMs {
		writeAutoscalerPlugin(sb, "apm", p)
	}
	for _, p := range as.Strategies {
		writeAutoscalerPlugin(sb, "strategy", p)
	}
	if ns := as.NodeScaling; ns != nil {
		var na attrs
		na.str("expander", ns.Expander)
		na.str("interval", ns.Interval)
		sb.WriteString("\n    node_scaling {\n")
		na.write(sb, "      ")
		for _, pool := range ns.Pools {
			var pa attrs
			pa.str("expander", pool.Expander)
			pa.int("max_nodes", pool.MaxNodes)
			pa.int("max_step", pool.MaxStep)
			pa.str("max_nodes_counts", pool.MaxNodesCounts)
			pa.boolPtr("balance", pool.Balance)
			pa.boolTrue("reserve_datacenter_loss", pool.ReserveDatacenterLoss)
			fmt.Fprintf(sb, "\n      pool %q {\n", pool.Name)
			pa.write(sb, "        ")
			sb.WriteString("      }\n")
		}
		sb.WriteString("    }\n")
	}
	sb.WriteString("  }\n")
}

// writeAutoscalerPlugin writes an apm or a strategy block of the autoscaler.
func writeAutoscalerPlugin(sb *strings.Builder, kind string, p config.AutoscalerPlugin) {
	var a attrs
	a.str("driver", p.Driver)
	a.list("args", p.Args)
	a.list("namespaces", p.Namespaces)
	fmt.Fprintf(sb, "\n    %s %q {\n", kind, p.Name)
	a.write(sb, "      ")
	if len(p.Config) > 0 {
		var ca attrs
		for _, k := range slices.Sorted(maps.Keys(p.Config)) {
			ca = append(ca, hclAttr{strconv.Quote(k), strconv.Quote(p.Config[k])})
		}
		sb.WriteString("      config {\n")
		ca.write(sb, "        ")
		sb.WriteString("      }\n")
	}
	sb.WriteString("    }\n")
}

// writeClientNorcaBlocks writes the Norca blocks of a client:
// native_service_discovery, usage, bus and dns.
func writeClientNorcaBlocks(sb *strings.Builder, cs *config.ClientSettings) {
	if d := cs.NativeServiceDiscovery; d != nil {
		var a attrs
		a.boolPtr("default_healthy_only", d.DefaultHealthyOnly)
		writeInnerBlock(sb, "native_service_discovery", a)
	}
	if u := cs.Usage; u != nil {
		var a attrs
		a.boolPtr("enabled", u.Enabled)
		a.boolPtr("app_metrics", u.AppMetrics)
		a.str("app_scrape_timeout", u.AppScrapeTimeout)
		writeInnerBlock(sb, "usage", a)
	}
	if b := cs.Bus; b != nil {
		var a attrs
		a.boolPtr("enabled", b.Enabled)
		writeInnerBlock(sb, "bus", a)
	}
	if d := cs.DNS; d != nil {
		var a attrs
		a.boolPtr("enabled", d.Enabled)
		a.str("bind", d.Bind)
		a.str("domain", d.Domain)
		a.boolPtr("consul_compat", d.ConsulCompat)
		a.list("recursors", d.Recursors)
		a.str("ttl", d.TTL)
		a.list("namespaces", d.Namespaces)
		writeInnerBlock(sb, "dns", a)
	}
}

// writeRebalancer writes the rebalancer block of a server.
func writeRebalancer(sb *strings.Builder, r *config.RebalancerConfig) {
	if r.Empty() {
		return
	}
	var a attrs
	a.boolPtr("enabled", r.Enabled)
	a.boolPtr("dry_run", r.DryRun)
	a.str("interval", r.Interval)
	a.int("max_concurrent_drains", r.MaxConcurrentDrains)
	a.str("drain_timeout", r.DrainTimeout)
	a.floatPtr("fragmentation_threshold", r.FragmentationThreshold)
	a.floatPtr("min_improvement", r.MinImprovement)
	a.floatPtr("max_candidate_utilization", r.MaxCandidateUtilization)
	a.floatPtr("max_target_utilization", r.MaxTargetUtilization)
	a.floatPtr("max_score_loss", r.MaxScoreLoss)
	a.str("node_cooldown", r.NodeCooldown)
	a.list("node_pools", r.NodePools)
	a.int("min_pool_nodes", r.MinPoolNodes)
	a.boolPtr("cancel_on_blocked_evals", r.CancelOnBlockedEvals)
	a.str("after_drain", r.AfterDrain)
	a.str("scope", r.Scope)
	a.str("trigger", r.Trigger)
	writeInnerBlock(sb, "rebalancer", a)
}
