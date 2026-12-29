// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	rigger "github.com/bacanoo-io/norca/rigger"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// A stack the servers' check answers unchanged is neither planned nor
// sent: the run is in sync, and says that the stack was not sent.
func TestSync_SkipsUnchanged(t *testing.T) {
	f := &fakeNorca{checkAnswers: map[string]string{"demo": checkUnchanged}}

	res, events, err := syncStack(t.Context(), f, stackRun())
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != OutcomeInSync || !res.Unchanged || res.Stack != "demo" || res.Commit != sha {
		t.Errorf("result %+v", res)
	}
	if calls := f.called(); len(calls) != 1 || calls[0] != checkCall+"?region=eu" {
		t.Errorf("calls %v", calls)
	}
	if !hasLine(details(events, PhasePlan), "the stack demo is "+NotSent) {
		t.Errorf("events %+v", events)
	}
	if got := res.String(); !strings.Contains(got, NotSent) {
		t.Errorf("result line %q", got)
	}

	// What the check asked: the stack as its plan would send it.
	checks := f.checked()
	if len(checks) != 1 || len(checks[0]) != 1 {
		t.Fatalf("checks %+v", checks)
	}
	c := checks[0][0]
	if c.Namespace != "production" || c.Stack != "demo" || !strings.HasPrefix(c.PackageDigest, "sha256:") || !strings.HasPrefix(c.ValuesHash, "sha256:") {
		t.Errorf("check %+v", c)
	}
	archive, _, err := (&Packer{}).PackIn(t.Context(), stackRun().Files, "")
	if err != nil {
		t.Fatal(err)
	}
	if c.PackageDigest != rigger.PackageDigest(archive) {
		t.Errorf("package digest %s, want %s", c.PackageDigest, rigger.PackageDigest(archive))
	}
	if want := api.RiggerValuesHash("", json.RawMessage(`{"replicas":3}`)); c.ValuesHash != want {
		t.Errorf("values hash %s, want %s", c.ValuesHash, want)
	}
}

// A stack the check has sent for a reason is planned and applied as
// before; the reason is in the result and, unless the stack is new, in an
// event. A release kept without prune leaves the stack in sync, not failed.
func TestSync_SendReason(t *testing.T) {
	f := &fakeNorca{
		checkAnswers: map[string]string{"demo": checkReasonFailed},
		plans:        []fakeAnswer{planOf("", fakeRelease{name: "cache", action: "unchanged"}, fakeRelease{name: "old", action: "remove"})},
	}

	res, events, err := syncStack(t.Context(), f, stackRun())
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != OutcomeInSync || res.Unchanged || res.SendReason != checkReasonText(checkReasonFailed) {
		t.Errorf("result %+v", res)
	}
	if f.count(applyCall) != 0 {
		t.Errorf("calls %v", f.called())
	}
	if !hasLine(details(events, PhasePlan), "the stack demo is sent: its last apply did not do all it planned") {
		t.Errorf("events %+v", events)
	}
}

// --full, and a binding whose policy says full, send the stack without a
// check.
func TestRun_Full(t *testing.T) {
	srv := newTarballServer(t)

	for name, tc := range map[string]struct {
		full   bool
		policy bool
	}{
		"the flag":   {full: true},
		"the policy": {policy: true},
	} {
		t.Run(name, func(t *testing.T) {
			b := &config.GitOpsBinding{Name: "b", Namespace: "production", Region: "eu",
				Policy:  &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly, Full: tc.policy},
				Forgejo: &config.RepoConfig{URL: srv + "/o/r.git"}}
			f := &fakeNorca{checkAnswers: map[string]string{"demo": checkUnchanged}}

			res, err := (&Runner{Client: f, Full: tc.full}).Run(t.Context(), b, FetchOptionsFor(b), nil)
			if err != nil {
				t.Fatal(err)
			}
			if f.count(checkCall) != 0 || f.count(planCall) != 1 || res.Unchanged {
				t.Errorf("result %+v, calls %v", res, f.called())
			}
		})
	}

	// Without either the check answers first, and the unchanged stack is
	// not planned.
	b := &config.GitOpsBinding{Name: "b", Namespace: "production", Region: "eu",
		Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly}, Forgejo: &config.RepoConfig{URL: srv + "/o/r.git"}}
	f := &fakeNorca{checkAnswers: map[string]string{"demo": checkUnchanged}}

	res, err := (&Runner{Client: f}).Run(t.Context(), b, FetchOptionsFor(b), nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.count(checkCall) != 1 || f.count(planCall) != 0 || !res.Unchanged || res.Outcome != OutcomeInSync {
		t.Errorf("result %+v, calls %v", res, f.called())
	}
}

// Servers without the check (an HTTP 404) have every stack sent, with one
// warning for the run.
func TestRun_CheckUnavailable(t *testing.T) {
	srv := newTarballServer(t)
	b := &config.GitOpsBinding{Name: "b", Namespace: "production", Region: "eu",
		Forgejo: &config.RepoConfig{URL: srv + "/o/r.git"}}
	f := &fakeNorca{checkStatus: http.StatusNotFound}

	var events []Event

	r := &Runner{Client: f, Report: func(e Event) { events = append(events, e) }}
	res, err := r.Run(t.Context(), b, FetchOptionsFor(b), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != OutcomeApplied || f.count(applyCall) != 1 {
		t.Errorf("result %+v, calls %v", res, f.called())
	}
	if warnings := details(events, PhaseCheck); len(warnings) != 1 || warnings[0] != "warning: "+checkUnavailable {
		t.Errorf("warnings %q", warnings)
	}
}

// A check that fails otherwise has the stacks sent too, with a warning
// that names the failure; the end of the run is an error.
func TestCheckStacks_FailsOpen(t *testing.T) {
	f := &fakeNorca{checkStatus: http.StatusInternalServerError}
	entries := checkEntries(f, 3)

	var events []Event

	checks, err := CheckStacks(t.Context(), entries, func(e Event) { events = append(events, e) })
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range checks {
		if c.Unchanged || c.Reason != "" || c.Stack != fmt.Sprintf("s%d", i) {
			t.Errorf("check %d: %+v", i, c)
		}
	}
	if warnings := details(events, PhaseCheck); len(warnings) != 1 || !strings.Contains(warnings[0], "the check of the stacks failed") {
		t.Errorf("warnings %q", warnings)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := CheckStacks(ctx, checkEntries(&fakeNorca{}, 1), nil); err == nil {
		t.Error("a check after the end of the run: no error")
	}
}

// A run of more stacks than one check holds sends several: 2500 stacks are
// three checks of 1000, 1000 and 500, the answers in the order of the
// stacks.
func TestRun_CheckBatches(t *testing.T) {
	f := &fakeNorca{checkAnswers: map[string]string{"s1": checkUnchanged, "s2499": checkReasonPackage}}
	entries := checkEntries(f, 2500)

	checks, err := CheckStacks(t.Context(), entries, nil)
	if err != nil {
		t.Fatal(err)
	}

	got := f.checked()
	if len(got) != 3 || len(got[0]) != stackCheckMax || len(got[1]) != stackCheckMax || len(got[2]) != 500 {
		t.Fatalf("%d checks", len(got))
	}
	if got[2][499].Stack != "s2499" || f.count(checkCall+"?region=eu") != 3 {
		t.Errorf("checks %v", f.called())
	}
	if len(checks) != 2500 || !checks[1].Unchanged || checks[0].Unchanged || checks[2499].Reason != checkReasonPackage || checks[2].Reason != checkReasonNew {
		t.Errorf("answers %+v %+v %+v", checks[0], checks[1], checks[2499])
	}
}

// The stacks of other clients and regions go in checks of their own; a
// published stack is not asked about and is sent.
func TestCheckStacks_Groups(t *testing.T) {
	a, b := &fakeNorca{checkAnswers: map[string]string{"s0": checkUnchanged}}, &fakeNorca{checkAnswers: map[string]string{"s1": checkUnchanged}}
	entries := []*CheckEntry{
		{client: a, region: "eu", check: stackCheck{Stack: "s0"}},
		{client: b, region: "eu", check: stackCheck{Stack: "s1"}},
		{client: a, region: "us", check: stackCheck{Stack: "s2"}},
		{client: a, region: "eu", sent: true},
		{client: a, region: "eu", check: stackCheck{Stack: "s4"}},
	}

	checks, err := CheckStacks(t.Context(), entries, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !checks[0].Unchanged || !checks[1].Unchanged || checks[2].Unchanged || checks[3].Unchanged || checks[4].Unchanged {
		t.Errorf("answers %+v", checks)
	}
	if got := a.called(); len(got) != 2 || got[0] != checkCall+"?region=eu" || got[1] != checkCall+"?region=us" {
		t.Errorf("calls of a %v", got)
	}
	if got := a.checked(); len(got[0]) != 2 || got[0][1].Stack != "s4" {
		t.Errorf("checks of a %+v", got)
	}

	// Two copies of one HTTP client with the same token are one client;
	// another token is another.
	h := &HTTPClient{BaseURL: "https://norca:4646", Token: "t"}
	if c := *h; !sameClient(h, &c) {
		t.Error("a copy is another client")
	}
	if !sameClient(a, a) || sameClient(a, b) || sameClient(h, &HTTPClient{BaseURL: h.BaseURL, Token: "u"}) || sameClient(h, a) {
		t.Error("other clients are the same")
	}
}

// The hash of the values is the one the servers record of an apply
// (api.RiggerValuesHash), for the body a plan sends.
func TestValuesHash_IsTheServers(t *testing.T) {
	for name, values := range map[string]map[string]any{
		"none":    nil,
		"simple":  {"replicas": 3},
		"html":    {"banner": "<b>a & b</b>", "url": "https://x?a=1&b=2"},
		"unicode": {"name": "árvíztűrő ☃", "list": []any{1.5, "x", true, nil}},
		"nested":  {"z": map[string]any{"b": 1, "a": []any{map[string]any{"k": "v"}}}, "a": 1e21},
	} {
		t.Run(name, func(t *testing.T) {
			run := stackRun()
			run.Values = values

			s, err := (&Runner{Client: &fakeNorca{}}).newSync(t.Context(), run)
			if err != nil {
				t.Fatal(err)
			}

			got, err := bodyValuesHash(s.body)
			if err != nil {
				t.Fatal(err)
			}

			// The servers decode the body into their request and hash it.
			var req struct {
				Values     string
				ValuesJSON json.RawMessage `json:",omitempty"`
			}
			if err := json.Unmarshal(s.body, &req); err != nil {
				t.Fatal(err)
			}
			if want := api.RiggerValuesHash(req.Values, req.ValuesJSON); got != want {
				t.Errorf("hash %s, want %s", got, want)
			}
		})
	}

	for _, tc := range []struct{ values, json string }{
		{"replicas = 3\n", ""},
		{"", `{ "a" : [1, 2] }`},
		{"", `not json`},
		{"x = 1", `{"a":1}`},
	} {
		if got, want := valuesHash(tc.values, json.RawMessage(tc.json)), api.RiggerValuesHash(tc.values, json.RawMessage(tc.json)); got != want {
			t.Errorf("valuesHash(%q, %q) = %s, want %s", tc.values, tc.json, got, want)
		}
	}
}

// checkClient answers every check with answer, and keeps the body it got.
type checkClient struct {
	answer string
	body   []byte
}

func (c *checkClient) API(_ context.Context, method, path string, body []byte) (int, string, error) {
	if method != http.MethodPost || !strings.HasPrefix(path, stackCheckPath) {
		return http.StatusNotFound, "not in the fake: " + path, nil
	}
	c.body = body
	return http.StatusOK, c.answer, nil
}

// An answer counts for the stack of its name in its namespace only: an
// answer of the same name in another namespace, or out of order, has the
// stack sent. A stack that names no namespace is answered for the default
// one, as the servers do.
func TestCheckStacks_AnswerOfAnotherNamespace(t *testing.T) {
	answer := func(results ...api.RiggerStackCheckResult) string {
		out, err := json.Marshal(struct{ Results []api.RiggerStackCheckResult }{results})
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	entries := func(c APIClient, namespaces ...string) []*CheckEntry {
		out := make([]*CheckEntry, len(namespaces))
		for i, ns := range namespaces {
			out[i] = &CheckEntry{client: c, region: "eu", check: stackCheck{Namespace: ns, Stack: "web"}}
		}
		return out
	}

	swapped := &checkClient{answer: answer(
		api.RiggerStackCheckResult{Namespace: "b", Stack: "web", Answer: api.RiggerCheckUnchanged},
		api.RiggerStackCheckResult{Namespace: "a", Stack: "web", Answer: api.RiggerCheckSend, Reason: api.RiggerCheckReasonPackage},
	)}
	checks, err := CheckStacks(t.Context(), entries(swapped, "a", "b"), nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range checks {
		if c.Unchanged || c.Reason != "" {
			t.Errorf("stack %d took the answer of another namespace: %+v", i, c)
		}
	}

	defaulted := &checkClient{answer: answer(api.RiggerStackCheckResult{Namespace: "default", Stack: "web", Answer: api.RiggerCheckUnchanged})}
	if checks, err := CheckStacks(t.Context(), entries(defaulted, ""), nil); err != nil || !checks[0].Unchanged {
		t.Errorf("a stack without a namespace answered for the default one: %+v, %v", checks, err)
	}
}

// The check speaks the wire format of the API of Norca: the body is that of
// its request type for the same stacks, an answer of its result type reads
// as it means, and the answers, the reasons and the most stacks of one
// check are its constants.
func TestCheckWire_IsTheAPIs(t *testing.T) {
	stacks := []stackCheck{
		{Namespace: "production", Stack: "web", PackageDigest: "sha256:aa", ValuesHash: "sha256:bb"},
		{Stack: "db", PackageDigest: "sha256:cc", ValuesHash: "sha256:dd"},
	}
	want := make([]api.RiggerStackCheck, len(stacks))
	for i, s := range stacks {
		want[i] = api.RiggerStackCheck{Namespace: s.Namespace, Stack: s.Stack, PackageDigest: s.PackageDigest, ValuesHash: s.ValuesHash}
	}
	wantBody, err := json.Marshal(struct{ Stacks []api.RiggerStackCheck }{want})
	if err != nil {
		t.Fatal(err)
	}

	answer, err := json.Marshal(struct{ Results []api.RiggerStackCheckResult }{[]api.RiggerStackCheckResult{
		{Namespace: "production", Stack: "web", Answer: api.RiggerCheckUnchanged},
		{Namespace: "default", Stack: "db", Answer: api.RiggerCheckSend, Reason: api.RiggerCheckReasonMissing},
	}})
	if err != nil {
		t.Fatal(err)
	}

	c := &checkClient{answer: string(answer)}
	got, err := postCheck(t.Context(), c, "eu", stacks)
	if err != nil {
		t.Fatal(err)
	}
	if string(c.body) != string(wantBody) {
		t.Errorf("body\n%s\nwant that of the API\n%s", c.body, wantBody)
	}
	if !got[0].Unchanged || got[1].Unchanged || got[1].Reason != api.RiggerCheckReasonMissing {
		t.Errorf("the answer of the API read as %+v", got)
	}

	// The result type decodes field by field into the deployer's.
	var res stackCheckResult
	if err := json.Unmarshal([]byte(`{"Namespace":"n","Stack":"s","Answer":"send","Reason":"values"}`), &res); err != nil ||
		res != (stackCheckResult{Namespace: "n", Stack: "s", Answer: api.RiggerCheckSend, Reason: api.RiggerCheckReasonValues}) {
		t.Errorf("decoded %+v, %v", res, err)
	}

	for name, pair := range map[string][2]any{
		"unchanged":  {checkUnchanged, api.RiggerCheckUnchanged},
		"send":       {checkSend, api.RiggerCheckSend},
		"new":        {checkReasonNew, api.RiggerCheckReasonNew},
		"package":    {checkReasonPackage, api.RiggerCheckReasonPackage},
		"values":     {checkReasonValues, api.RiggerCheckReasonValues},
		"servers":    {checkReasonServers, api.RiggerCheckReasonServers},
		"failed":     {checkReasonFailed, api.RiggerCheckReasonFailed},
		"missing":    {checkReasonMissing, api.RiggerCheckReasonMissing},
		"max stacks": {stackCheckMax, api.RiggerStackCheckMax},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s: %v, the API's %v", name, pair[0], pair[1])
		}
	}
}

// checkEntries are n stacks s0, s1, ... of the region eu, asked with f.
func checkEntries(f *fakeNorca, n int) []*CheckEntry {
	out := make([]*CheckEntry, n)
	for i := range out {
		out[i] = &CheckEntry{client: f, region: "eu", check: stackCheck{Namespace: "production", Stack: fmt.Sprintf("s%d", i), PackageDigest: "sha256:00", ValuesHash: "sha256:00"}}
	}
	return out
}

// CheckStack only asks: it sends nothing to be planned, and says when the servers
// do not answer it.
func TestCheckStack(t *testing.T) {
	for _, tt := range []struct {
		name      string
		f         *fakeNorca
		unchanged bool
		isNew     bool
		reason    string
		status    int
	}{
		{"unchanged", &fakeNorca{checkAnswers: map[string]string{"demo": checkUnchanged}}, true, false, "", 0},
		{"new", &fakeNorca{checkAnswers: map[string]string{"demo": checkReasonNew}}, false, true, checkReasonText(checkReasonNew), 0},
		{"the values", &fakeNorca{checkAnswers: map[string]string{"demo": checkReasonValues}}, false, false, checkReasonText(checkReasonValues), 0},
		{"refused", &fakeNorca{refuse: http.StatusForbidden}, false, false, "", http.StatusForbidden},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, err := (&Runner{Client: tt.f}).CheckStack(t.Context(), stackRun())
			if (err != nil) != (tt.status != 0) || StatusOf(err) != tt.status {
				t.Fatalf("error %v, status %d", err, StatusOf(err))
			}
			if c.Unchanged != tt.unchanged || c.IsNew() != tt.isNew || c.SendReason() != tt.reason {
				t.Errorf("got %+v", c)
			}
			if calls := tt.f.called(); len(calls) != 1 || calls[0] != checkCall+"?region=eu" {
				t.Errorf("calls %v", calls)
			}
		})
	}
}
