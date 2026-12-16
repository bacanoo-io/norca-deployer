// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/pem"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/backend"
	"github.com/go-git/go-git/v6/plumbing/transport"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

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
	files, _, _, err := extractTarGzStream(&buf, fetchFilter{})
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

// ArchiveRoot is the URL below which the archive requests of a binding go
// with its token: the API of its forge as the fetch derives it, the default
// api.github.com of a github.com repository included; a URL without an
// archive API has none.
func TestArchiveRoot(t *testing.T) {
	t.Parallel()

	repo := func(u string) config.RepoConfig { return config.RepoConfig{URL: u, Branch: "main"} }
	block := func(u string) *config.RepoConfig {
		r := repo(u)
		return &r
	}

	for name, tc := range map[string]struct {
		b    *config.GitOpsBinding
		want string
		ok   bool
	}{
		"github.com": {&config.GitOpsBinding{GitHub: &config.GitHubConfig{RepoConfig: repo("https://github.com/acme/web.git")}},
			"https://api.github.com/repos/acme/web", true},
		"github api_url": {&config.GitOpsBinding{GitHub: &config.GitHubConfig{RepoConfig: repo("https://ghe.corp/acme/web.git"), APIURL: "https://api.corp/"}},
			"https://api.corp/repos/acme/web", true},
		"github enterprise": {&config.GitOpsBinding{GitHub: &config.GitHubConfig{RepoConfig: repo("https://ghe.corp/acme/web.git")}},
			"https://ghe.corp/api/v3/repos/acme/web", true},
		"forgejo":        {&config.GitOpsBinding{Forgejo: block("https://git.example.com/acme/platform.git")}, "https://git.example.com/api/v1/repos/acme/platform", true},
		"forgejo prefix": {&config.GitOpsBinding{Forgejo: block("https://example.com/forgejo/acme/platform.git")}, "https://example.com/forgejo/api/v1/repos/acme/platform", true},
		"gitlab": {&config.GitOpsBinding{GitLab: &config.GitLabConfig{RepoConfig: repo("https://gitlab.example/x.git"), ProjectPath: "fin/billing"}},
			"https://gitlab.example/api/v4/projects/fin%2Fbilling", true},
		"provider over block": {&config.GitOpsBinding{Provider: "gitea", Forgejo: block("https://g.example/a/b.git")}, "https://g.example/api/v1/repos/a/b", true},
		"ssh":                 {&config.GitOpsBinding{Forgejo: block("ssh://git@git.example.com/acme/platform.git")}, "", false},
		"file":                {&config.GitOpsBinding{Forgejo: block("file:///srv/git/platform.git")}, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, ok, err := ArchiveRoot(tc.b)
			if err != nil || got != tc.want || ok != tc.ok {
				t.Fatalf("ArchiveRoot = %q, %v, %v; want %q, %v", got, ok, err, tc.want, tc.ok)
			}

			if !ok {
				return
			}

			// Every archive request of the fetch lies below the root.
			archive, _, err := buildArchiveURLAndHeaders(tc.b.EffectiveProvider(), FetchOptionsFor(tc.b), "0123abc")
			if err != nil || !strings.HasPrefix(archive, got+"/") {
				t.Errorf("archive URL %q (%v) is not below %q", archive, err, got)
			}
		})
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
	res, err := FetchStackInMemory(context.Background(), &FetchOptions{Provider: "forgejo", URL: gitHTTPServer(t, dir), Branch: branchOf(t, dir), Subpath: "stacks/a"})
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
		Forgejo: &config.RepoConfig{URL: gitHTTPServer(t, dir), Branch: branchOf(t, dir), Subpath: "stacks/a"}}
	_, _ = r.Run(t.Context(), b, FetchOptionsFor(b), nil)
	for _, e := range events {
		if e.Phase == PhaseFetch && strings.Contains(e.Details, "archive API") && strings.Contains(e.Details, "HTTP 404") {
			return
		}
	}
	t.Fatalf("events %+v", events)
}

// sshGitServer is an SSH server with an ECDSA and an Ed25519 host key that
// takes any client key and refuses the git command; exec reports that a
// client got through the handshake.
func sshGitServer(t *testing.T) (addr string, ecdsaKey, ed25519Key gossh.PublicKey, exec <-chan struct{}) {
	t.Helper()
	cfg := &gossh.ServerConfig{
		PublicKeyCallback: func(gossh.ConnMetadata, gossh.PublicKey) (*gossh.Permissions, error) { return nil, nil },
	}
	ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, priv := range []any{ecPriv, edPriv} {
		signer, err := gossh.NewSignerFromKey(priv)
		if err != nil {
			t.Fatal(err)
		}
		cfg.AddHostKey(signer)
		if signer.PublicKey().Type() == gossh.KeyAlgoED25519 {
			ed25519Key = signer.PublicKey()
		} else {
			ecdsaKey = signer.PublicKey()
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	execs := make(chan struct{}, 8)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, chans, reqs, err := gossh.NewServerConn(conn, cfg)
				if err != nil {
					return
				}
				go gossh.DiscardRequests(reqs)
				for nc := range chans {
					ch, requests, err := nc.Accept()
					if err != nil {
						return
					}
					for req := range requests {
						// The exec is counted before the reply: the client
						// returns on the reply, and the test looks then.
						if req.Type == "exec" {
							execs <- struct{}{}
						}
						_ = req.Reply(false, nil)
						if req.Type == "exec" {
							_ = ch.Close()
						}
					}
				}
			}()
		}
	}()
	return ln.Addr().String(), ecdsaKey, ed25519Key, execs
}

// The known hosts of a binding are all the client needs: no known_hosts
// file on the machine, and the host key algorithm is that of the key the
// binding knows, whichever the client prefers (review of
// fix/review-2026-12-01, B2).
func TestFetch_SSHWithInMemoryKnownHostsOnly(t *testing.T) {
	t.Run("no known_hosts file", func(t *testing.T) {
		t.Setenv("SSH_KNOWN_HOSTS", filepath.Join(t.TempDir(), "absent"))
		testSSHFetchWithInMemoryKnownHosts(t)
	})
	t.Run("a known_hosts file without the host", func(t *testing.T) {
		empty := filepath.Join(t.TempDir(), "known_hosts")
		if err := os.WriteFile(empty, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("SSH_KNOWN_HOSTS", empty)
		testSSHFetchWithInMemoryKnownHosts(t)
	})
}

func testSSHFetchWithInMemoryKnownHosts(t *testing.T) {
	addr, ecdsaKey, ed25519Key, execs := sshGitServer(t)
	_, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := gossh.MarshalPrivateKey(clientPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string]gossh.PublicKey{"ecdsa": ecdsaKey, "ed25519": ed25519Key} {
		t.Run(name, func(t *testing.T) {
			opts := &FetchOptions{
				URL: "ssh://git@" + addr + "/repo.git",
				Auth: &AuthCredentials{
					SSHPrivateKey: string(pem.EncodeToMemory(block)),
					KnownHosts:    knownhosts.Line([]string{knownhosts.Normalize(addr)}, key),
				},
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			_, err := fetchWithGoGit(ctx, opts, fetchFilter{})
			select {
			case <-execs:
			default:
				t.Fatalf("the clone did not get through the SSH handshake: %v", err)
			}
		})
	}
}

// The known_hosts lines of a binding are read as ssh reads them: a
// @revoked key is refused, a @cert-authority key is no host key, and a
// hashed host (ssh-keyscan -H) is found (review G6.7).
func TestKnownHostsCallback_MarkersAndHashedHosts(t *testing.T) {
	newKey := func() gossh.PublicKey {
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		key, err := gossh.NewPublicKey(pub)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	line := func(marker, host string, key gossh.PublicKey) string {
		if marker != "" {
			marker += " "
		}
		return marker + host + " " + string(gossh.MarshalAuthorizedKey(key))
	}
	plain, hashed, revoked, ca, other := newKey(), newKey(), newKey(), newKey(), newKey()
	lines := line("", "git.example", plain) +
		line("", knownhosts.HashHostname("hashed.example"), hashed) +
		line("", "[ported.example]:2222", hashed) +
		line("@revoked", "git.example", revoked) +
		line("", "git.example", revoked) +
		line("@cert-authority", "git.example", ca)
	check, err := knownHostsCallback(lines)
	if err != nil {
		t.Fatal(err)
	}
	addr := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 22}
	for name, tc := range map[string]struct {
		host string
		key  gossh.PublicKey
		ok   bool
	}{
		"a plain host":             {"git.example:22", plain, true},
		"a hashed host":            {"hashed.example:22", hashed, true},
		"a host on another port":   {"ported.example:2222", hashed, true},
		"another key":              {"git.example:22", other, false},
		"a revoked key":            {"git.example:22", revoked, false},
		"the key of a CA":          {"git.example:22", ca, false},
		"a hashed key, other host": {"other.example:22", hashed, false},
	} {
		if err := check(tc.host, addr, tc.key); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}
