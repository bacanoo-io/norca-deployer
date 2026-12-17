// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api/mtls/linkca"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The paths of the link CA API of the servers.
const (
	linkStatusPath  = "/v1/mtls/link-ca/status"
	linkRequestPath = "/v1/mtls/link-ca/request"
	linkInstallPath = "/v1/mtls/link-ca"
)

// fakeLinkCA is the link CA of a region as its servers keep it, behind the
// endpoints EnsureLinkCA calls: a request makes a key and its CSR, an
// install checks the intermediate as the servers do (linkca.CheckIntermediate)
// and keeps it.
type fakeLinkCA struct {
	t      *testing.T
	region string

	mu          sync.Mutex
	trustDomain string
	pending     *ecdsa.PrivateKey
	certPEM     []byte
	rootPEM     []byte
	notAfter    time.Time
	fingerprint string
	calls       []string
}

func newFakeLinkCA(t *testing.T, region string) *fakeLinkCA {
	t.Helper()
	td, err := linkca.TrustDomain(region)
	if err != nil {
		t.Fatal(err)
	}
	return &fakeLinkCA{t: t, region: region, trustDomain: td}
}

func (f *fakeLinkCA) API(_ context.Context, method, path string, body []byte) (int, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, query, _ := strings.Cut(path, "?")
	q, err := url.ParseQuery(query)
	if err != nil || q.Get("region") != f.region {
		return http.StatusBadRequest, "the call names no region or another one: " + path, nil
	}
	f.calls = append(f.calls, method+" "+p)
	switch method + " " + p {
	case http.MethodGet + " " + linkStatusPath:
		out, err := json.Marshal(map[string]any{
			"TrustDomain": f.trustDomain, "Installed": f.certPEM != nil, "NotAfter": f.notAfter,
			"RootFingerprint": f.fingerprint, "Pending": f.pending != nil,
		})
		if err != nil {
			return 0, "", err
		}
		return http.StatusOK, string(out), nil
	case http.MethodPut + " " + linkRequestPath:
		csr := f.newRequest()
		out, err := json.Marshal(map[string]string{"CSR": csr})
		if err != nil {
			return 0, "", err
		}
		return http.StatusOK, string(out), nil
	case http.MethodPut + " " + linkInstallPath:
		var in struct{ CertPEM, RootPEM string }
		if err := json.Unmarshal(body, &in); err != nil {
			return http.StatusBadRequest, err.Error(), nil
		}
		if f.pending == nil {
			return http.StatusBadRequest, "no request pending", nil
		}
		if err := linkca.CheckIntermediate([]byte(in.CertPEM), []byte(in.RootPEM), f.region, f.pending.Public()); err != nil {
			return http.StatusBadRequest, err.Error(), nil
		}
		f.install([]byte(in.CertPEM), []byte(in.RootPEM))
		return http.StatusOK, "{}", nil
	}
	return http.StatusNotFound, "no such path", nil
}

// newRequest makes the key of a request and returns its CSR; the caller
// holds mu.
func (f *fakeLinkCA) newRequest() string {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		f.t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "ignored"}}, key)
	if err != nil {
		f.t.Fatal(err)
	}
	f.pending = key
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
}

// install keeps an intermediate and its root; the caller holds mu.
func (f *fakeLinkCA) install(certPEM, rootPEM []byte) {
	block, _ := pem.Decode(certPEM)
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		f.t.Fatal(err)
	}
	fp, err := linkca.RootFingerprint(rootPEM)
	if err != nil {
		f.t.Fatal(err)
	}
	f.certPEM, f.rootPEM, f.notAfter, f.fingerprint, f.pending = certPEM, rootPEM, cert.NotAfter, fp, nil
}

// installForeign gives the region an intermediate of another root, made
// here, and returns the fingerprint of that root.
func (f *fakeLinkCA) installForeign(now time.Time) string {
	rootPEM, keyPEM, err := linkca.CreateRoot(now)
	if err != nil {
		f.t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	csr := f.newRequest()
	certPEM, err := linkca.SignIntermediate([]byte(csr), rootPEM, keyPEM, f.region, now)
	if err != nil {
		f.t.Fatal(err)
	}
	f.install(certPEM, rootPEM)
	return f.fingerprint
}

// callsSince returns the calls after the first n.
func (f *fakeLinkCA) callsSince(n int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls[n:])
}

func (f *fakeLinkCA) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeLinkCA) installed() (certPEM []byte, notAfter time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.certPEM, f.notAfter
}

var (
	firstInstall = []string{"GET " + linkStatusPath, "PUT " + linkRequestPath, "PUT " + linkInstallPath}
	statusOnly   = []string{"GET " + linkStatusPath}
)

// linkPlan writes a plan of region eu with security.region_links (ca), in
// a directory of its own next to the link-ca directory that ca_dir names,
// as the plans of the regions share it; it returns the plan and ca_dir.
func linkPlan(t *testing.T, ca string) (*config.DeploymentPlan, string) {
	t.Helper()
	base := t.TempDir()
	dir := filepath.Join(base, "eu")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	links := "{ca: " + ca + ", ca_dir: ../link-ca}"
	if ca != config.LinkCAAutoGenerate {
		links = "{ca: '" + ca + "'}"
	}
	yaml := "metadata: {name: prod, region: eu}\nrelease: {version: v0.2.0}\nsecurity:\n  region_links: " + links +
		"\ninventory:\n  masters:\n    - {host: 10.0.0.1, hostname: s1}\n"
	path := filepath.Join(dir, "plan.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return loadPlanFile(t, path), filepath.Join(base, "link-ca")
}

// writeRoot writes a new link root valid from now into ca_dir, its key in
// the clear, and returns its fingerprint.
func writeRoot(t *testing.T, caDir string, now time.Time) string {
	t.Helper()
	certPEM, keyPEM, err := linkca.CreateRoot(now)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(caDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(caDir, config.LinkRootCertFile), certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(caDir, config.LinkRootKeyFile), keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	fp, err := linkca.RootFingerprint(certPEM)
	if err != nil {
		t.Fatal(err)
	}
	return fp
}

func readBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// noRoot fails the test when ca_dir holds a file of a link root.
func noRoot(t *testing.T, caDir string) {
	t.Helper()
	for _, name := range []string{config.LinkRootCertFile, config.LinkRootKeyFile} {
		if _, err := os.Stat(filepath.Join(caDir, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: %v, want no file", name, err)
		}
	}
}

func sameCalls(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// An empty ca_dir and a region without an intermediate: apply creates the
// root and installs the intermediate it signs. The next run changes nothing.
func TestLinkCA_CreatesRootOnce(t *testing.T) {
	plan, caDir := linkPlan(t, config.LinkCAAutoGenerate)
	api := newFakeLinkCA(t, "eu")
	now := time.Now()

	res, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	sameCalls(t, api.callsSince(0), firstInstall)
	certPEM := readBytes(t, filepath.Join(caDir, config.LinkRootCertFile))
	keyPEM := readBytes(t, filepath.Join(caDir, config.LinkRootKeyFile))
	fp, err := linkca.RootFingerprint(certPEM)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		t.Fatalf("the root files are no pair: %v", err)
	}
	if !res.RootCreated || !res.Installed || res.RootFingerprint != fp || res.TrustDomain != "eu.link" {
		t.Fatalf("result %+v, root %s", res, fp)
	}
	if api.fingerprint != fp || !slices.Equal(api.rootPEM, certPEM) {
		t.Fatalf("the region has root %s, ca_dir %s", api.fingerprint, fp)
	}
	cert, notAfter := api.installed()
	if want := now.UTC().Truncate(time.Second).AddDate(2, 0, 0); !notAfter.Equal(want) || !res.NotAfter.Equal(want) {
		t.Fatalf("the intermediate ends %s (result %s), want %s", notAfter, res.NotAfter, want)
	}
	if s := res.String(); !strings.Contains(s, "created") || !strings.Contains(s, "installed") {
		t.Errorf("String() = %q", s)
	}

	n := api.callCount()
	res, err = EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true, Now: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	sameCalls(t, api.callsSince(n), statusOnly)
	if res.RootCreated || res.Installed || res.Changed() {
		t.Fatalf("second run: %+v", res)
	}
	if again, _ := api.installed(); !slices.Equal(again, cert) {
		t.Fatal("the second run installed another intermediate")
	}
	if !slices.Equal(readBytes(t, filepath.Join(caDir, config.LinkRootCertFile)), certPEM) ||
		!slices.Equal(readBytes(t, filepath.Join(caDir, config.LinkRootKeyFile)), keyPEM) {
		t.Fatal("the second run rewrote the root")
	}
}

// With a master key the root key is written in the !enc: form of the
// generated values; without one it is PEM, readable by its owner only.
func TestLinkCA_KeyEncryptedWithMasterKey(t *testing.T) {
	t.Run("with a master key", func(t *testing.T) {
		plan, caDir := linkPlan(t, config.LinkCAAutoGenerate)
		vault := testVault(t)
		res, err := EnsureLinkCA(t.Context(), plan, newFakeLinkCA(t, "eu"), LinkCAOptions{MayCreateRoot: true, Vault: vault})
		if err != nil {
			t.Fatal(err)
		}
		data := string(readBytes(t, filepath.Join(caDir, config.LinkRootKeyFile)))
		if !strings.HasPrefix(data, crypto.EncryptedPrefix) {
			t.Fatalf("key file: %.40q", data)
		}
		keyPEM, err := vault.Decrypt(strings.TrimSpace(data))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tls.X509KeyPair(readBytes(t, filepath.Join(caDir, config.LinkRootCertFile)), []byte(keyPEM)); err != nil {
			t.Fatalf("the decrypted key is not the root's: %v", err)
		}
		if res.KeyInTheClear || strings.Contains(res.String(), "UNENCRYPTED") {
			t.Errorf("result %+v: %s", res, res)
		}
	})

	t.Run("without a master key", func(t *testing.T) {
		plan, caDir := linkPlan(t, config.LinkCAAutoGenerate)
		res, err := EnsureLinkCA(t.Context(), plan, newFakeLinkCA(t, "eu"), LinkCAOptions{MayCreateRoot: true})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(caDir, config.LinkRootKeyFile)
		if data := string(readBytes(t, path)); !strings.HasPrefix(data, "-----BEGIN PRIVATE KEY-----") {
			t.Fatalf("key file: %.40q", data)
		}
		if runtime.GOOS != "windows" { // Windows has no POSIX modes
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if mode := info.Mode().Perm(); mode != 0o600 {
				t.Fatalf("mode %o, want 600", mode)
			}
		}
		if !res.KeyInTheClear || !strings.Contains(res.String(), "UNENCRYPTED") {
			t.Errorf("result %+v: %s", res, res)
		}
	})

	t.Run("a key in the clear is encrypted once apply has a master key", func(t *testing.T) {
		plan, caDir := linkPlan(t, config.LinkCAAutoGenerate)
		api := newFakeLinkCA(t, "eu")
		if _, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true}); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(caDir, config.LinkRootKeyFile)
		plain := readBytes(t, path)

		// The daemon never rewrites the root.
		vault := testVault(t)
		if _, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{Vault: vault}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(readBytes(t, path), plain) {
			t.Fatal("a run that may not create the root rewrote its key")
		}

		res, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true, Vault: vault})
		if err != nil {
			t.Fatal(err)
		}
		data := strings.TrimSpace(string(readBytes(t, path)))
		keyPEM, err := vault.Decrypt(data)
		if err != nil {
			t.Fatalf("key file %.40q: %v", data, err)
		}
		if keyPEM != string(plain) || !res.KeyEncrypted || !res.Changed() {
			t.Fatalf("result %+v", res)
		}
	})

	t.Run("an encrypted key without the master key", func(t *testing.T) {
		plan, _ := linkPlan(t, config.LinkCAAutoGenerate)
		api := newFakeLinkCA(t, "eu")
		vault := testVault(t)
		if _, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true, Vault: vault}); err != nil {
			t.Fatal(err)
		}
		// Nothing to sign: the key is not read.
		if _, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{}); err != nil {
			t.Fatalf("a run with nothing to sign needs no master key: %v", err)
		}
		// A request is pending: the key is needed.
		api.mu.Lock()
		api.newRequest()
		api.mu.Unlock()
		_, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{})
		if err == nil || !strings.Contains(err.Error(), "master key") {
			t.Fatalf("got %v, want the missing master key", err)
		}
	})
}

// An intermediate with less than a third of its lifetime left is renewed;
// one with more is kept.
func TestLinkCA_RenewsPastTwoThirds(t *testing.T) {
	tests := []struct {
		name  string
		left  time.Duration // of the installed intermediate
		renew bool
	}{
		{"less than a third left", 200 * 24 * time.Hour, true},
		{"more than a third left", 300 * 24 * time.Hour, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan, _ := linkPlan(t, config.LinkCAAutoGenerate)
			api := newFakeLinkCA(t, "eu")
			now := time.Now()
			// The first intermediate was signed two years before it ends.
			signed := now.Add(tt.left).AddDate(-2, 0, 0)
			if _, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true, Now: signed}); err != nil {
				t.Fatal(err)
			}
			first, _ := api.installed()

			n := api.callCount()
			res, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{Now: now})
			if err != nil {
				t.Fatal(err)
			}
			cert, notAfter := api.installed()
			if !tt.renew {
				sameCalls(t, api.callsSince(n), statusOnly)
				if res.Installed || !slices.Equal(cert, first) {
					t.Fatalf("renewed: %+v", res)
				}
				return
			}
			sameCalls(t, api.callsSince(n), firstInstall)
			if want := now.UTC().Truncate(time.Second).AddDate(2, 0, 0); !res.Installed || !notAfter.Equal(want) {
				t.Fatalf("result %+v, the intermediate ends %s, want %s", res, notAfter, want)
			}
			if !strings.Contains(res.Reason, "third") {
				t.Errorf("reason %q", res.Reason)
			}
		})
	}
}

// A region whose intermediate chains to another root than the one of
// ca_dir: the step stops with both fingerprints and ca_dir, and changes
// nothing.
func TestLinkCA_RefusesForeignRoot(t *testing.T) {
	plan, caDir := linkPlan(t, config.LinkCAAutoGenerate)
	now := time.Now()
	ours := writeRoot(t, caDir, now)
	api := newFakeLinkCA(t, "eu")
	theirs := api.installForeign(now)
	cert, _ := api.installed()

	_, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true, Now: now})
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{ours, theirs, caDir} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error has no %q:\n%v", want, err)
		}
	}
	sameCalls(t, api.callsSince(0), statusOnly)
	if again, _ := api.installed(); !slices.Equal(again, cert) {
		t.Fatal("the intermediate was replaced")
	}
}

// No root in ca_dir, and the region has an intermediate: the step stops,
// and no root is created, not even by apply.
func TestLinkCA_RefusesMissingRootWithIntermediate(t *testing.T) {
	plan, caDir := linkPlan(t, config.LinkCAAutoGenerate)
	api := newFakeLinkCA(t, "eu")
	theirs := api.installForeign(time.Now())

	_, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true})
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{theirs, caDir} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error has no %q:\n%v", want, err)
		}
	}
	sameCalls(t, api.callsSince(0), statusOnly)
	noRoot(t, caDir)
}

// gitops run and gitops daemon never create a root: with an empty ca_dir
// the error says to run apply.
func TestLinkCA_DaemonNeverCreatesRoot(t *testing.T) {
	plan, caDir := linkPlan(t, config.LinkCAAutoGenerate)
	api := newFakeLinkCA(t, "eu")

	_, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{})
	if err == nil || !strings.Contains(err.Error(), "norca-deployer apply") {
		t.Fatalf("got %v, want an error that says to run apply", err)
	}
	sameCalls(t, api.callsSince(0), statusOnly)
	noRoot(t, caDir)
}

// A request that waits for its intermediate (norca mtls link-ca request)
// is completed: it is how an operator renews before the time.
func TestLinkCA_CompletesAPendingRequest(t *testing.T) {
	plan, _ := linkPlan(t, config.LinkCAAutoGenerate)
	api := newFakeLinkCA(t, "eu")
	if _, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true}); err != nil {
		t.Fatal(err)
	}
	first, _ := api.installed()
	if code, out, err := api.API(t.Context(), http.MethodPut, linkRequestPath+"?region=eu", nil); err != nil || code != http.StatusOK {
		t.Fatalf("request: %d %s %v", code, out, err)
	}

	n := api.callCount()
	res, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sameCalls(t, api.callsSince(n), firstInstall)
	if cert, _ := api.installed(); !res.Installed || slices.Equal(cert, first) || !strings.Contains(res.Reason, "pending") {
		t.Fatalf("result %+v", res)
	}
}

// An intermediate that already ends with its root is not renewed: a new
// one could not last longer. The result says when the root ends.
func TestLinkCA_RootExpiryCapsRenewal(t *testing.T) {
	plan, caDir := linkPlan(t, config.LinkCAAutoGenerate)
	now := time.Now()
	// A root of ten years with 100 days left.
	writeRoot(t, caDir, now.AddDate(-10, 0, 0).Add(100*24*time.Hour))
	api := newFakeLinkCA(t, "eu")
	res, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Installed {
		t.Fatalf("first run: %+v", res)
	}
	first, _ := api.installed()

	n := api.callCount()
	res, err = EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{Now: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	sameCalls(t, api.callsSince(n), statusOnly)
	if cert, _ := api.installed(); res.Installed || !slices.Equal(cert, first) {
		t.Fatalf("renewed: %+v", res)
	}
	if !strings.Contains(res.Warning, "link root") || !strings.Contains(res.String(), res.Warning) {
		t.Fatalf("warning %q, String() %q", res.Warning, res)
	}
}

// ca names the files of an existing root: it is used as it is and never
// written; files that are not there are an error, even for apply.
func TestLinkCA_FilesOfARoot(t *testing.T) {
	plan, _ := linkPlan(t, "../root/link.pem,../root/link.key")
	cert, key, auto := plan.LinkRootPaths()
	if auto {
		t.Fatal("the files of ca are AUTO_GENERATE")
	}
	api := newFakeLinkCA(t, "eu")

	_, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true})
	if err == nil || !strings.Contains(err.Error(), cert) {
		t.Fatalf("got %v, want an error naming %s", err, cert)
	}
	if _, err := os.Stat(filepath.Dir(cert)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the directory of the root was made: %v", err)
	}

	certPEM, keyPEM, err := linkca.CreateRoot(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cert), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cert, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true, Vault: testVault(t)})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Installed || res.RootCreated || res.KeyEncrypted || !slices.Equal(api.rootPEM, certPEM) {
		t.Fatalf("result %+v", res)
	}
	if !slices.Equal(readBytes(t, key), keyPEM) {
		t.Fatal("the user's key file was rewritten")
	}
}

// A root of which only one file is in ca_dir is an error: the step never
// writes over the half of a root.
func TestLinkCA_IncompleteRoot(t *testing.T) {
	plan, caDir := linkPlan(t, config.LinkCAAutoGenerate)
	writeRoot(t, caDir, time.Now())
	if err := os.Remove(filepath.Join(caDir, config.LinkRootCertFile)); err != nil {
		t.Fatal(err)
	}
	key := readBytes(t, filepath.Join(caDir, config.LinkRootKeyFile))
	api := newFakeLinkCA(t, "eu")

	_, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true})
	if err == nil || !strings.Contains(err.Error(), config.LinkRootCertFile) {
		t.Fatalf("got %v, want an error naming %s", err, config.LinkRootCertFile)
	}
	if _, err := os.Stat(filepath.Join(caDir, config.LinkRootCertFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a certificate was written: %v", err)
	}
	if !slices.Equal(readBytes(t, filepath.Join(caDir, config.LinkRootKeyFile)), key) {
		t.Fatal("the key was rewritten")
	}
	if got := api.callsSince(0); slices.Contains(got, "PUT "+linkRequestPath) {
		t.Fatalf("calls: %v", got)
	}
}

// The servers name the trust domain of their region: another one than the
// plan's region has is an error (the plan reaches another region).
func TestLinkCA_OtherTrustDomain(t *testing.T) {
	plan, caDir := linkPlan(t, config.LinkCAAutoGenerate)
	api := newFakeLinkCA(t, "eu")
	api.trustDomain = "us-east.link"
	_, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true})
	if err == nil || !strings.Contains(err.Error(), "us-east.link") {
		t.Fatalf("got %v", err)
	}
	noRoot(t, caDir)
}

// A plan without region_links has no link CA step.
func TestLinkCA_NotConfigured(t *testing.T) {
	plan := loadPlan(t, "metadata: {name: prod, region: eu.west}\nrelease: {version: v0.2.0}\ninventory:\n  masters:\n    - {host: 10.0.0.1, hostname: s1}\n")
	api := newFakeLinkCA(t, "eu")
	res, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true})
	if err != nil || res.Changed() || api.callCount() != 0 {
		t.Fatalf("result %+v, err %v, calls %v", res, err, api.callsSince(0))
	}
}

// apply runs the step through the CLI of the first server, with the
// management token; without one it skips it, as the other steps that need
// the token.
func TestApplyLinkCA(t *testing.T) {
	plan := strings.Replace(bootstrapPlan, "security:\n", "security:\n  region_links: {ca: AUTO_GENERATE, ca_dir: link-ca}\n", 1)

	t.Run("installs through the first server", func(t *testing.T) {
		r, first, api := bootstrapRunner(t, plan)
		region := newFakeLinkCA(t, "eu")
		region.mu.Lock()
		csr := region.newRequest()
		region.mu.Unlock()
		body, err := json.Marshal(map[string]string{"CSR": csr})
		if err != nil {
			t.Fatal(err)
		}
		api.answers["GET "+linkStatusPath] = `< HTTP/1.1 200 OK
{"TrustDomain":"eu.link","Installed":false,"NotAfter":"0001-01-01T00:00:00Z","RootFingerprint":"","Pending":false}`
		api.answers["PUT "+linkRequestPath] = "< HTTP/1.1 200 OK\n" + string(body)
		if err := r.applyLinkCA(first, "token"); err != nil {
			t.Fatal(err)
		}
		want := []string{"GET " + linkStatusPath + "?region=eu", "PUT " + linkRequestPath + "?region=eu", "PUT " + linkInstallPath + "?region=eu"}
		if got := strings.Join(api.calls, "\n"); got != strings.Join(want, "\n") {
			t.Fatalf("calls:\n%s", got)
		}
		var in struct{ CertPEM, RootPEM string }
		if err := json.Unmarshal([]byte(api.bodies["PUT "+linkInstallPath+"?region=eu"]), &in); err != nil {
			t.Fatal(err)
		}
		rootPEM := readBytes(t, filepath.Join(r.plan.BaseDir(), "link-ca", config.LinkRootCertFile))
		if in.RootPEM != string(rootPEM) {
			t.Fatal("the install sends another root than ca_dir has")
		}
		if err := linkca.CheckIntermediate([]byte(in.CertPEM), rootPEM, "eu", region.pending.Public()); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("an error of the servers stops the apply", func(t *testing.T) {
		r, first, api := bootstrapRunner(t, plan)
		api.answers["GET "+linkStatusPath] = "< HTTP/1.1 403 Forbidden\nPermission denied"
		err := r.applyLinkCA(first, "token")
		if err == nil || !strings.Contains(err.Error(), "403") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("without a management token nothing is called", func(t *testing.T) {
		r, first, api := bootstrapRunner(t, plan)
		if err := r.applyLinkCA(first, ""); err != nil {
			t.Fatal(err)
		}
		if len(api.calls) != 0 {
			t.Fatalf("calls: %v", api.calls)
		}
	})

	t.Run("a plan without region_links has nothing to do", func(t *testing.T) {
		r, first, api := bootstrapRunner(t, bootstrapPlan)
		if err := r.applyLinkCA(first, "token"); err != nil {
			t.Fatal(err)
		}
		if len(api.calls) != 0 {
			t.Fatalf("calls: %v", api.calls)
		}
	})
}
