// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
)

// savedOf is the saved plan of the test stack with one plan.
func savedOf(t *testing.T, p *gitops.StackPlan, g Guards, deployer string, now time.Time) *SavedPlan {
	t.Helper()

	tr := &Tree{Manifest: &Manifest{Tree: TreeBlock{Name: "acme"}}}
	versions := &VersionReport{Servers: map[string]int{"0.3.0": 3}}

	return NewSavedPlan(tr, "eu-1", []*Planned{{Stack: testStack(), Plan: p}}, g, versions, deployer, now)
}

func TestSavedPlan(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	update := planWith("upgrade", gitops.ResourceChange{Kind: "job", Name: "api", Action: "update", Diff: []string{`Env "PW": "s3cret" -> ""`}})
	saved := savedOf(t, update, Guards{}, "v0.9.1", now)

	// Written and read back, without the secret of the stack.
	path := filepath.Join(t.TempDir(), "plan.json")
	if err := WriteSavedPlan(path, saved); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(data), "s3cret") {
		t.Fatalf("the saved plan holds a secret value:\n%s", data)
	}

	back, err := ReadSavedPlan(path)
	if err != nil || back.Fingerprint != saved.Fingerprint || back.TreeHash != saved.TreeHash {
		t.Fatalf("read back %+v, %v", back, err)
	}

	tests := []struct {
		name  string
		fresh *SavedPlan
		at    time.Time
		want  string
	}{
		{name: "the same", fresh: savedOf(t, update, Guards{}, "v0.9.3", now), at: now.Add(time.Hour)},
		{name: "too old", fresh: savedOf(t, update, Guards{}, "v0.9.1", now), at: now.Add(25 * time.Hour), want: "more than --max-plan-age"},
		{name: "another change", fresh: savedOf(t, planWith("upgrade", gitops.ResourceChange{Kind: "job", Name: "api", Action: "delete"}), Guards{}, "v0.9.1", now), at: now,
			want: "stack workbook-ns-apps: delete of job api in apps/workbook-apps was not in the plan"},
		{name: "wider flags", fresh: savedOf(t, update, Guards{Prune: true}, "v0.9.1", now), at: now, want: "the plan was made without --prune"},
		{name: "another program", fresh: savedOf(t, update, Guards{}, "v0.10.0", now), at: now, want: "made by norca-deployer v0.9.1, this is v0.10.0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := CheckApply(back, tt.fresh, DefaultMaxPlanAge, tt.at)

			switch {
			case tt.want == "" && err != nil:
				t.Fatalf("CheckApply = %v", err)
			case tt.want != "" && (!errors.Is(err, ErrBlocked) || !strings.Contains(err.Error(), tt.want)):
				t.Fatalf("CheckApply = %v, want a stale plan with %q", err, tt.want)
			}
		})
	}
}

// The apply of each stack checks the plan it is made of against the saved
// one: a change between the comparison and the apply is refused too.
func TestRunner_CheckApproved(t *testing.T) {
	t.Parallel()

	s := testStack()
	update := planWith("upgrade", gitops.ResourceChange{Kind: "job", Name: "api", Action: "update"})
	r := &Runner{Approved: map[string]SavedStack{s.Name: savedStack(s, update)}}

	if err := r.checkApproved(s, update); err != nil {
		t.Fatalf("the approved plan: %v", err)
	}

	err := r.checkApproved(s, planWith("upgrade", gitops.ResourceChange{Kind: "job", Name: "batch", Action: "delete"}))
	if !errors.Is(err, ErrStale) || !errors.Is(err, ErrBlocked) {
		t.Fatalf("another plan: %v", err)
	}

	other := testStack()
	other.Name = "workbook-ns-web"

	if err := r.checkApproved(other, update); !errors.Is(err, ErrStale) {
		t.Fatalf("a stack not in the plan: %v", err)
	}
}

// The values of a stack are part of what was planned: a plan made with
// replicas = 3 does not apply replicas = 30, nor another secret
// (doc/errors.md 8.2). The digest of a secret is no plain hash of it.
func TestSavedStackDigestCoversTheValues(t *testing.T) {
	t.Parallel()

	update := planWith("upgrade", gitops.ResourceChange{Kind: "job", Name: "api", Action: "update"})
	withValues := func(replicas any, secret string) SavedStack {
		s := testStack()
		s.Values["replicas"] = replicas
		s.Values["workbook_secret_1"] = secret
		s.Sensitive = []string{secret}

		return savedStack(s, update)
	}

	saved := withValues(3, "s3cret")
	if diffs := StackDiff(saved, withValues(3, "s3cret")); len(diffs) > 0 {
		t.Fatalf("the same values: %v", diffs)
	}

	for name, fresh := range map[string]SavedStack{
		"another plain value": withValues(30, "s3cret"),
		"another secret":      withValues(3, "other"),
	} {
		if diffs := StackDiff(saved, fresh); len(diffs) == 0 {
			t.Errorf("%s: the plan still holds", name)
		}
	}

	plain := sha256.Sum256([]byte("s3cret"))
	if data, _ := json.Marshal(saved); strings.Contains(string(data), hex.EncodeToString(plain[:])) {
		t.Fatalf("the saved stack holds a plain hash of the secret: %s", data)
	}
}
