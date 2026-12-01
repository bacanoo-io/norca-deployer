// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/backend"
	"github.com/go-git/go-git/v6/plumbing/transport"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

func TestExtractTarGzStream(t *testing.T) {
	// Create an in-memory tar.gz buffer
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)

	// File 1: stack.hcl
	metaContent := []byte(stackHCL)
	_ = tw.WriteHeader(&tar.Header{
		Name:     "repo-main/stack.hcl",
		Mode:     0644,
		Size:     int64(len(metaContent)),
		Typeflag: tar.TypeReg,
	})
	_, _ = tw.Write(metaContent)

	// File 2: variables.hcl in subpath
	varContent := []byte(`variable "count" { default = 1 }`)
	_ = tw.WriteHeader(&tar.Header{
		Name:     "repo-main/variables.hcl",
		Mode:     0644,
		Size:     int64(len(varContent)),
		Typeflag: tar.TypeReg,
	})
	_, _ = tw.Write(varContent)

	_ = tw.Close()
	_ = gw.Close()

	// Extract in memory
	files, _, err := extractTarGzStream(&buf, "")
	if err != nil {
		t.Fatalf("extract failed: %v", err)
	}

	if len(files) != 2 {
		t.Fatalf("expected 2 files, got %d", len(files))
	}
	if string(files["stack.hcl"]) != string(metaContent) {
		t.Errorf("stack.hcl content mismatch: %s", string(files["stack.hcl"]))
	}
	if string(files["variables.hcl"]) != string(varContent) {
		t.Errorf("variables.hcl content mismatch: %s", string(files["variables.hcl"]))
	}

	res, err := buildFetchResult("forgejo", "main", "", "", files, "")
	if err != nil {
		t.Fatalf("buildFetchResult failed: %v", err)
	}
	if res.Ref != "main" || len(res.Files) != 2 {
		t.Errorf("got %+v", res)
	}

	// A directory without a stack.hcl is no stack.
	delete(files, "stack.hcl")
	if _, err := buildFetchResult("forgejo", "main", "stacks/a", "", files, ""); err == nil || !strings.Contains(err.Error(), `no stack.hcl in "stacks/a"`) {
		t.Errorf("got %v", err)
	}
	if _, err := buildFetchResult("forgejo", "main", "", "", nil, ""); err == nil {
		t.Error("no files must be refused")
	}
}

func TestBuildArchiveURL(t *testing.T) {
	opts := &FetchOptions{
		URL: "https://forgejo.internal/org/my-env.git",
		Auth: &AuthCredentials{
			Token: "my-pat-token",
		},
	}

	url, headers, err := buildArchiveURLAndHeaders("forgejo", opts, "v1.2.0")
	if err != nil {
		t.Fatalf("failed to build archive URL: %v", err)
	}

	expectedURL := "https://forgejo.internal/api/v1/repos/org/my-env/archive/v1.2.0.tar.gz"
	if url != expectedURL {
		t.Errorf("expected %s, got %s", expectedURL, url)
	}
	if headers["Authorization"] != "token my-pat-token" {
		t.Errorf("expected token header, got %s", headers["Authorization"])
	}
}

// A Forgejo or Gitea under a path prefix has its API under that prefix: the
// archive request and its token go there, not to the root of the host
// (review G6.1).
func TestBuildArchiveURL_ForgeUnderAPathPrefix(t *testing.T) {
	for _, provider := range []string{"forgejo", "gitea"} {
		opts := &FetchOptions{URL: "https://example.com/forgejo/acme/env.git"}
		got, _, err := buildArchiveURLAndHeaders(provider, opts, "v1")
		if err != nil {
			t.Fatal(err)
		}
		if want := "https://example.com/forgejo/api/v1/repos/acme/env/archive/v1.tar.gz"; got != want {
			t.Errorf("%s: got %s, want %s", provider, got, want)
		}
	}
}

// gitHTTPServer serves the repository of dir over smart HTTP at /o/r.git,
// and answers 404 to everything else, as a host without the archive API
// of the provider does.
func gitHTTPServer(t *testing.T, dir string) string {
	t.Helper()
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	b := backend.New(transport.MapLoader{"o/r.git": repo.Storer, "/o/r.git": repo.Storer})
	srv := httptest.NewServer(b)
	t.Cleanup(srv.Close)
	return srv.URL + "/o/r.git"
}

// When the archive API fails and the clone works, the result says why the
// archive was not used: a forge whose archive API is not where it is
// looked for is no longer cloned without a word (review G6.1).
func TestFetch_ArchiveFailureBeforeTheCloneIsReported(t *testing.T) {
	dir, _, second := localRepo(t)
	res, err := FetchStackInMemory(context.Background(), &FetchOptions{Provider: "forgejo", URL: gitHTTPServer(t, dir), Subpath: "stacks/a"})
	if err != nil {
		t.Fatal(err)
	}
	if res.CommitSHA != second || !strings.Contains(res.ArchiveError, "HTTP 404") {
		t.Fatalf("commit %s, archive error %q", res.CommitSHA, res.ArchiveError)
	}
}

// The run reports the archive failure before the clone it fell back to.
func TestRun_ReportsTheArchiveFailure(t *testing.T) {
	dir, _, _ := localRepo(t)
	var events []Event
	r := &Runner{Client: &fakeNorca{}, Report: func(e Event) { events = append(events, e) }}
	b := &config.GitOpsBinding{Name: "b", Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly},
		Forgejo: &config.RepoConfig{URL: gitHTTPServer(t, dir), Subpath: "stacks/a"}}
	_, _ = r.Run(t.Context(), b, FetchOptionsFor(b), nil)
	for _, e := range events {
		if e.Phase == PhaseFetch && strings.Contains(e.Details, "archive API") && strings.Contains(e.Details, "HTTP 404") {
			return
		}
	}
	t.Fatalf("events %+v", events)
}
