// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"strings"
	"testing"
)

const (
	stackCheckCall = "POST /v1/rigger/stack/check"
	stackPlanCall  = "PUT /v1/rigger/stack/plan"
	answer500      = "< HTTP/1.1 500 Internal Server Error\n"
)

// planStacks is a runner of c that has the servers plan its stack.
func (c *readCluster) planStacks() *Runner {
	r := c.runner()
	r.PlanStacks = true
	return r
}

// An error of the servers is cut to a length. A secret that lies over the cut must
// not leave its beginning.
func TestPreviewCluster_SecretOverTheCut(t *testing.T) {
	c, f := appliedClusterRead(t, clusterPlan)
	f.answers[stackCheckCall] = stackAnswer("send", "values")
	for _, call := range []string{stackPlanCall, stackCheckCall} {
		for _, inside := range []int{1, 8, 9, 10} {
			f.answers[call] = answer500 + strings.Repeat("x", 4096-inside) + planSecretMark + "-var"
			got := strings.Join(clusterOf(t, c, c.planStacks(), ""), "\n")
			if rest := got[strings.LastIndex(got, "xxx")+3:]; !strings.Contains(got, "HTTP 500") || !strings.HasPrefix(notShown, rest) {
				t.Errorf("%s: with %d characters before the cut the end is %q", call, inside, rest)
			}
		}
		f.answers[call] = stackAnswer("send", "values")
	}
}

// Every value of the stack goes to the servers, so an error can have each of them,
// also one that nobody called a secret. The names stay.
func TestPreviewCluster_StackValuesInErrors(t *testing.T) {
	c, f := appliedClusterRead(t, clusterPlan)
	changePlan(t, c, "  vars: {", "  vars: {dsn: \"app:hunter2xyz@tcp(db)\", size: \"4938172045\", list: \"[\\\"inner-value\\\"]\", kind: \"platform\", ")
	f.answers[stackCheckCall] = stackAnswer("send", "values")
	f.answers[stackPlanCall] = answer500 + `the stack platform: "app:hunter2xyz@tcp(db)" is no URL, 4938172045, inner-value`
	const no = notShown
	sameLines(t, clusterOf(t, c, c.planStacks(), ""), []string{
		"unknown Rigger stack platform: not compared: the Rigger stack platform: plan: HTTP 500: the stack " + no + ": \"" + no + "\" is no URL, " + no + ", " + no,
	})
}
