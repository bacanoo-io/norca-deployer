// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"strings"
	"testing"
	"time"
)

// provider names the forge API a binding uses; the repository block gives
// the URL, the credentials and the other repository settings. Any provider
// goes with any block, and the settings are read from the block that is
// there.
func TestGitOpsProviderAndRepositoryBlock(t *testing.T) {
	for _, provider := range []string{"", "forgejo", "gitea", "github", "gitlab"} {
		for _, block := range []string{"forgejo", "gitea", "github", "gitlab"} {
			t.Run(provider+"/"+block, func(t *testing.T) {
				binding := "gitops:\n  enabled: true\n  bindings:\n    - name: a\n"
				if provider != "" {
					binding += "      provider: " + provider + "\n"
				}
				binding += "      policy: {mode: plan-only, poll_interval: \"off\"}\n      " + block + ":\n        url: https://git.example/o/r.git\n        auth_secret: token\n"
				plan, err := LoadFromFile(writePlan(t, "p.yaml", binding))
				if err != nil {
					t.Fatal(err)
				}
				want := provider
				if want == "" {
					want = block
				}
				b := plan.AllGitOpsBindings()[0]
				if b.EffectiveProvider() != want || b.EffectiveRepo().URL != "https://git.example/o/r.git" {
					t.Fatalf("provider %q, repository %+v", b.EffectiveProvider(), b.EffectiveRepo())
				}

				resolved, err := plan.ResolvedGitOpsBindings(func(v string) (string, error) { return "resolved-" + v, nil })
				if err != nil {
					t.Fatal(err)
				}
				r := resolved[0].EffectiveRepo()
				if r.URL != "https://git.example/o/r.git" || r.AuthSecret != "resolved-token" {
					t.Fatalf("resolved repository %+v", r)
				}
				// The plan keeps its own values.
				if plan.AllGitOpsBindings()[0].EffectiveRepo().AuthSecret != "token" {
					t.Fatal("the plan's binding was changed")
				}

				// The url of the block that is there is required.
				noURL := strings.Replace(binding, "        url: https://git.example/o/r.git\n", "", 1)
				if _, err := LoadFromFile(writePlan(t, "p.yaml", noURL)); err == nil || !strings.Contains(err.Error(), "the url of the "+block+" block is required") {
					t.Fatalf("without url: %v", err)
				}
			})
		}
	}
}

// A binding pinned with ref takes no branch and no webhook that filters on
// branches: a push to such a branch would make the daemon deploy that
// branch in place of the pinned revision, and the next apply go back.
func TestGitOpsRefIsPinned(t *testing.T) {
	// The rows with a webhook need verify (a plan-only binding a webhook
	// or the poll runs, review G5.4).
	head := "gitops:\n  enabled: true\n  bindings:\n    - name: a\n      policy: {mode: plan-only}\n      verify: {public_keys: [KEY]}\n" +
		"      forgejo:\n        url: https://git.example/o/r.git\n"
	tests := []struct {
		name, binding, err string
	}{
		{"ref", head + "        ref: v1.4.0\n", ""},
		{"ref with a webhook", head + "        ref: v1.4.0\n      webhook: {secret_key: s}\n", ""},
		{"ref with tag filters", head + "        ref: v1.4.0\n      webhook: {secret_key: s, filter_tags: [\"v*\"]}\n", ""},
		{"branch with branch filters", head + "        branch: main\n      webhook: {secret_key: s, filter_branches: [main]}\n", ""},
		{"branch and ref", head + "        branch: main\n        ref: v1.4.0\n", "branch and ref exclude each other"},
		{"ref with branch filters", head + "        ref: v1.4.0\n      webhook: {secret_key: s, filter_branches: [main]}\n", "webhook.filter_branches"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := LoadFromFile(writePlan(t, "p.yaml", tt.binding))
			if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Fatalf("got %v, want %q", err, tt.err)
			}
		})
	}
}

// The daemon takes each setting from the GitOps blocks that are enabled:
// rigger.gitops first, then the top-level gitops; a disabled block, or one
// that does not set the value, gives way to the other.
func TestGitOpsDaemonSettings(t *testing.T) {
	top := "gitops:\n  enabled: true\n  debounce_duration: 30s\n  log_buffer_size: 999\n  notifications:\n    - name: ops\n      url: https://hooks.example/x\n"
	tests := []struct {
		name, plan string
		debounce   time.Duration
		buffer     int
		notes      int
		err        string
	}{
		{"rigger.gitops disabled", "rigger:\n  gitops:\n    enabled: false\n    debounce_duration: 1s\n" + top, 30 * time.Second, 999, 1, ""},
		{"rigger.gitops sets nothing", "rigger:\n  gitops:\n    enabled: true\n" + top, 30 * time.Second, 999, 1, ""},
		{"only rigger.gitops", "rigger:\n  gitops:\n    enabled: true\n    debounce_duration: 2s\n", 2 * time.Second, 0, 0, ""},
		{"the same value twice", "rigger:\n  gitops:\n    enabled: true\n    debounce_duration: 30s\n" + top, 30 * time.Second, 999, 1, ""},
		{"two values", "rigger:\n  gitops:\n    enabled: true\n    debounce_duration: 2s\n" + top, 0, 0, 0, "debounce_duration"},
		{"two buffers", "rigger:\n  gitops:\n    enabled: true\n    log_buffer_size: 5\n" + top, 0, 0, 0, "log_buffer_size"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := LoadFromFile(writePlan(t, "p.yaml", tt.plan))
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("got %v, want %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if plan.GitOpsDebounce() != tt.debounce || plan.GitOpsLogBufferSize() != tt.buffer {
				t.Fatalf("debounce %s, buffer %d", plan.GitOpsDebounce(), plan.GitOpsLogBufferSize())
			}
			notes, err := plan.ResolvedGitOpsNotifications(func(v string) (string, error) { return v, nil })
			if err != nil || len(notes) != tt.notes {
				t.Fatalf("notifications %+v, %v", notes, err)
			}
		})
	}
}
