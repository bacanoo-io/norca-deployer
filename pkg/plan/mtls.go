// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"fmt"
	"regexp"
	"time"
)

// MTLSConfig is the mtls block written into the server block of every
// server: the native mTLS certificate authority of the region, which signs
// the workload certificates of the jobs with an mtls block and, with
// security.region_links, their link certificates. Every key left empty keeps
// the default of Norca.
type MTLSConfig struct {
	// Enabled runs the certificate authority (default true in Norca).
	// security.region_links needs it.
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// TrustDomain is the SPIFFE trust domain of the workload certificates
	// (default "<region>.norca"). It is not the trust domain of the node
	// certificates (security.pki.spiffe.trust_domain), nor the one of the
	// link certificates, which is always "<region>.link".
	TrustDomain string `yaml:"trust_domain,omitempty" json:"trust_domain,omitempty"`
	// LeafCertTTL is the lifetime of a workload certificate, a Go duration
	// of at least 10m (default 24h). A link certificate lasts at most 24h
	// whatever it says.
	LeafCertTTL string `yaml:"leaf_cert_ttl,omitempty" json:"leaf_cert_ttl,omitempty"`
	// CACertTTL is the lifetime of the CA of the region, at least ten times
	// leaf_cert_ttl (default 5 years, 43800h).
	CACertTTL string `yaml:"ca_cert_ttl,omitempty" json:"ca_cert_ttl,omitempty"`
	// CAActivationDelay is the time between the preparation of the next CA
	// by the automatic rotation and its activation (default 720h, 30 days);
	// "0s" activates it at once.
	CAActivationDelay string `yaml:"ca_activation_delay,omitempty" json:"ca_activation_delay,omitempty"`
}

// The defaults and bounds of the mtls block, as Norca has them.
const (
	DefaultMTLSLeafCertTTL = 24 * time.Hour
	DefaultMTLSCACertTTL   = 5 * 365 * 24 * time.Hour
	MinMTLSLeafCertTTL     = 10 * time.Minute
)

// mtlsTrustDomain is a trust domain Norca takes: lower case letters, digits,
// '.', '-' and '_'.
var mtlsTrustDomain = regexp.MustCompile(`^[a-z0-9._-]{1,255}$`)

// Empty reports whether the block sets nothing: no block is written then.
func (m *MTLSConfig) Empty() bool {
	return m == nil || (m.Enabled == nil && m.TrustDomain == "" && m.LeafCertTTL == "" &&
		m.CACertTTL == "" && m.CAActivationDelay == "")
}

// IsEnabled reports whether the servers run the certificate authority: true
// unless the plan sets enabled to false.
func (m *MTLSConfig) IsEnabled() bool {
	return m == nil || m.Enabled == nil || *m.Enabled
}

// validateMTLS mirrors the checks of the Norca server, which refuses to
// start with an invalid mtls block: the durations, a leaf of at least 10m
// and a CA that outlives ten leaves, with the defaults of Norca for the keys
// the plan leaves empty.
func (p *DeploymentPlan) validateMTLS() error {
	m := p.MTLS
	if m.Empty() {
		return nil
	}
	if m.TrustDomain != "" && !mtlsTrustDomain.MatchString(m.TrustDomain) {
		return fmt.Errorf("mtls.trust_domain %q: only lower case letters, digits, '.', '-' and '_' are allowed", m.TrustDomain)
	}
	// Zero is the default in Norca, as an empty value.
	parse := func(key, value string, def time.Duration) (time.Duration, error) {
		if value == "" {
			return def, nil
		}
		d, err := time.ParseDuration(value)
		if err != nil {
			return 0, fmt.Errorf("mtls.%s: %q is not a Go duration (\"12h\", \"90m\")", key, value)
		}
		if d == 0 {
			return def, nil
		}
		return d, nil
	}
	leaf, err := parse("leaf_cert_ttl", m.LeafCertTTL, DefaultMTLSLeafCertTTL)
	if err != nil {
		return err
	}
	ca, err := parse("ca_cert_ttl", m.CACertTTL, DefaultMTLSCACertTTL)
	if err != nil {
		return err
	}
	if _, err := parse("ca_activation_delay", m.CAActivationDelay, 0); err != nil {
		return err
	}
	if m.CAActivationDelay != "" {
		if d, _ := time.ParseDuration(m.CAActivationDelay); d < 0 {
			return fmt.Errorf("mtls.ca_activation_delay must not be negative, not %s", m.CAActivationDelay)
		}
	}
	if leaf < MinMTLSLeafCertTTL {
		return fmt.Errorf("mtls.leaf_cert_ttl must be at least %s, not %s", MinMTLSLeafCertTTL, m.LeafCertTTL)
	}
	// The CA must outlive several leaves, so that a retired CA stays in the
	// trust bundle until its certificates expire.
	if ca < 10*leaf {
		return fmt.Errorf("mtls.ca_cert_ttl (%s) must be at least ten times leaf_cert_ttl (%s)", ca, leaf)
	}
	if !m.IsEnabled() && p.Security.RegionLinks != nil {
		return fmt.Errorf("security.region_links needs the mTLS CA of the servers: mtls.enabled is false")
	}
	return nil
}
