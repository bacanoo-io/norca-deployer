// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
)

func TestSetAtomic(t *testing.T) {
	t.Parallel()

	tr, err := Load(sampleTree())
	if err != nil {
		t.Fatal(err)
	}

	stacks, err := Build(tr, "eu-1", nil, testResolver())
	if err != nil {
		t.Fatal(err)
	}

	SetAtomic(stacks, true)

	got := string(stacks[1].Files["stack.hcl"])
	if !strings.Contains(got, "module \"workbook-apps\" {\n  source = \"./modules/workbook-apps\"\n  atomic = true\n}") {
		t.Fatalf("stack.hcl:\n%s", got)
	}

	mustParse(t, "stack.hcl", stacks[1].Files["stack.hcl"])

	SetAtomic(stacks, false)

	if got := string(stacks[1].Files["stack.hcl"]); !strings.Contains(got, "atomic = false") || strings.Contains(got, "atomic = true") {
		t.Fatalf("stack.hcl after stop:\n%s", got)
	}
}

// The releases a run changed are rolled back to their revisions before
// it, newest first; one it installed stays and is reported; a rollback
// that fails is ErrRestoreFailed, with the cause of the run kept.
func TestRunner_RollBack(t *testing.T) {
	t.Parallel()

	api := &opsAPI{answers: map[string]string{
		"/v1/release/web/rollback": `{"Revision":5}`,
		"/v1/release/db/rollback":  `{"Revision":8}`,
	}}

	var events []string

	r := &Runner{Client: api, Report: func(e gitops.Event) { events = append(events, e.Details) }}
	res := &gitops.Result{Releases: []gitops.ReleaseOutcome{
		{Release: gitops.ReleaseRef{Namespace: "apps", Name: "web"}, Action: "upgrade", Revision: 4},
		{Release: gitops.ReleaseRef{Namespace: "apps", Name: "cache"}, Action: "unchanged", Revision: 2},
		{Release: gitops.ReleaseRef{Namespace: "apps", Name: "new"}, Action: "install", Revision: 1},
		{Release: gitops.ReleaseRef{Namespace: "apps", Name: "db"}, Action: "upgrade", Revision: 7},
	}}
	before := map[gitops.ReleaseRef]uint64{{Namespace: "apps", Name: "web"}: 3, {Namespace: "apps", Name: "db"}: 6, {Namespace: "apps", Name: "cache"}: 2}

	changed := applied(res, before, api, "eu-1")
	if len(changed) != 3 {
		t.Fatalf("applied %+v", changed)
	}

	cause := errors.New("stack workbook-ns-web: operation failed")

	if err := r.failed(context.Background(), cause, changed); !errors.Is(err, cause) || errors.Is(err, ErrRestoreFailed) {
		t.Fatalf("failed = %v", err)
	}

	want := []string{
		"the run failed: rolling back the 3 releases it changed, newest first",
		"rolled the release apps/db back to revision 6 (now revision 8)",
		"the release apps/new was installed by this run and is left installed",
		"rolled the release apps/web back to revision 3 (now revision 5)",
	}
	if strings.Join(events, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events:\n%s", strings.Join(events, "\n"))
	}

	delete(api.answers, "/v1/release/db/rollback")

	err := r.failed(context.Background(), cause, changed)
	if !errors.Is(err, cause) || !errors.Is(err, ErrRestoreFailed) || !strings.Contains(err.Error(), "rolling the release apps/db back") {
		t.Fatalf("a failed rollback: %v", err)
	}

	if err := r.failed(context.Background(), cause, nil); err != cause { //nolint:errorlint // the same error, nothing added
		t.Fatalf("nothing changed: %v", err)
	}
}

// stackAPI answers a stack whose operation fails after it upgraded web:
// the status before and after it, the plan, the operation and the
// rollback of a release.
type stackAPI struct {
	mu       sync.Mutex
	statuses int
	calls    []string
}

func (a *stackAPI) API(_ context.Context, method, path string, body []byte) (int, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.calls = append(a.calls, method+" "+path+" "+string(body))
	p, _, _ := strings.Cut(path, "?")
	switch {
	case p == "/v1/rigger/stack/status":
		web := 3
		if a.statuses++; a.statuses > 1 {
			web = 4
		}
		return http.StatusOK, fmt.Sprintf(`{"Stack":"workbook-ns-apps","Releases":[`+
			`{"revision":{"release":{"namespace":"apps","name":"web"},"number":%d}},`+
			`{"revision":{"release":{"namespace":"apps","name":"db"},"number":6}}]}`, web), nil
	case p == "/v1/rigger/stack/plan":
		return http.StatusOK, `{"Plan":{"stack":"workbook-ns-apps","region":"eu-1","releases":[` +
			`{"release":{"namespace":"apps","name":"web"},"action":"upgrade","module":{"name":"web"},"changes":[{"kind":"job","name":"web","action":"update"}]},` +
			`{"release":{"namespace":"apps","name":"db"},"action":"upgrade","module":{"name":"db"},"changes":[{"kind":"job","name":"db","action":"update"}]}]}}`, nil
	case p == "/v1/rigger/stack/apply":
		return http.StatusOK, `{"namespace":"apps","name":"op-1","status":{"phase":"Running","plan":[{"namespace":"apps","release":"web","action":"upgrade"}]}}`, nil
	case p == "/v1/rigger/operation/op-1/log":
		return http.StatusOK, `{"Phase":"Failed","Finished":true}`, nil
	case p == "/v1/object/rigger.norca.io/Operation/op-1":
		return http.StatusOK, `{"Name":"op-1","Status":{"phase":"Failed","error":"db: the job failed","outcomes":[` +
			`{"namespace":"apps","release":"web","action":"upgrade","revision":4},` +
			`{"namespace":"apps","release":"db","action":"upgrade","failed":true}]}}`, nil
	case p == "/v1/release/web/rollback":
		return http.StatusOK, `{"Revision":5}`, nil
	}

	return http.StatusNotFound, "not in the fake", nil
}

// With rollback_scope = run, a stack whose operation fails rolls back the
// releases it upgraded before the failure too, not only those of the
// stacks before it (doc/errors.md 8.6).
func TestRunner_RollBackTheFailingStack(t *testing.T) {
	t.Parallel()

	api := &stackAPI{}
	r := &Runner{Client: api, Tree: "acme", RollbackRun: true}
	stack := &Stack{Name: "workbook-ns-apps", Namespace: "apps", Region: "eu-1", Files: map[string][]byte{"stack.hcl": []byte(`rigger {}`)}}

	_, err := r.Apply(t.Context(), []*Stack{stack})
	if err == nil || !strings.Contains(err.Error(), "the job failed") {
		t.Fatalf("Apply = %v, want the failure of the operation", err)
	}

	var rollbacks []string
	for _, c := range api.calls {
		if strings.Contains(c, "/rollback") {
			rollbacks = append(rollbacks, c)
		}
	}
	if len(rollbacks) != 1 || !strings.HasPrefix(rollbacks[0], "PUT /v1/release/web/rollback") || !strings.Contains(rollbacks[0], `"Revision":3`) {
		t.Fatalf("rollbacks %q, want web back to revision 3", rollbacks)
	}
}
