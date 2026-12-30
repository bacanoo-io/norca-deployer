// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-pki"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// clusterPlan has each part of the cluster that an apply writes.
const clusterPlan = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
security:
  acl:
    enabled: true
    auto_bootstrap: true
    policies:
      - {name: ops, rules_file: ops.hcl}
node_pools:
  - {name: gpu, description: with a GPU}
namespaces:
  - {name: shop, description: the shop}
autopilot: {target_voters: 1}
secrets:
  bootstrap:
    - path: db/app
      items: {password: "` + planSecretMark + `-item"}
    - type: variable
      path: jobs/app
      items: {api_token: "!generate:app"}
      overwrite: true
rigger:
  stack_dir: stack
  vars: {password: "` + planSecretMark + `-var"}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1}
  clients:
    - {host: 10.0.0.4, hostname: c1}
`

const clusterStackVars = "variable \"password\" {\n  sensitive = true\n}\n"

// clusterAPI answers the API of a cluster on the first server. An apply may
// write; a plan may not.
type clusterAPI struct {
	t       *testing.T
	applies bool
	// answers are those that are not the default, by method and path.
	answers map[string]string
	// mu guards what follows: an abort can leave a request behind.
	mu    sync.Mutex
	calls []string
	// sent are the bodies of the requests.
	sent map[string]string
}

const answer200 = "< HTTP/1.1 200 OK\n"

func stackAnswer(answer, reason string) string {
	return answer200 + `{"Results":[{"Namespace":"platform","Stack":"platform","Answer":"` + answer + `","Reason":"` + reason + `"}]}`
}

func (f *clusterAPI) on(h *previewHost) {
	answerFirst(h, func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "'acl' 'token' 'self'") {
			return "{}", nil, true
		}
		m := apiCallRe.FindStringSubmatch(cmd)
		if m == nil {
			return "", nil, false
		}
		path, _, _ := strings.Cut(m[2], "?")
		call := m[1] + " " + path
		body, _ := h.file(callFile(cmd, "body"))
		for _, ext := range []string{"env", "body"} {
			h.remove(callFile(cmd, ext))
		}
		f.mu.Lock()
		f.sent[call] = string(body)
		f.calls = append(f.calls, m[1]+" "+m[2])
		f.mu.Unlock()
		if !f.applies && m[1] != "GET" && call != "POST /v1/rigger/stack/check" && call != "PUT /v1/rigger/stack/plan" {
			f.t.Errorf("a plan sends %s", call)
		}
		if out, ok := f.answers[call]; ok {
			return f.reply(out)
		}
		switch call {
		case "GET /v1/regions":
			return answer200 + `["eu"]`, nil, true
		case "GET /v1/var/" + stackMarkPath:
			return f.reply("< HTTP/1.1 404 Not Found\nvariable not found")
		case "GET /v1/acl/token/self":
			return answer200 + `{"Type":"management"}`, nil, true
		case "GET " + autopilotPath:
			return liveAutopilot(1, "1m0s", "5m0s", 7), nil, true
		case "GET /v1/namespace/shop", "GET /v1/namespace/lab":
			return "< HTTP/1.1 404 Not Found\nnot found", errors.New("exit status 1"), true
		case "GET /v1/namespace/norca-system":
			return answer200 + `{"Name":"norca-system","ModifyIndex":3}`, nil, true
		case "GET /v1/secrets":
			return answer200 + `[{"Path":"db/app"},{"Path":"db/app2"}]`, nil, true
		case "POST /v1/rigger/stack/check":
			return stackAnswer("unchanged", ""), nil, true
		}
		if m[1] == "GET" {
			return "", nil, false
		}
		return answer200 + "{}", nil, true
	})
}

func (f *clusterAPI) reply(out string) (string, error, bool) {
	if strings.HasPrefix(out, answer200) {
		return out, nil, true
	}
	return out, errors.New("exit status 1"), true
}

func newClusterRead(t *testing.T, text string) (*readCluster, *clusterAPI) {
	t.Helper()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"plan.yaml": text, "ops.hcl": "node { policy = \"read\" }\n", "stack/stack.hcl": testStackHCL, "stack/variables.hcl": clusterStackVars,
		config.StateDirName + "/management-token-eu": planSecretMark + "-management",
	})
	c := readClusterOf(t, loadPlanFile(t, filepath.Join(dir, "plan.yaml")))
	for _, h := range c.hosts {
		agreeHost(h)
	}
	f := &clusterAPI{t: t, answers: map[string]string{}, sent: map[string]string{}}
	f.on(c.hosts["10.0.0.1"])
	return c, f
}

// appliedClusterRead is a cluster after an apply.
func appliedClusterRead(t *testing.T, text string) (*readCluster, *clusterAPI) {
	t.Helper()
	c, f := newClusterRead(t, text)
	f.applies = true
	c.apply(t)
	f.applies, f.calls = false, nil
	return c, f
}

// clusterOf is the cluster part of a plan, which must leave the nodes, the
// directory of the plan and the cluster alone, and tell no secret.
func clusterOf(t *testing.T, c *readCluster, r *Runner, token string) []string {
	t.Helper()
	before := dirTree(t, c.plan.BaseDir())
	files := map[string]map[string][]byte{}
	for host, h := range c.hosts {
		files[host] = maps.Clone(h.files)
	}
	var res Preview
	var err error
	if out := captureStdout(t, func() { res, err = r.Preview(t.Context(), token) }); out != "" {
		t.Errorf("printed %q", out)
	}
	if err != nil {
		t.Fatal(err)
	}
	sameTree(t, before, dirTree(t, c.plan.BaseDir()))
	for host, h := range c.hosts {
		if !maps.EqualFunc(files[host], h.files, slices.Equal[[]byte]) {
			t.Errorf("%s was written", host)
		}
	}
	noPlanSecret(t, "the cluster", res, r.Notes())
	if len(res.Nodes) != len(c.hosts) {
		t.Errorf("%d nodes, want %d", len(res.Nodes), len(c.hosts))
	}
	var lines []string
	for _, ch := range res.Cluster {
		lines = append(lines, ch.Kind+" "+ch.Name+": "+ch.Detail)
	}
	return lines
}

func sameLines(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// changePlan writes and loads clusterPlan with to in the place of from.
func changePlan(t *testing.T, c *readCluster, from, to string) {
	t.Helper()
	if !strings.Contains(clusterPlan, from) {
		t.Fatalf("the plan has no %q", from)
	}
	path := filepath.Join(c.plan.BaseDir(), "plan.yaml")
	if err := os.WriteFile(path, []byte(strings.Replace(clusterPlan, from, to, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	old := c.plan
	c.plan = loadPlanFile(t, path)
	// The local archives: a test downloads nothing.
	c.plan.Release, c.plan.CNI, c.plan.Upgrade = old.Release, old.CNI, old.Upgrade
}

// A plan says which GitOps bindings an apply leaves out, and why. It asks the Git
// host only after a rollback or a rejection, and it syncs no registry.
func TestPreviewCluster_GitOpsBindings(t *testing.T) {
	const (
		name     = "run GitOps binding web: not compared: "
		runs     = name + "it runs at every apply"
		leftOut  = name + "an apply leaves it out now: "
		notHere  = ", auth_secret: \"!file:not-on-this-machine\""
		filter   = ", webhook: {secret_key: s, filter_tags: [\"v*\"]}"
		read     = "GET /v1/var/gitops/web/status"
		rollback = "it is paused: rolled back to a1a1a1 by gitops rollback: paused until a commit other than "
		sync     = "gitops sync or gitops run --force runs this one again"
	)
	url, _, commit := signedStackRepo(t)
	gone := "file://" + filepath.ToSlash(filepath.Join(t.TempDir(), "gone-Zq7Mark"))
	git := func(url, more string) string { return "forgejo: {url: \"" + url + "\"" + more + "}" }
	paused := func(st *gitops.BindingStatus) { st.Pause("incident") }
	rolledBack := func(head string) func(*gitops.BindingStatus) {
		return func(st *gitops.BindingStatus) { st.RolledBack("a1a1a1", head) }
	}
	reject := func(commit, reason string) func(*gitops.BindingStatus) {
		return func(st *gitops.BindingStatus) { rejected(st, commit, reason) }
	}
	window := func(w string) string { return ", policy: {window: \"" + w + "\"}" }
	for name, tc := range map[string]struct {
		binding string
		set     func(*gitops.BindingStatus)
		answer  string // in place of a status
		release string // the answer for the release cache
		want    string
	}{
		"no status":          {binding: git(url, notHere), answer: "< HTTP/1.1 404 Not Found\nno variable", want: runs},
		"paused":             {binding: git(url, notHere), set: paused, want: leftOut + "it is paused: incident; gitops resume ends the pause"},
		"destroyed":          {binding: git(url, notHere), set: (*gitops.BindingStatus).Destroyed, want: leftOut + "it is paused: destroyed by gitops destroy"},
		"outside the window": {binding: git(url, notHere) + window(closedWindow()), want: leftOut + "it is outside its change window " + closedWindow() + ", which opens at "},
		"inside the window":  {binding: git(url, notHere) + window(openWindow), want: runs},
		"rolled back":        {binding: git(url, ""), set: rolledBack(commit), want: leftOut + rollback + commit + "; a new commit or gitops resume ends the pause"},
		"a new commit":       {binding: git(url, ""), set: rolledBack("b2b2b2"), want: runs},
		"rolled back, no host": {binding: git(gone, ", auth_secret: \"!file:git-token\""), set: rolledBack("b2b2b2"),
			want: "unknown GitOps binding web: not compared: gitops binding web: listing the references of "},
		"rolled back, a published stack": {binding: "source: norca/web, version: \"~> 1.0\", sync_registries: [global]", set: rolledBack("1.0.2"),
			want: name + "it is paused after a rollback, and runs when the registry has another version than 1.0.2"},
		"rejected": {binding: git(url, ""), set: reject(commit, "Rejected"),
			want: leftOut + "a deployment of the commit " + commit[:12] + " was rejected; a new commit runs, and " + sync},
		"rejected, a new commit": {binding: git(url, ""), set: reject("b2b2b2", "Rejected"), want: runs},
		"rejected, the tag is gone": {binding: git(url, "") + filter, set: func(st *gitops.BindingStatus) {
			st.FollowedRef = "refs/tags/v2"
			rejected(st, commit, "Rejected")
		}, want: "unknown GitOps binding web: not compared: gitops binding web: tag v2: not in the repository"},
		"replaced by a newer version": {binding: git(url, notHere), set: reject(commit, "Superseded"), want: runs},
		"rejected, a published stack": {binding: "source: norca/web, version: \"~> 1.0\", sync_registries: [global]", set: reject("1.0.2", "Rejected"),
			want: name + "a deployment of the version 1.0.2 was rejected; it runs when the registry has another version, and " + sync},
		"a rejection that the status does not have": {binding: git(url, ""), set: func(st *gitops.BindingStatus) { *st = waits(commit) }, release: releaseReady("False", "Rejected"),
			want: leftOut + "a deployment of the commit " + commit[:12] + " was rejected; a new commit runs, and " + sync},
		"a version that waits": {binding: git(url, notHere), set: func(st *gitops.BindingStatus) { *st = waits(commit) }, release: releaseReady("Unknown", "AwaitingApproval"), want: runs},
		"a version that waits, no answer": {binding: git(url, notHere), set: func(st *gitops.BindingStatus) { *st = waits(commit) }, release: "< HTTP/1.1 500 Internal Server Error\nno leader",
			want: runs + " unless a person rejected its version, but the deployments that wait for approval were not looked at: the release production/cache: HTTP 500: no leader"},
		"a version that waits, no right": {binding: git(url, notHere), set: func(st *gitops.BindingStatus) { *st = waits(commit) }, release: "< HTTP/1.1 403 Forbidden\nPermission denied",
			want: runs + " unless a person rejected its version, but the deployments that wait for approval were not looked at: the release production/cache: the token has no right to read it"},
		"a pushed tag": {binding: git(url, notHere) + filter, set: func(st *gitops.BindingStatus) { st.FollowedRef = "refs/tags/v2" },
			want: runs + ", with the tag v2, which a push chose"},
		"a tag that the filters no longer let in": {binding: git(url, notHere) + filter, set: func(st *gitops.BindingStatus) { st.FollowedRef = "refs/tags/rel-1" },
			want: leftOut + "it follows the tag rel-1, which its webhook filters no longer let in; a push that its webhook filters let in, or gitops sync, ends that"},
		"no right": {binding: git(url, notHere), answer: "< HTTP/1.1 403 Forbidden\nPermission denied",
			want: "unknown GitOps binding web: not compared: the token has no right to read the Variable gitops/web/status in the namespace web"},
		"a broken server": {binding: git(url, notHere), answer: "< HTTP/1.1 500 Internal Server Error\nno leader",
			want: "unknown GitOps binding web: not compared: reading the status of the binding web: HTTP 500: no leader"},
	} {
		t.Run(name, func(t *testing.T) {
			c, f := appliedClusterRead(t, clusterPlan)
			writeFiles(t, c.plan.BaseDir(), map[string]string{"git-token": "gone-Zq7Mark\n"})
			changePlan(t, c, "  vars: {password:", "  gitops: {enabled: true, bindings: [{name: web, namespace: web, "+tc.binding+"}]}\n  vars: {password:")
			if f.answers[read] = tc.answer; tc.answer == "" {
				var st gitops.BindingStatus
				if tc.set != nil {
					tc.set(&st)
				}
				f.answers[read] = bindingStatus(t, st)
			}
			if tc.release != "" {
				f.answers["GET /v1/release/cache"] = tc.release
			}
			got := clusterOf(t, c, c.runner(), "")
			if len(got) != 1 || !strings.HasPrefix(got[0], tc.want) || (tc.want == runs && got[0] != runs) {
				t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), tc.want)
			}
			if strings.Contains(strings.Join(got, "\n"), "Zq7Mark") {
				t.Errorf("the token of the Git host is in the plan: %s", got)
			}
		})
	}
}

// Servers that do not answer leave the window, which is in the plan.
func TestPreviewCluster_GitOpsBindingsWithoutAnswer(t *testing.T) {
	c, f := appliedClusterRead(t, clusterPlan)
	changePlan(t, c, "  vars: {password:", "  gitops: {enabled: true, bindings: [{name: web, namespace: web, source: norca/web}, "+
		"{name: shop, namespace: shop, source: norca/shop, policy: {window: \""+closedWindow()+"\"}}]}\n  vars: {password:")
	f.answers["GET /v1/regions"] = "< HTTP/1.1 500 Internal Server Error\nno leader"
	got := clusterOf(t, c, c.runner(), "")
	for _, want := range []string{
		"run GitOps binding web: not compared: it runs at every apply unless it is paused or its version was rejected, which only the servers know",
		"run GitOps binding shop: not compared: an apply leaves it out now: it is outside its change window ",
	} {
		if !slices.ContainsFunc(got, func(line string) bool { return strings.HasPrefix(line, want) }) {
			t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), want)
		}
	}
}

// An apply that only adds a node does not submit a rejected version for approval
// again. A new commit runs in the same apply.
func TestApply_ANewNodeAndARejectedVersion(t *testing.T) {
	url, _, commit := signedStackRepo(t)
	for name, tc := range map[string]struct {
		rejected string
		runs     bool
	}{
		"the version of the plan": {commit, false},
		"an older version":        {"b2b2b2", true},
	} {
		t.Run(name, func(t *testing.T) {
			c, f := appliedClusterRead(t, clusterPlan)
			changePlan(t, c, "  vars: {password:", "  gitops: {enabled: true, bindings: [{name: web, namespace: web, forgejo: {url: \""+url+"\", subpath: stacks/platform}}]}\n  vars: {password:")
			c.plan.Inventory.Clients = append(c.plan.Inventory.Clients, c.plan.Inventory.Clients[0])
			added := &c.plan.Inventory.Clients[1]
			added.Host, added.Hostname = "10.0.0.5", "c2"
			h := newPreviewHost(c.plan, added.Arch, debianProbe)
			h.fresh, h.answer = true, healthyAgent
			agreeHost(h)
			c.hosts[added.Host] = h
			var st gitops.BindingStatus
			rejected(&st, tc.rejected, "Rejected")
			f.answers["GET /v1/var/gitops/web/status"] = bindingStatus(t, st)
			f.answers["GET /v1/rigger/info"] = answer200 + `{"Evaluation":{"Mode":"process","MaxMemory":1073741824,"MemoryEnforced":true,"MaxTime":300000000000}}`
			f.answers["PUT /v1/rigger/stack/plan"] = answer200 + strings.Replace(gitopsPlanAnswer, `"install"`, `"unchanged"`, 1)

			f.applies = true
			out := c.applyKeep(t)
			if hcl := string(h.files["/etc/norca.d/norca.hcl"]); hcl == "" {
				t.Errorf("the new node was not set up:\n%s", out)
			}
			sent := slices.ContainsFunc(f.calls, func(call string) bool { return strings.HasPrefix(call, "PUT /v1/rigger/stack/plan?namespace=web") })
			left := strings.Contains(out, "GitOps binding web is left out: a deployment of the commit "+commit[:12]+" was rejected; ")
			if sent != tc.runs || left == tc.runs {
				t.Errorf("sent %t, left out %t, calls %q\n%s", sent, left, f.calls, out)
			}
		})
	}
}

func TestPreviewCluster(t *testing.T) {
	const (
		pathNS    = "GET /v1/namespace/shop"
		forbidden = "< HTTP/1.1 403 Forbidden\nPermission denied"
		check     = "POST /v1/rigger/stack/check"
	)
	replace := func(from, to string) func(*testing.T, *readCluster, *clusterAPI) {
		return func(t *testing.T, c *readCluster, _ *clusterAPI) {
			t.Helper()
			changePlan(t, c, from, to)
		}
	}
	answer := func(call, out string) func(*testing.T, *readCluster, *clusterAPI) {
		return func(_ *testing.T, _ *readCluster, f *clusterAPI) { f.answers[call] = out }
	}
	for _, tt := range []struct {
		name string
		set  func(*testing.T, *readCluster, *clusterAPI)
		want []string
	}{
		{"nothing", func(*testing.T, *readCluster, *clusterAPI) {}, nil},
		{"a policy", func(t *testing.T, c *readCluster, _ *clusterAPI) {
			writeFiles(t, c.plan.BaseDir(), map[string]string{"ops.hcl": "node { policy = \"write\" }\n"})
		}, []string{"update ACL policy ops: changed since the last apply"}},
		{"a new policy", replace("      - {name: ops, rules_file: ops.hcl}", "      - {name: ops, rules_file: ops.hcl}\n      - {name: dev, rules_file: ops.hcl}"),
			[]string{"create ACL policy dev: not written by an apply yet"}},
		{"a policy without its file", func(t *testing.T, c *readCluster, _ *clusterAPI) {
			replace("with a GPU", "other")(t, c, nil)
			if err := os.Remove(filepath.Join(c.plan.BaseDir(), "ops.hcl")); err != nil {
				t.Fatal(err)
			}
		}, []string{"refused ACL policy ops: an apply stops here: ", "update node pool gpu: changed since the last apply; an apply stops before it, at ACL policy ops"}},
		{"a new namespace", replace("  - {name: shop, ", "  - {name: lab}\n  - {name: shop, "), []string{"create namespace lab: "}},
		{"a namespace that the cluster has", func(t *testing.T, c *readCluster, f *clusterAPI) {
			replace("description: the shop", "description: new")(t, c, f)
			f.answers[pathNS] = answer200 + `{"Name":"shop","Description":"old","ModifyIndex":3}`
		}, []string{"update namespace shop: another description or meta"}},
		{"a namespace as the plan has it", func(t *testing.T, c *readCluster, f *clusterAPI) {
			replace("description: the shop", "description: new")(t, c, f)
			f.answers[pathNS] = answer200 + `{"Name":"shop","Description":"new","ModifyIndex":3}`
		}, nil},
		{"the autopilot", answer("GET "+autopilotPath, liveAutopilot(3, "1m0s", "5m0s", 7)), []string{"update autopilot configuration: target_voters"}},
		{"a refused request", answer("GET "+autopilotPath, forbidden), []string{"unknown autopilot configuration: not compared: the token has no right operator:read"}},
		{"a secret that is gone", answer("GET /v1/secrets", answer200+`[{"Path":"db/app2"}]`), []string{"create secret default/db/app: "}},
		{"secrets that nobody may list", answer("GET /v1/secrets", forbidden), []string{"unknown secret default/db/app: not compared: the token has no right list-secrets in the namespace default"}},
		{"another variable", replace(`{api_token: "!generate:app"}`, `{api_token: "!generate:app", level: info}`), []string{"update variable default/jobs/app: changed since the last apply"}},
		{"a value that is not made yet", replace("!generate:app", "!generate:other"), []string{"update variable default/jobs/app: a value is made by the first apply"}},
		{"a stack that changed", answer(check, stackAnswer("send", "values")), []string{"update Rigger stack platform: its values changed since its last apply"}},
		{"a new stack", answer(check, stackAnswer("send", "new")), []string{"create Rigger stack platform: the servers have no record of an apply of it"}},
		{"a stack that the token may not apply", answer(check, stackAnswer("send", "")), []string{"unknown Rigger stack platform: not compared: the servers do not say whether it changed; the token needs the right to write releases in the namespace platform"}},
		{"servers without the check", answer(check, "< HTTP/1.1 404 Not Found\nunknown Rigger stack path"), []string{"unknown Rigger stack platform: not compared: these servers can't say whether a stack changed"}},
		{"what runs every time", replace("  vars: {password:", "  gitops: {enabled: true, bindings: [{name: web, namespace: web, source: norca/web, version: \"~> 1.0\"}]}\n  vars: {password:"),
			[]string{"run GitOps binding web: not compared: it runs at every apply"}},
		{"the workbook", replace("inventory:", "workbook: {path: book}\ninventory:"), []string{"run workbook book: not compared: it runs at every apply"}},
		{"a paused workbook", func(t *testing.T, c *readCluster, f *clusterAPI) {
			replace("inventory:", "workbook: {path: book}\ninventory:")(t, c, f)
			f.answers["GET /v1/var/gitops/_workbook/status"] = statusAnswer(`{"paused":true,"pauseReason":"incident"}`)
		}, []string{"run workbook book: not compared: an apply leaves it out now: it is paused (incident); gitops resume --workbook ends the pause"}},
		{"a paused binding with the name workbook", func(t *testing.T, c *readCluster, f *clusterAPI) {
			replace("inventory:", "workbook: {path: book}\ninventory:")(t, c, f)
			f.answers["GET /v1/var/gitops/workbook/status"] = statusAnswer(`{"paused":true,"pauseReason":"incident"}`)
		}, []string{"run workbook book: not compared: it runs at every apply"}},
		{"a workbook that nobody may ask about", func(t *testing.T, c *readCluster, f *clusterAPI) {
			replace("inventory:", "workbook: {path: book}\ninventory:")(t, c, f)
			f.answers["GET /v1/var/gitops/_workbook/status"] = forbidden
		}, []string{"unknown workbook book: not compared: "}},
		{"a stack after a restore", func(t *testing.T, c *readCluster, f *clusterAPI) {
			f.answers["GET /v1/var/"+stackMarkPath] = answer200 + `{"ModifyIndex":3,"Items":{"restore":"{\"backup\":\"b1\",\"started_at\":\"2026-12-30T09:15:00Z\"}"}}`
			f.answers[check] = stackAnswer("send", "values")
		}, []string{"run Rigger stack platform: an apply leaves it out now: the restore of 2026-12-30 09:15 UTC brought the releases of the backup b1 back", "update Rigger stack platform: its values changed"}},
		{"a mark of a restore that nobody may read", answer("GET /v1/var/"+stackMarkPath, forbidden),
			[]string{"unknown Rigger stack: not compared: the token has no right to read the Variable " + stackMarkPath}},
		{"a workbook binding", replace("  vars: {password:", "  gitops: {enabled: true, bindings: [{name: all, workbook: {}, forgejo: {url: \"https://git.example/all.git\"}}, "+
			"{name: web, namespace: web, source: norca/web, version: \"~> 1.0\"}]}\n  vars: {password:"),
			[]string{"run GitOps binding all: not compared: an apply skips a workbook binding; gitops daemon or gitops run applies it",
				"run GitOps binding web: not compared: it runs at every apply"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := appliedClusterRead(t, clusterPlan)
			tt.set(t, c, f)
			got := clusterOf(t, c, c.runner(), "")
			ok := len(got) == len(tt.want)
			for i := range min(len(got), len(tt.want)) {
				ok = ok && strings.HasPrefix(got[i], tt.want[i])
			}
			if !ok {
				t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
			// Without PlanStacks the servers get no value of the stack.
			if slices.ContainsFunc(f.calls, func(s string) bool { return strings.HasPrefix(s, "PUT ") }) {
				t.Errorf("calls %q", f.calls)
			}
		})
	}
}

// Before the first apply the servers cannot be asked, and there is no token either.
func TestPreviewCluster_NewCluster(t *testing.T) {
	c, _ := newClusterRead(t, clusterPlan+"workbook: {path: book}\n")
	if err := os.Remove(filepath.Join(c.plan.BaseDir(), config.StateDirName, "management-token-eu")); err != nil {
		t.Fatal(err)
	}
	got := clusterOf(t, c, c.runner(), "")
	if len(got) < 2 {
		t.Fatal("no part of the cluster")
	}
	if last := len(got) - 1; !strings.HasSuffix(got[last], "it runs at every apply unless it is paused, which only the servers know") {
		t.Errorf("the workbook: %q", got[last])
	} else {
		got = got[:last]
	}
	for _, l := range got {
		if !strings.HasSuffix(l, ": not compared: the first server has no Norca yet") {
			t.Errorf("got %q", l)
		}
	}
}

// openStateDir is a host whose directory for the private files others can open.
type openStateDir struct{ *previewHost }

func (h openStateDir) FileMode(p string) (os.FileMode, error) {
	if p == cliStateDir {
		return 0o755, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.modes[p], nil
}

func (openStateDir) Chmod(string, os.FileMode) error { return errors.New("a plan changes no mode") }

// noProgram makes a call of the program fail, as a shell does.
func noProgram(h *previewHost) {
	answerFirst(h, func(cmd string) (string, error, bool) {
		return "", errors.New("exit status 127: /usr/local/bin/norca: not found"), strings.HasPrefix(cmd, "set -a; ")
	})
}

// Without a cluster that answers each part says so, and the nodes are there.
func TestPreviewCluster_NotCompared(t *testing.T) {
	names := []string{"autopilot configuration", "ACL policies", "node pools", "namespaces", "secrets", "Rigger stack"}
	every := func(why string) []string {
		var res []string
		for _, n := range names {
			res = append(res, "unknown "+n+": not compared: "+why)
		}
		return res
	}
	for _, tt := range []struct {
		name string
		set  func(t *testing.T, c *readCluster, f *clusterAPI, r *Runner)
		why  string
	}{
		{"no token", func(t *testing.T, c *readCluster, _ *clusterAPI, _ *Runner) {
			if err := os.Remove(filepath.Join(c.plan.BaseDir(), config.StateDirName, "management-token-eu")); err != nil {
				t.Fatal(err)
			}
		}, "no ACL token"},
		{"another token", func(_ *testing.T, _ *readCluster, f *clusterAPI, _ *Runner) {
			f.answers["GET /v1/acl/token/self"] = "< HTTP/1.1 403 Forbidden\nPermission denied"
		}, "the cluster does not accept the ACL token"},
		{"no answer", func(_ *testing.T, c *readCluster, _ *clusterAPI, _ *Runner) {
			answerFirst(c.hosts["10.0.0.1"], func(cmd string) (string, error, bool) {
				return "connection refused", errors.New("exit status 1"), strings.Contains(cmd, "/v1/regions")
			})
		}, "the servers do not answer: "},
		{"an error", func(_ *testing.T, _ *readCluster, f *clusterAPI, _ *Runner) {
			f.answers["GET /v1/regions"] = "< HTTP/1.1 502 Bad Gateway\nno"
		}, "no usable answer from the servers: HTTP 502: no"},
		{"an error without a text", func(_ *testing.T, _ *readCluster, f *clusterAPI, _ *Runner) {
			f.answers["GET /v1/regions"] = "< HTTP/1.1 404 Not Found\n"
		}, "no usable answer from the servers: HTTP 404: Not Found"},
		{"an error at the token", func(_ *testing.T, _ *readCluster, f *clusterAPI, _ *Runner) {
			f.answers["GET /v1/acl/token/self"] = "< HTTP/1.1 500 Internal Server Error\n"
		}, "no usable answer from the servers: HTTP 500: Internal Server Error"},
		{"the server is not reached", func(_ *testing.T, c *readCluster, _ *clusterAPI, r *Runner) {
			next := r.connect
			r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
				if n.Host == "10.0.0.1" {
					return nil, errors.New("no route")
				}
				return next(n)
			}
		}, "the first server s1 was not reached"},
		{"no program", func(_ *testing.T, c *readCluster, _ *clusterAPI, _ *Runner) {
			c.hosts["10.0.0.1"].remove("/usr/local/bin/norca")
			noProgram(c.hosts["10.0.0.1"])
		}, "the first server has no Norca yet"},
		{"an answer, and the program is elsewhere", func(_ *testing.T, c *readCluster, f *clusterAPI, _ *Runner) {
			c.hosts["10.0.0.1"].remove("/usr/local/bin/norca")
			f.answers["GET /v1/regions"] = "< HTTP/1.1 502 Bad Gateway\nno"
		}, "no usable answer from the servers: HTTP 502: no"},
		{"an open directory", func(_ *testing.T, _ *readCluster, _ *clusterAPI, r *Runner) {
			next := r.connect
			r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
				conn, err := next(n)
				return openStateDir{conn.(*previewHost)}, err
			}
		}, "the directory " + cliStateDir + " of the first server is open to others"},
		{"no directory", func(_ *testing.T, c *readCluster, _ *clusterAPI, _ *Runner) {
			delete(c.hosts["10.0.0.1"].dirs, cliStateDir)
		}, "the first server has no directory " + cliStateDir + ", which an apply makes"},
		{"an open directory without the program", func(_ *testing.T, c *readCluster, _ *clusterAPI, r *Runner) {
			c.hosts["10.0.0.1"].remove("/usr/local/bin/norca")
			next := r.connect
			r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
				conn, err := next(n)
				return openStateDir{conn.(*previewHost)}, err
			}
		}, "the first server has no Norca yet"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := appliedClusterRead(t, clusterPlan)
			r := c.runner()
			tt.set(t, c, f, r)
			got := clusterOf(t, c, r, "")
			want := every(tt.why)
			if len(got) != len(want) {
				t.Fatalf("got %q", got)
			}
			for i := range want {
				if !strings.HasPrefix(got[i], want[i]) || strings.Contains(got[i], "not marked") {
					t.Errorf("got %q, want %q", got[i], want[i])
				}
			}
		})
	}
	t.Run("a Windows server", func(t *testing.T) {
		r, first, api := bootstrapRunner(t, bootstrapPlan)
		if err := r.openReadOnly(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer r.closeReadOnly()
		first.node.Platform = "windows"
		r.reading.reached[first.node] = true
		for _, c := range r.PreviewCluster(t.Context(), first, "token") {
			if c.Kind != string(connector.ChangeUnknown) || !strings.Contains(c.Detail, "Windows") {
				t.Errorf("got %+v", c)
			}
		}
		if len(api.calls) > 0 {
			t.Errorf("calls %q", api.calls)
		}
	})
}

// The first apply makes the management token too. Nothing says so for a cluster that
// is there, and for a token that is there.
func TestPreview_ManagementTokenPending(t *testing.T) {
	file := func(c *readCluster) string {
		return filepath.Join(c.plan.BaseDir(), config.StateDirName, "management-token-eu")
	}
	lose := func(c *readCluster) {
		if err := os.Remove(file(c)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		name  string
		plan  string
		apply bool
		set   func(c *readCluster)
		want  bool
	}{
		{"a new cluster", clusterPlan, false, lose, true},
		{"after the apply", clusterPlan, true, nil, false},
		{"after the apply, and the token is lost", clusterPlan, true, lose, false},
		{"the plan does not want it", strings.Replace(clusterPlan, "auto_bootstrap: true", "auto_bootstrap: false", 1), false, lose, false},
		{"the token of the user", clusterPlan, false, nil, false},
		{"an apply broke at it", clusterPlan, false, func(c *readCluster) {
			if err := os.Rename(file(c), file(c)+".pending"); err != nil {
				t.Fatal(err)
			}
		}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := newClusterRead(t, tt.plan)
			if tt.apply {
				f.applies = true
				c.apply(t)
				f.applies = false
			}
			if tt.set != nil {
				tt.set(c)
			}
			r := c.runner()
			clusterOf(t, c, r, "")
			if got := slices.Contains(r.Notes().Pending, Pending{"the ACL management token"}); got != tt.want {
				t.Errorf("%t, pending %q", got, r.Notes().Pending)
			}
		})
	}
}

// The token that the caller gives is the one of the requests, and no secret goes
// to the servers.
func TestPreviewCluster_Token(t *testing.T) {
	c, f := appliedClusterRead(t, clusterPlan)
	var tokens []string
	answerFirst(c.hosts["10.0.0.1"], func(cmd string) (string, error, bool) {
		if apiCallRe.MatchString(cmd) {
			env, _ := c.hosts["10.0.0.1"].file(callFile(cmd, "env"))
			tokens = append(tokens, string(env))
		}
		return "", nil, false
	})
	r := c.runner()
	clusterOf(t, c, r, planSecretMark+"-given")
	if s := r.redactor().text("the token is " + planSecretMark + "-given"); strings.Contains(s, "-given") {
		t.Errorf("the run does not know its token as a secret: %q", s)
	}
	if len(tokens) == 0 {
		t.Fatal("no request")
	}
	for _, env := range tokens {
		if !strings.Contains(env, "NORCA_TOKEN='"+planSecretMark+"-given'") {
			t.Errorf("the environment is %q", env)
		}
	}
	for call, body := range f.sent {
		if strings.HasPrefix(call, "POST") && strings.Contains(body, planSecretMark) {
			t.Errorf("%s sends a secret: %s", call, body)
		}
	}
}

// Servers that repeat what they got, or were told before, in an error.
func TestPreviewCluster_SecretsInErrors(t *testing.T) {
	c, f := appliedClusterRead(t, clusterPlan)
	writeFiles(t, c.plan.BaseDir(), map[string]string{
		"ops.hcl":             "node { policy = \"write\" }\n",
		"stack/variables.hcl": clusterStackVars + "\nvariable \"login\" {\n  type      = map(string)\n  sensitive = true\n}\n",
		"values.hcl":          "login = { key = \"" + planSecretMark + "-login\" }\n",
	})
	changePlan(t, c, "stack_dir: stack", "stack_dir: stack\n  values: [values.hcl]")
	const broken = "< HTTP/1.1 500 Internal Server Error\n"
	f.answers["GET "+autopilotPath] = broken + planSecretMark + "-management is bad"
	f.answers["GET /v1/secrets"] = broken + "https://user:" + planSecretMark + "-url@example.com"
	f.answers["POST /v1/rigger/stack/check"] = stackAnswer("send", "values")
	f.answers["PUT /v1/rigger/stack/plan"] = broken + planSecretMark + "-var and " + planSecretMark + "-login\x1b[2J"
	r := c.runner()
	r.PlanStacks = true
	got := clusterOf(t, c, r, "")
	want := []string{"unknown autopilot configuration: ", "update ACL policy ops: ", "unknown secret default/db/app: ", "unknown Rigger stack platform: "}
	if len(got) != len(want) {
		t.Fatalf("got %q", got)
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]) || strings.HasPrefix(want[i], "unknown") && !strings.Contains(got[i], "HTTP 500") {
			t.Errorf("got %q, want %q", got[i], want[i])
		}
	}
	if !strings.Contains(f.sent["PUT /v1/rigger/stack/plan"], planSecretMark+"-login") {
		t.Error("the fake servers did not get the secret: the test shows nothing")
	}
}

// With PlanStacks the servers plan a stack that changed.
func TestPreviewCluster_PlanStacks(t *testing.T) {
	const plan = "PUT /v1/rigger/stack/plan"
	upgrade := answer200 + `{"Plan":{"stack":"platform","region":"eu","releases":[` +
		`{"release":{"namespace":"platform","name":"cache"},"action":"upgrade","module":{"name":"redis","version":"0.4.1"}},` +
		`{"release":{"namespace":"platform","name":"web"},"action":"unchanged","module":{"name":"web","version":"1.0.0"}},` +
		`{"release":{"namespace":"platform","name":"old"},"action":"remove","module":{"name":"web","version":"1.0.0"}}],"outputs":[]}}`
	for _, tt := range []struct{ name, answer, want string }{
		{"one upgrade", upgrade, "update Rigger stack platform: 1 release to upgrade"},
		{"nothing to do", answer200 + `{"Plan":{"stack":"platform","region":"eu","releases":[],"outputs":[]}}`, ""},
		{"a running operation", "< HTTP/1.1 409 Conflict\nthe stack platform has a running operation, x: cancel it", "unknown Rigger stack platform: not compared: an operation runs"},
		{"a refusal", "< HTTP/1.1 403 Forbidden\nPermission denied", "unknown Rigger stack platform: not compared: the token has no right to read releases in the namespace platform"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := appliedClusterRead(t, clusterPlan)
			f.answers["POST /v1/rigger/stack/check"] = stackAnswer("send", "values")
			f.answers[plan] = tt.answer
			r := c.runner()
			r.PlanStacks = true
			old := stackConflictWait
			stackConflictWait = time.Millisecond
			defer func() { stackConflictWait = old }()
			var want []string
			if tt.want != "" {
				want = []string{tt.want}
			}
			sameLines(t, clusterOf(t, c, r, ""), want)
		})
	}
	if stackConflictWait != 30*time.Second {
		t.Errorf("a plan waits %s for another operation", stackConflictWait)
	}
}

// What goes to the cluster from a plan is on a list, whatever the code asks for.
func TestClusterReads(t *testing.T) {
	for call, want := range map[string]bool{
		"GET /v1/regions": true, "GET /v1/acl/token/self": true, "GET /v1/namespace/a?region=eu": true, "GET /v1/secrets?prefix=a": true,
		"GET /v1/vars": true, "GET " + autopilotPath: true, "GET " + linkCAStatusPath + "?region=eu": true, "POST /v1/rigger/stack/check": true,
		"GET /v1/client/gc?node_id=a": false, "GET /v1/secret/a": false, "GET /v1/var/a": false, "PUT /v1/namespace/a": false, "DELETE /v1/namespace/a": false,
		"POST /v1/regions": false, "PUT /v1/rigger/stack/apply": false, "PUT /v1/rigger/registry/a/sync": false, "GET /v1/namespace/../client/gc": false,
		"GET /v1/node/a": true, "GET /v1/node/a/drain": false, "POST /v1/node/a": false,
		"GET /v1/var/gitops/a/status?namespace=b": true, "PUT /v1/var/gitops/a/status": false, "GET /v1/var/gitops/a": false, "GET /v1/var/gitops//status": false,
		"GET /v1/release/a?namespace=b": true, "PUT /v1/release/a": false, "GET /v1/release/a/values": false, "GET /v1/release/": false,
		"GET /v1/var/gitops/a/b/status": false, "GET /v1/var/gitops/../../status": false,
	} {
		method, path, _ := strings.Cut(call, " ")
		if got := clusterReads(false)(method, path); got != want {
			t.Errorf("%s: %t, want %t", call, got, want)
		}
	}
	const plan = "/v1/rigger/stack/plan?namespace=a"
	if clusterReads(false)("PUT", plan) || !clusterReads(true)("PUT", plan) {
		t.Error("the plan of a stack counts as a read without PlanStacks, or not with it")
	}
}

// previewFirst is PreviewCluster of a runner whose first server is connected: the
// lines of the changes whose name starts with prefix.
func previewFirst(t *testing.T, r *Runner, first *target, api *apiRecorder, prefix string) []string {
	t.Helper()
	api.answers["GET /v1/regions"] = answer200 + `["eu"]`
	before := dirTree(t, r.plan.BaseDir())
	if err := r.openReadOnly(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer r.closeReadOnly()
	if err := r.loadInventory(); err != nil {
		t.Fatal(err)
	}
	r.reading.reached[first.node] = true
	first.conn.(*connector.FakeConnector).Dirs[cliStateDir] = 0o700
	first.conn = connector.Preview(first.conn)
	res := r.PreviewCluster(t.Context(), first, planSecretMark+"-token")
	noPlanSecret(t, "the cluster", res, r.Notes())
	sameTree(t, before, dirTree(t, r.plan.BaseDir()))
	for _, call := range api.calls {
		if !strings.HasPrefix(call, "GET ") {
			t.Errorf("a plan sends %s", call)
		}
	}
	var lines []string
	for _, c := range res {
		if strings.HasPrefix(c.Name, prefix) {
			lines = append(lines, c.Kind+" "+c.Name+": "+c.Detail)
		}
	}
	return lines
}

func TestPreviewCluster_NodeScaling(t *testing.T) {
	const network, bootstrap = "Variable norca-system/nodescaler/network/eu: ", "Variable norca-system/nodescaler/bootstrap/eu: "
	issue := func(t *testing.T, r *Runner) []string {
		t.Helper()
		files, err := IssueNodeCA(r.plan, NodeCAOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
	for _, tt := range []struct {
		name string
		set  func(*testing.T, *Runner, *target)
		want []string
		warn string
	}{
		{"no node CA", func(*testing.T, *Runner, *target) {}, []string{"create " + network + noApplyYet}, "the bootstrap is not written"},
		{"new", func(t *testing.T, r *Runner, _ *target) { issue(t, r) }, []string{"create " + network + noApplyYet, "create " + bootstrap + noApplyYet}, ""},
		{"applied", func(t *testing.T, r *Runner, first *target) {
			issue(t, r)
			if err := r.publishNodeScaling(first, "token"); err != nil {
				t.Fatal(err)
			}
		}, nil, ""},
		{"no key", func(t *testing.T, r *Runner, _ *target) {
			if err := os.Remove(issue(t, r)[1]); err != nil {
				t.Fatal(err)
			}
		}, []string{"refused node scaling Variables: an apply stops here: node_scaling: the bootstrap Variable: the key of the node CA"}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, first, api := bootstrapRunner(t, nodeScalingPlan)
			if err := r.initPKI(); err != nil {
				t.Fatal(err)
			}
			tt.set(t, r, first)
			api.calls = nil
			got := previewFirst(t, r, first, api, "")
			got = slices.DeleteFunc(got, func(s string) bool { return !strings.Contains(s, "odescaler") && !strings.Contains(s, "node scaling") })
			if len(got) != len(tt.want) {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
			for i := range got {
				if !strings.HasPrefix(got[i], tt.want[i]) {
					t.Errorf("got %q, want %q", got[i], tt.want[i])
				}
			}
			if warn := strings.Join(r.Notes().Warnings, "\n"); !strings.Contains(warn, tt.warn) || tt.warn == "" && warn != "" {
				t.Errorf("warnings %q", warn)
			}
		})
	}
}

// denyNew takes the right to add a file, or a directory, to dir. Whoever has it anyway, as
// root does, skips the test.
func denyNew(t *testing.T, dir string, aDirectory bool) {
	t.Helper()
	right, add := "WD", func(path string) error { return os.WriteFile(path, nil, 0o600) }
	if aDirectory {
		right, add = "AD", func(path string) error { return os.Mkdir(path, 0o700) }
	}
	if runtime.GOOS == "windows" {
		icacls := func(args ...string) error {
			out, err := exec.CommandContext(context.WithoutCancel(t.Context()), "icacls", append([]string{dir}, args...)...).CombinedOutput()
			if err != nil {
				err = fmt.Errorf("icacls: %w: %s", err, out)
			}
			return err
		}
		if err := icacls("/deny", "*S-1-1-0:("+right+")"); err != nil { // everyone
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := icacls("/remove:d", "*S-1-1-0"); err != nil {
				t.Error(err)
			}
		})
	} else {
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	}
	if probe := filepath.Join(dir, "probe"); add(probe) == nil {
		_ = os.Remove(probe)
		t.Skip("this user may write to each directory")
	}
}

// The local client certificates are compared as an apply does it.
func TestPreviewCluster_LocalCertificates(t *testing.T) {
	const pool = "local certificate client-pool.pem: "
	newCA := func(t *testing.T, years int) *pki.CertificateAuthority {
		t.Helper()
		ca, err := pki.NewCA("c", years, nil)
		if err != nil {
			t.Fatal(err)
		}
		return ca
	}
	remove := func(t *testing.T, path string) {
		t.Helper()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		name string
		set  func(t *testing.T, r *Runner, c localClientCert)
		want []string
	}{
		{"kept", func(*testing.T, *Runner, localClientCert) {}, nil},
		{"no certificate", func(t *testing.T, _ *Runner, c localClientCert) { t.Helper(); remove(t, c.certPath) }, []string{"create " + pool + "issued"}},
		{"no key", func(t *testing.T, _ *Runner, c localClientCert) { t.Helper(); remove(t, c.keyPath) },
			[]string{"update " + pool + "issued again (client-pool-key.pem does not exist)"}},
		{"another CA", func(t *testing.T, r *Runner, _ localClientCert) { t.Helper(); r.ca = newCA(t, 10) },
			[]string{"update " + pool + "issued again (is not signed by the CA of the plan)"}},
		{"near its end", func(t *testing.T, r *Runner, c localClientCert) {
			t.Helper()
			id, err := r.localClientIdentity(c)
			if err != nil {
				t.Fatal(err)
			}
			b, err := r.ca.IssueFor(id, 21*24*time.Hour+time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			writeFiles(t, filepath.Dir(c.certPath), map[string]string{filepath.Base(c.certPath): string(b.CertPEM), filepath.Base(c.keyPath): string(b.KeyPEM)})
		}, []string{"update " + pool + "issued again (ends in 21 days)"}},
		{"nobody can read it", func(t *testing.T, _ *Runner, c localClientCert) {
			t.Helper()
			remove(t, c.certPath)
			writeFiles(t, c.certPath, map[string]string{"a": "a"})
		}, []string{"unknown " + pool + "not compared: client-pool.pem: "}},
		{"nobody can read its key", func(t *testing.T, _ *Runner, c localClientCert) {
			t.Helper()
			remove(t, c.keyPath)
			writeFiles(t, c.keyPath, map[string]string{"a": "a"})
		}, []string{"unknown " + pool + "not compared: client-pool-key.pem: "}},
		{"due, and nobody can replace its key", func(t *testing.T, r *Runner, c localClientCert) {
			t.Helper()
			r.ca = newCA(t, 10)
			remove(t, c.keyPath)
			writeFiles(t, c.keyPath, map[string]string{"a": "a"})
		}, []string{"unknown " + pool + "not compared: it is due (is not signed by the CA of the plan), and an apply cannot write client-pool-key.pem: it is no file"}},
		{"due, and nobody may write it", func(t *testing.T, r *Runner, c localClientCert) {
			t.Helper()
			r.ca, r.newCA = nil, true
			if err := os.Chmod(c.certPath, 0o400); err != nil {
				t.Fatal(err)
			}
			if f, err := os.OpenFile(c.certPath, os.O_WRONLY, 0); err == nil {
				_ = f.Close()
				t.Skip("this user may write each file")
			}
			t.Cleanup(func() { _ = os.Chmod(c.certPath, 0o600) })
		}, []string{"unknown " + pool + "not compared: it is due (by the CA that the apply makes), and an apply cannot write client-pool.pem: open client-pool.pem: "}},
		{"no certificate, and nobody may add one", func(t *testing.T, _ *Runner, c localClientCert) {
			t.Helper()
			remove(t, c.certPath)
			denyNew(t, filepath.Dir(c.certPath), false)
		}, []string{"unknown " + pool + "not compared: it is due (does not exist), and an apply cannot write client-pool.pem: no new file in its directory: "}},
		{"no key, and nobody may add one", func(t *testing.T, _ *Runner, c localClientCert) {
			t.Helper()
			remove(t, c.keyPath)
			denyNew(t, filepath.Dir(c.certPath), false)
		}, []string{"unknown " + pool + "not compared: it is due (client-pool-key.pem does not exist), and an apply cannot write client-pool-key.pem: no new file in its directory: "}},
		{"no directory, and nobody may add one", func(t *testing.T, r *Runner, c localClientCert) {
			t.Helper()
			r.ca, r.newCA = nil, true
			if err := os.RemoveAll(filepath.Dir(c.certPath)); err != nil {
				t.Fatal(err)
			}
			denyNew(t, r.plan.BaseDir(), true)
		}, []string{"unknown " + pool + "not compared: it is due (does not exist), and an apply cannot write client-pool.pem: no new file in its directory: "}},
		{"no directory", func(t *testing.T, r *Runner, c localClientCert) {
			t.Helper()
			r.ca, r.newCA = nil, true
			if err := os.RemoveAll(filepath.Dir(c.certPath)); err != nil {
				t.Fatal(err)
			}
		}, []string{"create " + pool + "issued"}},
		{"the first apply makes the CA", func(t *testing.T, r *Runner, c localClientCert) {
			t.Helper()
			remove(t, c.certPath)
			r.ca, r.newCA = nil, true
		}, []string{"create " + pool + "issued"}},
		{"a new CA beside an old certificate", func(_ *testing.T, r *Runner, _ localClientCert) { r.ca, r.newCA = nil, true },
			[]string{"update " + pool + "issued again (by the CA that the apply makes)"}},
		{"no CA", func(_ *testing.T, r *Runner, _ localClientCert) { r.ca = nil }, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, first, api := bootstrapRunner(t, strings.Replace(bootstrapPlan, "security:\n", "security:\n  pki: {generate_worker_pool_cert: true}\n", 1))
			r.Out = io.Discard
			r.ca = newCA(t, 10)
			c := r.localClientCerts()[0]
			if err := r.issueLocalClientCert(c); err != nil {
				t.Fatal(err)
			}
			tt.set(t, r, c)
			got := previewFirst(t, r, first, api, "local ")
			for i, want := range tt.want { // the system has its own words for the reason
				if strings.HasPrefix(want, "unknown ") && i < len(got) && strings.HasPrefix(got[i], want) {
					got[i] = want
				}
			}
			sameLines(t, got, tt.want)
			if tt.name != "nobody can read it" {
				return
			}
			// It is the same without the key of the CA.
			r.reading.noCAKey = true
			cluster := &clusterRead{Runner: r, ctx: t.Context()}
			if cluster.localCerts(); len(cluster.changes) != 1 || cluster.changes[0].Kind != "unknown" || !strings.HasPrefix(cluster.changes[0].Detail, "not compared: client-pool.pem: ") {
				t.Errorf("without the key of the CA: %+v", cluster.changes)
			}
		})
	}
}

// An apply encrypts the key of a CA that it made itself with the master key. The first
// characters of the file say whether it is due, so a key is not opened, and nobody knows
// whether it is the key of the CA.
func TestPreviewCluster_CAKeys(t *testing.T) {
	const (
		encrypted = ": not compared: it is in the clear, and a plan does not open it; an apply encrypts it with the master key, " +
			"which every plan that uses this CA needs then, or stops when it is not the key of the CA"
		plain = "-----BEGIN PRIVATE KEY-----\n"
	)
	for _, tt := range []struct {
		name string
		set  func(t *testing.T, r *Runner, certs string)
		want []string
	}{
		{"in the clear", func(t *testing.T, _ *Runner, certs string) {
			t.Helper()
			writeFiles(t, certs, map[string]string{"norca-ca-key.pem": plain, "libvirt-ca-eu-key.pem": plain})
		}, []string{"unknown local key norca-ca-key.pem" + encrypted, "unknown local key libvirt-ca-eu-key.pem" + encrypted}},
		// It says the same of a damaged key: whoever does not open it cannot tell.
		{"damaged", func(t *testing.T, _ *Runner, certs string) {
			t.Helper()
			writeFiles(t, certs, map[string]string{"norca-ca-key.pem": "no key"})
		}, []string{"unknown local key norca-ca-key.pem" + encrypted}},
		{"without a master key", func(t *testing.T, r *Runner, certs string) {
			t.Helper()
			r.vault = nil
			writeFiles(t, certs, map[string]string{"norca-ca-key.pem": plain, "libvirt-ca-eu-key.pem": plain})
		}, nil},
		{"encrypted", func(t *testing.T, _ *Runner, certs string) {
			t.Helper()
			writeFiles(t, certs, map[string]string{"norca-ca-key.pem": "\n " + crypto.EncryptedPrefix + "abc", "libvirt-ca-eu-key.pem": crypto.EncryptedPrefix + "abc"})
		}, nil},
		{"gone", func(*testing.T, *Runner, string) {}, nil},
		{"of a CA that the apply makes", func(t *testing.T, r *Runner, certs string) {
			t.Helper()
			r.ca, r.libvirtCA, r.newCA, r.newLibvirtCA = nil, nil, true, true
			writeFiles(t, certs, map[string]string{"norca-ca-key.pem": plain, "libvirt-ca-eu-key.pem": plain})
		}, nil},
		{"of the user", func(t *testing.T, r *Runner, certs string) {
			t.Helper()
			writeFiles(t, certs, map[string]string{"norca-ca-key.pem": plain, "libvirt-ca-eu-key.pem": plain})
			cert, key, _ := caPaths(r.plan)
			r.plan.Security.PKI = &config.PKIConfig{CACertPath: cert, CAKeyPath: key}
			cert, key, _ = libvirtCAPaths(r.plan)
			r.plan.Libvirt = &config.LibvirtConfig{Migration: &config.LibvirtMigration{CACertPath: cert, CAKeyPath: key}}
		}, nil},
		{"unreadable", func(t *testing.T, _ *Runner, certs string) {
			t.Helper()
			writeFiles(t, certs, map[string]string{"norca-ca-key.pem/a": "a"})
		}, []string{"unknown local key norca-ca-key.pem: not compared: "}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, first, api := bootstrapRunner(t, bootstrapPlan)
			ca, err := pki.NewCA("c", 10, nil)
			if err != nil {
				t.Fatal(err)
			}
			r.ca, r.libvirtCA, r.vault = ca, ca, testVault(t)
			tt.set(t, r, filepath.Join(r.plan.BaseDir(), "certs"))
			got := previewFirst(t, r, first, api, "local key ")
			if tt.name == "unreadable" && len(got) == 1 && strings.HasPrefix(got[0], tt.want[0]) {
				return
			}
			sameLines(t, got, tt.want)
		})
	}
}

// A stack written in the plan is packed with the lock file of the last apply,
// outside of the directory of the plan, and its secrets stay out of an error.
func TestPreviewCluster_InlineStack(t *testing.T) {
	plan := func(t *testing.T) string {
		t.Helper()
		return bootstrapPlan + "\nrigger:\n  stack: |" + `
    rigger {
      name      = "platform"
      namespace = "platform"

      registry "acme" {
        source = "` + registryRepo(t) + `"
      }
    }

    module "api" {
      source  = "acme/api"
      version = "~> 1.0"
    }
`
	}
	const unknown = "unknown Rigger stack platform: not compared: these servers can't say whether a stack changed"
	t.Run("before an apply", func(t *testing.T) {
		r, first, api := bootstrapRunner(t, plan(t))
		sameLines(t, previewFirst(t, r, first, api, "Rigger"), []string{unknown})
	})
	t.Run("after an apply", func(t *testing.T) {
		r, first, api := bootstrapRunner(t, plan(t))
		riggerAnswers(api)
		if err := r.deployRigger(first, "token"); err != nil {
			t.Fatal(err)
		}
		api.calls = nil
		sameLines(t, previewFirst(t, r, first, api, "Rigger"), []string{unknown})
	})
	t.Run("a file of values that is none", func(t *testing.T) {
		r, first, api := bootstrapRunner(t, bootstrapPlan+"\nrigger: {stack_dir: stack, values: [values.hcl]}\n")
		writeStack(t, r, "stack")
		writeFiles(t, r.plan.BaseDir(), map[string]string{"values.hcl": "password = " + planSecretMark + "\n" + planSecretMark + " {}\n"})
		got := previewFirst(t, r, first, api, "Rigger")
		if len(got) != 1 || !strings.HasSuffix(got[0], "is no file of values; an apply says why") {
			t.Errorf("got %q", got)
		}
	})
}

func TestPreviewCluster_LinkCA(t *testing.T) {
	plan := strings.Replace(bootstrapPlan, "security:\n", "security:\n  region_links: {ca: AUTO_GENERATE, ca_dir: link-ca}\n", 1)
	status := func(fingerprint string, ends time.Duration) string {
		data, _ := json.Marshal(map[string]any{"TrustDomain": "eu.link", "Installed": fingerprint != "", "RootFingerprint": fingerprint,
			"NotBefore": time.Now().Add(-time.Hour), "NotAfter": time.Now().Add(ends)})
		return answer200 + string(data)
	}
	for _, tt := range []struct {
		name   string
		root   bool
		ends   time.Duration
		answer string
		want   string
	}{
		{"no root", false, 0, "", "create link CA: made by the first apply"},
		{"as it is", true, 1000 * time.Hour, "", ""},
		{"an old one", true, time.Minute, "", "update link CA: a new intermediate: " + linkReasonLifetime},
		{"refused", true, 0, "< HTTP/1.1 403 Forbidden\nPermission denied", "unknown link CA: not compared: the token has no right operator:read"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, first, api := bootstrapRunner(t, plan)
			fp := ""
			if tt.root {
				fp = writeRoot(t, filepath.Join(r.plan.BaseDir(), "link-ca"), time.Now())
			}
			api.answers["GET "+linkCAStatusPath] = tt.answer
			if tt.answer == "" {
				api.answers["GET "+linkCAStatusPath] = status(fp, tt.ends)
			}
			got := previewFirst(t, r, first, api, "link CA")
			if strings.Join(got, "\n") != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// A run that ends says so in each part that is left.
func TestPreviewCluster_Interrupted(t *testing.T) {
	c, f := appliedClusterRead(t, clusterPlan)
	r := c.runner()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	answerFirst(c.hosts["10.0.0.1"], func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, autopilotPath) {
			cancel()
		}
		return "", nil, false
	})
	res, err := r.Preview(ctx, "")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error %v", err)
	}
	if len(res.Nodes) != 2 || res.Nodes[1].Error != "" || len(res.Cluster) == 0 {
		t.Fatalf("got %+v", res)
	}
	if last := res.Cluster[len(res.Cluster)-1]; last.Detail != "not compared: interrupted" {
		t.Errorf("got %+v", last)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if slices.ContainsFunc(f.calls, func(s string) bool { return strings.Contains(s, "stack") }) {
		t.Errorf("calls %q", f.calls)
	}
}
