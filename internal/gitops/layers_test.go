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

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// ${region} in the subpath of a stack binding is the region of the run:
// the binding's, else the servers', read before the fetch. One binding
// serves every region from stacks/regions/<region>.
func TestRun_SubpathRegion(t *testing.T) {
	t.Parallel()

	srv := newTarballServerOf(t, map[string]string{
		"r/stacks/regions/eu/stack.hcl":       stackHCL,
		"r/stacks/regions/eu/region.vars.hcl": "replicas = 3\n",
		"r/stacks/regions/us/stack.hcl":       stackHCL,
		"r/stacks/regions/us/region.vars.hcl": "replicas = 5\n",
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
				ValuesFiles: []string{"region.vars.hcl"}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly},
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
		"r/workbook/fleet/cluster/acl/policies/dev.acl.hcl": `acl_policy "dev" {}`,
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
