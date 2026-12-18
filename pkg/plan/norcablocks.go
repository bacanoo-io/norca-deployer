// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"fmt"
	"math"
	"net"
	"path"
	"slices"
	"strings"
	"time"
)

// The smaller blocks of Norca the plan writes into norca.hcl: the
// native_service_discovery, rigger and secrets blocks of the servers, and
// the native_service_discovery, usage, bus and dns blocks of a client.
// Every key left empty keeps the default of Norca.

// ServerDiscoveryConfig is the native_service_discovery block of the
// servers.
type ServerDiscoveryConfig struct {
	// DefaultOverflowFraction is the overflow_fraction the servers fill in
	// at job registration for the discovery blocks that leave it unset: 0
	// to 1, 0 turns the overflow rule off (default 0.2 in Norca).
	DefaultOverflowFraction *float64 `yaml:"default_overflow_fraction,omitempty" json:"default_overflow_fraction,omitempty"`
}

// Empty reports whether the block sets nothing: no block is written then.
func (d *ServerDiscoveryConfig) Empty() bool {
	return d == nil || d.DefaultOverflowFraction == nil
}

func (p *DeploymentPlan) validateServerDiscovery() error {
	d := p.NativeServiceDiscovery
	if d.Empty() {
		return nil
	}
	if f := *d.DefaultOverflowFraction; f < 0 || f > 1 || math.IsNaN(f) {
		return fmt.Errorf("native_service_discovery.default_overflow_fraction must be between 0 and 1, not %v", f)
	}
	return nil
}

// RiggerServerConfig is the rigger block of the servers (rigger.server of
// the plan): the limits of what Rigger fetches and evaluates on them. A
// limit left empty, or 0, keeps the default of Norca.
type RiggerServerConfig struct {
	// FetchTreeMaxBytes, FetchFileMaxBytes and FetchTreeMaxFiles bound one
	// fetched commit: its files together, one file, and their number.
	FetchTreeMaxBytes string `yaml:"fetch_tree_max_bytes,omitempty" json:"fetch_tree_max_bytes,omitempty"`
	FetchFileMaxBytes string `yaml:"fetch_file_max_bytes,omitempty" json:"fetch_file_max_bytes,omitempty"`
	FetchTreeMaxFiles int    `yaml:"fetch_tree_max_files,omitempty" json:"fetch_tree_max_files,omitempty"`
	// FetchMirrorMaxBytes bounds what one clone or fetch writes into the
	// mirror of a repository.
	FetchMirrorMaxBytes string `yaml:"fetch_mirror_max_bytes,omitempty" json:"fetch_mirror_max_bytes,omitempty"`
	// EvaluationMaxSteps bounds the steps of one evaluation of a module or
	// a stack, EvaluationMaxMemory the memory of the process of the
	// evaluations (Linux) and EvaluationMaxTime one evaluation in it.
	EvaluationMaxSteps  int    `yaml:"evaluation_max_steps,omitempty" json:"evaluation_max_steps,omitempty"`
	EvaluationMaxMemory string `yaml:"evaluation_max_memory,omitempty" json:"evaluation_max_memory,omitempty"`
	EvaluationMaxTime   string `yaml:"evaluation_max_time,omitempty" json:"evaluation_max_time,omitempty"`
}

// Empty reports whether the block sets nothing: no block is written then.
func (r *RiggerServerConfig) Empty() bool {
	return r == nil || *r == RiggerServerConfig{}
}

// riggerServer returns rigger.server of the plan, nil without it.
func (p *DeploymentPlan) riggerServer() *RiggerServerConfig {
	if p.Rigger == nil {
		return nil
	}
	return p.Rigger.Server
}

// RiggerServer returns the rigger block of the servers; nil when the plan
// sets none.
func (p *DeploymentPlan) RiggerServer() *RiggerServerConfig {
	if r := p.riggerServer(); !r.Empty() {
		return r
	}
	return nil
}

// validateRiggerServer mirrors the checks of the Norca server.
func (p *DeploymentPlan) validateRiggerServer() error {
	r := p.RiggerServer()
	if r == nil {
		return nil
	}
	for _, s := range []struct{ key, value string }{
		{"fetch_tree_max_bytes", r.FetchTreeMaxBytes},
		{"fetch_file_max_bytes", r.FetchFileMaxBytes},
		{"fetch_mirror_max_bytes", r.FetchMirrorMaxBytes},
		{"evaluation_max_memory", r.EvaluationMaxMemory},
	} {
		if s.value == "" {
			continue
		}
		if _, err := ParseByteSize(s.value); err != nil {
			return fmt.Errorf("rigger.server.%s: %q is not a size (\"1GiB\", \"256MiB\")", s.key, s.value)
		}
	}
	if r.FetchTreeMaxFiles < 0 || r.EvaluationMaxSteps < 0 {
		return fmt.Errorf("rigger.server: fetch_tree_max_files and evaluation_max_steps must not be negative")
	}
	if r.EvaluationMaxTime != "" {
		if d, err := time.ParseDuration(r.EvaluationMaxTime); err != nil || d < 0 {
			return fmt.Errorf("rigger.server.evaluation_max_time %q must be a Go duration that is not negative (\"60s\")", r.EvaluationMaxTime)
		}
	}
	return nil
}

// SecretsServerConfig is the secrets block of the servers (secrets.server
// of the plan): the server side of the built-in secret store. Its seal is
// the keyring section.
type SecretsServerConfig struct {
	// AuditFile is the audit file of every server, an absolute path on the
	// servers (no file by default); the audit_rotate keys rotate it.
	AuditFile           string `yaml:"audit_file,omitempty" json:"audit_file,omitempty"`
	AuditRotateBytes    int    `yaml:"audit_rotate_bytes,omitempty" json:"audit_rotate_bytes,omitempty"`
	AuditRotateDuration string `yaml:"audit_rotate_duration,omitempty" json:"audit_rotate_duration,omitempty"`
	AuditRotateMaxFiles int    `yaml:"audit_rotate_max_files,omitempty" json:"audit_rotate_max_files,omitempty"`
	// VaultFallback lets jobs with vault blocks register without a Vault
	// integration (default true in Norca).
	VaultFallback *bool `yaml:"vault_fallback,omitempty" json:"vault_fallback,omitempty"`
	// ExpiryWarning is how long before expires_at a secret is announced
	// as expiring (default 168h).
	ExpiryWarning string `yaml:"expiry_warning,omitempty" json:"expiry_warning,omitempty"`
	// OperatorMaxConcurrent and OperatorTimeout bound the calls to the
	// operator of a secret engine (default 10 and 10s).
	OperatorMaxConcurrent int    `yaml:"operator_max_concurrent,omitempty" json:"operator_max_concurrent,omitempty"`
	OperatorTimeout       string `yaml:"operator_timeout,omitempty" json:"operator_timeout,omitempty"`
}

// Empty reports whether the block sets nothing: no block is written then.
func (s *SecretsServerConfig) Empty() bool {
	return s == nil || (s.AuditFile == "" && s.AuditRotateBytes == 0 && s.AuditRotateDuration == "" &&
		s.AuditRotateMaxFiles == 0 && s.VaultFallback == nil && s.ExpiryWarning == "" &&
		s.OperatorMaxConcurrent == 0 && s.OperatorTimeout == "")
}

// SecretsServer returns the secrets block of the servers; nil when the plan
// sets none.
func (p *DeploymentPlan) SecretsServer() *SecretsServerConfig {
	if p.Secrets == nil || p.Secrets.Server.Empty() {
		return nil
	}
	return p.Secrets.Server
}

// validateSecretsServer mirrors the checks of the Norca server.
func (p *DeploymentPlan) validateSecretsServer() error {
	s := p.SecretsServer()
	if s == nil {
		return nil
	}
	if s.AuditFile != "" && !strings.HasPrefix(s.AuditFile, "/") && !windowsAbsRe.MatchString(s.AuditFile) {
		return fmt.Errorf("secrets.server.audit_file %q must be an absolute path on the servers", s.AuditFile)
	}
	if s.AuditFile == "" && (s.AuditRotateBytes != 0 || s.AuditRotateDuration != "" || s.AuditRotateMaxFiles != 0) {
		return fmt.Errorf("secrets.server: the audit_rotate keys need audit_file")
	}
	if s.AuditRotateBytes < 0 || s.AuditRotateMaxFiles < 0 || s.OperatorMaxConcurrent < 0 {
		return fmt.Errorf("secrets.server: audit_rotate_bytes, audit_rotate_max_files and operator_max_concurrent must not be negative")
	}
	for _, d := range []struct {
		key, value string
		min        time.Duration
		what       string
	}{
		{"audit_rotate_duration", s.AuditRotateDuration, 0, "not negative"},
		{"expiry_warning", s.ExpiryWarning, time.Nanosecond, "positive"},
		{"operator_timeout", s.OperatorTimeout, time.Second, "at least 1s"},
	} {
		if d.value == "" {
			continue
		}
		v, err := time.ParseDuration(d.value)
		if err != nil || v < d.min {
			return fmt.Errorf("secrets.server.%s %q must be a Go duration, %s", d.key, d.value, d.what)
		}
	}
	return nil
}

// ClientDiscoveryConfig is the native_service_discovery block of a client.
type ClientDiscoveryConfig struct {
	// DefaultHealthyOnly makes the service lookups of the workloads of the
	// client return healthy instances only unless the request says
	// otherwise (default false).
	DefaultHealthyOnly *bool `yaml:"default_healthy_only,omitempty" json:"default_healthy_only,omitempty"`
}

// ClientUsageConfig is the usage block of a client: the usage reports of its
// task groups for the autoscaler and the metrics store of the servers.
type ClientUsageConfig struct {
	// Enabled reports the usage (default true); AppMetrics reads the
	// metrics endpoints of the allocations (default true), each read bound
	// by AppScrapeTimeout (default 2s).
	Enabled          *bool  `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	AppMetrics       *bool  `yaml:"app_metrics,omitempty" json:"app_metrics,omitempty"`
	AppScrapeTimeout string `yaml:"app_scrape_timeout,omitempty" json:"app_scrape_timeout,omitempty"`
}

// ClientBusConfig is the bus block of a client: whether it connects to the
// system bus of the servers (default true).
type ClientBusConfig struct {
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
}

// ClientDNSConfig is the dns block of a client: the built-in DNS server that
// answers from the native service catalog.
type ClientDNSConfig struct {
	// Enabled starts the DNS server (default false).
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// Bind is host:port, over UDP and TCP (default 127.0.0.1:8600).
	Bind string `yaml:"bind,omitempty" json:"bind,omitempty"`
	// Domain is the domain of the catalog (default norca).
	Domain string `yaml:"domain,omitempty" json:"domain,omitempty"`
	// ConsulCompat answers *.service.consul as well.
	ConsulCompat *bool `yaml:"consul_compat,omitempty" json:"consul_compat,omitempty"`
	// Recursors are the nameservers (host or host:port) other names are
	// forwarded to; without them such queries are refused.
	Recursors []string `yaml:"recursors,omitempty" json:"recursors,omitempty"`
	// TTL of the answers, a Go duration (default 5s).
	TTL string `yaml:"ttl,omitempty" json:"ttl,omitempty"`
	// Namespaces are answered for; the first one, a name, is the one of the
	// names without a namespace, the others may be patterns (default
	// [default]).
	Namespaces []string `yaml:"namespaces,omitempty" json:"namespaces,omitempty"`
}

// validateClientBlocks checks the Norca blocks of a client as the client
// does when it starts.
func validateClientBlocks(what string, cs *ClientSettings) error {
	if u := cs.Usage; u != nil && u.AppScrapeTimeout != "" {
		if d, err := time.ParseDuration(u.AppScrapeTimeout); err != nil || d <= 0 {
			return fmt.Errorf("%s: usage.app_scrape_timeout %q must be a positive Go duration", what, u.AppScrapeTimeout)
		}
	}
	if d := cs.DNS; d != nil {
		if err := d.validate(); err != nil {
			return fmt.Errorf("%s: dns.%w", what, err)
		}
	}
	return nil
}

func (d *ClientDNSConfig) validate() error {
	if d.Bind != "" {
		if _, _, err := net.SplitHostPort(d.Bind); err != nil {
			return fmt.Errorf("bind %q must be host:port", d.Bind)
		}
	}
	if d.TTL != "" {
		if v, err := time.ParseDuration(d.TTL); err != nil || v < 0 {
			return fmt.Errorf("ttl %q must be a Go duration that is not negative", d.TTL)
		}
	}
	domain := strings.Trim(strings.ToLower(d.Domain), ".")
	if d.Domain != "" && (domain == "" || strings.Contains(domain, "..")) {
		return fmt.Errorf("domain %q is not a domain", d.Domain)
	}
	if d.ConsulCompat != nil && *d.ConsulCompat && domain == "consul" {
		return fmt.Errorf("consul_compat cannot be used with the domain consul")
	}
	for i, ns := range d.Namespaces {
		switch {
		case ns == "":
			return fmt.Errorf("namespaces: an empty namespace")
		case i == 0 && strings.ContainsAny(ns, "*?["):
			return fmt.Errorf("namespaces: the first one (%q) is the namespace of names without one and must be a name, not a pattern", ns)
		}
		if _, err := path.Match(ns, ""); err != nil {
			return fmt.Errorf("namespaces: %q is not a pattern: %w", ns, err)
		}
	}
	if slices.Contains(d.Recursors, "") {
		return errors.New("recursors: an empty address")
	}
	return nil
}
