// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
)

// testOutcomes runs the tests of the releases an operation installed or
// upgraded; the first failure is returned, wrapped in gitops.ErrTestFailed.
func (r *Runner) testOutcomes(ctx context.Context, client gitops.APIClient, s *Stack, res *gitops.Result) error {
	for _, o := range res.Releases {
		if o.Skipped || o.Failed || (o.Action != "install" && o.Action != "upgrade") {
			continue
		}

		if res.Waits(o.Release) {
			// The new version does not run before the approval.
			r.report(gitops.PhaseApply, "the release %s/%s is not tested: its deployment waits for approval", o.Release.Namespace, o.Release.Name)

			continue
		}

		tr, err := gitops.TestRelease(ctx, client, o.Release, s.Region)
		if err != nil {
			return fmt.Errorf("stack %s: %w", s.Name, err)
		}

		if !tr.Succeeded {
			return fmt.Errorf("stack %s: %w: %s", s.Name, gitops.ErrTestFailed, tr.Failure())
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
func (r *Runner) Test(ctx context.Context, stacks []*Stack) ([]*gitops.TestResult, error) {
	var out []*gitops.TestResult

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
			tr, err := gitops.TestRelease(ctx, runner.Client, rs.Revision.Release, s.Region)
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
