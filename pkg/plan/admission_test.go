// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"strings"
	"testing"
)

func TestValidateAdmission(t *testing.T) {
	hook := func(mutate func(w *AdmissionWebhook)) *AdmissionConfig {
		w := AdmissionWebhook{Name: "policy", URL: "https://policy.internal:8443/review"}
		mutate(&w)
		return &AdmissionConfig{Webhooks: []AdmissionWebhook{w}}
	}
	for name, a := range map[string]*AdmissionConfig{
		"none":    nil,
		"empty":   {},
		"minimal": hook(func(*AdmissionWebhook) {}),
		"full": hook(func(w *AdmissionWebhook) {
			w.Mode, w.Timeout, w.FailurePolicy = "mutate", "3s", "ignore"
			w.Namespaces, w.ExcludeNamespaces = []string{"apps-*"}, []string{"policy"}
			w.CAFile, w.CertFile, w.KeyFile, w.TLSServerName = "ca.pem", "c.pem", "c-key.pem", "policy"
		}),
		"variables": hook(func(w *AdmissionWebhook) {
			w.Resources, w.VariablePaths, w.IncludeVariableItems = []string{"job", "variable"}, []string{"apps/*"}, true
		}),
		"items over loopback http": hook(func(w *AdmissionWebhook) {
			w.URL, w.Resources, w.IncludeVariableItems = "http://127.0.0.1:9000/", []string{"variable"}, true
		}),
		"two": {Webhooks: []AdmissionWebhook{{Name: "a", URL: "http://a:1"}, {Name: "b", URL: "http://b:1"}}},
	} {
		p := validPlan()
		p.Admission = a
		if err := p.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for want, a := range map[string]*AdmissionConfig{
		`admission.webhooks[0]: name "" must be`:      hook(func(w *AdmissionWebhook) { w.Name = "" }),
		`name "../x" must be letters`:                 hook(func(w *AdmissionWebhook) { w.Name = "../x" }),
		`admission.webhooks: "a" is given twice`:      {Webhooks: []AdmissionWebhook{{Name: "a", URL: "http://a:1"}, {Name: "a", URL: "http://b:1"}}},
		`admission.webhooks[policy]: url "policy:80"`: hook(func(w *AdmissionWebhook) { w.URL = "policy:80" }),
		`url "ftp://x/" must be an absolute http(s)`:  hook(func(w *AdmissionWebhook) { w.URL = "ftp://x/" }),
		"include_variable_items needs an https URL": hook(func(w *AdmissionWebhook) {
			w.URL, w.Resources, w.IncludeVariableItems = "http://p:1", []string{"variable"}, true
		}),
		`mode "check" must be validate or mutate`:       hook(func(w *AdmissionWebhook) { w.Mode = "check" }),
		`failure_policy "retry" must be fail or ignore`: hook(func(w *AdmissionWebhook) { w.FailurePolicy = "retry" }),
		`timeout "5" must be a Go duration`:             hook(func(w *AdmissionWebhook) { w.Timeout = "5" }),
		`timeout "-1s" must be a Go duration`:           hook(func(w *AdmissionWebhook) { w.Timeout = "-1s" }),
		"cert_file and key_file must be set together":   hook(func(w *AdmissionWebhook) { w.CertFile = "c.pem" }),
		`resource "node" must be job or variable`:       hook(func(w *AdmissionWebhook) { w.Resources = []string{"node"} }),
		"a mutating webhook cannot apply to the variable resource": hook(func(w *AdmissionWebhook) {
			w.Mode, w.Resources = "mutate", []string{"variable"}
		}),
		"variable_paths and include_variable_items need the variable resource": hook(func(w *AdmissionWebhook) {
			w.VariablePaths = []string{"apps/*"}
		}),
	} {
		p := validPlan()
		p.Admission = a
		if err := p.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: got %v, want an error with %q", a, err, want)
		}
	}
}
