// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"strings"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// A stack of the plan without a rigger name is named so, not with a
// formatting error (doc/errors.md 4.12).
func TestPlanStack_NoName(t *testing.T) {
	t.Parallel()

	p := &config.DeploymentPlan{Rigger: &config.RiggerConfig{Stack: "rigger {\n  namespace = \"x\"\n}\n"}}

	_, err := planStack(p)
	if err == nil || strings.Contains(err.Error(), "%!") || !strings.Contains(err.Error(), "no name") {
		t.Fatalf("err = %v", err)
	}
}
