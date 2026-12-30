// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// GatedRelease is a release whose apply ended at an approval gate: the
// servers recorded it as deployed, and the deployment of its job waits for an
// operator to approve or reject it (the release's Ready condition is Unknown
// with the reason AwaitingApproval).
type GatedRelease struct {
	Stack     string `json:"stack,omitempty"`
	Namespace string `json:"namespace"`
	Release   string `json:"release"`
	Revision  uint64 `json:"revision,omitempty"`
	// Deployments are the deployments of the release's jobs that wait, as
	// far as they were read.
	Deployments []WaitingDeployment `json:"deployments,omitempty"`
}

// WaitingDeployment is a deployment of a job that waits for approval.
type WaitingDeployment struct {
	Job string `json:"job"`
	ID  string `json:"id"`
}

// String names a gated release and the deployments that wait, for a log, a
// notification and the status.
func (g *GatedRelease) String() string {
	name := g.Namespace + "/" + g.Release
	if len(g.Deployments) == 0 {
		return name
	}

	ids := make([]string, 0, len(g.Deployments))
	for _, d := range g.Deployments {
		ids = append(ids, "deployment "+d.ID+" of the job "+d.Job)
	}

	return name + " (" + strings.Join(ids, ", ") + ")"
}

// gatedText names gated releases in one line.
func gatedText(gated []GatedRelease) string {
	parts := make([]string, 0, len(gated))
	for i := range gated {
		parts = append(parts, gated[i].String())
	}

	return strings.Join(parts, ", ")
}

// Waits reports whether the deployment of a release of the result waits for
// approval: the tests of such a release are not run.
func (r *Result) Waits(ref ReleaseRef) bool {
	return slices.ContainsFunc(r.Gated, func(g GatedRelease) bool { return g.Namespace == ref.Namespace && g.Release == ref.Name })
}

// The reasons of a release's Ready condition that the approval gate gives
// (the Rigger release manager of the servers).
const (
	conditionReady         = "Ready"
	readyTrue              = "True"
	readyFalse             = "False"
	reasonAwaitingApproval = "AwaitingApproval"
	reasonRejected         = "Rejected"
	reasonDeploymentFailed = "DeploymentFailed"
	// reasonSuperseded: the deployment was cancelled by a newer version of
	// the job, approved or not.
	reasonSuperseded = "Superseded"
)

// gateState is where a release stands at the approval gate.
type gateState int

const (
	// gateWaiting: the deployment waits for approval, or was approved and
	// runs (Ready Unknown, reason AwaitingApproval).
	gateWaiting gateState = iota
	// gateReady: the deployment succeeded (Ready True), or the release
	// does not wait at a gate (Ready Unknown for another reason, such as
	// NotWaited, or no Ready condition).
	gateReady
	// gateRejected: an operator rejected the deployment (Ready False,
	// reason Rejected); the job is back on its previous version.
	gateRejected
	// gateSuperseded: a newer version of the job replaced the deployment,
	// approved or not (Ready False, reason Superseded). It is handled as a
	// rejection: the commit is not applied again by itself.
	gateSuperseded
	// gateFailed: the deployment failed after the approval (Ready False for
	// another reason, DeploymentFailed).
	gateFailed
)

// releaseReadiness is a release as GET /v1/release/<name> answers it, as far
// as the approval gate goes.
type releaseReadiness struct {
	Status struct {
		Revision  uint64 `json:"revision"`
		Resources []struct {
			Type      string `json:"type"`
			Namespace string `json:"namespace"`
			Name      string `json:"name"`
			Hook      string `json:"hook"`
		} `json:"resources"`
		Conditions []struct {
			Type    string `json:"type"`
			Status  string `json:"status"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"conditions"`
	}
}

// ready is the Ready condition of the release: its status, reason and
// message; all empty when it has none.
func (rr *releaseReadiness) ready() (status, reason, message string) {
	for _, c := range rr.Status.Conditions {
		if c.Type == conditionReady {
			return c.Status, c.Reason, c.Message
		}
	}

	return "", "", ""
}

// awaitingApproval reports whether the apply of the release ended at an
// approval gate.
func (rr *releaseReadiness) awaitingApproval() bool {
	status, reason, _ := rr.ready()
	return status == "Unknown" && reason == reasonAwaitingApproval
}

// state is where the release stands at the approval gate, and for a
// rejection or a failure what its Ready condition says.
func (rr *releaseReadiness) state() (gateState, string) {
	status, reason, message := rr.ready()
	text := reason
	if message != "" {
		text += ": " + clip(message, maxMessageBytes)
	}

	switch {
	case rr.awaitingApproval():
		return gateWaiting, ""
	case status == readyFalse && reason == reasonRejected:
		return gateRejected, text
	case status == readyFalse && reason == reasonSuperseded:
		return gateSuperseded, text
	case status == readyFalse:
		return gateFailed, text
	}

	return gateReady, ""
}

// errReleaseGone is a release the servers no longer have: nothing of it
// waits.
var errReleaseGone = errors.New("the release is gone")

// readReadiness reads a release for its Ready condition.
func readReadiness(ctx context.Context, client APIClient, ref ReleaseRef, region string) (*releaseReadiness, error) {
	q := url.Values{"namespace": {ref.Namespace}}
	if region != "" {
		q.Set("region", region)
	}

	var rr releaseReadiness
	err := getAPI(ctx, client, "/v1/release/"+url.PathEscape(ref.Name)+"?"+q.Encode(), &rr)
	if e, ok := errors.AsType[*apiError](err); ok && e.Status == http.StatusNotFound {
		return nil, errReleaseGone
	}

	if StatusOf(err) == http.StatusForbidden {
		err = fmt.Errorf("the token has no right to read it: %w", err)
	}

	if err != nil {
		return nil, fmt.Errorf("the release %s/%s: %w", ref.Namespace, ref.Name, err)
	}

	return &rr, nil
}

// waitingDeployments are the deployments of the jobs of a release that wait
// (the latest deployment of each job, pending); the jobs of hooks are left
// out. A deployment that can't be read is left out too: the IDs are for the
// status, the gate itself is the release's condition.
func waitingDeployments(ctx context.Context, client APIClient, rr *releaseReadiness, ref ReleaseRef, region string) []WaitingDeployment {
	var out []WaitingDeployment

	for _, res := range rr.Status.Resources {
		if res.Type != "job" || res.Hook != "" {
			continue
		}

		ns := res.Namespace
		if ns == "" {
			ns = ref.Namespace
		}

		q := url.Values{"namespace": {ns}}
		if region != "" {
			q.Set("region", region)
		}

		var d *struct {
			ID     string
			Status string
		}
		if err := getAPI(ctx, client, "/v1/job/"+url.PathEscape(res.Name)+"/deployment?"+q.Encode(), &d); err != nil || d == nil {
			continue
		}

		if d.Status == "pending" && d.ID != "" {
			out = append(out, WaitingDeployment{Job: res.Name, ID: d.ID})
		}
	}

	return out
}

// gateReadRetry is the wait before a release that could not be read after
// its apply is read again.
const gateReadRetry = 500 * time.Millisecond

// gates are the releases an operation applied whose deployments wait for
// approval. A release that can't be read is read once more; when it still
// can't be read it is taken as waiting, without deployments, never as not
// gated: its commit must not become the good one while its deployment may
// wait. The approval check reads it again and settles it.
func (s *stackSync) gates(ctx context.Context, releases []ReleaseOutcome) []GatedRelease {
	var out []GatedRelease

	for _, o := range releases {
		if o.Skipped || o.Failed || o.Action == actionUnchanged || o.Action == actionDisabled || o.Action == actionRemove {
			continue
		}

		g := GatedRelease{Stack: s.stack, Namespace: o.Release.Namespace, Release: o.Release.Name, Revision: o.Revision}

		rr, err := readReadiness(ctx, s.runner.Client, o.Release, s.run.Region)
		if err != nil && !errors.Is(err, errReleaseGone) && sleep(ctx, gateReadRetry) == nil {
			rr, err = readReadiness(ctx, s.runner.Client, o.Release, s.run.Region)
		}

		switch {
		case errors.Is(err, errReleaseGone):
			continue
		case err != nil:
			s.report(PhaseApply, "warning: whether the deployment of the release %s/%s waits for approval was not read: %v; "+
				"it is taken as waiting until the approval check reads it", o.Release.Namespace, o.Release.Name, err)
			out = append(out, g)

			continue
		case !rr.awaitingApproval():
			continue
		}

		g.Deployments = waitingDeployments(ctx, s.runner.Client, rr, o.Release, s.run.Region)
		s.report(PhaseApply, "the release %s waits for approval: approve it with norca deployment run, reject it with norca deployment fail", g.String())
		out = append(out, g)
	}

	return out
}

// mergeGated adds the gated releases of an earlier run that still wait
// (before, as the approval check left them right before the run) to those of
// the run that just ended: a run of the same commit plans them in sync and
// applies nothing, but their deployments still wait.
func mergeGated(gated, before []GatedRelease) []GatedRelease {
	out := slices.Clone(gated)

	for _, g := range before {
		if !slices.ContainsFunc(out, func(o GatedRelease) bool { return o.Namespace == g.Namespace && o.Release == g.Release }) {
			out = append(out, g)
		}
	}

	return out
}
