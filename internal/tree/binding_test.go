// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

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
	// busy are the namespaces whose stack has an operation of another run:
	// an apply is refused once, and the plan is unchanged afterwards (the
	// other operation applied it).
	busy map[string]bool
	// info is the answer of GET /v1/rigger/info; empty is HTTP 404, as
	// servers before the evaluation in a process of their own answer.
	info string
	// asked are the requests of GET /v1/rigger/info, planned the number of
	// stack plans.
	asked   []string
	planned int
	// values are the values of the variables each apply sent.
	values []string
	// gated are the namespaces whose operation upgrades the release r, whose
	// deployment then waits for approval.
	gated map[string]bool
	// region is the region of the servers (GET /v1/regions); "" is global.
	// planRegions are the regions the stack plans named.
	region       string
	planRegions  []string
	regionsAsked int
	// checks answer POST /v1/rigger/stack/check per stack: "unchanged", or
	// the reason of a send ("package", "failed", ...); a stack not in it is
	// sent as new. nil answers HTTP 404, as servers without the check do.
	// checked are the stacks of each check.
	checks  map[string]string
	checked [][]string
	// adopts are the Adopt of each apply.
	adopts []bool
	// noReleases is the status that the list of the releases is refused with;
	// 0 answers it.
	noReleases int
	// refuseAdopt refuses an apply without Adopt as servers refuse a
	// take-over of an object no release owns (HTTP 409).
	refuseAdopt bool
}

// check answers POST /v1/rigger/stack/check; c.mu is held.
func (c *cluster) check(body []byte) (int, string, error) {
	var req struct {
		Stacks []struct{ Namespace, Stack string }
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return 0, "", err
	}

	names := make([]string, 0, len(req.Stacks))
	for _, s := range req.Stacks {
		names = append(names, s.Stack)
	}

	c.checked = append(c.checked, names)

	if c.checks == nil {
		return http.StatusNotFound, "unknown Rigger stack path", nil
	}

	results := make([]map[string]string, 0, len(req.Stacks))

	for _, s := range req.Stacks {
		res := map[string]string{"Namespace": s.Namespace, "Stack": s.Stack, "Answer": "send", "Reason": "new"}
		if answer, ok := c.checks[s.Stack]; ok {
			res["Reason"] = answer
			if answer == "unchanged" {
				res["Answer"], res["Reason"] = "unchanged", ""
			}
		}

		results = append(results, res)
	}

	out, err := json.Marshal(map[string]any{"Results": results})

	return http.StatusOK, string(out), err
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
		return http.StatusOK, `{"config":{"Region":"` + cmp.Or(c.region, "global") + `"}}`, nil
	case u.Path == "/v1/agent/members":
		return http.StatusOK, c.members, nil
	case u.Path == "/v1/regions":
		c.regionsAsked++

		return http.StatusOK, `["` + cmp.Or(c.region, "global") + `"]`, nil
	case u.Path == "/v1/releases" && c.noReleases != 0:
		return c.noReleases, "no list of releases", nil
	case u.Path == "/v1/releases":
		return http.StatusOK, "[]", nil
	case u.Path == "/v1/rigger/info":
		c.asked = append(c.asked, path)
		if c.info == "" {
			return http.StatusNotFound, "404 page not found", nil
		}

		return http.StatusOK, c.info, nil
	case u.Path == "/v1/rigger/stack/check" && method == http.MethodPost:
		return c.check(body)
	case u.Path == "/v1/rigger/stack/plan":
		c.planned++
		c.planRegions = append(c.planRegions, u.Query().Get("region"))

		return http.StatusOK, c.plans[ns], nil
	case u.Path == "/v1/rigger/stack/apply" && c.busy[ns]:
		delete(c.busy, ns)
		c.plans[ns] = planOf("workbook-ns-"+ns, ns, "unchanged", "")

		return http.StatusConflict, "the stack workbook-ns-" + ns + " has a running operation, op-other: cancel it or wait for its end", nil
	case u.Path == "/v1/rigger/stack/apply":
		var req struct {
			Origin     *gitops.Origin
			ValuesJSON json.RawMessage
			Adopt      bool
		}
		_ = json.Unmarshal(body, &req)

		c.adopts = append(c.adopts, req.Adopt)
		if c.refuseAdopt && !req.Adopt {
			return http.StatusConflict, adoptRefusal, nil
		}

		commit := ""
		if req.Origin != nil {
			commit = req.Origin.Commit
		}

		c.applies, c.commits = append(c.applies, ns), append(c.commits, commit)
		c.values = append(c.values, string(req.ValuesJSON))
		c.operated++

		return http.StatusOK, `{"namespace":"` + ns + `","name":"op-` + ns + `","status":{"phase":"Running"}}`, nil
	case strings.HasSuffix(u.Path, "/log"):
		return http.StatusOK, `{"Phase":"Succeeded","Finished":true,"Lines":[]}`, nil
	case strings.HasPrefix(u.Path, "/v1/object/rigger.norca.io/Operation/"):
		name := strings.TrimPrefix(u.Path, "/v1/object/rigger.norca.io/Operation/")
		outcomes := "[]"
		if opNS := strings.TrimPrefix(name, "op-"); c.gated[opNS] {
			outcomes = `[{"namespace":"` + opNS + `","release":"r","action":"upgrade","revision":2.0}]`
		}

		return http.StatusOK, `{"Name":"` + name + `","Status":{"phase":"Succeeded","outcomes":` + outcomes + `}}`, nil
	case u.Path == "/v1/release/r" && c.gated[ns]:
		return http.StatusOK, `{"Status":{"revision":2,"conditions":[{"type":"Ready","status":"Unknown","reason":"AwaitingApproval"}]}}`, nil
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

// A stack whose apply waited for an operation of another run and then had
// nothing to do applied nothing: the tree run is in sync, as the run of a
// stack binding is, not "applied" without an operation (the chaos test of
// tree watch saw "applied, the last operation ," after a restarted watcher
// waited for the operation of the killed one).
func TestBindingApplierWaitedInSync(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		verified := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply}}
		origin := &gitops.Origin{Repository: "https://git.example/acme/platform", Commit: strings.Repeat("a", 40)}
		c := &cluster{members: oneServer, busy: map[string]bool{"apps": true}, plans: map[string]string{
			"default": planOf("workbook-shared", "default", "unchanged", ""),
			"apps":    planOf("workbook-ns-apps", "apps", "upgrade", `{"kind":"job","name":"api","action":"update"}`),
			"web":     planOf("workbook-ns-web", "web", "unchanged", ""),
		}}

		var events []string

		res, err := (&BindingApplier{}).ApplyTree(t.Context(), verified, fetchedTree(), origin, c, func(e gitops.Event) { events = append(events, e.Details) }, nil)
		if err != nil {
			t.Fatalf("ApplyTree: %v\n%s", err, strings.Join(events, "\n"))
		}

		if res.Outcome != gitops.OutcomeInSync || res.Operation != "" || c.operated != 0 {
			t.Fatalf("result %+v, operated %d\n%s", res, c.operated, strings.Join(events, "\n"))
		}

		if got := res.String(); !strings.Contains(got, "is in sync") {
			t.Fatalf("the summary %q", got)
		}
	})
}

// A stack whose release waits for approval after its apply holds nothing
// back: the stacks after it are applied, as the servers apply the releases
// after it in a stack, and the run names the release that waits.
func TestBindingApplier_AGatedStack(t *testing.T) {
	t.Parallel()

	verified := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply}}
	origin := &gitops.Origin{Repository: "https://git.example/acme/platform", Commit: strings.Repeat("a", 40)}
	c := &cluster{members: oneServer, gated: map[string]bool{"apps": true}, plans: map[string]string{
		"default": planOf("workbook-shared", "default", "unchanged", ""),
		"apps":    planOf("workbook-ns-apps", "apps", "upgrade", `{"kind":"job","name":"api","action":"update"}`),
		"web":     planOf("workbook-ns-web", "web", "install", ""),
	}}

	var events []string

	res, err := (&BindingApplier{}).ApplyTree(t.Context(), verified, fetchedTree(), origin, c, func(e gitops.Event) { events = append(events, e.Details) }, nil)
	if err != nil {
		t.Fatalf("ApplyTree: %v\n%s", err, strings.Join(events, "\n"))
	}

	if res.Outcome != gitops.OutcomeApplied || strings.Join(c.applies, ",") != "apps,web" {
		t.Fatalf("result %+v, applies %v", res, c.applies)
	}

	want := []gitops.GatedRelease{{Stack: "workbook-ns-apps", Namespace: "apps", Release: "r", Revision: 2}}
	if !reflect.DeepEqual(res.Gated, want) {
		t.Fatalf("gated %+v", res.Gated)
	}

	if !strings.Contains(res.String(), "waiting for approval: apps/r") {
		t.Fatalf("the summary %q", res.String())
	}
}

// A tree no signature vouches for goes stack by stack to the servers only
// when they evaluate stacks in a process of their own: the check of the run
// asks the servers of the region once, before the first stack is sent, with
// the client of that stack; servers that do not are sent no stack.
func TestBindingApplierChecksAnUnsignedTree(t *testing.T) {
	t.Parallel()

	b := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply}}
	newCluster := func(info string) *cluster {
		return &cluster{members: oneServer, info: info, plans: map[string]string{
			"default": planOf("workbook-shared", "default", "unchanged", ""),
			"apps":    planOf("workbook-ns-apps", "apps", "upgrade", `{"kind":"job","name":"api","action":"update"}`),
			"web":     planOf("workbook-ns-web", "web", "install", ""),
		}}
	}

	for name, tc := range map[string]struct {
		info    string
		refused string
	}{
		"a process of their own": {info: `{"Version":"0.4.0","Evaluation":{"Mode":"process"}}`},
		"older servers":          {refused: "HTTP 404"},
		"another mode":           {info: `{"Version":"0.4.0","Evaluation":{"Mode":"inline"}}`, refused: `mode "inline"`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			c := newCluster(tc.info)
			res, err := (&BindingApplier{}).ApplyTree(t.Context(), b, fetchedTree(), &gitops.Origin{}, c, func(gitops.Event) {}, &gitops.IsolationCheck{})

			c.mu.Lock()
			defer c.mu.Unlock()

			if len(c.asked) != 1 || !strings.Contains(c.asked[0], "region=global") {
				t.Fatalf("asked %v", c.asked)
			}

			if tc.refused == "" {
				if err != nil || res.Outcome != gitops.OutcomeApplied || strings.Join(c.applies, ",") != "apps,web" {
					t.Fatalf("got %+v, %v, applies %v", res, err, c.applies)
				}

				return
			}

			if !errors.Is(err, gitops.ErrNeedsVerify) || !strings.Contains(err.Error(), tc.refused) || c.planned != 0 || c.operated != 0 {
				t.Fatalf("got %v, %d plans, %d applies", err, c.planned, c.operated)
			}
		})
	}

	// Without a check (a signed tree, a plan by hand) nobody is asked.
	c := newCluster("")
	if _, err := (&BindingApplier{}).ApplyTree(t.Context(), b, fetchedTree(), &gitops.Origin{}, c, func(gitops.Event) {}, nil); err != nil || len(c.asked) != 0 {
		t.Fatalf("got %v, asked %v", err, c.asked)
	}
}

func TestBindingApplier(t *testing.T) {
	t.Parallel()

	verified := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply}}
	planOnly := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly}}
	origin := &gitops.Origin{Repository: "https://git.example/acme/platform", Commit: strings.Repeat("a", 40)}

	newCluster := func() *cluster {
		return &cluster{members: oneServer, plans: map[string]string{
			"default": planOf("workbook-shared", "default", "unchanged", ""),
			"apps":    planOf("workbook-ns-apps", "apps", "upgrade", `{"kind":"job","name":"api","action":"update"}`),
			"web":     planOf("workbook-ns-web", "web", "install", ""),
		}}
	}

	// Apply: the stacks with changes are applied in order with the commit.
	c := newCluster()

	var events []string

	report := func(e gitops.Event) { events = append(events, e.Details) }

	res, err := (&BindingApplier{}).ApplyTree(context.Background(), verified, fetchedTree(), origin, c, report, nil)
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

	res, err = (&BindingApplier{}).ApplyTree(context.Background(), planOnly, fetchedTree(), origin, c, report, nil)
	if err != nil || res.Outcome != gitops.OutcomePlanned || c.operated != 0 {
		t.Fatalf("plan-only: %+v, %v, %d applies", res, err, c.operated)
	}

	// A guard blocks one stack: nothing at all is applied, and it is no
	// failure that passes by itself.
	c = newCluster()
	c.plans["apps"] = planOf("workbook-ns-apps", "apps", "upgrade", `{"kind":"job","name":"old","action":"delete"}`)

	_, err = (&BindingApplier{}).ApplyTree(context.Background(), verified, fetchedTree(), origin, c, report, nil)
	if !errors.Is(err, ErrBlocked) || !strings.Contains(err.Error(), "nothing is applied") || c.operated != 0 || gitops.IsTransient(err) {
		t.Fatalf("blocked: %v, %d applies", err, c.operated)
	}

	// Mixed server versions: retried later.
	c = newCluster()
	c.members = `{"Members":[` +
		`{"Name":"s1","Status":"alive","Tags":{"role":"nomad","region":"global","norca_vsn":"0.3.0"}},` +
		`{"Name":"s2","Status":"alive","Tags":{"role":"nomad","region":"global","norca_vsn":"0.4.0"}}]}`

	_, err = (&BindingApplier{}).ApplyTree(context.Background(), verified, fetchedTree(), origin, c, report, nil)
	if !errors.Is(err, gitops.ErrRetryLater) || !gitops.IsTransient(err) || c.operated != 0 {
		t.Fatalf("mixed: %v", err)
	}

	// An invalid tree: refused before anything is asked.
	broken := fetchedTree()
	broken.Files["namespaces/apps/jobs/x.hcl"] = []byte("job {}")
	c = newCluster()

	if _, err = (&BindingApplier{}).ApplyTree(context.Background(), verified, broken, origin, c, report, nil); err == nil || !strings.Contains(err.Error(), "the extension names no kind") {
		t.Fatalf("invalid: %v", err)
	}
}

// A binding with prune = true removes the releases of a namespace directory that
// is gone. A run that could not look for them is no good run of its commit. It
// is tried again when the servers may answer the next time.
func TestBindingApplier_PruneWithoutTheSearch(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		status    int
		prune     bool
		mode      string
		failed    bool
		transient bool
	}{
		"prune, no right to list":            {status: http.StatusForbidden, prune: true, mode: config.GitOpsModeApply, failed: true},
		"prune, the servers have no leader":  {status: http.StatusInternalServerError, prune: true, mode: config.GitOpsModeApply, failed: true, transient: true},
		"prune, a binding that only plans":   {status: http.StatusForbidden, prune: true, mode: config.GitOpsModePlanOnly, failed: true},
		"without prune, no right to list":    {status: http.StatusForbidden, mode: config.GitOpsModeApply},
		"prune, the servers answer the list": {prune: true, mode: config.GitOpsModeApply},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: tc.mode, Prune: tc.prune}}
			c := &cluster{members: oneServer, noReleases: tc.status, plans: map[string]string{
				"default": planOf("workbook-shared", "default", "unchanged", ""),
				"apps":    planOf("workbook-ns-apps", "apps", "upgrade", ""),
				"web":     planOf("workbook-ns-web", "web", "unchanged", ""),
			}}

			const missed = "the releases of removed namespace directories were not looked for"

			warned := false
			report := func(e gitops.Event) { warned = warned || strings.HasPrefix(e.Details, "warning: "+missed) }

			res, err := (&BindingApplier{}).ApplyTree(t.Context(), b, fetchedTree(), &gitops.Origin{}, c, report, nil)

			if !tc.failed {
				if err != nil || res.Outcome != gitops.OutcomeApplied || c.operated != 1 || warned != (tc.status != 0) {
					t.Fatalf("result %+v, error %v, %d applies, warned %t", res, err, c.operated, warned)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), missed) || !strings.Contains(err.Error(), "no list of releases") || c.planned != 0 {
				t.Fatalf("result %+v, error %v, %d plans", res, err, c.planned)
			}

			if gitops.IsTransient(err) != tc.transient {
				t.Errorf("tried again: %t, want %t: %v", !tc.transient, tc.transient, err)
			}
		})
	}
}

// auto_apply decides per stack: a stack whose plan changes a kind outside
// it is held, and so is every stack after it; [] holds them all.
func TestBindingApplier_AutoApply(t *testing.T) {
	t.Parallel()

	origin := &gitops.Origin{Commit: strings.Repeat("a", 40)}
	binding := func(auto []string) *config.GitOpsBinding {
		policy := &config.GitOpsPolicy{Mode: config.GitOpsModeApply}
		if auto != nil {
			policy.AutoApply = &auto
		}
		return &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: policy}
	}
	newCluster := func() *cluster {
		return &cluster{members: oneServer, plans: map[string]string{
			"default": planOf("workbook-shared", "default", "unchanged", ""),
			"apps":    planOf("workbook-ns-apps", "apps", "upgrade", `{"kind":"job","name":"api","action":"update"}`),
			"web":     planOf("workbook-ns-web", "web", "upgrade", `{"kind":"variable","name":"cfg","action":"update"}`),
		}}
	}
	outcomes := func(res *gitops.Result) string {
		var parts []string
		for _, s := range res.Stacks {
			parts = append(parts, s.Stack+"="+s.Outcome)
		}

		return strings.Join(parts, " ")
	}

	for _, tt := range []struct {
		name    string
		auto    []string
		applies string
		want    string
		reason  string
	}{
		{name: "jobs", auto: []string{"job"}, applies: "apps",
			want: "workbook-shared=in-sync workbook-ns-apps=applied workbook-ns-web=held", reason: "changes the kind variable"},
		{name: "Variables only", auto: []string{"data"}, applies: "",
			want: "workbook-shared=in-sync workbook-ns-apps=held workbook-ns-web=held", reason: "the stack workbook-ns-apps before it is held"},
		{name: "none", auto: []string{}, applies: "", want: "workbook-shared=in-sync workbook-ns-apps=held workbook-ns-web=held"},
		{name: "unset", auto: nil, applies: "apps,web", want: "workbook-shared=in-sync workbook-ns-apps=applied workbook-ns-web=applied"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := newCluster()

			res, err := (&BindingApplier{}).ApplyTree(context.Background(), binding(tt.auto), fetchedTree(), origin, c, func(gitops.Event) {}, nil)
			if err != nil {
				t.Fatal(err)
			}

			if got := strings.Join(c.applies, ","); got != tt.applies {
				t.Errorf("applies %q, want %q", got, tt.applies)
			}

			if got := outcomes(res); got != tt.want {
				t.Errorf("outcomes %q, want %q", got, tt.want)
			}

			if tt.reason != "" && !strings.Contains(res.Stacks[2].Reason, tt.reason) {
				t.Errorf("reason %q, want %q", res.Stacks[2].Reason, tt.reason)
			}

			// A run with held stacks leaves the binding out of sync.
			st := &gitops.BindingStatus{}
			st.Succeeded(res, time.Now())

			if strings.Contains(tt.want, "held") && st.Phase != gitops.PhaseOutOfSync {
				t.Errorf("phase %s", st.Phase)
			}
		})
	}

	if _, err := (&BindingApplier{}).ApplyTree(context.Background(), binding([]string{"jobs"}), fetchedTree(), origin, newCluster(), func(gitops.Event) {}, nil); err == nil ||
		!strings.Contains(err.Error(), `policy auto_apply: "jobs" is no kind`) {
		t.Fatalf("a wrong kind: %v", err)
	}
}

// The scoped tokens of the tree configuration's region: each stack is
// planned and applied with its own; one that gives nothing blocks the run.
func TestBindingApplier_ScopedTokens(t *testing.T) {
	c := &cluster{members: oneServer, plans: map[string]string{
		"default": planOf("workbook-shared", "default", "unchanged", ""),
		"apps":    planOf("workbook-ns-apps", "apps", "upgrade", `{"kind":"job","name":"api","action":"update"}`),
		"web":     planOf("workbook-ns-web", "web", "unchanged", ""),
	}}

	tokens := map[string]map[string]bool{}

	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		mu.Lock()
		ns := r.URL.Query().Get("namespace")
		if strings.HasPrefix(r.URL.Path, "/v1/rigger/stack/") {
			if tokens[ns] == nil {
				tokens[ns] = map[string]bool{}
			}
			tokens[ns][r.Header.Get("X-Nomad-Token")] = true
		}
		mu.Unlock()

		status, answer, _ := c.API(r.Context(), r.Method, r.URL.RequestURI(), body)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)

	client, err := gitops.NewHTTPClient(srv.URL, "daemon-token", "", false)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("T_APPS", "apps-token")

	cfg := &Config{Regions: []RegionConfig{{Name: "global", ScopedTokens: []ScopedToken{
		{Name: "apps", TokenEnv: "T_APPS", Stacks: []string{"workbook-ns-apps"}},
	}}}}
	b := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply}}

	if _, err := (&BindingApplier{Config: cfg}).ApplyTree(t.Context(), b, fetchedTree(), &gitops.Origin{}, client, func(gitops.Event) {}, nil); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	if !tokens["apps"]["apps-token"] || tokens["apps"]["daemon-token"] || !tokens["default"]["daemon-token"] {
		t.Errorf("tokens %v", tokens)
	}
	mu.Unlock()

	// The scoped token gives nothing: blocked, nothing applied.
	t.Setenv("T_APPS", "")

	c.applies = nil

	_, err = (&BindingApplier{Config: cfg}).ApplyTree(t.Context(), b, fetchedTree(), &gitops.Origin{}, client, func(gitops.Event) {}, nil)
	if !errors.Is(err, ErrBlocked) || !strings.Contains(err.Error(), "the scoped token apps gives no token") || len(c.applies) != 0 {
		t.Fatalf("an empty scoped token: %v, applies %v", err, c.applies)
	}
}

// With TokenRequired (norca-gitops) a stack that neither a scoped token nor
// the region's token names is blocked: it is never applied with the token of
// the base client.
func TestBindingApplier_TokenRequired(t *testing.T) {
	t.Parallel()

	c := &cluster{members: oneServer, plans: map[string]string{
		"default": planOf("workbook-shared", "default", "unchanged", ""),
		"apps":    planOf("workbook-ns-apps", "apps", "upgrade", `{"kind":"job","name":"api","action":"update"}`),
		"web":     planOf("workbook-ns-web", "web", "unchanged", ""),
	}}

	tokens := map[string]bool{}

	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		if strings.HasPrefix(r.URL.Path, "/v1/rigger/stack/") {
			mu.Lock()
			tokens[r.Header.Get("X-Nomad-Token")] = true
			mu.Unlock()
		}

		status, answer, _ := c.API(r.Context(), r.Method, r.URL.RequestURI(), body)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)

	client, err := gitops.NewHTTPClient(srv.URL, "base-token", "", false)
	if err != nil {
		t.Fatal(err)
	}

	cfg := &Config{Regions: []RegionConfig{{Name: "global", ScopedTokens: []ScopedToken{
		{Name: "apps", Token: "apps-token", Stacks: []string{"workbook-ns-apps"}},
	}}}}
	b := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply}}

	_, err = (&BindingApplier{Config: cfg, TokenRequired: true}).ApplyTree(t.Context(), b, fetchedTree(), &gitops.Origin{}, client, func(gitops.Event) {}, nil)
	if !errors.Is(err, ErrBlocked) || !strings.Contains(err.Error(), "no token for stack workbook-shared") || len(c.applies) != 0 {
		t.Fatalf("a stack without a token: %v, applies %v", err, c.applies)
	}

	mu.Lock()
	defer mu.Unlock()

	if tokens["base-token"] {
		t.Errorf("a stack was planned with the base client's token: %v", tokens)
	}
}

// The client of a stack outside a run (a heal's rollback, the cancel of its
// operations, the image updates): with TokenRequired the stack's own token
// as in a run, the scoped one else the region's, and an error when it has
// none; without TokenRequired (the daemon, the watcher) the base client. The
// binding's own client (the image-update marker) is the region's token.
func TestBindingApplier_StackClient(t *testing.T) {
	t.Parallel()

	base, err := gitops.NewHTTPClient("http://127.0.0.1:1", "base-token", "", false)
	if err != nil {
		t.Fatal(err)
	}

	b := &config.GitOpsBinding{Name: "platform", Region: "eu-1", Tree: &config.GitOpsTree{}}
	scoped := []ScopedToken{{Name: "apps", Token: "apps-token", Stacks: []string{"workbook-ns-apps"}}}
	withDefault := &Config{Regions: []RegionConfig{{Name: "eu-1", Token: "default-token", ScopedTokens: scoped}}}
	withoutDefault := &Config{Regions: []RegionConfig{{Name: "eu-1", ScopedTokens: scoped}}}

	token := func(c gitops.APIClient) string {
		hc, ok := c.(*gitops.HTTPClient)
		if !ok {
			return fmt.Sprintf("%T", c)
		}

		return hc.Token
	}

	for _, tc := range []struct {
		name    string
		applier *BindingApplier
		stack   string
		want    string // the token; "" with wantErr
		wantErr string
		binding string // the token of BindingClient
		bindErr string
	}{
		{name: "daemon: the base client", applier: &BindingApplier{Config: withDefault}, stack: "workbook-ns-apps", want: "base-token", binding: "base-token"},
		{name: "a scoped token", applier: &BindingApplier{Config: withDefault, TokenRequired: true}, stack: "workbook-ns-apps", want: "apps-token", binding: "default-token"},
		{name: "the region's token", applier: &BindingApplier{Config: withDefault, TokenRequired: true}, stack: "workbook-ns-web", want: "default-token", binding: "default-token"},
		{name: "a scoped token without a default", applier: &BindingApplier{Config: withoutDefault, TokenRequired: true}, stack: "workbook-ns-apps", want: "apps-token",
			bindErr: "no token for the binding platform"},
		{name: "no token", applier: &BindingApplier{Config: withoutDefault, TokenRequired: true}, stack: "workbook-ns-web", wantErr: "no token for stack workbook-ns-web",
			bindErr: "no token for the binding platform"},
		{name: "no configuration", applier: &BindingApplier{TokenRequired: true}, stack: "workbook-ns-web", wantErr: "no token for any stack",
			bindErr: "no token for the binding platform"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if tc.applier.StackTokens() != tc.applier.TokenRequired {
				t.Errorf("StackTokens = %t with TokenRequired %t", tc.applier.StackTokens(), tc.applier.TokenRequired)
			}

			c, err := tc.applier.StackClient(b, base, tc.stack)
			switch {
			case tc.wantErr != "":
				if !errors.Is(err, ErrBlocked) || !strings.Contains(err.Error(), tc.wantErr) || c != nil {
					t.Errorf("StackClient = %v, %v; want the error %q", c, err, tc.wantErr)
				}
			case err != nil || token(c) != tc.want:
				t.Errorf("StackClient = %s, %v; want %s", token(c), err, tc.want)
			}

			c, err = tc.applier.BindingClient(b, base)
			switch {
			case tc.bindErr != "":
				if !errors.Is(err, ErrBlocked) || !strings.Contains(err.Error(), tc.bindErr) || c != nil {
					t.Errorf("BindingClient = %v, %v; want the error %q", c, err, tc.bindErr)
				}
			case err != nil || token(c) != tc.binding:
				t.Errorf("BindingClient = %s, %v; want %s", token(c), err, tc.binding)
			}
		})
	}

	if token(base) != "base-token" {
		t.Fatalf("the base client was changed: %s", token(base))
	}
}

// A workbook binding without a region is built for the region of its
// servers: every region is its own cluster. Its stacks go to that region,
// and the clients of its stacks outside a run take that region's block of
// the configuration. A binding's own region is used as it is, and servers
// that do not say their region fail the run.
func TestBindingApplier_ServersRegion(t *testing.T) {
	t.Parallel()

	planOnly := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly}}
	newCluster := func(region string) *cluster {
		return &cluster{members: oneServer, region: region, plans: map[string]string{
			"default": planOf("workbook-shared", "default", "unchanged", ""),
			"apps":    planOf("workbook-ns-apps", "apps", "unchanged", ""),
			"web":     planOf("workbook-ns-web", "web", "unchanged", ""),
		}}
	}

	c := newCluster("eu")
	a := &BindingApplier{}

	if _, err := a.ApplyTree(t.Context(), planOnly, fetchedTree(), nil, c, func(gitops.Event) {}, nil); err != nil {
		t.Fatal(err)
	}

	if len(c.planRegions) != 3 || slices.ContainsFunc(c.planRegions, func(r string) bool { return r != "eu" }) {
		t.Fatalf("the stacks were planned in the regions %v, want eu", c.planRegions)
	}

	// The binding's own region needs no read.
	c = newCluster("us")
	named := *planOnly
	named.Region = "us"

	if _, err := a.ApplyTree(t.Context(), &named, fetchedTree(), nil, c, func(gitops.Event) {}, nil); err != nil {
		t.Fatal(err)
	}

	if c.regionsAsked != 0 || len(c.planRegions) != 3 || slices.ContainsFunc(c.planRegions, func(r string) bool { return r != "us" }) {
		t.Fatalf("the stacks were planned in the regions %v after %d reads of the region, want us and none", c.planRegions, c.regionsAsked)
	}

	c = newCluster("..")
	if _, err := a.ApplyTree(t.Context(), planOnly, fetchedTree(), nil, c, func(gitops.Event) {}, nil); err == nil ||
		!strings.Contains(err.Error(), `the region of the servers: the region ".." is no region name`) {
		t.Fatalf("a region that is no region name: %v", err)
	}

	if _, err := a.ApplyTree(t.Context(), planOnly, fetchedTree(), nil, regionsDown{}, func(gitops.Event) {}, nil); err == nil ||
		!strings.Contains(err.Error(), "the binding names no region, and the region of the servers was not read (") {
		t.Fatalf("servers that do not answer: %v", err)
	}

	// Outside a run the clients take the block of the region the last run
	// was built for; before a run, the only block of the configuration.
	base, err := gitops.NewHTTPClient("http://127.0.0.1:1", "base-token", "", false)
	if err != nil {
		t.Fatal(err)
	}

	two := &Config{Regions: []RegionConfig{{Name: "eu", Token: "eu-token"}, {Name: "us", Token: "us-token"}}}
	withTokens := &BindingApplier{Config: two, TokenRequired: true}

	if _, err := withTokens.StackClient(planOnly, base, "workbook-ns-apps"); err == nil || !strings.Contains(err.Error(), "several regions") {
		t.Fatalf("before a run with two region blocks: %v", err)
	}

	if _, err := withTokens.buildRegion(t.Context(), planOnly, newCluster("us")); err != nil {
		t.Fatal(err)
	}

	sc, err := withTokens.StackClient(planOnly, base, "workbook-ns-apps")
	if hc, ok := sc.(*gitops.HTTPClient); err != nil || !ok || hc.Token != "us-token" {
		t.Fatalf("StackClient after a run in us = %v, %v", sc, err)
	}

	bc, err := withTokens.BindingClient(planOnly, base)
	if hc, ok := bc.(*gitops.HTTPClient); err != nil || !ok || hc.Token != "us-token" {
		t.Fatalf("BindingClient after a run in us = %v, %v", bc, err)
	}
}

// regionsDown is servers that answer no request.
type regionsDown struct{}

func (regionsDown) API(context.Context, string, string, []byte) (int, string, error) {
	return http.StatusBadGateway, "bad gateway", nil
}

func TestBindingApplier_HealAllowed(t *testing.T) {
	t.Parallel()

	drift := func(types ...string) []gitops.DriftedRelease {
		d := gitops.DriftedRelease{Release: "workbook-shared"}
		for _, ty := range types {
			d.Resources = append(d.Resources, gitops.DriftResource{Type: ty, Name: "x", Reason: "modified"})
		}

		return []gitops.DriftedRelease{d}
	}
	b := &config.GitOpsBinding{Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Heal: []string{"admission-policy", "acl"}}}
	a := &BindingApplier{}

	for name, tc := range map[string]struct {
		drifted []gitops.DriftedRelease
		want    bool
	}{
		"all of heal":    {drift("admission-policy", "acl-policy"), true},
		"a job among":    {drift("acl-policy", "job"), false},
		"an object kind": {drift("object"), false},
		"nothing":        {nil, false},
	} {
		if got, err := a.HealAllowed(b, tc.drifted); err != nil || got != tc.want {
			t.Errorf("%s: HealAllowed = %v, %v, want %v", name, got, err, tc.want)
		}
	}

	if ok, _ := a.HealAllowed(&config.GitOpsBinding{Tree: &config.GitOpsTree{}}, drift("acl-policy")); ok {
		t.Error("a binding without heal heals")
	}
}

// healPlanOf is the plan answer of a stack whose release r drifted: the
// servers plan it as an upgrade of its deployed content, with its drift.
func healPlanOf(stack, ns, changes string) string {
	return `{"Plan":{"stack":"` + stack + `","region":"global","releases":[{"release":{"namespace":"` + ns + `","name":"r"},"action":"upgrade","module":{"name":"r"},` +
		`"changes":[` + changes + `],"drift":[{"kind":"volume","name":"data","detail":"modified"}]}]}}`
}

// The heal of a release whose write-only secrets drifted applies the
// stack that owns it again from the fetched commit: the tree is built, so
// the value forms of the secrets are resolved and sent; only that stack is
// planned and applied, with the daemon's token, whatever auto_apply holds.
// A plan that does more than apply the drifted release again, or that a
// guard blocks, heals nothing.
func TestBindingApplier_HealTree(t *testing.T) {
	const secret = "s3cret-of-the-heal"

	t.Setenv("NORCA_TEST_HEAL_TOKEN", secret)

	fetched := fetchedTree()
	fetched.Files["namespaces/apps/volumes/data.volume.hcl"] = volumeFile("  token = \"!env:NORCA_TEST_HEAL_TOKEN\"\n")
	drifted := []gitops.DriftedRelease{{Stack: "workbook-ns-apps", Namespace: "apps", Release: "r",
		Resources: []gitops.DriftResource{{Type: "volume", Name: "data", Reason: "modified"}}}}
	origin := &gitops.Origin{Commit: fetched.CommitSHA}
	// auto_apply holds every stack of a run; a heal is no run.
	b := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply, AutoApply: &[]string{}, Heal: []string{"all"}}}
	cfg := func() *Config {
		return &Config{Values: ValuesConfig{Env: []string{"NORCA_TEST_HEAL_TOKEN"}}, Regions: []RegionConfig{{Name: "global", ScopedTokens: []ScopedToken{
			{Name: "apps", TokenEnv: "NORCA_TEST_HEAL_SCOPED", Stacks: []string{"workbook-ns-apps"}},
		}}}}
	}

	t.Setenv("NORCA_TEST_HEAL_SCOPED", "apps-token")

	// serve answers the requests of the cluster over HTTP, recording the
	// tokens of the stack requests.
	serve := func(t *testing.T, c *cluster) (gitops.APIClient, func() map[string]bool) {
		t.Helper()

		var mu sync.Mutex

		tokens := map[string]bool{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)

			if strings.HasPrefix(r.URL.Path, "/v1/rigger/stack/") {
				mu.Lock()
				tokens[r.Header.Get("X-Nomad-Token")] = true
				mu.Unlock()
			}

			status, answer, _ := c.API(r.Context(), r.Method, r.URL.RequestURI(), body)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, answer)
		}))
		t.Cleanup(srv.Close)

		client, err := gitops.NewHTTPClient(srv.URL, "daemon-token", "", false)
		if err != nil {
			t.Fatal(err)
		}

		return client, func() map[string]bool {
			mu.Lock()
			defer mu.Unlock()

			return maps.Clone(tokens)
		}
	}

	t.Run("healed", func(t *testing.T) {
		c := &cluster{members: oneServer, plans: map[string]string{
			"default": planOf("workbook-shared", "default", "install", ""),
			"apps":    healPlanOf("workbook-ns-apps", "apps", `{"kind":"volume","name":"data","action":"update"}`),
			"web":     planOf("workbook-ns-web", "web", "install", ""),
		}}
		client, tokens := serve(t, c)

		var events []string

		res, err := (&BindingApplier{Config: cfg()}).HealTree(t.Context(), b, fetched, origin, client, func(e gitops.Event) { events = append(events, e.Details) }, nil, drifted)
		if err != nil {
			t.Fatalf("HealTree: %v\n%s", err, strings.Join(events, "\n"))
		}

		if res.Outcome != gitops.OutcomeApplied || res.Operation != "op-apps" || len(res.Stacks) != 1 || res.Stacks[0].Stack != "workbook-ns-apps" {
			t.Fatalf("result %+v", res)
		}

		c.mu.Lock()
		defer c.mu.Unlock()

		// The plan of the heal and the plan its apply is made of, both of
		// apps: no other stack is planned.
		if c.planned != 2 || strings.Join(c.applies, ",") != "apps" || c.commits[0] != fetched.CommitSHA {
			t.Fatalf("%d plans, applies %v, commits %v", c.planned, c.applies, c.commits)
		}

		if !strings.Contains(c.values[0], secret) {
			t.Fatalf("the apply did not send the secret: %s", c.values[0])
		}

		if got := tokens(); !got["daemon-token"] || got["apps-token"] {
			t.Fatalf("tokens %v", got)
		}

		if strings.Contains(strings.Join(events, "\n"), secret) {
			t.Fatalf("an event holds the secret:\n%s", strings.Join(events, "\n"))
		}
	})

	// With TokenRequired (norca-gitops) a heal plans and applies a stack
	// with its scoped token, never with the client's.
	t.Run("token required: the scoped token", func(t *testing.T) {
		c := &cluster{members: oneServer, plans: map[string]string{
			"apps": healPlanOf("workbook-ns-apps", "apps", `{"kind":"volume","name":"data","action":"update"}`),
		}}
		client, tokens := serve(t, c)

		res, err := (&BindingApplier{Config: cfg(), TokenRequired: true}).HealTree(t.Context(), b, fetched, origin, client, func(gitops.Event) {}, nil, drifted)
		if err != nil || res.Outcome != gitops.OutcomeApplied {
			t.Fatalf("HealTree: %+v, %v", res, err)
		}

		if got := tokens(); !got["apps-token"] || got["daemon-token"] {
			t.Fatalf("tokens %v, want the scoped token only", got)
		}
	})

	// A drifted stack no token names is not healed with the client's.
	t.Run("token required: no token", func(t *testing.T) {
		c := &cluster{members: oneServer, plans: map[string]string{
			"default": healPlanOf("workbook-shared", "default", `{"kind":"volume","name":"data","action":"update"}`),
		}}
		client, tokens := serve(t, c)
		shared := []gitops.DriftedRelease{{Stack: "workbook-shared", Namespace: "default", Release: "r",
			Resources: []gitops.DriftResource{{Type: "volume", Name: "data", Reason: "modified"}}}}

		_, err := (&BindingApplier{Config: cfg(), TokenRequired: true}).HealTree(t.Context(), b, fetched, origin, client, func(gitops.Event) {}, nil, shared)
		if !errors.Is(err, ErrBlocked) || !strings.Contains(err.Error(), "no token for stack workbook-shared") {
			t.Fatalf("got %v, want no token for stack workbook-shared", err)
		}

		c.mu.Lock()
		defer c.mu.Unlock()

		if got := tokens(); len(got) != 0 || c.operated != 0 {
			t.Fatalf("tokens %v, %d applies: want no stack request", got, c.operated)
		}
	})

	for name, tc := range map[string]struct {
		plan   string
		limits LimitsConfig
		want   string
	}{
		"content changed": {plan: planOf("workbook-ns-apps", "apps", "upgrade", `{"kind":"volume","name":"data","action":"update"}`),
			want: "the release apps/r at this commit is not what it deployed (the plan would upgrade it)"},
		"planned unchanged": {plan: planOf("workbook-ns-apps", "apps", "unchanged", ""),
			want: "the servers plan the drifted release apps/r as unchanged"},
		"another release": {plan: `{"Plan":{"stack":"workbook-ns-apps","region":"global","releases":[` +
			`{"release":{"namespace":"apps","name":"r"},"action":"upgrade","module":{"name":"r"},"drift":[{"kind":"volume","name":"data"}]},` +
			`{"release":{"namespace":"apps","name":"s"},"action":"install","module":{"name":"s"}}]}}`,
			want: "the plan would install the release apps/s, which did not drift"},
		"a secret written": {plan: `{"Plan":{"stack":"workbook-ns-apps","region":"global","releases":[` +
			`{"release":{"namespace":"apps","name":"r"},"action":"upgrade","module":{"name":"r"},"drift":[{"kind":"volume","name":"data"}]}],` +
			`"secrets":[{"path":"api/db","action":"overwrite"}]}}`,
			want: "the plan would overwrite the secret api/db"},
		"a delete without prune": {plan: healPlanOf("workbook-ns-apps", "apps", `{"kind":"job","name":"old","action":"delete"}`),
			want: "the delete of the job old of the release apps/r needs --prune"},
		"a kind outside limits.kinds": {plan: healPlanOf("workbook-ns-apps", "apps", `{"kind":"volume","name":"data","action":"update"}`),
			limits: LimitsConfig{Kinds: []string{"job"}}, want: "changes the volume data, a kind this run may not change"},
	} {
		t.Run(name, func(t *testing.T) {
			c := &cluster{members: oneServer, plans: map[string]string{"apps": tc.plan}}
			client, _ := serve(t, c)
			conf := cfg()
			conf.Limits = tc.limits

			_, err := (&BindingApplier{Config: conf}).HealTree(t.Context(), b, fetched, origin, client, func(gitops.Event) {}, nil, drifted)
			if !errors.Is(err, ErrBlocked) || !strings.Contains(err.Error(), "nothing is healed") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}

			c.mu.Lock()
			defer c.mu.Unlock()

			if c.operated != 0 {
				t.Fatalf("%d applies", c.operated)
			}
		})
	}

	t.Run("the watcher's own job", func(t *testing.T) {
		c := &cluster{members: oneServer, plans: map[string]string{
			"apps": healPlanOf("workbook-ns-apps", "apps", `{"kind":"job","name":"api","action":"update"}`),
		}}
		client, _ := serve(t, c)

		a := &BindingApplier{Config: cfg(), Self: &SelfJob{Namespace: "apps", Job: "api"}}

		_, err := a.HealTree(t.Context(), b, fetched, origin, client, func(gitops.Event) {}, nil, drifted)

		c.mu.Lock()
		defer c.mu.Unlock()

		if !errors.Is(err, ErrBlocked) || !strings.Contains(err.Error(), "the watcher's own job apps/api") || c.operated != 0 {
			t.Fatalf("got %v, %d applies", err, c.operated)
		}
	})

	t.Run("a stack the workbook does not have", func(t *testing.T) {
		gone := []gitops.DriftedRelease{{Stack: "workbook-ns-gone", Namespace: "gone", Release: "r"}}

		_, err := (&BindingApplier{Config: cfg()}).HealTree(t.Context(), b, fetched, origin, &cluster{members: oneServer}, func(gitops.Event) {}, nil, gone)
		if err == nil || !strings.Contains(err.Error(), "the workbook has no stack workbook-ns-gone") {
			t.Fatalf("got %v", err)
		}
	})
}
