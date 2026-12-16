// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// ${region} in the subpath of a stack binding is the region of the run:
// the binding's, else the servers', read before the fetch. One binding
// serves every region from stacks/regions/<region>.
func TestRun_SubpathRegion(t *testing.T) {
	t.Parallel()

	srv := newTarballServerOf(t, map[string]string{
		"r/stacks/regions/eu/stack.hcl":              stackHCL,
		"r/stacks/regions/eu/values/region.vars.hcl": "replicas = 3\n",
		"r/stacks/regions/us/stack.hcl":              stackHCL,
		"r/stacks/regions/us/values/region.vars.hcl": "replicas = 5\n",
	})

	for name, tc := range map[string]struct {
		region  string
		fake    *fakeNorca
		values  string
		wantErr string
	}{
		"the binding's region":      {region: "eu", fake: &fakeNorca{region: "eu"}, values: `{"replicas":3}`},
		"the region of the servers": {fake: &fakeNorca{region: "us"}, values: `{"replicas":5}`},
		"servers that do not answer": {
			fake:    &fakeNorca{regionsStatus: http.StatusBadGateway},
			wantErr: "gitops binding b: the subpath names ${region}, and the region of the servers was not read (",
		},
		"a servers' region that is no region name": {
			fake: &fakeNorca{region: ".."}, wantErr: `gitops binding b: the subpath names ${region}: the region ".." is no region name`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b := &config.GitOpsBinding{Name: "b", Namespace: "production", Region: tc.region,
				ValuesFiles: []string{"values/region.vars.hcl"}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly},
				Forgejo: &config.RepoConfig{URL: srv + "/o/r.git", Branch: "main", Subpath: "stacks/regions/${region}"}}
			opts := FetchOptionsFor(b)

			_, err := (&Runner{Client: tc.fake}).Run(t.Context(), b, opts, nil)

			if opts.Subpath != "stacks/regions/${region}" {
				t.Fatalf("the run changed the options of its caller: subpath %q", opts.Subpath)
			}

			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got %v, want %q", err, tc.wantErr)
				}

				return
			}

			if err != nil {
				t.Fatal(err)
			}

			if n := tc.fake.count(regionsCall); n != 1 {
				t.Fatalf("read the region of the servers %d times", n)
			}

			if asked := tc.fake.asked(); len(asked) != 1 || string(asked[0].ValuesJSON) != tc.values {
				t.Fatalf("requests %+v, want the values %s of the region's directory", asked, tc.values)
			}
		})
	}
}

// layeredTree is a tree applier whose workbooks take the layers dirs.
type layeredTree struct {
	dirs    []string
	fetched atomic.Pointer[FetchResult]
	binding atomic.Pointer[config.GitOpsBinding]
}

func (l *layeredTree) ApplyTree(_ context.Context, b *config.GitOpsBinding, fetched *FetchResult, _ *Origin, _ APIClient, _ func(Event), _ *IsolationCheck) (*Result, error) {
	l.fetched.Store(fetched)
	l.binding.Store(b)

	return &Result{Outcome: OutcomeInSync}, nil
}

func (l *layeredTree) LayerDirs(_ string, files map[string][]byte) ([]string, error) {
	if !strings.Contains(string(files[treeManifest]), "layers") {
		return nil, nil
	}

	return l.dirs, nil
}

// A workbook binding whose manifest has layers is fetched again with them
// at the commit of the first fetch: the layers' files are in the result by
// their paths in the repository, and nothing else of the repository is.
func TestRun_TreeLayers(t *testing.T) {
	t.Parallel()

	const commit = "0123456789abcdef0123456789abcdef01234567"

	var fetches atomic.Int32

	files := map[string]string{
		"r/workbook/fleet/cluster/acl/policies/dev.acl.hcl": `policy "dev" {}`,
		"r/workbook/regions/eu/workbook.hcl":                `layers = ["../../fleet", "."]`,
		"r/workbook/regions/us/workbook.hcl":                `layers = ["../../fleet", "."]`,
		"r/stacks/other/stack.hcl":                          stackHCL,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		if n := fetches.Load(); n == 2 && !strings.Contains(r.URL.Path, commit) {
			t.Errorf("the second fetch asks for %s, not the commit of the first", r.URL.Path)
		}
		_, _ = w.Write(tarball(t, commit, files))
	}))
	t.Cleanup(srv.Close)

	b := &config.GitOpsBinding{Name: "b", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly},
		Forgejo: &config.RepoConfig{URL: srv.URL + "/o/r.git", Branch: "main", Subpath: "workbook/regions/${region}"}}
	tree := &layeredTree{dirs: []string{"workbook/fleet"}}

	if _, err := (&Runner{Client: &fakeNorca{region: "us"}, Tree: tree}).Run(t.Context(), b, FetchOptionsFor(b), nil); err != nil {
		t.Fatal(err)
	}

	got := tree.fetched.Load()
	if got == nil || got.Subpath != "workbook/regions/us" || got.CommitSHA != commit {
		t.Fatalf("fetched %+v", got)
	}

	if _, ok := got.Files[treeManifest]; !ok || len(got.Files) != 1 {
		t.Fatalf("the files of the subpath: %v", slices.Collect(maps.Keys(got.Files)))
	}

	if _, ok := got.Layers["workbook/fleet/cluster/acl/policies/dev.acl.hcl"]; !ok || len(got.Layers) != 1 {
		t.Fatalf("the files of the layers: %v", slices.Collect(maps.Keys(got.Layers)))
	}

	if n := fetches.Load(); n != 2 {
		t.Fatalf("fetched %d times, want the workbook, then it and its layers", n)
	}
}

// A workbook whose layer leaves the repository fails the run after the
// first fetch.
func TestRun_TreeLayerOutside(t *testing.T) {
	t.Parallel()

	srv := newTarballServerOf(t, map[string]string{"r/workbook/workbook.hcl": `layers = ["../../x", "."]`})
	b := &config.GitOpsBinding{Name: "b", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly},
		Forgejo: &config.RepoConfig{URL: srv + "/o/r.git", Branch: "main", Subpath: "workbook"}}
	tree := layerError{}

	_, err := (&Runner{Client: &fakeNorca{}, Tree: tree}).Run(t.Context(), b, FetchOptionsFor(b), nil)
	if err == nil || !strings.Contains(err.Error(), "gitops binding b: layers: ../../x is outside the repository") {
		t.Fatalf("got %v", err)
	}
}

// layerError is a tree applier whose workbooks name a layer outside the
// repository.
type layerError struct{}

func (layerError) ApplyTree(context.Context, *config.GitOpsBinding, *FetchResult, *Origin, APIClient, func(Event), *IsolationCheck) (*Result, error) {
	return nil, nil
}

func (layerError) LayerDirs(string, map[string][]byte) ([]string, error) {
	return nil, errLayerOutside
}

var errLayerOutside = errors.New("layers: ../../x is outside the repository")

// A workbook binding without a region is built for the region of its
// servers, read before the fetch as for ${region}: the tree applier gets
// the binding with that region, and the binding of the caller keeps none.
func TestRun_TreeRegion(t *testing.T) {
	t.Parallel()

	srv := newTarballServerOf(t, map[string]string{"r/workbook/workbook.hcl": "workbook {}"})

	for name, tc := range map[string]struct {
		region  string
		fake    *fakeNorca
		want    string
		reads   int
		wantErr string
	}{
		"the region of the servers": {fake: &fakeNorca{region: "us"}, want: "us", reads: 1},
		"the binding's region":      {region: "us", fake: &fakeNorca{region: "us"}, want: "us", reads: 1},
		"servers that do not answer": {
			fake:    &fakeNorca{regionsStatus: http.StatusBadGateway},
			wantErr: "gitops binding b: the workbook is built for the region of the run, and the region of the servers was not read (",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b := &config.GitOpsBinding{Name: "b", Region: tc.region, Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly},
				Forgejo: &config.RepoConfig{URL: srv + "/o/r.git", Branch: "main", Subpath: "workbook"}}
			tree := &layeredTree{}

			_, err := (&Runner{Client: tc.fake, Tree: tree}).Run(t.Context(), b, FetchOptionsFor(b), nil)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got %v, want %q", err, tc.wantErr)
				}

				return
			}

			if err != nil {
				t.Fatal(err)
			}

			if got := tree.binding.Load(); got == nil || got.Region != tc.want || b.Region != tc.region {
				t.Fatalf("the tree got the binding %+v; the caller's region is %q", got, b.Region)
			}

			// checkRegion reads the region of a binding that names one; the
			// run reads it once either way.
			if n := tc.fake.count(regionsCall); n != tc.reads {
				t.Fatalf("read the region of the servers %d times", n)
			}
		})
	}
}

// layerSequence is a tree applier whose workbook names other layers, or
// fails, at its second fetch.
type layerSequence struct {
	calls  atomic.Int32
	second []string
	err    error
}

func (*layerSequence) ApplyTree(context.Context, *config.GitOpsBinding, *FetchResult, *Origin, APIClient, func(Event), *IsolationCheck) (*Result, error) {
	return &Result{Outcome: OutcomeInSync}, nil
}

func (l *layerSequence) LayerDirs(string, map[string][]byte) ([]string, error) {
	if l.calls.Add(1) == 1 {
		return []string{"workbook/fleet"}, nil
	}

	return l.second, l.err
}

// The manifest of the second fetch decides: an error of it is the run's
// error as it is, and only another list of layers is retried later.
func TestRun_TreeLayersSecondFetch(t *testing.T) {
	t.Parallel()

	srv := newTarballServerOf(t, map[string]string{
		"r/workbook/fleet/cluster/a.quota.hcl": `quota "a" {}`,
		"r/workbook/regions/eu/workbook.hcl":   `layers = ["../../fleet", "."]`,
	})
	b := &config.GitOpsBinding{Name: "b", Region: "eu", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly},
		Forgejo: &config.RepoConfig{URL: srv + "/o/r.git", Branch: "main", Subpath: "workbook/regions/eu"}}

	outside := errors.New("layers: ../../../x is outside the repository")

	_, err := (&Runner{Client: &fakeNorca{}, Tree: &layerSequence{err: outside}}).Run(t.Context(), b, FetchOptionsFor(b), nil)
	if !errors.Is(err, outside) || errors.Is(err, ErrRetryLater) {
		t.Fatalf("an error of the second manifest: %v", err)
	}

	_, err = (&Runner{Client: &fakeNorca{}, Tree: &layerSequence{second: []string{"workbook/other"}}}).Run(t.Context(), b, FetchOptionsFor(b), nil)
	if !errors.Is(err, ErrRetryLater) || !strings.Contains(err.Error(), "changed between its two fetches (workbook/fleet, then workbook/other)") {
		t.Fatalf("other layers at the second fetch: %v", err)
	}
}

// A commit that changes only the fleet layer of a region's workbook is a
// new head of the branch: the poll of the binding (the daemon's, the
// watcher's) schedules a run, and the run fetches the changed fleet file.
func TestReconciler_AFleetCommitRunsTheRegion(t *testing.T) {
	t.Parallel()

	const (
		first  = "1111111111111111111111111111111111111111"
		second = "2222222222222222222222222222222222222222"
	)

	region := map[string]string{"r/workbook/regions/eu/workbook.hcl": `layers = ["../../fleet", "."]`}
	at := map[string]map[string]string{first: {}, second: {}}
	for commit, quota := range map[string]string{first: `quota "apps" { description = "v1" }`, second: `quota "apps" { description = "v2" }`} {
		maps.Copy(at[commit], region)
		at[commit]["r/workbook/fleet/cluster/quotas/apps.quota.hcl"] = quota
	}

	var head atomic.Value
	head.Store(first)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		commit := head.Load().(string)
		if strings.Contains(r.URL.Path, first) {
			commit = first
		}
		_, _ = w.Write(tarball(t, commit, at[commit]))
	}))
	t.Cleanup(srv.Close)

	tree := &layeredTree{dirs: []string{"workbook/fleet"}}
	r := NewReconciler(nil, &fakeNorca{}, time.Hour)
	t.Cleanup(r.Close)
	r.SetStore(&MemoryStore{})
	r.SetTreeApplier(tree)
	r.head = func(context.Context, *FetchOptions) (string, error) { return head.Load().(string), nil }

	b := config.GitOpsBinding{Name: "eu", Region: "eu", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply},
		Forgejo: &config.RepoConfig{URL: srv.URL + "/o/r.git", Branch: "main", Subpath: "workbook/regions/eu"}}
	r.RegisterBinding(b)

	quota := func() string {
		return string(tree.fetched.Load().Layers["workbook/fleet/cluster/quotas/apps.quota.hcl"])
	}

	if err := r.ReconcileBinding(t.Context(), b.Name, triggerPoll, &WebhookEvent{Branch: "main", CommitSHA: first}); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(quota(), "v1") {
		t.Fatalf("the first run fetched the fleet quota %q", quota())
	}

	// The fleet changes; the region's directory does not.
	head.Store(second)
	r.PollOnce(t.Context(), b.Name)

	if !r.active(b.Name) {
		t.Fatal("the poll scheduled no run for a commit of the fleet")
	}

	if err := r.ReconcileBinding(t.Context(), b.Name, triggerPoll, &WebhookEvent{Branch: "main", CommitSHA: second}); err != nil {
		t.Fatal(err)
	}

	if got := tree.fetched.Load(); got.CommitSHA != second || !strings.Contains(quota(), "v2") {
		t.Fatalf("the run of the fleet commit fetched %s with the fleet quota %q", got.CommitSHA, quota())
	}
}
