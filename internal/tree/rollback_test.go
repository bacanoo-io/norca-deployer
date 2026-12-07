// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"fmt"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
)

// A rollback goes with the stack's own client, its scoped token for an
// apply, as an apply of the stack does: not with the default token
// (doc/errors.md 8.9).
func TestRunner_RollbackWithTheStacksClient(t *testing.T) {
	t.Parallel()

	r := &Runner{
		Client: statusAPI{},
		ClientFor: func(stack string, plan bool) (gitops.APIClient, error) {
			if stack != "workbook-ns-apps" || plan {
				return nil, fmt.Errorf("the client of %s (plan %v)", stack, plan)
			}

			return statusAPI{"/v1/release/web/rollback": `{"Revision":3}`}, nil
		},
	}

	rev, err := r.Rollback(context.Background(), "workbook-ns-apps", gitops.ReleaseRef{Namespace: "apps", Name: "web"}, "global", 0)
	if err != nil || rev != 3 {
		t.Fatalf("Rollback = %d, %v", rev, err)
	}
}
