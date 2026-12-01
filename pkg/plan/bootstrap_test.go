// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"strings"
	"testing"
)

// node_scaling.namespace is a namespace name, as namespaces[].name is: upper
// case letters are allowed, other characters are not.
func TestNodeScalingNamespace(t *testing.T) {
	for ns, ok := range map[string]bool{"Ops": true, "norca-system": true, "a_b": false, "": true} {
		t.Run(ns, func(t *testing.T) {
			p := validPlan()
			p.Security.TLSEnabled = true
			p.NodeScaling = &NodeScalingConfig{Enabled: true, Namespace: ns}
			err := p.Validate()
			if ok && err != nil || !ok && (err == nil || !strings.Contains(err.Error(), "node_scaling.namespace")) {
				t.Fatalf("got %v", err)
			}
		})
	}
}
