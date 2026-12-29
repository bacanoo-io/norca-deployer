// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"net"
	"os"
	"path/filepath"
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

// What is wrong in the files of a stack stops each apply. What a source answers can be
// another thing the next time.
func TestPreviewCluster_StackThatIsNotPacked(t *testing.T) {
	const (
		broken = testStackHCL + "\nreleas \"a\" {\n}\n"
		module = "module \"api\" {\n  source  = \"acme/api\"\n  version = \"1.0.0\"\n}\n"
		stops  = "refused Rigger stack: an apply stops here: rigger: "
	)
	inline := func(t *testing.T, c *readCluster, text string) {
		t.Helper()
		changePlan(t, c, "stack_dir: stack\n  vars: {password: \""+planSecretMark+"-var\"}", "stack: |\n    "+strings.ReplaceAll(strings.TrimSpace(text), "\n", "\n    "))
	}
	for name, tt := range map[string]struct {
		set  func(*testing.T, *readCluster)
		want string
		says string
	}{
		"a wrong block": {func(t *testing.T, c *readCluster) {
			t.Helper()
			writeFiles(t, c.plan.BaseDir(), map[string]string{"stack/stack.hcl": broken})
		}, stops, "Unsupported block type"},
		"a wrong block in the plan": {func(t *testing.T, c *readCluster) {
			t.Helper()
			inline(t, c, broken)
		}, stops, "Unsupported block type"},
		"a module without its lock": {func(t *testing.T, c *readCluster) {
			t.Helper()
			writeFiles(t, c.plan.BaseDir(), map[string]string{"stack/stack.hcl": testStackHCL + module})
		}, stops, "rigger.lock.hcl"},
		"a source that is gone": {func(t *testing.T, c *readCluster) {
			t.Helper()
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := ln.Addr().String()
			_ = ln.Close()
			inline(t, c, strings.Replace(testStackHCL, "}\n", "\n  registry \"acme\" {\n    source = \"http://"+addr+"/acme.git\"\n  }\n}\n", 1)+module)
		}, "unknown Rigger stack: not compared: rigger: ", "the stack was not synced"},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := appliedClusterRead(t, clusterPlan)
			tt.set(t, c)
			got := clusterOf(t, c, c.runner(), "")
			samePrefixes(t, got, []string{tt.want})
			if !strings.Contains(strings.Join(got, ""), tt.says) {
				t.Errorf("got %q, want the reason %q", got, tt.says)
			}
		})
	}
}

// Of two items without a value the one counts that stops an apply, at each run: a
// value that the first apply makes does not.
func TestPreviewCluster_ItemsInOrder(t *testing.T) {
	c, _ := appliedClusterRead(t, clusterPlan)
	writeFiles(t, c.plan.BaseDir(), map[string]string{"gone": "a", "gone2": "a"})
	changePlan(t, c, `{api_token: "!generate:app"}`, `{a: "!generate:one", b: "!generate:two", c: "@gone", d: "!generate:three", e: "@gone2"}`)
	for _, name := range []string{"gone", "gone2"} {
		if err := os.Remove(filepath.Join(c.plan.BaseDir(), name)); err != nil {
			t.Fatal(err)
		}
	}
	for range 20 {
		got := clusterOf(t, c, c.runner(), "")
		samePrefixes(t, got, []string{"refused variable default/jobs/app: an apply stops here: variable default/jobs/app item c: "})
		if t.Failed() {
			return
		}
	}
}
