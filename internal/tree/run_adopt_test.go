// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// adoptRefusal is how the servers refuse an apply that would take over an
// object that exists and no release owns (CheckAdopt of Rigger, HTTP 409).
const adoptRefusal = "release default/workbook-cluster takes over namespace apps, which exists and no release owns: " +
	"it is taken over only when asked to (adopt; the flag --adopt)"

// adoptPlan is the plan of the stack workbook-cluster whose namespace apps
// exists and no release owns.
const adoptPlan = `{"Plan":{"stack":"workbook-cluster","region":"eu-1","releases":[{"release":{"namespace":"default","name":"workbook-cluster"},` +
	`"action":"install","module":{"name":"workbook-cluster"},"changes":[{"kind":"namespace","name":"apps","action":"update","owner":"(no release)"}]}]}}`

// adoptServers answer as servers that take over an object no release owns
// only with Adopt: the plan shows the take-over, an apply without Adopt is
// refused with 409, one with it succeeds. Only an apply that succeeded is
// recorded, so the check of the stack answers send until then.
type adoptServers struct {
	mu sync.Mutex
	// applied: an apply succeeded, and the check answers unchanged.
	applied bool
	// adopts are the Adopt of each apply; checks the answer of each check.
	adopts []bool
	checks []string
}

func (a *adoptServers) API(_ context.Context, method, path string, body []byte) (int, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	u, err := url.Parse(path)
	if err != nil {
		return 0, "", err
	}

	switch {
	case u.Path == "/v1/rigger/stack/check" && method == http.MethodPost:
		answer, reason := "send", "new"
		if a.applied {
			answer, reason = "unchanged", ""
		}

		a.checks = append(a.checks, answer)

		return http.StatusOK, `{"Results":[{"Namespace":"default","Stack":"workbook-cluster","Answer":"` + answer + `","Reason":"` + reason + `"}]}`, nil
	case u.Path == "/v1/rigger/stack/plan":
		return http.StatusOK, adoptPlan, nil
	case u.Path == "/v1/rigger/stack/apply":
		var req struct{ Adopt bool }
		if err := json.Unmarshal(body, &req); err != nil {
			return 0, "", err
		}

		a.adopts = append(a.adopts, req.Adopt)

		if !req.Adopt {
			return http.StatusConflict, adoptRefusal, nil
		}

		a.applied = true

		return http.StatusOK, `{"namespace":"default","name":"op-1","status":{"phase":"Running"}}`, nil
	case strings.HasSuffix(u.Path, "/log"):
		return http.StatusOK, `{"Phase":"Succeeded","Finished":true,"Lines":[]}`, nil
	case strings.HasPrefix(u.Path, "/v1/object/rigger.norca.io/Operation/"):
		return http.StatusOK, `{"Name":"op-1","Status":{"phase":"Succeeded","outcomes":[]}}`, nil
	}

	return http.StatusNotFound, "not in the fake: " + path, nil
}

// clusterStack is the stack of cluster/ with the namespace apps.
func clusterStack() *Stack {
	return &Stack{
		Name: ClusterStack, Namespace: "default", Region: "eu-1",
		Files: map[string][]byte{"stack.hcl": []byte("rigger {\n  name      = \"workbook-cluster\"\n  namespace = \"default\"\n}\n")},
	}
}

// A workbook run that would take over an object no release owns fails with
// the servers' refusal; the plan.yaml's objects get the hint to adopt once.
// The refused stack is not recorded, so the next run sends it without
// --full, and with --adopt the request carries Adopt and the stack is
// applied; the run after that sends nothing. A gitops run --adopt of a
// workbook binding adopts too, for that run only.
func TestTreeRun_Adopt(t *testing.T) {
	t.Parallel()

	t.Run("refused, then adopted", func(t *testing.T) {
		t.Parallel()

		srv := &adoptServers{}
		stacks := []*Stack{clusterStack()}

		r := &Runner{Client: srv, Tree: "acme"}

		plans, err := r.Plan(t.Context(), stacks)
		if err != nil || len(plans) != 1 || plans[0].NotSent {
			t.Fatalf("plan: %v, %+v", err, plans)
		}

		_, err = r.Apply(t.Context(), stacks)
		if err == nil || !strings.Contains(err.Error(), "HTTP 409: "+adoptRefusal) {
			t.Fatalf("the refusal of the servers is not passed on: %v", err)
		}

		if strings.Contains(err.Error(), adoptHint) {
			t.Fatalf("a hint without objects of the plan.yaml: %v", err)
		}

		// The next run without --full sends the stack: its apply did not
		// succeed. --adopt takes the namespace over.
		r = &Runner{Client: srv, Tree: "acme", Adopt: true}

		plans, err = r.Plan(t.Context(), stacks)
		if err != nil || len(plans) != 1 || plans[0].NotSent || plans[0].SendReason == "" {
			t.Fatalf("the refused stack is not sent again: %v, %+v", err, plans)
		}

		res, err := r.Apply(t.Context(), stacks)
		if err != nil || len(res) != 1 || res[0].Outcome != gitops.OutcomeApplied {
			t.Fatalf("apply with --adopt: %v, %+v", err, res)
		}

		if want := []bool{false, true}; !slices.Equal(srv.adopts, want) {
			t.Fatalf("Adopt of the applies %v, want %v", srv.adopts, want)
		}

		// Recorded now: a run without --adopt sends nothing.
		plans, err = (&Runner{Client: srv, Tree: "acme"}).Plan(t.Context(), stacks)
		if err != nil || !plans[0].NotSent {
			t.Fatalf("the applied stack is sent again: %v, %+v", err, plans)
		}

		if want := []string{"send", "send", "unchanged"}; !slices.Equal(srv.checks, want) {
			t.Fatalf("checks %v, want %v", srv.checks, want)
		}
	})

	t.Run("hint for objects of the plan.yaml", func(t *testing.T) {
		t.Parallel()

		for _, tt := range []struct {
			name     string
			plan     *config.DeploymentPlan
			wantHint bool
		}{
			{"namespace of the plan", &config.DeploymentPlan{Namespaces: []config.NamespaceConfig{{Name: "apps"}}}, true},
			{"another namespace", &config.DeploymentPlan{Namespaces: []config.NamespaceConfig{{Name: "web"}}}, false},
			{"a node pool of that name", &config.DeploymentPlan{NodePools: []config.NodePoolConfig{{Name: "apps"}}}, false},
		} {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				r := &Runner{Client: &adoptServers{}, Tree: "acme", PlanObjects: PlanObjects(tt.plan)}

				_, err := r.Apply(t.Context(), []*Stack{clusterStack()})
				if err == nil || !strings.Contains(err.Error(), adoptRefusal) {
					t.Fatalf("apply: %v", err)
				}

				hinted := strings.HasSuffix(err.Error(), "\n"+adoptHint)
				if hinted != tt.wantHint {
					t.Fatalf("hint %t, want %t: %v", hinted, tt.wantHint, err)
				}
			})
		}
	})

	// norca-deployer apply runs the workbook as a binding: its refusal
	// names apply --adopt, the flag of the command that ran, and the hint
	// of the plan.yaml's objects does not name another.
	t.Run("the flag of the command that ran", func(t *testing.T) {
		t.Parallel()

		const flag = "norca-deployer apply --adopt"

		ctx := gitops.WithAdoptFlag(t.Context(), flag)
		applier := &BindingApplier{PlanObjects: map[string]bool{"namespace/apps": true}}
		b := &config.GitOpsBinding{Name: "workbook", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply}}
		c := &cluster{members: oneServer, plans: map[string]string{
			"default": planOf("workbook-cluster", "default", "upgrade", `{"kind":"namespace","name":"apps","action":"update","owner":"(no release)"}`),
			"apps":    planOf("workbook-ns-apps", "apps", "unchanged", ""),
			"web":     planOf("workbook-ns-web", "web", "install", ""),
		}, refuseAdopt: true}

		_, err := applier.ApplyTree(ctx, b, fetchedTree(), &gitops.Origin{}, c, func(gitops.Event) {}, nil)
		if err == nil || !strings.Contains(err.Error(), "take it over with "+flag+", for this run only\n"+planMadeHint) {
			t.Fatalf("apply: %v, want the flag %s and the hint of the plan's objects", err, flag)
		}

		if strings.Contains(err.Error(), adoptHint) {
			t.Fatalf("the hint names --adopt again: %v", err)
		}
	})

	t.Run("gitops run --adopt of a workbook binding", func(t *testing.T) {
		t.Parallel()

		b := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply}}

		for _, tt := range []struct {
			name  string
			ctx   func(context.Context) context.Context
			adopt bool
		}{
			{"with --adopt", gitops.WithAdopt, true},
			{"without", func(ctx context.Context) context.Context { return ctx }, false},
		} {
			c := &cluster{members: oneServer, plans: map[string]string{
				"default": planOf("workbook-cluster", "default", "upgrade", `{"kind":"namespace","name":"apps","action":"update","owner":"(no release)"}`),
				"apps":    planOf("workbook-ns-apps", "apps", "unchanged", ""),
				"web":     planOf("workbook-ns-web", "web", "install", ""),
			}}

			res, err := (&BindingApplier{}).ApplyTree(tt.ctx(t.Context()), b, fetchedTree(), &gitops.Origin{}, c, func(gitops.Event) {}, nil)
			if err != nil || res.Outcome != gitops.OutcomeApplied {
				t.Fatalf("%s: %v, %+v", tt.name, err, res)
			}

			if len(c.adopts) != 2 || slices.ContainsFunc(c.adopts, func(a bool) bool { return a != tt.adopt }) {
				t.Fatalf("%s: Adopt of the applies %v, want all %t", tt.name, c.adopts, tt.adopt)
			}
		}

		if b.Tree == nil || b.Name != "cluster" {
			t.Fatalf("the binding changed: %+v", b)
		}
	})
}
