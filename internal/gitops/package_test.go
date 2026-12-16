// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/fetch"
	"github.com/bacanoo-io/norca/rigger/sign"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// readStackArchive reads the package of a stack: every entry a regular file
// with a valid path that is there once, the manifest that names the
// directory of the stack and the manifest of the package. It returns the
// entries in their order, the files without the two manifests, and the
// directory of the stack.
func readStackArchive(data []byte) (names []string, files map[string]string, dir string, err error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, nil, "", err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	files = map[string]string{}
	manifests := 0
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, "", err
		}
		if _, seen := files[h.Name]; h.Typeflag != tar.TypeReg || !fs.ValidPath(h.Name) || seen {
			return nil, nil, "", fmt.Errorf("the entry %q is not a file of a stack", h.Name)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			return nil, nil, "", err
		}
		names = append(names, h.Name)
		switch h.Name {
		case ".rigger-stack.json":
			var m struct {
				Dir string `json:"dir"`
			}
			if err := json.Unmarshal(body, &m); err != nil {
				return nil, nil, "", err
			}
			dir = m.Dir
			manifests++
		case rigger.PackageManifestFile:
			manifests++
		default:
			files[h.Name] = string(body)
		}
	}
	if manifests != 2 || !fs.ValidPath(dir) {
		return nil, nil, "", fmt.Errorf("%d manifests, directory %q", manifests, dir)
	}
	return names, files, dir, nil
}

// packageManifest is the manifest of the package of a stack.
func packageManifest(t *testing.T, archive []byte) rigger.PackageManifest {
	t.Helper()
	s, diags := offlineEngine(t).LoadPackage(t.Context(), archive)
	if diags.HasErrors() {
		t.Fatalf("the servers would refuse the package: %v", diags)
	}
	return *s.PackageManifest()
}

// offlineEngine is an engine that fetches nothing, as the servers load a
// package: every source comes from the package, its digest computed again.
func offlineEngine(t *testing.T) *rigger.Engine {
	t.Helper()
	e, err := rigger.New(rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// writeTree writes files, by their slash separated names, under dir.
func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, data := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// commitAll commits every file of the repository in dir, created when it
// is none yet, and tags the commit when tag is set. It returns the commit.
func commitAll(t *testing.T, dir, tag string) string {
	t.Helper()
	repo, err := git.PlainOpen(dir)
	if errors.Is(err, git.ErrRepositoryNotExists) {
		repo, err = git.PlainInit(dir, false)
	}
	if err != nil {
		t.Fatal(err)
	}
	w, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if err := w.AddWithOptions(&git.AddOptions{All: true}); err != nil {
		t.Fatal(err)
	}
	h, err := w.Commit("commit", &git.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()}})
	if err != nil {
		t.Fatal(err)
	}
	if tag != "" {
		if _, err := repo.CreateTag(tag, plumbing.NewHash(h.String()), nil); err != nil {
			t.Fatal(err)
		}
	}
	return h.String()
}

// fileURL is the file:// address of a directory.
func fileURL(dir string) string {
	p := filepath.ToSlash(dir)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return "file://" + p
}

// signedRegistry is the repository of the registry acme with the module
// api 1.0.0, signed by a fresh key. It returns the address of the
// repository and the signature as a package records it.
func signedRegistry(t *testing.T) (address, signature string) {
	t.Helper()
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"modules/api/metadata.hcl":  "module {\n  name    = \"api\"\n  version = \"1.0.0\"\n}\n",
		"modules/api/variables.hcl": "variable \"replicas\" {\n  default = 1\n}\n",
	})

	digest, err := offlineEngine(t).ModuleDigest(t.Context(), os.DirFS(dir), "modules/api")
	if err != nil {
		t.Fatal(err)
	}
	key, err := sign.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	id, err := sign.KeyID(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := sign.Sign(key, digest, "api", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(sig)
	if err != nil {
		t.Fatal(err)
	}
	writeTree(t, dir, map[string]string{path.Join("modules/api", sign.SignatureDir, sign.FileName(id)): string(data)})
	commitAll(t, dir, "api/v1.0.0")
	return fileURL(dir), string(data)
}

// siteStack is a stack with the module api of the registry at registry and
// its own module db.
func siteStack(registry string) map[string]string {
	return map[string]string{
		"stack.hcl": "rigger {\n  name      = \"site\"\n  namespace = \"production\"\n\n  registry \"acme\" {\n    source = \"" + registry + "\"\n  }\n}\n\n" +
			"module \"api\" {\n  source  = \"acme/api\"\n  version = \"~> 1.0\"\n}\n\nmodule \"db\" {\n  source = \"./modules/db\"\n}\n",
		"modules/db/metadata.hcl": "module {\n  name    = \"db\"\n  version = \"1.0.0\"\n}\n",
	}
}

// syncLock writes the lock file of the stack in dir, as rigger stack sync
// writes it.
func syncLock(t *testing.T, dir string) {
	t.Helper()
	e, err := rigger.New(rigger.WithLogger(slog.New(slog.DiscardHandler)), rigger.WithFetcher(fetch.New(t.TempDir())))
	if err != nil {
		t.Fatal(err)
	}
	_, lock, diags := e.SyncStack(t.Context(), os.DirFS(dir), ".", false)
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	writeTree(t, dir, map[string]string{"rigger.lock.hcl": string(lock)})
}

// norcaPackage is the package of the stack in dir as norca rigger stack
// apply packs it: loaded from its directory with the fetcher of the
// program, then packed.
func norcaPackage(t *testing.T, dir string) *rigger.Package {
	t.Helper()
	e, err := rigger.New(rigger.WithLogger(slog.New(slog.DiscardHandler)), rigger.WithFetcher(fetch.New(t.TempDir())))
	if err != nil {
		t.Fatal(err)
	}
	s, diags := e.LoadStack(t.Context(), os.DirFS(dir), ".")
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	p, diags := s.Package()
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	return p
}

// A binding of a stack in git sends the package of the fetched files: the
// bytes norca rigger stack apply sends for that directory, with the module
// of the registry in it as it was fetched and its signature in the
// manifest, which the servers load without fetching anything.
func TestGitOpsSync_Package(t *testing.T) {
	registry, signature := signedRegistry(t)

	repo := t.TempDir()
	stackDir := filepath.Join(repo, "stacks", "site")
	writeTree(t, stackDir, siteStack(registry))
	syncLock(t, stackDir)
	commitAll(t, repo, "")

	f := &fakeNorca{}
	r := &Runner{Client: f, Sources: Sources{AllowLocal: true}}
	b := &config.GitOpsBinding{Name: "b", Namespace: "production", Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly},
		Forgejo: &config.RepoConfig{URL: fileURL(repo), Branch: branchOf(t, repo), Subpath: "stacks/site"}}
	if _, err := r.Run(t.Context(), b, FetchOptionsFor(b), nil); err != nil {
		t.Fatal(err)
	}

	reqs := f.asked()
	if len(reqs) != 1 || reqs[0].Path != "/v1/rigger/stack/plan?namespace=production" {
		t.Fatalf("requests %v", f.called())
	}
	sent := reqs[0].Files

	if want := norcaPackage(t, stackDir).Archive; !bytes.Equal(sent, want) {
		t.Fatalf("the package sent is not the one norca rigger packs (%d bytes, want %d)", len(sent), len(want))
	}

	names, _, _, err := readStackArchive(sent)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"stack.hcl", "rigger.lock.hcl", "modules/db/metadata.hcl",
		".rigger-sources/modules/acme_api_1.0.0/modules/api/metadata.hcl"} {
		if !slices.Contains(names, want) {
			t.Errorf("the package has no %s: %v", want, names)
		}
	}

	m := packageManifest(t, sent)
	i := slices.IndexFunc(m.Sources, func(s rigger.PackageSource) bool { return s.Release == "api" })
	if i < 0 || m.Sources[i].Kind != rigger.SourceRegistry || !slices.Equal(m.Sources[i].Signatures, []string{signature}) {
		t.Fatalf("the sources of the package %+v, want api of the registry with its signature", m.Sources)
	}
}

// The stack of a run that is not a stack is not sent.
func TestPackStack_RefusesWhatIsNoStack(t *testing.T) {
	for name, files := range map[string]map[string][]byte{
		"no files":            {},
		"hidden files only":   {".env": []byte("x")},
		"a module not there":  {"stack.hcl": []byte("rigger {\n  name = \"s\"\n}\n\nmodule \"a\" {\n  source = \"./modules/a\"\n}\n")},
		"a source not locked": {"stack.hcl": []byte("rigger {\n  name = \"s\"\n}\n\nmodule \"a\" {\n  source  = \"norca/redis\"\n  version = \"1.0.0\"\n}\n")},
	} {
		t.Run(name, func(t *testing.T) {
			if archive, _, err := (&Packer{}).Pack(t.Context(), files); err == nil {
				t.Fatalf("must be refused, got %d bytes", len(archive))
			}
		})
	}
}

// The token of a binding goes to the repositories of its sources at the
// origin of its repository, its scheme, host and port, and to no other:
// not over http, not to another port.
func TestCredentialsFor(t *testing.T) {
	opts := &FetchOptions{URL: "https://git.example.com/o/stacks.git", Auth: &AuthCredentials{Token: "ghp_x"}}
	creds := CredentialsFor(opts)
	for repository, want := range map[string]bool{
		"https://git.example.com/o/registry.git": true,
		"git.example.com/o/registry":             true,
		"https://GIT.example.com:443/o/r.git":    true,
		"http://git.example.com/o/registry.git":  false,
		"https://git.example.com:8443/o/r.git":   false,
		"ssh://git@git.example.com/o/r.git":      false,
		"git@git.example.com:o/r.git":            false,
		"https://github.com/o/registry.git":      false,
		"github.com/o/registry":                  false,
		"file:///srv/registry":                   false,
		"/srv/registry":                          false,
		"C:/repos/registry":                      false,
	} {
		c, err := creds(context.Background(), repository)
		if err != nil {
			t.Fatal(err)
		}
		if got := c != nil; got != want {
			t.Errorf("%s: credentials %t, want %t", repository, got, want)
			continue
		}
		if c != nil && (c.Username != "oauth2" || c.Password != "ghp_x" || c.SSHKey != nil) {
			t.Errorf("%s: credentials %+v", repository, c)
		}
	}

	// A binding over http gives its password over http, to its origin.
	plain := CredentialsFor(&FetchOptions{URL: "http://git.internal:3000/o/stacks.git", Auth: &AuthCredentials{Username: "u", Password: "pw"}})
	for repository, want := range map[string]bool{
		"http://git.internal:3000/o/registry.git":  true,
		"https://git.internal:3000/o/registry.git": false,
		"http://git.internal/o/registry.git":       false,
	} {
		if c, err := plain(context.Background(), repository); err != nil || (c != nil) != want {
			t.Errorf("http binding, %s: %+v %v, want credentials %t", repository, c, err, want)
		}
	}
}

// The SSH key of a binding goes to the ssh repositories of its sources on
// the host and port of its repository; its passphrase opens the key and
// never reaches a source over http(s) as a password.
func TestCredentialsFor_SSH(t *testing.T) {
	ssh := CredentialsFor(&FetchOptions{URL: "git@git.example.com:o/stacks.git",
		Auth: &AuthCredentials{Username: "git", SSHPrivateKey: "KEY", Password: "PASSPHRASE", KnownHosts: "HOSTS"}})
	for repository, want := range map[string]bool{
		"ssh://git@git.example.com/o/registry.git":    true,
		"git@git.example.com:o/registry.git":          true,
		"ssh://git@git.example.com:22/o/registry.git": true,
		"ssh://git@git.example.com:2222/o/r.git":      false,
		"git@github.com:o/registry.git":               false,
		"https://git.example.com/o/registry.git":      false,
		"http://git.example.com/o/registry.git":       false,
		"git.example.com/o/registry":                  false,
	} {
		c, err := ssh(context.Background(), repository)
		if err != nil {
			t.Fatal(err)
		}
		if got := c != nil; got != want {
			t.Errorf("%s: credentials %t, want %t", repository, got, want)
			continue
		}
		if c == nil {
			continue
		}
		if string(c.SSHKey) != "KEY" || c.SSHKeyPassphrase != "PASSPHRASE" || string(c.KnownHosts) != "HOSTS" || c.SSHUser != "git" {
			t.Errorf("%s: credentials %+v", repository, c)
		}
		if c.Password != "" || c.Username != "" {
			t.Errorf("%s: the passphrase or the user would go as Basic auth: %+v", repository, c)
		}
	}

	if CredentialsFor(&FetchOptions{URL: "https://git.example.com/o/r.git", Auth: &AuthCredentials{}}) != nil {
		t.Error("a binding without credentials gives some")
	}
}
