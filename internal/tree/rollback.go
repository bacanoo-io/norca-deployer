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
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
)

// The values of limits.on_failure and limits.rollback_scope (design §7.8,
// stage D).
const (
	OnFailureRollback    = "rollback"
	OnFailureStop        = "stop"
	RollbackScopeRelease = "release"
	RollbackScopeRun     = "run"
)

// ErrRestoreFailed is a rollback that failed: the run reports it loudly
// (exit code 4), the next plan shows the live state against the tree.
var ErrRestoreFailed = errors.New("a rollback failed")

// SetAtomic writes the failure policy into the generated stacks: with
// atomic a failed release is restored by the servers (on_failure
// rollback), without it it stays as far as it got (stop). Written stacks
// are sent as they are, with their own settings.
func SetAtomic(stacks []*Stack, atomic bool) {
	for _, s := range stacks {
		if s.release == "" {
			continue
		}

		f, err := hclwritePatch(s.Files["stack.hcl"], s.release, atomic)
		if err == nil {
			s.Files["stack.hcl"] = f
		}
	}
}

// hclwritePatch sets atomic in the module block of a generated stack.hcl.
func hclwritePatch(src []byte, release string, atomic bool) ([]byte, error) {
	f, diags := hclwrite.ParseConfig(src, "stack.hcl", hcl.InitialPos)
	if diags.HasErrors() {
		return nil, diags
	}

	for _, b := range f.Body().Blocks() {
		if b.Type() == "module" && len(b.Labels()) == 1 && b.Labels()[0] == release {
			b.Body().SetAttributeValue("atomic", cty.BoolVal(atomic))
		}
	}

	return hclwrite.Format(f.Bytes()), nil
}

// appliedRelease is a release a run upgraded, and the revision it had
// before; 0 for one the run installed.
type appliedRelease struct {
	Release gitops.ReleaseRef
	Before  uint64
	Action  string
	// client and region are those of the stack the release is of.
	client gitops.APIClient
	region string
}

// revisionsOf reads the current revision of each release a stack owns.
func revisionsOf(ctx context.Context, runner *gitops.Runner, run *gitops.StackRun) (map[gitops.ReleaseRef]uint64, error) {
	st, err := runner.Status(ctx, run)
	if err != nil {
		return nil, err
	}

	out := map[gitops.ReleaseRef]uint64{}
	for _, rs := range st.Releases {
		out[rs.Revision.Release] = rs.Revision.Number
	}

	return out, nil
}

// applied are the releases an operation changed, with their revisions
// before it.
func applied(res *gitops.Result, before map[gitops.ReleaseRef]uint64, client gitops.APIClient, region string) []appliedRelease {
	var out []appliedRelease

	for _, o := range res.Releases {
		if o.Skipped || (o.Action != "install" && o.Action != "upgrade") {
			continue
		}

		out = append(out, appliedRelease{Release: o.Release, Before: before[o.Release], Action: o.Action, client: client, region: region})
	}

	return out
}

// rollbackRequest is the body of PUT /v1/release/<name>/rollback.
type rollbackRequest struct {
	Revision uint64
	Wait     bool
}

// RollbackRelease re-applies a revision of a release (0: the one before
// the deployed one) and returns the revision it made.
func RollbackRelease(ctx context.Context, client gitops.APIClient, ref gitops.ReleaseRef, region string, revision uint64) (uint64, error) {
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

// rollBack rolls the releases a run changed back to the revisions they had
// before it, newest first. A release the run installed is left installed
// and reported: removing it is a prune, which a rollback does not do.
func (r *Runner) rollBack(ctx context.Context, releases []appliedRelease) error {
	var errs []error

	for _, a := range slices.Backward(releases) {
		name := a.Release.Namespace + "/" + a.Release.Name

		if a.Before == 0 {
			r.report(gitops.PhaseApply, "the release %s was installed by this run and is left installed", name)

			continue
		}

		rev, err := RollbackRelease(ctx, a.client, a.Release, a.region, a.Before)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		r.report(gitops.PhaseApply, "rolled the release %s back to revision %d (now revision %d)", name, a.Before, rev)
	}

	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("%w: %w", ErrRestoreFailed, err)
	}

	return nil
}
