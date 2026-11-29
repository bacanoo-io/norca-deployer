// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"errors"
	"strings"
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
