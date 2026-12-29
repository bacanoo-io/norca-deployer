// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"strings"
	"testing"
)

// samePrefixes compares lines with the beginnings of the lines that are wanted.
func samePrefixes(t *testing.T, got, want []string) {
	t.Helper()
	ok := len(got) == len(want)
	for i := range min(len(got), len(want)) {
		ok = ok && strings.HasPrefix(got[i], want[i])
	}
	if !ok {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The servers refuse a whole plan for one change that they would not take, before
// anything else is looked at. A change that the token may not see is no such one.
func TestPreviewCluster_ChangeThatTheServersRefuse(t *testing.T) {
	const (
		noPool  = `{"kind":"Job","name":"web","action":"update","error":"node pool \"gone\" does not exist"}`
		refused = `refused Rigger stack platform: an apply stops here: the servers refuse the Job web of the release platform/cache: node pool "gone" does not exist`
	)
	release := func(action, more string, changes ...string) string {
		return `{"release":{"namespace":"platform","name":"cache"},"action":"` + action + `"` + more + `,"changes":[` + strings.Join(changes, ",") + `]}`
	}
	for name, tt := range map[string]struct {
		releases string
		adopt    bool
		want     []string
	}{
		"a job":                {release("upgrade", "", noPool), false, []string{refused}},
		"with --adopt":         {release("upgrade", "", noPool), true, []string{refused}},
		"beside a good one":    {`{"release":{"namespace":"platform","name":"db"},"action":"upgrade"},` + release("upgrade", "", noPool), false, []string{refused}},
		"before a take-over":   {`{"release":{"namespace":"platform","name":"db"},"action":"upgrade","takes_over":"ops/other"},` + release("upgrade", "", noPool), false, []string{refused}},
		"without a prune":      {release("remove", "", noPool), false, []string{refused}},
		"beside a hidden one":  {release("upgrade", "", `{"kind":"Job","name":"api","action":"update","not_checked":"no right"}`, noPool), false, []string{refused}},
		"only not compared":    {release("upgrade", "", `{"kind":"Job","name":"web","action":"update","not_checked":"no right"}`), false, []string{"update Rigger stack platform: 1 release to upgrade, the token may not read all of it"}},
		"an error with values": {release("upgrade", "", `{"kind":"Job","name":"web","action":"update","error":"`+planSecretMark+`-var is no name"}`), false, []string{"refused Rigger stack platform: an apply stops here: the servers refuse the Job web of the release platform/cache: " + notShown + " is no name"}},
	} {
		t.Run(name, func(t *testing.T) {
			c, f := appliedClusterRead(t, clusterPlan)
			f.answers[stackCheckCall] = stackAnswer("send", "values")
			f.answers[stackPlanCall] = answer200 + `{"Plan":{"stack":"platform","region":"eu","outputs":[],"releases":[` + tt.releases + "]}}"
			r := c.planStacks()
			r.Adopt = tt.adopt
			sameLines(t, clusterOf(t, c, r, ""), tt.want)
		})
	}
}
