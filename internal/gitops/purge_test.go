// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"strings"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// purgingPlan is a plan whose apply deletes a namespace with secrets in it.
func purgingPlan() fakeAnswer {
	return planOf(`{"Plan":{"releases":[{"release":{"namespace":"production","name":"site"},"action":"upgrade","module":{"name":"site"},` +
		`"changes":[{"kind":"namespace","name":"team","action":"delete","purge":"2 secret(s), 1 secret engine(s)"}]}]}}`)
}

// A run that may not delete secrets stops at such a plan, before it asks for
// the apply; one that may says so in its requests.
func TestSync_PurgeSecrets(t *testing.T) {
	f := &fakeNorca{plans: []fakeAnswer{purgingPlan()}}
	run := stackRun()
	run.Prune = true

	_, events, err := syncStack(t.Context(), f, run)
	if err == nil || !strings.Contains(err.Error(), "namespace team (2 secret(s), 1 secret engine(s))") || !strings.Contains(err.Error(), "prune_data") {
		t.Fatalf("got %v", err)
	}
	if f.count(applyCall) != 0 {
		t.Errorf("calls %v", f.called())
	}
	if all := strings.Join(details(events, PhasePlan), "\n"); !strings.Contains(all, "namespace team: delete (deletes its secrets too: 2 secret(s), 1 secret engine(s))") {
		t.Errorf("the plan does not name the secrets:\n%s", all)
	}
	for _, req := range f.requests {
		if _, ok := req.Keys["PurgeSecrets"]; ok {
			t.Errorf("%s asks for the delete of secrets", req.Path)
		}
	}

	f = &fakeNorca{plans: []fakeAnswer{purgingPlan()}, ends: []string{opSucceeded}}
	run.PurgeSecrets = true

	if res, _, err := syncStack(t.Context(), f, run); err != nil || res.Outcome != OutcomeApplied {
		t.Fatalf("got %+v, %v", res, err)
	}
	if last := f.requests[len(f.requests)-1]; string(last.Keys["PurgeSecrets"]) != "true" {
		t.Errorf("the apply sent %v", last.Keys)
	}
}

// The report of a plan with many changes is cut, but never by a namespace
// whose secrets go.
func TestReportPlan_LongPurge(t *testing.T) {
	changes := strings.Repeat(`{"kind":"variable","name":"v","action":"delete"},`, 12)
	body := strings.Replace(purgingPlan().body, `"changes":[`, `"changes":[`+changes, 1)
	f := &fakeNorca{plans: []fakeAnswer{{status: 200, body: body}}}
	run := stackRun()
	run.PlanOnly = true

	_, events, err := syncStack(t.Context(), f, run)
	if err != nil {
		t.Fatal(err)
	}

	all := strings.Join(details(events, PhasePlan), "\n")
	if !strings.Contains(all, "namespace team: delete (deletes its secrets too") || !strings.Contains(all, "; and 2 more") {
		t.Errorf("the plan hides the secrets that go:\n%s", all)
	}
}

// A release the stack no longer has stays without prune, and its namespace
// with it.
func TestSync_PurgeOfAKeptRelease(t *testing.T) {
	removed := strings.Replace(purgingPlan().body, `"upgrade"`, `"remove"`, 1)
	f := &fakeNorca{plans: []fakeAnswer{{status: 200, body: removed}}}

	if res, _, err := syncStack(t.Context(), f, stackRun()); err != nil || res.Outcome != OutcomeInSync {
		t.Fatalf("got %+v, %v", res, err)
	}
}

// prune_data of the policy counts with prune only, as the flags of a workbook.
func TestBinding_PruneData(t *testing.T) {
	for _, tt := range []struct {
		policy *config.GitOpsPolicy
		want   bool
	}{
		{policy: nil},
		{policy: &config.GitOpsPolicy{Prune: true}},
		{policy: &config.GitOpsPolicy{PruneData: true}},
		{policy: &config.GitOpsPolicy{Prune: true, PruneData: true}, want: true},
	} {
		if got := (&config.GitOpsBinding{Policy: tt.policy}).PruneData(); got != tt.want {
			t.Errorf("PruneData of %+v = %t, want %t", tt.policy, got, tt.want)
		}
	}
}
