// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"errors"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
)

// An apply of a saved plan that was interrupted is finished with the same
// plan: what it applied plans unchanged now, or with fewer changes, which
// does no more than was approved (doc/errors.md 8.9). A change the saved
// plan did not have is still stale.
func TestRunner_CheckApprovedAfterAnInterruptedApply(t *testing.T) {
	t.Parallel()

	s := testStack()
	saved := planWith("upgrade",
		gitops.ResourceChange{Kind: "job", Name: "api", Action: "update"},
		gitops.ResourceChange{Kind: "job", Name: "web", Action: "update"})
	saved.Secrets = []gitops.SecretPlan{{Path: "apps/db", Action: "create"}}
	r := &Runner{Approved: map[string]SavedStack{s.Name: savedStack(s, saved)}}

	applied := planWith("unchanged")
	applied.Secrets = []gitops.SecretPlan{{Path: "apps/db", Action: secretKeep}}
	if err := r.checkApproved(s, applied); err != nil {
		t.Errorf("everything applied: %v", err)
	}

	half := planWith("upgrade", gitops.ResourceChange{Kind: "job", Name: "web", Action: "update"})
	if err := r.checkApproved(s, half); err != nil {
		t.Errorf("half applied: %v", err)
	}

	more := planWith("upgrade", gitops.ResourceChange{Kind: "job", Name: "web", Action: "delete"})
	if err := r.checkApproved(s, more); !errors.Is(err, ErrStale) {
		t.Errorf("another change: %v", err)
	}
}
