// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"strings"
	"testing"
)

func TestMTLSEmpty(t *testing.T) {
	no := false
	if !(*MTLSConfig)(nil).Empty() || !(&MTLSConfig{}).Empty() {
		t.Error("an unset or empty mtls section is not empty")
	}
	if (&MTLSConfig{Enabled: &no}).Empty() || (&MTLSConfig{LeafCertTTL: "12h"}).Empty() {
		t.Error("a set key is empty")
	}
	if !(&MTLSConfig{}).IsEnabled() || (&MTLSConfig{Enabled: &no}).IsEnabled() {
		t.Error("IsEnabled: the CA runs unless enabled is false")
	}
}

func TestValidateMTLS(t *testing.T) {
	no := false
	for _, m := range []*MTLSConfig{
		nil,
		{},
		{LeafCertTTL: "12h"},
		{LeafCertTTL: "10m"},
		{LeafCertTTL: "0s"}, // Norca's default, as unset
		{LeafCertTTL: "1h", CACertTTL: "10h"},
		{CACertTTL: "240h"}, // ten default leaves
		{CAActivationDelay: "0s"},
		{CAActivationDelay: "168h", TrustDomain: "prod.example_1-x"},
		{Enabled: &no},
	} {
		p := validPlan()
		p.MTLS = m
		if err := p.Validate(); err != nil {
			t.Errorf("%+v: %v", m, err)
		}
	}
	for want, m := range map[string]*MTLSConfig{
		`mtls.leaf_cert_ttl: "12 hours" is not a Go duration`:            {LeafCertTTL: "12 hours"},
		"mtls.leaf_cert_ttl must be at least 10m0s, not 9m":              {LeafCertTTL: "9m"},
		"mtls.leaf_cert_ttl must be at least 10m0s, not -1h":             {LeafCertTTL: "-1h"},
		"mtls.ca_cert_ttl (239h0m0s) must be at least ten times leaf":    {CACertTTL: "239h"},
		"mtls.ca_cert_ttl (9h0m0s) must be at least ten times leaf_cert": {LeafCertTTL: "1h", CACertTTL: "9h"},
		`mtls.ca_cert_ttl: "5y" is not a Go duration`:                    {CACertTTL: "5y"},
		"mtls.ca_activation_delay must not be negative":                  {CAActivationDelay: "-1s"},
		`mtls.ca_activation_delay: "a month" is not a Go duration`:       {CAActivationDelay: "a month"},
		`mtls.trust_domain "Prod.Example": only lower case letters`:      {TrustDomain: "Prod.Example"},
		`mtls.trust_domain "spiffe://x": only lower case letters`:        {TrustDomain: "spiffe://x"},
	} {
		p := validPlan()
		p.MTLS = m
		if err := p.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: got %v, want an error with %q", m, err, want)
		}
	}
}

// Region links need the CA: the servers refuse every change of the link CA
// while mtls is disabled.
func TestValidateMTLSRegionLinks(t *testing.T) {
	no, yes := false, true
	p := validPlan()
	p.Security.RegionLinks = &RegionLinksConfig{CA: LinkCAAutoGenerate, CADir: "link-ca"}
	p.MTLS = &MTLSConfig{Enabled: &no}
	if err := p.validateMTLS(); err == nil || !strings.Contains(err.Error(), "security.region_links needs the mTLS CA") {
		t.Errorf("mtls disabled with region links: got %v", err)
	}
	p.MTLS = &MTLSConfig{Enabled: &yes, LeafCertTTL: "12h"}
	if err := p.validateMTLS(); err != nil {
		t.Errorf("mtls enabled with region links: %v", err)
	}
}
