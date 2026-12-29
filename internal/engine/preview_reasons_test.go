// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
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

// The servers know nothing yet of what the same apply writes before the stack. So their
// error is a refusal only when it writes nothing before.
func TestPreviewCluster_ServersErrorAfterAChange(t *testing.T) {
	const (
		says    = `the servers refuse the Job web of the release platform/cache: job "web" is in nonexistent node pool "big"`
		unknown = "unknown Rigger stack platform: not compared: " + says + "; an apply writes this before it, which can repair that: "
		pools   = "  - {name: gpu, description: with a GPU}"
	)
	replace := func(from, to string) func(*testing.T, *readCluster, *clusterAPI) {
		return func(t *testing.T, c *readCluster, _ *clusterAPI) {
			t.Helper()
			changePlan(t, c, from, to)
		}
	}
	script := func(with string) func(*testing.T, *readCluster, *clusterAPI) {
		return replace("rigger:\n", "scripts:\n  - {name: s, inline: 'true', phase: "+with+"}\nrigger:\n")
	}
	halt := func(host string) func(*testing.T, *readCluster, *clusterAPI) {
		return func(_ *testing.T, c *readCluster, _ *clusterAPI) {
			answerFirst(c.hosts[host], func(cmd string) (string, error, bool) {
				return "", errors.New("exit status 3"), strings.HasPrefix(cmd, "systemctl is-active --quiet norca")
			})
		}
	}
	fail := func(host string) func(*testing.T, *readCluster, *clusterAPI) {
		return func(_ *testing.T, c *readCluster, _ *clusterAPI) {
			c.hosts[host].fail = "# check: norca service enabled"
		}
	}
	for name, tt := range map[string]struct {
		set  func(*testing.T, *readCluster, *clusterAPI)
		take bool // a release of another owner too
		want []string
	}{
		"nothing before":               {func(*testing.T, *readCluster, *clusterAPI) {}, false, []string{"refused Rigger stack platform: an apply stops here: " + says}},
		"a client that is not reached": {func(*testing.T, *readCluster, *clusterAPI) {}, false, []string{"refused Rigger stack platform: an apply stops here: " + says}},
		"a node pool":                  {replace(pools, pools+"\n  - {name: big}"), false, []string{"create node pool big: ", unknown + "node pool big"}},
		"a namespace":                  {replace("  - {name: shop, ", "  - {name: lab}\n  - {name: shop, "), false, []string{"create namespace lab: ", unknown + "namespace lab"}},
		"many":                         {replace(pools, pools+strings.Join([]string{"", "a", "b", "c", "d", "e", "f}"}, "}\n  - {name: ")[1:]), false, nil},
		"one not compared": {func(_ *testing.T, _ *readCluster, f *clusterAPI) {
			f.answers["GET /v1/secrets"] = "< HTTP/1.1 500 x\nno"
		}, false, []string{"unknown secret ", unknown + "secret default/db/app"}},
		"a server starts":                   {halt("10.0.0.1"), false, []string{unknown + "the agent of s1"}},
		"a client starts":                   {halt("10.0.0.4"), false, []string{unknown + "the agent of c1"}},
		"a server fails":                    {fail("10.0.0.1"), false, []string{unknown + "the agent of s1"}},
		"a script of a client":              {replace("rigger:\n", "scripts:\n  - {name: s, phase: post_install, roles: [client], inline: 'true', env: {A: '!enc:v1:aes-gcm:xx'}}\nrigger:\n"), false, []string{unknown + "the agent of c1"}},
		"a new script of a server, before":  {script("pre_install, roles: [master]"), false, []string{unknown + "the changes on s1"}},
		"a new script of a server, after":   {script("post_install, roles: [master]"), false, []string{unknown + "the changes on s1"}},
		"a new script of a client":          {script("post_install, roles: [client]"), false, []string{unknown + "the changes on c1"}},
		"a script that runs at every apply": {script("post_install, roles: [master], always: true"), false, []string{unknown + "the changes on s1"}},
		"a setting of the kernel":           {replace("rigger:\n", "tuning: {apply_sysctl: true}\nrigger:\n"), false, []string{unknown + "the changes on s1, the changes on c1"}},
		"packages that are there":           {replace("rigger:\n", "host_packages:\n  apt: {install: [{name: curl}]}\nrigger:\n"), false, []string{"refused Rigger stack platform: an apply stops here: " + says}},
		"a registry":                        {replace("  stack_dir: stack\n", "  stack_dir: stack\n  sync_registries: [acme]\n"), false, []string{"run registry acme: ", "refused Rigger stack platform: an apply stops here: " + says}},
		"a take-over stays":                 {replace(pools, pools+"\n  - {name: big}"), true, []string{"create node pool big: ", "refused Rigger stack platform: an apply stops here: the release platform/db is of ops/other"}},
	} {
		t.Run(name, func(t *testing.T) {
			c, f := appliedClusterRead(t, clusterPlan)
			tt.set(t, c, f)
			releases := `{"release":{"namespace":"platform","name":"cache"},"action":"upgrade","changes":[{"kind":"Job","name":"web","action":"update","error":"job \"web\" is in nonexistent node pool \"big\""}]}`
			if tt.take {
				releases += `,{"release":{"namespace":"platform","name":"db"},"action":"upgrade","takes_over":"ops/other"}`
			}
			f.answers[stackCheckCall] = stackAnswer("send", "values")
			f.answers[stackPlanCall] = answer200 + `{"Plan":{"stack":"platform","region":"eu","outputs":[],"releases":[` + releases + "]}}"
			r := c.planStacks()
			if name == "a client that is not reached" {
				next := r.connect
				r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
					if n.Host == "10.0.0.4" {
						return nil, errors.New("no route")
					}
					return next(n)
				}
			}
			got := clusterOf(t, c, r, "")
			if name == "many" {
				got = got[len(got)-1:]
				tt.want = []string{unknown + "node pool a, node pool b, node pool c and 3 more"}
			}
			samePrefixes(t, got, tt.want)
		})
	}
}

// A step at which an apply stops repairs nothing, and it is not named as one that can. Who
// repairs that step can repair the error of the servers with it, so this is no refusal.
func TestPreviewCluster_ServersErrorAfterARefusal(t *testing.T) {
	const (
		pool   = "  - {name: gpu, description: with a GPU}"
		policy = "refused ACL policy ops: an apply stops here: "
		says   = "unknown Rigger stack platform: not compared: the servers refuse the Job web of the release platform/cache: no such policy"
		stops  = "; an apply stops before it, at ACL policy ops"
	)
	for name, tt := range map[string]struct {
		pools string
		want  []string
	}{
		"alone":                {pool, []string{policy, says + stops}},
		"and a change with it": {pool + "\n  - {name: big}", []string{policy, "create node pool big: ", says + "; an apply writes this before it, which can repair that: node pool big" + stops}},
	} {
		t.Run(name, func(t *testing.T) {
			c, f := appliedClusterRead(t, clusterPlan)
			changePlan(t, c, pool, tt.pools)
			if err := os.Remove(filepath.Join(c.plan.BaseDir(), "ops.hcl")); err != nil {
				t.Fatal(err)
			}
			f.answers[stackCheckCall] = stackAnswer("send", "values")
			f.answers[stackPlanCall] = answer200 + `{"Plan":{"stack":"platform","region":"eu","outputs":[],"releases":[{"release":{"namespace":"platform","name":"cache"},` +
				`"action":"upgrade","changes":[{"kind":"Job","name":"web","action":"update","error":"no such policy"}]}]}}`
			samePrefixes(t, clusterOf(t, c, c.planStacks(), ""), tt.want)
		})
	}
}

// An apply asks with the management token that it stored. What the servers say to another
// token can be a right that this one lacks, and only the management token has all of them.
func TestPreviewCluster_ServersErrorForAGivenToken(t *testing.T) {
	const (
		stack = "Rigger stack platform: "
		says  = "the servers refuse the Job web of the release platform/cache: Permission denied"
		other = "; an apply asks with the management token, and the given one can lack a right"
	)
	for name, tt := range map[string]struct {
		token   string
		plan    string // more node pools
		release string
		want    []string
	}{
		"another token":        {"-given", "", "", []string{"unknown " + stack + "not compared: " + says + other}},
		"the management token": {"-management", "", "", []string{"refused " + stack + "an apply stops here: " + says}},
		"after a change": {"-given", "\n  - {name: big}", "", []string{"create node pool big: ",
			"unknown " + stack + "not compared: " + says + "; an apply writes this before it, which can repair that: node pool big" + other}},
		"another token, and nobody can read the stored one": {"-given", "", "", []string{"unknown " + stack + "not compared: " + says + other}},
		"a take-over": {"-given", "", `,{"release":{"namespace":"platform","name":"db"},"action":"upgrade","takes_over":"ops/other"}`,
			[]string{"refused " + stack + "an apply stops here: the release platform/db is of ops/other"}},
	} {
		t.Run(name, func(t *testing.T) {
			c, f := appliedClusterRead(t, clusterPlan)
			const pool = "  - {name: gpu, description: with a GPU}"
			changePlan(t, c, pool, pool+tt.plan)
			if strings.Contains(name, "nobody can read") {
				writeFiles(t, c.plan.BaseDir(), map[string]string{config.StateDirName + "/management-token-eu": crypto.EncryptedPrefix + "abc"})
			}
			f.answers[stackCheckCall] = stackAnswer("send", "values")
			f.answers[stackPlanCall] = answer200 + `{"Plan":{"stack":"platform","region":"eu","outputs":[],"releases":[{"release":{"namespace":"platform","name":"cache"},` +
				`"action":"upgrade","changes":[{"kind":"Job","name":"web","action":"update","error":"Permission denied"}]}` + tt.release + "]}}"
			samePrefixes(t, clusterOf(t, c, c.planStacks(), planSecretMark+tt.token), tt.want)
		})
	}
}

// Whatever an apply changes on a node counts, also a kind of change that comes later. Only
// what runs at every apply and is a step of the deployer does not.
func TestChangesBeforeStack(t *testing.T) {
	for _, kind := range []connector.ChangeKind{connector.ChangeCreate, connector.ChangeUpdate, connector.ChangeDelete, connector.ChangeMode,
		connector.ChangeRun, connector.ChangeUnknown, "a kind that comes later"} {
		if !beforeStack(connector.NodeChange{Kind: kind, What: "x"}) {
			t.Errorf("%s does not count", kind)
		}
	}
	for what, want := range map[string]bool{"apt versions": false, "script s runs": true} {
		if got := beforeStack(connector.NodeChange{Kind: connector.ChangeRun, What: what, EveryTime: true}); got != want {
			t.Errorf("%s at every apply: %v, want %v", what, got, want)
		}
	}
}

// Each step of an apply before the stack is a part of the plan, in the same order: what
// it changes can repair an error of the servers. Whoever adds a step has to add its part.
func TestClusterParts_StepsOfApply(t *testing.T) {
	r := &Runner{plan: &config.DeploymentPlan{}}
	var steps, parts []string
	for _, s := range r.postClusterSteps() {
		steps = append(steps, strings.TrimPrefix(s.name, "the "))
	}
	for _, p := range r.clusterParts() {
		parts = append(parts, p.name)
	}
	// PreviewCluster has the first one and the last two itself.
	want := slices.Concat([]string{"decommission"}, parts, []string{"GitOps bindings", "workbook"})
	if !slices.Equal(steps, want) {
		t.Errorf("an apply does %q\na plan has   %q", steps, want)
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
