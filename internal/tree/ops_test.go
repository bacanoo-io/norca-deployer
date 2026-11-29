// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
)

// opsAPI answers by the path of the request and records the calls.
type opsAPI struct {
	mu      sync.Mutex
	answers map[string]string
	calls   []string
}

func (o *opsAPI) API(_ context.Context, method, path string, _ []byte) (int, string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.calls = append(o.calls, method+" "+path)

	p, _, _ := strings.Cut(path, "?")
	if body, ok := o.answers[p]; ok {
		return http.StatusOK, body, nil
	}

	return http.StatusNotFound, "not in the fake", nil
}

func (o *opsAPI) called(prefix string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()

	for _, c := range o.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}

	return false
}

const statusOfApps = `{"Stack":"workbook-ns-apps","Releases":[{"revision":{"release":{"namespace":"apps","name":"workbook-apps"},"number":2,"status":"deployed"}}]}`

func TestRunner_Test(t *testing.T) {
	t.Parallel()

	api := &opsAPI{answers: map[string]string{
		"/v1/rigger/stack/status":        statusOfApps,
		"/v1/release/workbook-apps/test": `{"revision":2,"succeeded":false,"hooks":[{"job":"smoke","status":"failed","message":"exit 1"}]}`,
	}}
	r := &Runner{Client: api, Tree: "acme"}

	results, err := r.Test(context.Background(), []*Stack{testStack()})
	if err != nil {
		t.Fatal(err)
	}

	if len(results) != 1 || results[0].Succeeded || results[0].Revision != 2 || results[0].Hooks[0].Job != "smoke" {
		t.Fatalf("results %+v", results)
	}

	if got := results[0].Failure(); got != "the test of the release apps/workbook-apps failed (smoke failed: exit 1)" {
		t.Errorf("failure = %q", got)
	}
}

// After an apply with Test, the releases the operation installed or
// upgraded are tested, the others not; a failed test stops the run.
func TestRunner_TestOutcomes(t *testing.T) {
	t.Parallel()

	api := &opsAPI{answers: map[string]string{
		"/v1/release/web/test": `{"succeeded":true}`,
		"/v1/release/db/test":  `{"succeeded":false,"hooks":[{"job":"db-check","status":"timeout"}]}`,
	}}
	r := &Runner{Client: api, Tree: "acme", TestAfterApply: true}
	s := testStack()

	res := &gitops.Result{Outcome: gitops.OutcomeApplied, Releases: []gitops.ReleaseOutcome{
		{Release: gitops.ReleaseRef{Namespace: "apps", Name: "web"}, Action: "install"},
		{Release: gitops.ReleaseRef{Namespace: "apps", Name: "cache"}, Action: "unchanged"},
		{Release: gitops.ReleaseRef{Namespace: "apps", Name: "db"}, Action: "upgrade"},
	}}

	err := r.testOutcomes(context.Background(), api, s, res)
	if !errors.Is(err, gitops.ErrTestFailed) || !strings.Contains(err.Error(), "the test of the release apps/db failed (db-check timeout)") {
		t.Fatalf("testOutcomes = %v", err)
	}

	if api.called("PUT /v1/release/cache/test") {
		t.Error("an unchanged release was tested")
	}

	// A release without test hooks: the servers answer no result.
	api.answers["/v1/release/db/test"] = "null"
	if err := r.testOutcomes(context.Background(), api, s, res); err != nil {
		t.Fatalf("no hooks: %v", err)
	}
}

func TestRunner_Cancel(t *testing.T) {
	t.Parallel()

	api := &opsAPI{answers: map[string]string{
		"/v1/objects/rigger.norca.io/Operation": `[` +
			`{"Name":"op-old","Spec":{"stack":"workbook-ns-apps"},"Status":{"phase":"Succeeded"}},` +
			`{"Name":"op-run","Spec":{"stack":"workbook-ns-apps"},"Status":{"phase":"Running"}},` +
			`{"Name":"op-other","Spec":{"stack":"other"},"Status":{"phase":"Running"}}]`,
		"/v1/rigger/operation/op-run/cancel": `{}`,
	}}
	r := &Runner{Client: api, Tree: "acme"}

	names, err := r.Cancel(context.Background(), []*Stack{testStack()})
	if err != nil || len(names) != 1 || names[0] != "op-run" {
		t.Fatalf("Cancel = %v, %v", names, err)
	}

	if api.called("PUT /v1/rigger/operation/op-other/cancel") {
		t.Error("the operation of another stack was cancelled")
	}
}
