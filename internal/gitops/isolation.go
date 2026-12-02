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
	"sync"
)

// EvaluationProcess is the evaluation mode of servers that evaluate the
// modules and stacks of Rigger in a process of their own (GET
// /v1/rigger/info of Norca, Rigger 4.6d): a stack that exhausts the memory
// or the time of that process fails its operation, not the server.
const EvaluationProcess = "process"

// infoPath is where the servers say how they evaluate stacks. Servers before
// the evaluation in a process of their own have no such path.
const infoPath = "/v1/rigger/info"

// ErrNeedsVerify refuses to send a stack that no signature vouches for to
// servers that evaluate stacks in their own process: a stack that exhausts
// its memory would end the leader, and a push would put that within reach of
// everyone who can push.
var ErrNeedsVerify = errors.New("a stack that no signature vouches for (no verify keys) is sent to apply, " +
	"or to plan unattended, only to servers that evaluate stacks in a process of their own: give the binding a verify block with public_keys")

// riggerInfo is the answer of GET /v1/rigger/info as far as a check reads it.
type riggerInfo struct {
	Version    string
	Evaluation struct {
		Mode string
	}
}

// IsolationCheck asks the servers whether they evaluate stacks in a process
// of their own before a stack that no signature vouches for is sent to them
// (StackRun.Isolation). It asks the servers of a region once and keeps the
// answer, a refusal too, for every later stack of that region: one check
// serves one run. The zero value is ready to use.
type IsolationCheck struct {
	mu      sync.Mutex
	regions map[string]error
}

// Check returns nil when the servers of the region evaluate stacks in a
// process of their own, else why not, wrapping ErrNeedsVerify. It asks with
// the client that sends the stack, in the namespace of the stack: the
// servers answer to a token that may read its releases. An empty region is
// the one of the server that is asked.
func (c *IsolationCheck) Check(ctx context.Context, client APIClient, namespace, region string) error {
	c.mu.Lock()
	err, asked := c.regions[region]
	c.mu.Unlock()

	if asked {
		return err
	}

	err = askIsolation(ctx, client, namespace, region)

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.regions == nil {
		c.regions = map[string]error{}
	}

	if first, ok := c.regions[region]; ok {
		// Another stack asked meanwhile: one answer holds for the run.
		return first
	}

	c.regions[region] = err

	return err
}

// askIsolation asks the servers of a region how they evaluate stacks.
func askIsolation(ctx context.Context, client APIClient, namespace, region string) error {
	servers := "the servers"
	if region != "" {
		servers += " of the region " + region
	}

	q := url.Values{}
	if namespace != "" {
		q.Set("namespace", namespace)
	}

	if region != "" {
		q.Set("region", region)
	}

	path := infoPath
	if len(q) > 0 {
		path += "?" + q.Encode()
	}

	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()

	status, body, err := client.API(ctx, http.MethodGet, path, nil)

	switch {
	case err != nil:
		return fmt.Errorf("%s were not asked how they evaluate stacks (GET %s: %w): %w", servers, infoPath, err, ErrNeedsVerify)
	case status == http.StatusNotFound:
		return fmt.Errorf("%s do not say how they evaluate stacks (GET %s: HTTP 404, Norca before the evaluation in a process of their own): %w",
			servers, infoPath, ErrNeedsVerify)
	case status != http.StatusOK:
		return fmt.Errorf("%s were not asked how they evaluate stacks (GET %s: %w): %w", servers, infoPath, &apiError{Status: status, Body: body}, ErrNeedsVerify)
	}

	var info riggerInfo
	if err := json.Unmarshal([]byte(body), &info); err != nil {
		return fmt.Errorf("%s were not asked how they evaluate stacks (GET %s: %w): %w", servers, infoPath, &answerError{err: err}, ErrNeedsVerify)
	}

	if info.Evaluation.Mode != EvaluationProcess {
		return fmt.Errorf("%s evaluate stacks in the mode %q, not in a process of their own (GET %s): %w",
			servers, clip(info.Evaluation.Mode, 64), infoPath, ErrNeedsVerify)
	}

	return nil
}
