// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"fmt"
	"net"
	"net/url"
	"time"
)

// AdmissionConfig is the admission block written into the server block of
// every server: the dynamic admission webhooks, which Norca takes from the
// configuration of the servers only, never from its API.
type AdmissionConfig struct {
	// Webhooks are called in their order.
	Webhooks []AdmissionWebhook `yaml:"webhooks,omitempty" json:"webhooks,omitempty"`
}

// AdmissionWebhook is one webhook block of the admission block.
type AdmissionWebhook struct {
	// Name is the label of the block, and part of the names of its files on
	// the servers: letters, digits, '_', '.' and '-' (not first).
	Name string `yaml:"name" json:"name"`
	// URL is the http(s) URL the admission review is POSTed to.
	URL string `yaml:"url" json:"url"`
	// Mode is validate (default in Norca) or mutate.
	Mode string `yaml:"mode,omitempty" json:"mode,omitempty"`
	// Timeout of one call, a Go duration (default 5s in Norca).
	Timeout string `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	// FailurePolicy is fail (default in Norca) or ignore.
	FailurePolicy string `yaml:"failure_policy,omitempty" json:"failure_policy,omitempty"`
	// Namespaces and ExcludeNamespaces limit the webhook to some namespaces
	// (glob patterns).
	Namespaces        []string `yaml:"namespaces,omitempty" json:"namespaces,omitempty"`
	ExcludeNamespaces []string `yaml:"exclude_namespaces,omitempty" json:"exclude_namespaces,omitempty"`
	// Resources are the object kinds sent to the webhook: job and variable
	// (default jobs only).
	Resources []string `yaml:"resources,omitempty" json:"resources,omitempty"`
	// VariablePaths limits the Variables sent (glob patterns), and
	// IncludeVariableItems sends their decrypted items: both need the
	// variable resource.
	VariablePaths        []string `yaml:"variable_paths,omitempty" json:"variable_paths,omitempty"`
	IncludeVariableItems bool     `yaml:"include_variable_items,omitempty" json:"include_variable_items,omitempty"`
	// CAFile is a PEM bundle that verifies the certificate of the webhook,
	// CertFile and KeyFile a client certificate for mTLS: files on the
	// deployer machine (relative to the plan; the key may be encrypted with
	// the master key), which apply uploads into the TLS directory of every
	// server. Without CAFile the system roots of the servers verify it.
	CAFile   string `yaml:"ca_file,omitempty" json:"ca_file,omitempty"`
	CertFile string `yaml:"cert_file,omitempty" json:"cert_file,omitempty"`
	KeyFile  string `yaml:"key_file,omitempty" json:"key_file,omitempty"`
	// TLSServerName overrides the name the certificate of the webhook is
	// verified for.
	TLSServerName string `yaml:"tls_server_name,omitempty" json:"tls_server_name,omitempty"`
}

// The values of the admission webhooks, as Norca has them.
const (
	AdmissionModeValidate        = "validate"
	AdmissionModeMutate          = "mutate"
	AdmissionFailurePolicyFail   = "fail"
	AdmissionFailurePolicyIgnore = "ignore"
	AdmissionResourceJob         = "job"
	AdmissionResourceVariable    = "variable"
)

// Empty reports whether the block has no webhook: no block is written then.
func (a *AdmissionConfig) Empty() bool {
	return a == nil || len(a.Webhooks) == 0
}

// validateAdmission mirrors the checks of the Norca server, which refuses
// to start with an invalid admission block. The files are read when apply
// uploads them.
func (p *DeploymentPlan) validateAdmission() error {
	if p.Admission.Empty() {
		return nil
	}
	seen := map[string]bool{}
	for i := range p.Admission.Webhooks {
		w := &p.Admission.Webhooks[i]
		// The name goes into the names of the files on the servers.
		if !locationNameRe.MatchString(w.Name) {
			return fmt.Errorf("admission.webhooks[%d]: name %q must be letters, digits, '_', '.' or '-' (not first)", i, w.Name)
		}
		if seen[w.Name] {
			return fmt.Errorf("admission.webhooks: %q is given twice", w.Name)
		}
		seen[w.Name] = true
		if err := w.validate(); err != nil {
			return fmt.Errorf("admission.webhooks[%s]: %w", w.Name, err)
		}
	}
	return nil
}

func (w *AdmissionWebhook) validate() error {
	u, err := url.Parse(w.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("url %s must be an absolute http(s) URL", shownURL(w.URL))
	}
	// The items are the decrypted secrets of the Variables.
	if w.IncludeVariableItems && u.Scheme != "https" && !isLoopbackHost(u.Hostname()) {
		return fmt.Errorf("include_variable_items needs an https URL (or a loopback address)")
	}
	switch w.Mode {
	case "", AdmissionModeValidate, AdmissionModeMutate:
	default:
		return fmt.Errorf("mode %q must be %s or %s", w.Mode, AdmissionModeValidate, AdmissionModeMutate)
	}
	switch w.FailurePolicy {
	case "", AdmissionFailurePolicyFail, AdmissionFailurePolicyIgnore:
	default:
		return fmt.Errorf("failure_policy %q must be %s or %s", w.FailurePolicy, AdmissionFailurePolicyFail, AdmissionFailurePolicyIgnore)
	}
	if w.Timeout != "" {
		d, err := time.ParseDuration(w.Timeout)
		if err != nil || d < 0 {
			return fmt.Errorf("timeout %q must be a Go duration that is not negative (\"5s\")", w.Timeout)
		}
	}
	if (w.CertFile == "") != (w.KeyFile == "") {
		return fmt.Errorf("cert_file and key_file must be set together")
	}
	forVariables := false
	for _, r := range w.Resources {
		switch r {
		case AdmissionResourceJob:
		case AdmissionResourceVariable:
			forVariables = true
		default:
			return fmt.Errorf("resource %q must be %s or %s", r, AdmissionResourceJob, AdmissionResourceVariable)
		}
	}
	if forVariables && w.Mode == AdmissionModeMutate {
		return fmt.Errorf("a mutating webhook cannot apply to the %s resource", AdmissionResourceVariable)
	}
	if !forVariables && (len(w.VariablePaths) > 0 || w.IncludeVariableItems) {
		return fmt.Errorf("variable_paths and include_variable_items need the %s resource", AdmissionResourceVariable)
	}
	return nil
}

// isLoopbackHost reports whether the host of a URL is the server itself.
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
