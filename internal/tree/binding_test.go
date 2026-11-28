// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package tree

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// cluster is a fake of the servers for a whole run of a tree: the agent,
// the releases, the stack plans by namespace, applies with operations that
// succeed at once, and the requests it got.
type cluster struct {
	mu       sync.Mutex
	members  string
	plans    map[string]string // namespace -> plan answer
	applies  []string          // the namespaces applied
	commits  []string          // the Origin.Commit of each apply
	operated int
}

func (c *cluster) API(_ context.Context, method, path string, body []byte) (int, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	u, err := url.Parse(path)
	if err != nil {
		return 0, "", err
	}

	ns := u.Query().Get("namespace")

	switch {
	case u.Path == "/v1/agent/self":
		return http.StatusOK, `{"config":{"Region":"global"}}`, nil
	case u.Path == "/v1/agent/members":
		return http.StatusOK, c.members, nil
	case u.Path == "/v1/releases":
		return http.StatusOK, "[]", nil
	case u.Path == "/v1/rigger/stack/plan":
		return http.StatusOK, c.plans[ns], nil
	case u.Path == "/v1/rigger/stack/apply":
		var req struct{ Origin *gitops.Origin }
		_ = json.Unmarshal(body, &req)

		commit := ""
		if req.Origin != nil {
			commit = req.Origin.Commit
		}

		c.applies, c.commits = append(c.applies, ns), append(c.commits, commit)
		c.operated++

		return http.StatusOK, `{"namespace":"` + ns + `","name":"op-` + ns + `","status":{"phase":"Running"}}`, nil
	case strings.HasSuffix(u.Path, "/log"):
		return http.StatusOK, `{"Phase":"Succeeded","Finished":true,"Lines":[]}`, nil
	case strings.HasPrefix(u.Path, "/v1/object/rigger.norca.io/Operation/"):
		name := strings.TrimPrefix(u.Path, "/v1/object/rigger.norca.io/Operation/")

		return http.StatusOK, `{"Name":"` + name + `","Status":{"phase":"Succeeded","outcomes":[]}}`, nil
	}

	return http.StatusNotFound, "not in the fake: " + path, nil
}

// fetchedTree is the sample tree as a fetch answers it.
func fetchedTree() *gitops.FetchResult {
	files := map[string][]byte{}
	for name, f := range sampleTree() {
		files[name] = f.Data
	}

	return &gitops.FetchResult{CommitSHA: strings.Repeat("a", 40), Files: files}
}

const oneServer = `{"Members":[{"Name":"s1","Status":"alive","Tags":{"role":"nomad","region":"global","norca_vsn":"0.3.0"}}]}`

// planOf is the plan answer of a stack of one release.
func planOf(stack, ns, action, changes string) string {
	return `{"Plan":{"stack":"` + stack + `","region":"global","releases":[{"release":{"namespace":"` + ns + `","name":"r"},"action":"` + action + `","module":{"name":"r"},"changes":[` + changes + `]}]}}`
}

func TestBindingApplier(t *testing.T) {
	t.Parallel()

	verified := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply}}
	planOnly := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly}}
	origin := &gitops.Origin{Repository: "https://git.example/acme/platform", Commit: strings.Repeat("a", 40)}

	newCluster := func() *cluster {
		return &cluster{members: oneServer, plans: map[string]string{
			"default": planOf("tree-global", "default", "unchanged", ""),
			"apps":    planOf("tree-ns-apps", "apps", "upgrade", `{"kind":"job","name":"api","action":"update"}`),
			"web":     planOf("tree-ns-web", "web", "install", ""),
		}}
	}

	// Apply: the stacks with changes are applied in order with the commit.
	c := newCluster()

	var events []string

	report := func(e gitops.Event) { events = append(events, e.Details) }

	res, err := (&BindingApplier{}).ApplyTree(context.Background(), verified, fetchedTree(), origin, c, report)
	if err != nil {
		t.Fatalf("ApplyTree: %v\n%s", err, strings.Join(events, "\n"))
	}

	if res.Outcome != gitops.OutcomeApplied || strings.Join(c.applies, ",") != "apps,web" || c.commits[0] != origin.Commit {
		t.Fatalf("result %+v, applies %v, commits %v", res, c.applies, c.commits)
	}

	if len(res.Stacks) != 3 || res.Stacks[0].Outcome != gitops.OutcomeInSync || res.Stacks[1].Operation != "op-apps" {
		t.Fatalf("stacks %+v", res.Stacks)
	}

	// Plan-only: nothing applied, the plan reported.
	c = newCluster()

	res, err = (&BindingApplier{}).ApplyTree(context.Background(), planOnly, fetchedTree(), origin, c, report)
	if err != nil || res.Outcome != gitops.OutcomePlanned || c.operated != 0 {
		t.Fatalf("plan-only: %+v, %v, %d applies", res, err, c.operated)
	}

	// A guard blocks one stack: nothing at all is applied, and it is no
	// failure that passes by itself.
	c = newCluster()
	c.plans["apps"] = planOf("tree-ns-apps", "apps", "upgrade", `{"kind":"job","name":"old","action":"delete"}`)

	_, err = (&BindingApplier{}).ApplyTree(context.Background(), verified, fetchedTree(), origin, c, report)
	if !errors.Is(err, ErrBlocked) || !strings.Contains(err.Error(), "nothing is applied") || c.operated != 0 || gitops.IsTransient(err) {
		t.Fatalf("blocked: %v, %d applies", err, c.operated)
	}

	// Mixed server versions: retried later.
	c = newCluster()
	c.members = `{"Members":[` +
		`{"Name":"s1","Status":"alive","Tags":{"role":"nomad","region":"global","norca_vsn":"0.3.0"}},` +
		`{"Name":"s2","Status":"alive","Tags":{"role":"nomad","region":"global","norca_vsn":"0.4.0"}}]}`

	_, err = (&BindingApplier{}).ApplyTree(context.Background(), verified, fetchedTree(), origin, c, report)
	if !errors.Is(err, gitops.ErrRetryLater) || !gitops.IsTransient(err) || c.operated != 0 {
		t.Fatalf("mixed: %v", err)
	}

	// An invalid tree: refused before anything is asked.
	broken := fetchedTree()
	broken.Files["namespaces/apps/jobs/x.hcl"] = []byte("job {}")
	c = newCluster()

	if _, err = (&BindingApplier{}).ApplyTree(context.Background(), verified, broken, origin, c, report); err == nil || !strings.Contains(err.Error(), "the extension names no kind") {
		t.Fatalf("invalid: %v", err)
	}
}
