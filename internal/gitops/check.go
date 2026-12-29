// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"

	rigger "github.com/bacanoo-io/norca/rigger"
)

// A run sends only the stacks that changed. Before it uploads any, it asks
// the servers in one check (POST /v1/rigger/stack/check of Norca) which of
// its stacks differ from what they applied last in full: the digest of the
// package, the hash of the values, how the servers evaluate stacks, and what
// that apply put in place. A stack they answer unchanged is not sent: an
// upload of the same content would find every release unchanged. Nothing is
// rendered for a check.

// The answers of the servers' check of a stack (api.RiggerCheckUnchanged,
// api.RiggerCheckSend of Norca).
const (
	checkUnchanged = "unchanged"
	checkSend      = "send"
)

// The reasons the servers give a stack to send (api.RiggerCheckReasonNew, ...
// of Norca).
const (
	checkReasonNew     = "new"
	checkReasonPackage = "package"
	checkReasonValues  = "values"
	checkReasonServers = "servers"
	checkReasonFailed  = "failed"
	checkReasonMissing = "missing"
)

// stackCheckMax is the most stacks one check holds (api.RiggerStackCheckMax
// of Norca); a run of more sends several.
const stackCheckMax = 1000

// stackCheckPath is the check of the servers.
const stackCheckPath = "/v1/rigger/stack/check"

// checkDefaultNamespace is the namespace the servers answer for a stack of
// a check that names none: that of the request, which names none either.
const checkDefaultNamespace = "default"

// checkUnavailable is the warning of a run whose servers have no check: an
// HTTP 404, as servers before it answer.
const checkUnavailable = "the servers cannot check stacks; every stack is sent"

// NotSent is how a plan shows a stack the check found unchanged.
const NotSent = "unchanged (not sent)"

// StackCheck is what the servers' check said of a stack of a run.
type StackCheck struct {
	// Stack is the name of the stack, as its package records it.
	Stack string
	// Unchanged: the servers applied the stack last, in full, as it is now;
	// it is not sent.
	Unchanged bool
	// Reason is why the servers want the stack sent (checkReasonNew, ...):
	// empty when they gave none (a stack the token may not plan), or when
	// the run did not ask them (servers without the check).
	Reason string
}

// SendReason is why a stack is sent, in words; "" for one unchanged, and for
// one sent without a reason.
func (c StackCheck) SendReason() string {
	if c.Unchanged {
		return ""
	}

	return checkReasonText(c.Reason)
}

// IsNew says that the servers have no record of an apply of the stack.
func (c StackCheck) IsNew() bool { return c.Reason == checkReasonNew }

// CheckStack asks the servers whether a stack changed since they applied it last.
// They compare digests with their state and store nothing, and get no value of a
// variable. In contrast to CheckStacks a check that fails is an error.
func (r *Runner) CheckStack(ctx context.Context, run *StackRun) (StackCheck, error) {
	s, err := r.newSync(ctx, run)
	if err != nil {
		return StackCheck{}, err
	}
	entry, err := s.checkEntry(ctx)
	if err != nil {
		return StackCheck{}, err
	}
	if entry.sent {
		return StackCheck{}, s.errorf("a published stack has no package to compare")
	}
	answers, err := postCheck(ctx, entry.client, entry.region, []stackCheck{entry.check})
	if err != nil {
		return StackCheck{}, s.errorf("the check of the stack: %w", err)
	}
	return answers[0], nil
}

// checkReasonText is a reason of the servers' check in words; "" for none.
func checkReasonText(reason string) string {
	switch reason {
	case "":
		return ""
	case checkReasonNew:
		return "the servers have no record of an apply of it"
	case checkReasonPackage:
		return "its package changed since its last apply"
	case checkReasonValues:
		return "its values changed since its last apply"
	case checkReasonServers:
		return "the servers evaluate stacks otherwise since its last apply"
	case checkReasonFailed:
		return "its last apply did not do all it planned (it failed, still runs, or kept a release to remove without prune)"
	case checkReasonMissing:
		return "something its last apply put in place is gone or changed"
	}

	return "the servers' reason " + clip(reason, 64)
}

// CheckEntry is a stack of a run as the servers' check takes it, and the
// client and region it is asked with.
type CheckEntry struct {
	client APIClient
	region string
	// sent: the stack has no package (a published stack), and is always
	// sent; it is not asked about.
	sent  bool
	check stackCheck
}

// stackCheck is a stack of the body of a check (api.RiggerStackCheck of
// Norca).
type stackCheck struct {
	Namespace     string
	Stack         string
	PackageDigest string
	ValuesHash    string
}

// stackCheckResult is the answer for a stack (api.RiggerStackCheckResult).
type stackCheckResult struct {
	Namespace string
	Stack     string
	Answer    string
	Reason    string
}

// CheckEntry packs the stack of run as its plan sends it and returns what
// the check of the servers takes of it: its namespace and name, the digest
// of its package and the hash of its values. A run with an isolation check
// asks the servers first, as a plan does. The check goes with the client of
// r, which needs what the plan of the stack needs.
func (r *Runner) CheckEntry(ctx context.Context, run *StackRun) (*CheckEntry, error) {
	s, err := r.newSync(ctx, run)
	if err != nil {
		return nil, err
	}

	return s.checkEntry(ctx)
}

// checkEntry is the check of the stack of s.
func (s *stackSync) checkEntry(ctx context.Context) (*CheckEntry, error) {
	e := &CheckEntry{client: s.runner.Client, region: s.run.Region}
	if s.archive == nil {
		e.sent = true

		return e, nil
	}

	namespace := s.run.Namespace

	if s.name == "" || namespace == "" || e.region == "" {
		// A stack packed before the run (StackRun.Package) has its name in
		// its manifest; a run that names no namespace or region sends the
		// stack to those of its rigger block, as the servers load it.
		stack, err := LoadPackage(ctx, s.archive)
		if err != nil {
			return nil, s.errorf("%w", err)
		}

		s.name = cmp.Or(s.name, stack.Name())
		namespace = cmp.Or(namespace, stack.Namespace())
		e.region = cmp.Or(e.region, stack.NamedRegion())
	}

	values, err := bodyValuesHash(s.body)
	if err != nil {
		return nil, s.errorf("the values of the check: %w", err)
	}

	e.check = stackCheck{Namespace: namespace, Stack: s.name, PackageDigest: rigger.PackageDigest(s.archive), ValuesHash: values}

	return e, nil
}

// CheckStacks asks the servers which of the stacks of entries changed since
// they applied them last, and returns their answers in the order of
// entries. The stacks that share a client and a region go in one check of
// at most stackCheckMax stacks; a larger run sends several. Servers without
// the check (HTTP 404) have every stack sent, with one warning; a check that
// fails otherwise has the stacks not yet answered sent, with a warning: a
// stack sent that did not change is applied unchanged. Only the end of ctx
// is an error.
func CheckStacks(ctx context.Context, entries []*CheckEntry, report func(Event)) ([]StackCheck, error) {
	out := make([]StackCheck, len(entries))
	for i, e := range entries {
		out[i] = StackCheck{Stack: e.check.Stack}
	}

	for _, g := range checkGroups(entries) {
		for chunk := range slices.Chunk(g.indexes, stackCheckMax) {
			stacks := make([]stackCheck, len(chunk))
			for j, i := range chunk {
				stacks[j] = entries[i].check
			}

			results, err := postCheck(ctx, g.client, g.region, stacks)
			if err != nil {
				if ctx.Err() != nil {
					return nil, fmt.Errorf("the check of the stacks: %w", err)
				}

				warn := checkUnavailable
				if e, ok := errors.AsType[*apiError](err); !ok || e.Status != http.StatusNotFound {
					warn = fmt.Sprintf("the check of the stacks failed (%v); every stack not yet checked is sent", err)
				}

				if report != nil {
					report(Event{Phase: PhaseCheck, Details: "warning: " + warn})
				}

				return out, nil
			}

			for j, i := range chunk {
				out[i] = results[j]
			}
		}
	}

	return out, nil
}

// checkGroup are the entries asked together: their client and region.
type checkGroup struct {
	client  APIClient
	region  string
	indexes []int
}

// checkGroups are the entries that are asked about, grouped by their client
// and region in the order they first come.
func checkGroups(entries []*CheckEntry) []*checkGroup {
	var groups []*checkGroup

	for i, e := range entries {
		if e.sent {
			continue
		}

		at := slices.IndexFunc(groups, func(g *checkGroup) bool { return g.region == e.region && sameClient(g.client, e.client) })
		if at < 0 {
			groups = append(groups, &checkGroup{client: e.client, region: e.region})
			at = len(groups) - 1
		}

		groups[at].indexes = append(groups[at].indexes, i)
	}

	return groups
}

// sameClient reports whether two clients send with the same token to the
// same servers. The clients of a workbook's stacks are copies of one client
// with the stack's token (scoped tokens), made for each stack.
func sameClient(a, b APIClient) bool {
	ha, aok := a.(*HTTPClient)
	hb, bok := b.(*HTTPClient)

	if aok || bok {
		return aok && bok && (ha == hb || (ha.BaseURL == hb.BaseURL && ha.Token == hb.Token && ha.HTTP == hb.HTTP && ha.cert == hb.cert))
	}

	t := reflect.TypeOf(a)

	return t != nil && t == reflect.TypeOf(b) && t.Comparable() && a == b
}

// postCheck sends one check of stacks and returns the answers in their
// order.
func postCheck(ctx context.Context, client APIClient, region string, stacks []stackCheck) ([]StackCheck, error) {
	body, err := json.Marshal(struct{ Stacks []stackCheck }{stacks})
	if err != nil {
		return nil, err
	}

	path := stackCheckPath
	if region != "" {
		path += "?" + url.Values{"region": {region}}.Encode()
	}

	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()

	status, answer, err := client.API(ctx, http.MethodPost, path, body)
	if err != nil {
		return nil, err
	}

	if status != http.StatusOK {
		return nil, &apiError{Status: status, Body: answer}
	}

	var resp struct{ Results []stackCheckResult }
	if err := json.Unmarshal([]byte(answer), &resp); err != nil {
		return nil, &answerError{err: err}
	}

	if len(resp.Results) != len(stacks) {
		return nil, &answerError{err: fmt.Errorf("%d answers to a check of %d stacks", len(resp.Results), len(stacks))}
	}

	out := make([]StackCheck, len(stacks))

	for i, asked := range stacks {
		res := resp.Results[i]
		out[i] = StackCheck{Stack: asked.Stack}

		switch {
		case res.Stack != asked.Stack || res.Namespace != cmp.Or(asked.Namespace, checkDefaultNamespace):
			// An answer of another stack, or of the same name in another
			// namespace, tells nothing of this one: sent.
		case res.Answer == checkUnchanged:
			out[i].Unchanged = true
		default:
			out[i].Reason = res.Reason
		}
	}

	return out, nil
}

// bodyValuesHash is the hash of the values of the body of a stack request,
// as the servers read them from it (valuesHash).
func bodyValuesHash(body []byte) (string, error) {
	var req struct {
		Values     string
		ValuesJSON json.RawMessage
	}

	if err := json.Unmarshal(body, &req); err != nil {
		return "", err
	}

	return valuesHash(req.Values, req.ValuesJSON), nil
}

// valuesHash is the hash the servers record of the values of an apply and
// compare in a check: "sha256:" and the hexadecimal SHA-256 of the values
// file (values, HCL), or when it is empty of valuesJSON compacted; of
// nothing without values. It is api.RiggerValuesHash of Norca, which this
// program does not link (the API module of Norca brings modules of its own);
// a test keeps the two the same.
func valuesHash(values string, valuesJSON json.RawMessage) string {
	var data []byte

	switch {
	case values != "":
		data = append([]byte("hcl\n"), values...)
	case len(valuesJSON) > 0:
		var buf bytes.Buffer
		if err := json.Compact(&buf, valuesJSON); err != nil {
			// Not JSON: the servers refuse the values of the apply anyway.
			buf.Reset()
			buf.Write(valuesJSON)
		}

		data = append([]byte("json\n"), buf.Bytes()...)
	}

	sum := sha256.Sum256(data)

	return "sha256:" + hex.EncodeToString(sum[:])
}
