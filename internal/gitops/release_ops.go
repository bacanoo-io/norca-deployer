// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// testTimeout bounds one release test request: the servers answer when the
// test hooks ended or their own timeout passed.
const testTimeout = 30 * time.Minute

// ErrTestFailed is a release test that failed.
var ErrTestFailed = errors.New("a release test failed")

// TestResult is the result of the tests of a release.
type TestResult struct {
	Release   ReleaseRef   `json:"release"`
	Revision  uint64       `json:"revision"`
	Succeeded bool         `json:"succeeded"`
	Hooks     []HookResult `json:"hooks,omitempty"`
}

// HookResult is the result of one test hook job.
type HookResult struct {
	Job     string `json:"job"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

// Failure is the text of a failed test result.
func (t *TestResult) Failure() string {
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

// TestRelease runs the test hooks of a release (PUT /v1/release/<name>/test)
// and returns their result. A release without test hooks passes.
func TestRelease(ctx context.Context, client APIClient, ref ReleaseRef, region string) (*TestResult, error) {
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

// rollbackRequest is the body of PUT /v1/release/<name>/rollback.
type rollbackRequest struct {
	Revision uint64
	Wait     bool
}

// RollbackRelease re-applies a revision of a release (0: the one before
// the deployed one) and returns the revision it made.
func RollbackRelease(ctx context.Context, client APIClient, ref ReleaseRef, region string, revision uint64) (uint64, error) {
	body, err := json.Marshal(rollbackRequest{Revision: revision, Wait: true})
	if err != nil {
		return 0, err
	}

	q := url.Values{"namespace": {ref.Namespace}}
	if region != "" {
		q.Set("region", region)
	}

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	status, answer, err := client.API(ctx, http.MethodPut, "/v1/release/"+url.PathEscape(ref.Name)+"/rollback?"+q.Encode(), body)
	if err != nil {
		return 0, fmt.Errorf("rolling the release %s/%s back: %w", ref.Namespace, ref.Name, err)
	}

	if status != http.StatusOK {
		return 0, fmt.Errorf("rolling the release %s/%s back: HTTP %d: %s", ref.Namespace, ref.Name, status, strings.TrimSpace(answer))
	}

	var out struct{ Revision uint64 }
	if err := json.Unmarshal([]byte(answer), &out); err != nil {
		return 0, fmt.Errorf("rolling the release %s/%s back: %w", ref.Namespace, ref.Name, err)
	}

	return out.Revision, nil
}
