// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"net/http"
	"testing"
)

// syncRecorder answers every request with 200 and keeps its path and
// whether its context had a deadline.
type syncRecorder struct {
	paths     []string
	deadlines []bool
}

func (s *syncRecorder) API(ctx context.Context, _, path string, _ []byte) (int, string, error) {
	_, ok := ctx.Deadline()
	s.paths = append(s.paths, path)
	s.deadlines = append(s.deadlines, ok)

	return http.StatusOK, "{}", nil
}

// The sync of a registry before the plans names the region and has a
// timeout, as the sync of a GitOps binding does (doc/errors.md 8.9).
func TestRunner_SyncRegistriesNamesTheRegion(t *testing.T) {
	t.Parallel()

	rec := &syncRecorder{}
	if err := (&Runner{Client: rec}).SyncRegistries(context.Background(), "eu", []string{"modules"}); err != nil {
		t.Fatal(err)
	}

	if len(rec.paths) != 1 || rec.paths[0] != "/v1/rigger/registry/modules/sync?region=eu" || !rec.deadlines[0] {
		t.Fatalf("requests %v, deadlines %v", rec.paths, rec.deadlines)
	}
}
