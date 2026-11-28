// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package tree

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
)

// testTimeout bounds one release test request: the servers answer when the
// test hooks ended or their own timeout passed.
const testTimeout = 30 * time.Minute

// ErrTestFailed is a release test that failed.
var ErrTestFailed = errors.New("a release test failed")

// TestResult is the result of the tests of a release.
type TestResult struct {
	Release   gitops.ReleaseRef `json:"release"`
	Revision  uint64            `json:"revision"`
	Succeeded bool              `json:"succeeded"`
	Hooks     []HookResult      `json:"hooks,omitempty"`
}

// HookResult is the result of one test hook job.
type HookResult struct {
	Job     string `json:"job"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

// failure is the text of a failed test result.
func (t *TestResult) failure() string {
	var parts []string

	for _, h := range t.Hooks {
		if h.Status != "succeeded" {
			part := h.Job + " " + h.Status
			if h.Message != "" {
				part += ": " + h.Message
			}

			parts = append(parts, part)
		}
	}

	return fmt.Sprintf("the test of the release %s/%s failed (%s)", t.Release.Namespace, t.Release.Name, strings.Join(parts, "; "))
}

// testRelease runs the test hooks of a release (PUT /v1/release/<name>/test)
// and returns their result. A release without test hooks passes.
func testRelease(ctx context.Context, client gitops.APIClient, ref gitops.ReleaseRef, region string) (*TestResult, error) {
	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	q := url.Values{"namespace": {ref.Namespace}}
	if region != "" {
		q.Set("region", region)
	}

	status, body, err := client.API(ctx, http.MethodPut, "/v1/release/"+url.PathEscape(ref.Name)+"/test?"+q.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("testing the release %s/%s: %w", ref.Namespace, ref.Name, err)
	}

	if status != http.StatusOK {
		return nil, fmt.Errorf("testing the release %s/%s: HTTP %d: %s", ref.Namespace, ref.Name, status, strings.TrimSpace(body))
	}

	res := &TestResult{Release: ref, Succeeded: true}

	if strings.TrimSpace(body) == "" || strings.TrimSpace(body) == "null" {
		return res, nil
	}

	if err := json.Unmarshal([]byte(body), res); err != nil {
		return nil, fmt.Errorf("testing the release %s/%s: %w", ref.Namespace, ref.Name, err)
	}

	res.Release = ref

	return res, nil
}

// testOutcomes runs the tests of the releases an operation installed or
// upgraded; the first failure is returned, wrapped in ErrTestFailed.
func (r *Runner) testOutcomes(ctx context.Context, client gitops.APIClient, s *Stack, res *gitops.Result) error {
	for _, o := range res.Releases {
		if o.Skipped || o.Failed || (o.Action != "install" && o.Action != "upgrade") {
			continue
		}

		tr, err := testRelease(ctx, client, o.Release, s.Region)
		if err != nil {
			return fmt.Errorf("stack %s: %w", s.Name, err)
		}

		if !tr.Succeeded {
			return fmt.Errorf("stack %s: %w: %s", s.Name, ErrTestFailed, tr.failure())
		}

		r.report(gitops.PhaseApply, "the test of the release %s/%s passed", o.Release.Namespace, o.Release.Name)
	}

	return nil
}

// report sends an event to the reporter of the runner.
func (r *Runner) report(phase, format string, args ...any) {
	if r.Report != nil {
		r.Report(gitops.Event{Phase: phase, Details: fmt.Sprintf(format, args...)})
	}
}

// Test runs the tests of every release the stacks own and returns their
// results; a failed test does not stop the others.
func (r *Runner) Test(ctx context.Context, stacks []*Stack) ([]*TestResult, error) {
	var out []*TestResult

	for _, s := range stacks {
		runner, err := r.stacks(s.Name, false)
		if err != nil {
			return out, err
		}

		st, err := runner.Status(ctx, r.run(ctx, runner.Client, s, true))
		if err != nil {
			return out, redact(err, s)
		}

		for _, rs := range st.Releases {
			tr, err := testRelease(ctx, runner.Client, rs.Revision.Release, s.Region)
			if err != nil {
				return out, fmt.Errorf("stack %s: %w", s.Name, err)
			}

			tr.Revision = rs.Revision.Number
			out = append(out, tr)
		}
	}

	return out, nil
}

// Cancel cancels the running operation of each stack, if it has one; the
// servers stop it before its next release. It returns the names of the
// operations it cancelled.
func (r *Runner) Cancel(ctx context.Context, stacks []*Stack) ([]string, error) {
	var out []string

	for _, s := range stacks {
		runner, err := r.stacks(s.Name, false)
		if err != nil {
			return out, err
		}

		name, err := runningOperation(ctx, runner.Client, s)
		if err != nil {
			return out, err
		}

		if name == "" {
			continue
		}

		q := url.Values{"namespace": {s.Namespace}}
		if s.Region != "" {
			q.Set("region", s.Region)
		}

		status, body, err := runner.Client.API(ctx, http.MethodPut, "/v1/rigger/operation/"+url.PathEscape(name)+"/cancel?"+q.Encode(), nil)
		if err != nil {
			return out, fmt.Errorf("stack %s: cancelling %s: %w", s.Name, name, err)
		}

		if status != http.StatusOK {
			return out, fmt.Errorf("stack %s: cancelling %s: HTTP %d: %s", s.Name, name, status, strings.TrimSpace(body))
		}

		out = append(out, name)
	}

	return out, nil
}

// runningOperation is the name of the running operation of a stack; "" when
// it has none.
func runningOperation(ctx context.Context, client gitops.APIClient, s *Stack) (string, error) {
	q := url.Values{"namespace": {s.Namespace}}
	if s.Region != "" {
		q.Set("region", s.Region)
	}

	var objects []operationObject
	if err := getJSON(ctx, client, "/v1/objects/rigger.norca.io/Operation?"+q.Encode(), &objects); err != nil {
		return "", fmt.Errorf("stack %s: the operations: %w", s.Name, err)
	}

	for _, o := range objects {
		if o.Spec.Stack == s.Name && o.Status.Phase == "Running" {
			return o.Name, nil
		}
	}

	return "", nil
}

// Destroy uninstalls every release of one stack through the servers'
// StackDestroy. It is never part of a plan or an apply: a person asks for
// it by name.
func (r *Runner) Destroy(ctx context.Context, s *Stack) (*gitops.Result, error) {
	runner, err := r.stacks(s.Name, false)
	if err != nil {
		return nil, err
	}

	run := r.run(ctx, runner.Client, s, false)
	run.Check = nil

	res, err := runner.Destroy(ctx, run)
	if err != nil {
		return nil, redact(err, s)
	}

	return res, nil
}
