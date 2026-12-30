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
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/api/mtls/linkca"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The paths of the link CA API of the servers.
const (
	linkStatusPath  = "/v1/mtls/link-ca/status"
	linkRequestPath = "/v1/mtls/link-ca/request"
	linkInstallPath = "/v1/mtls/link-ca"
	linkTrustPath   = "/v1/mtls/link-ca/trust"
)

// fakeLinkCA is the link CA of a region as its servers keep it, behind the
// endpoints EnsureLinkCA calls: a request makes a key and its CSR, an
// install checks the intermediate as the servers do (linkca.CheckIntermediate)
// and keeps it; the roots of a rotation follow the rules of the servers: a
// next root that a trust change sets, the switch to it by an install, the
// previous root until it is removed, and ReplaceRoot.
type fakeLinkCA struct {
	t      *testing.T
	region string

	mu          sync.Mutex
	trustDomain string
	pending     *ecdsa.PrivateKey
	certPEM     []byte
	rootPEM     []byte
	notBefore   time.Time
	notAfter    time.Time
	fingerprint string
	next        string
	previous    string
	calls       []string
	// older makes the status that of a server before NotBefore.
	older bool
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
		st := map[string]any{
			"TrustDomain": f.trustDomain, "Installed": f.certPEM != nil, "NotAfter": f.notAfter,
			"NotBefore": f.notBefore, "RootFingerprint": f.fingerprint, "Pending": f.pending != nil,
			"NextRootFingerprint": f.next, "PreviousRootFingerprint": f.previous,
		}
		if f.older {
			delete(st, "NotBefore")
		}
		out, err := json.Marshal(st)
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
		var in struct {
			CertPEM, RootPEM string
			ReplaceRoot      bool
		}
		if err := json.Unmarshal(body, &in); err != nil {
			return http.StatusBadRequest, err.Error(), nil
		}
		if f.pending == nil {
			return http.StatusBadRequest, "no request pending", nil
		}
		if err := linkca.CheckIntermediate([]byte(in.CertPEM), []byte(in.RootPEM), f.region, f.pending.Public()); err != nil {
			return http.StatusBadRequest, err.Error(), nil
		}
		fp, err := linkca.RootFingerprint([]byte(in.RootPEM))
		if err != nil {
			return http.StatusBadRequest, err.Error(), nil
		}
		switch {
		case in.ReplaceRoot:
			f.next, f.previous = "", ""
		case f.fingerprint == "" || fp == f.fingerprint:
		case fp == f.next:
			f.previous, f.next = f.fingerprint, ""
		default:
			return http.StatusConflict, "the intermediate chains to a root the region neither uses nor trusts as next", nil
		}
		f.install([]byte(in.CertPEM), []byte(in.RootPEM))
		return http.StatusOK, "{}", nil
	case http.MethodPut + " " + linkTrustPath:
		var in struct {
			NextRootPEM                string
			RemoveNext, RemovePrevious bool
		}
		if err := json.Unmarshal(body, &in); err != nil {
			return http.StatusBadRequest, err.Error(), nil
		}
		switch {
		case f.fingerprint == "":
			return http.StatusConflict, "the region has no link root yet", nil
		case in.RemoveNext:
			f.next = ""
		case in.RemovePrevious:
			f.previous = ""
		default:
			if err := linkca.CheckRoot([]byte(in.NextRootPEM)); err != nil {
				return http.StatusBadRequest, err.Error(), nil
			}
			fp, err := linkca.RootFingerprint([]byte(in.NextRootPEM))
			if err != nil || fp == f.fingerprint || fp == f.previous {
				return http.StatusBadRequest, "refused next root", nil
			}
			f.next = fp
		}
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
	f.certPEM, f.rootPEM, f.notBefore, f.notAfter, f.fingerprint, f.pending = certPEM, rootPEM, cert.NotBefore, cert.NotAfter, fp, nil
}

// setValidity has the status give another validity of the installed
// intermediate, as one signed by hand with another lifetime.
func (f *fakeLinkCA) setValidity(notBefore, notAfter time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notBefore, f.notAfter = notBefore, notAfter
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

// dropIntermediate drops the installed intermediate and makes a request,
// keeping the root, as the servers do for norca mtls link-ca request
// -force when the key of the intermediate was lost.
func (f *fakeLinkCA) dropIntermediate() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.newRequest()
	f.certPEM, f.notBefore, f.notAfter = nil, time.Time{}, time.Time{}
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
		if len(res.KeysInTheClear) != 0 || strings.Contains(res.String(), "UNENCRYPTED") {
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
		if len(res.KeysInTheClear) == 0 || !strings.Contains(res.String(), "UNENCRYPTED") {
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

		// The daemon never rewrites the root, but says that its key is in
		// the clear.
		vault := testVault(t)
		res, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{Vault: vault})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(readBytes(t, path), plain) {
			t.Fatal("a run that may not create the root rewrote its key")
		}
		if len(res.KeysInTheClear) == 0 || !strings.Contains(res.Warnings(), "UNENCRYPTED") || res.Changed() {
			t.Fatalf("daemon run: %+v", res)
		}

		res, err = EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true, Vault: vault})
		if err != nil {
			t.Fatal(err)
		}
		data := strings.TrimSpace(string(readBytes(t, path)))
		keyPEM, err := vault.Decrypt(data)
		if err != nil {
			t.Fatalf("key file %.40q: %v", data, err)
		}
		if keyPEM != string(plain) || len(res.KeysEncrypted) == 0 || !res.Changed() {
			t.Fatalf("result %+v", res)
		}
		// One line says that the other plans sharing ca_dir need this
		// master key now.
		want := "[WARN] The link root key " + path + " is now encrypted with the master key of this run: " +
			"every other plan that shares " + caDir + " needs this same master key from now on"
		if w := res.Warnings(); w != want {
			t.Fatalf("Warnings() = %q, want %q", w, want)
		}
		if !strings.Contains(res.String(), "\n"+want) {
			t.Fatalf("String() = %q", res.String())
		}

		// The next apply finds the key encrypted and says nothing more.
		res, err = EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true, Vault: vault})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.KeysEncrypted) != 0 || res.Warnings() != "" {
			t.Fatalf("second apply: %+v, warnings %q", res, res.Warnings())
		}
	})

	// apply reads the key on every run: a missing or another master key
	// fails it at once. gitops run and the daemon read it only to sign.
	for _, tt := range []struct {
		name    string
		vault   func(t *testing.T) *crypto.Vault
		wantErr string
	}{
		{"an encrypted key without the master key", func(*testing.T) *crypto.Vault { return nil }, "no master key is available"},
		{"a key encrypted with another master key", testVault,
			"most likely because another master key encrypted it: every plan that shares the link root (its ca_dir) " +
				"must use the same master key (the same --secret-key, --secret-key-file, NORCA_DEPLOYER_SECRET_KEY or .norca-deployer.key)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plan, caDir := linkPlan(t, config.LinkCAAutoGenerate)
			api := newFakeLinkCA(t, "eu")
			if _, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true, Vault: testVault(t)}); err != nil {
				t.Fatal(err)
			}
			key := readBytes(t, filepath.Join(caDir, config.LinkRootKeyFile))
			vault := tt.vault(t)

			n := api.callCount()
			_, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true, Vault: vault})
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("apply with nothing to sign: got %v, want %q", err, tt.wantErr)
			}
			sameCalls(t, api.callsSince(n), statusOnly)
			if !slices.Equal(readBytes(t, filepath.Join(caDir, config.LinkRootKeyFile)), key) {
				t.Fatal("apply rewrote the key")
			}

			// Nothing to sign: gitops run does not read the key.
			if _, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{Vault: vault}); err != nil {
				t.Fatalf("a run with nothing to sign needs no master key: %v", err)
			}
			// A request is pending: the key is needed.
			api.mu.Lock()
			api.newRequest()
			api.mu.Unlock()
			n = api.callCount()
			_, err = EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{Vault: vault})
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("got %v, want %q", err, tt.wantErr)
			}
			sameCalls(t, api.callsSince(n), statusOnly)
		})
	}

	t.Run("a key that is not the root's", func(t *testing.T) {
		plan, caDir := linkPlan(t, config.LinkCAAutoGenerate)
		now := time.Now()
		writeRoot(t, caDir, now)
		_, otherKey, err := linkca.CreateRoot(now)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(caDir, config.LinkRootKeyFile), otherKey, 0o600); err != nil {
			t.Fatal(err)
		}
		api := newFakeLinkCA(t, "eu")
		_, err = EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true, Now: now})
		if err == nil || !strings.Contains(err.Error(), "not the key of its certificate") {
			t.Fatalf("got %v", err)
		}
		sameCalls(t, api.callsSince(0), statusOnly)
	})
}

// gitops run in plan-only mode reports an intermediate that is due, and
// requests, signs and installs nothing.
func TestLinkCA_ReportOnly(t *testing.T) {
	t.Run("a region without an intermediate", func(t *testing.T) {
		plan, caDir := linkPlan(t, config.LinkCAAutoGenerate)
		writeRoot(t, caDir, time.Now())
		api := newFakeLinkCA(t, "eu")
		res, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{ReportOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		sameCalls(t, api.callsSince(0), statusOnly)
		if res.Installed || res.Changed() || res.Due != linkReasonFirst || !res.NotAfter.IsZero() {
			t.Fatalf("result %+v", res)
		}
		if s := res.String(); !strings.Contains(s, "plan-only") || strings.Contains(s, "0001") {
			t.Errorf("String() = %q", s)
		}
	})

	t.Run("a pending request", func(t *testing.T) {
		plan, _ := linkPlan(t, config.LinkCAAutoGenerate)
		api := newFakeLinkCA(t, "eu")
		if _, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true}); err != nil {
			t.Fatal(err)
		}
		first, _ := api.installed()
		api.mu.Lock()
		api.newRequest()
		api.mu.Unlock()
		n := api.callCount()
		res, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{ReportOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		sameCalls(t, api.callsSince(n), statusOnly)
		if cert, _ := api.installed(); res.Installed || res.Due != linkReasonPending || !slices.Equal(cert, first) {
			t.Fatalf("result %+v", res)
		}
		if s := res.String(); !strings.Contains(s, "plan-only") || !strings.Contains(s, "valid until") {
			t.Errorf("String() = %q", s)
		}
	})

	t.Run("never creates the root", func(t *testing.T) {
		plan, caDir := linkPlan(t, config.LinkCAAutoGenerate)
		api := newFakeLinkCA(t, "eu")
		_, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true, ReportOnly: true})
		if err == nil || !strings.Contains(err.Error(), "norca-deployer apply") {
			t.Fatalf("got %v", err)
		}
		noRoot(t, caDir)
	})
}

// An intermediate with less than a third of its lifetime left is renewed;
// one with more is kept. The lifetime is that of the status (NotAfter -
// NotBefore); a server that gives no NotBefore has two years assumed.
func TestLinkCA_RenewsPastTwoThirds(t *testing.T) {
	const day = 24 * time.Hour
	tests := []struct {
		name     string
		left     time.Duration // of the installed intermediate
		lifetime time.Duration // that the status gives; 0: as signed (two years)
		older    bool          // a server without NotBefore
		renew    bool
	}{
		{name: "less than a third left", left: 200 * day, renew: true},
		{name: "more than a third left", left: 300 * day, renew: false},
		{name: "a short one with more than a third left", left: 25 * day, lifetime: 60 * day, renew: false},
		{name: "a short one with less than a third left", left: 15 * day, lifetime: 60 * day, renew: true},
		{name: "an older server: two years assumed", left: 25 * day, lifetime: 60 * day, older: true, renew: true},
		{name: "an older server, more than a third of two years left", left: 300 * day, older: true, renew: false},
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
			if tt.lifetime != 0 {
				api.setValidity(now.Add(tt.left-tt.lifetime), now.Add(tt.left))
			}
			api.older = tt.older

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

// After the servers dropped an intermediate whose key was lost (norca mtls
// link-ca request -force), they still name the root of the region: with an
// empty ca_dir the step stops and creates no root, not even by apply, and
// with another root it stops too.
func TestLinkCA_DroppedIntermediateKeepsTheRoot(t *testing.T) {
	plan, caDir := linkPlan(t, config.LinkCAAutoGenerate)
	now := time.Now()
	api := newFakeLinkCA(t, "eu")
	theirs := api.installForeign(now)
	api.dropIntermediate()

	_, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true, Now: now})
	if err == nil {
		t.Fatal("no error with an empty ca_dir")
	}
	for _, want := range []string{theirs, caDir, "never makes a new root"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error has no %q:\n%v", want, err)
		}
	}
	noRoot(t, caDir)

	ours := writeRoot(t, caDir, now)
	_, err = EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true, Now: now})
	if err == nil {
		t.Fatal("no error with another root")
	}
	for _, want := range []string{ours, theirs, "neither trusts it as its next root", "pki rotate-link-root"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error has no %q:\n%v", want, err)
		}
	}
	sameCalls(t, api.callsSince(0), []string{"GET " + linkStatusPath, "GET " + linkStatusPath})
	if cert, _ := api.installed(); cert != nil {
		t.Fatal("an intermediate was installed")
	}
}

// After a dropped intermediate, the root of the region in ca_dir signs the
// new one: the daemon completes the recovery without making a root.
func TestLinkCA_ReinstallsAfterDroppedIntermediate(t *testing.T) {
	plan, caDir := linkPlan(t, config.LinkCAAutoGenerate)
	now := time.Now()
	api := newFakeLinkCA(t, "eu")
	if _, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true, Now: now}); err != nil {
		t.Fatal(err)
	}
	first, _ := api.installed()
	fp := api.fingerprint
	api.dropIntermediate()

	n := api.callCount()
	res, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{Now: now})
	if err != nil {
		t.Fatal(err)
	}
	sameCalls(t, api.callsSince(n), firstInstall)
	cert, _ := api.installed()
	if !res.Installed || res.RootCreated || cert == nil || slices.Equal(cert, first) || api.fingerprint != fp {
		t.Fatalf("result %+v", res)
	}
	if _, err := os.Stat(filepath.Join(caDir, config.LinkRootCertFile)); err != nil {
		t.Fatal(err)
	}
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
// one could not last longer. The result says when a root that the deployer
// does not rotate (its files named in ca) ends.
func TestLinkCA_RootExpiryCapsRenewal(t *testing.T) {
	plan, _ := linkPlan(t, "../root/link.pem,../root/link.key")
	certPath, keyPath, _ := plan.LinkRootPaths()
	now := time.Now()
	// A root of ten years with 100 days left.
	certPEM, keyPEM, err := linkca.CreateRoot(now.AddDate(-10, 0, 0).Add(100 * 24 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(certPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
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
	if !strings.Contains(res.Warning, "rotates only a link root of AUTO_GENERATE") || !strings.Contains(res.String(), res.Warning) {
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
	if !res.Installed || res.RootCreated || len(res.KeysEncrypted) != 0 || !slices.Equal(api.rootPEM, certPEM) {
		t.Fatalf("result %+v", res)
	}
	if !slices.Equal(readBytes(t, key), keyPEM) {
		t.Fatal("the user's key file was rewritten")
	}
}

// A root of which only one file is in ca_dir is an error: the step never
// writes over the half of a root.
func TestLinkCA_IncompleteRoot(t *testing.T) {
	for _, tt := range []struct{ name, missing, kept string }{
		{"a key without its certificate", config.LinkRootCertFile, config.LinkRootKeyFile},
		{"a certificate without its key", config.LinkRootKeyFile, config.LinkRootCertFile},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plan, caDir := linkPlan(t, config.LinkCAAutoGenerate)
			writeRoot(t, caDir, time.Now())
			if err := os.Remove(filepath.Join(caDir, tt.missing)); err != nil {
				t.Fatal(err)
			}
			kept := readBytes(t, filepath.Join(caDir, tt.kept))
			api := newFakeLinkCA(t, "eu")

			_, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true})
			if err == nil || !strings.Contains(err.Error(), tt.missing) {
				t.Fatalf("got %v, want an error naming %s", err, tt.missing)
			}
			if _, err := os.Stat(filepath.Join(caDir, tt.missing)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("%s was written: %v", tt.missing, err)
			}
			if !slices.Equal(readBytes(t, filepath.Join(caDir, tt.kept)), kept) {
				t.Fatalf("%s was rewritten", tt.kept)
			}
			sameCalls(t, api.callsSince(0), statusOnly)
		})
	}
}

// createLinkRoot never writes over a file: a key that is there stops it
// before anything is written, and a certificate that is there stops it
// with the key it wrote removed again.
func TestCreateLinkRoot_RefusesExistingFiles(t *testing.T) {
	for _, tt := range []struct{ name, existing string }{
		{"the key is there", config.LinkRootKeyFile},
		{"the certificate is there", config.LinkRootCertFile},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			certPath, keyPath := filepath.Join(dir, config.LinkRootCertFile), filepath.Join(dir, config.LinkRootKeyFile)
			existing := filepath.Join(dir, tt.existing)
			if err := os.WriteFile(existing, []byte("there before"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := createLinkRoot(certPath, keyPath, nil, time.Now()); !errors.Is(err, fs.ErrExist) {
				t.Fatalf("got %v, want fs.ErrExist", err)
			}
			if got := string(readBytes(t, existing)); got != "there before" {
				t.Fatalf("%s rewritten: %q", tt.existing, got)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 {
				t.Fatalf("files left: %v", entries)
			}
		})
	}
}

// The wire structs of the link CA are those of the api module: every field
// of api.MTLSLinkCAStatus goes through linkCAStatus unchanged, and an install
// sends the body api.MTLS.LinkCAInstall sends.
func TestLinkCAWireContract(t *testing.T) {
	t.Run("status", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		want := api.MTLSLinkCAStatus{
			TrustDomain: "eu.link", Installed: true, NotAfter: now.AddDate(2, 0, 0), NotBefore: now,
			RootFingerprint: "ab12", NextRootFingerprint: "cd34", PreviousRootFingerprint: "ef56", Pending: true,
		}
		if n, m := reflect.TypeFor[api.MTLSLinkCAStatus]().NumField(), reflect.TypeFor[linkCAStatus]().NumField(); n != m {
			t.Fatalf("api.MTLSLinkCAStatus has %d fields, linkCAStatus %d", n, m)
		}
		wire, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		var st linkCAStatus
		if err := json.Unmarshal(wire, &st); err != nil {
			t.Fatal(err)
		}
		back, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		var got api.MTLSLinkCAStatus
		if err := json.Unmarshal(back, &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("through linkCAStatus:\n%+v\nwant\n%+v", got, want)
		}
	})

	// The bodies of an install, with and without ReplaceRoot, and of each
	// trust change are the same from the api module and the deployer.
	t.Run("bodies", func(t *testing.T) {
		var body []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ = io.ReadAll(r.Body)
			_, _ = w.Write([]byte("{}"))
		}))
		t.Cleanup(srv.Close)
		client, err := api.NewClient(&api.Config{Address: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		same := func(call func() error, ours any) {
			t.Helper()
			if err := call(); err != nil {
				t.Fatal(err)
			}
			wire, err := json.Marshal(ours)
			if err != nil {
				t.Fatal(err)
			}
			var a, b map[string]any
			if err := json.Unmarshal(body, &a); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(wire, &b); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(a, b) {
				t.Fatalf("api sends %s, the deployer %s", body, wire)
			}
		}
		m := client.MTLS()
		same(func() error { return m.LinkCAInstall("cert", "root", nil) }, linkCAInstall{CertPEM: "cert", RootPEM: "root"})
		same(func() error {
			return m.LinkCAInstallOpts("cert", "root", &api.LinkCAInstallOptions{ReplaceRoot: true}, nil)
		}, linkCAInstall{CertPEM: "cert", RootPEM: "root", ReplaceRoot: true})
		same(func() error { return m.LinkCATrust(&api.LinkCATrustRequest{NextRootPEM: "next"}, nil) },
			linkCATrust{NextRootPEM: "next"})
		same(func() error { return m.LinkCATrust(&api.LinkCATrustRequest{RemoveNext: true}, nil) },
			linkCATrust{RemoveNext: true})
		same(func() error { return m.LinkCATrust(&api.LinkCATrustRequest{RemovePrevious: true}, nil) },
			linkCATrust{RemovePrevious: true})
		if n, m := reflect.TypeFor[api.LinkCATrustRequest]().NumField(), reflect.TypeFor[linkCATrust]().NumField(); n != m {
			t.Fatalf("api.LinkCATrustRequest has %d fields, linkCATrust %d", n, m)
		}
	})

	// The api module and the deployer call the same three paths, and the
	// reply to a request in the deployer's shape (linkCARequestReply) gives
	// both the CSR.
	t.Run("calls", func(t *testing.T) {
		const csr = "-----BEGIN CERTIFICATE REQUEST-----\ncsr\n-----END CERTIFICATE REQUEST-----\n"
		status := api.MTLSLinkCAStatus{
			TrustDomain: "eu.link", Installed: true, NotAfter: time.Now().UTC().Truncate(time.Second).AddDate(2, 0, 0),
			RootFingerprint: "ab12",
		}
		var (
			mu    sync.Mutex
			calls []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls = append(calls, r.Method+" "+r.URL.Path+" region="+r.URL.Query().Get("region"))
			mu.Unlock()
			// The headers of a query of the servers, which the api module reads.
			w.Header().Set("X-Nomad-Index", "7")
			w.Header().Set("X-Nomad-LastContact", "0")
			w.Header().Set("X-Nomad-KnownLeader", "true")
			var reply any
			switch r.Method + " " + r.URL.Path {
			case http.MethodGet + " " + linkCAStatusPath:
				reply = status
			case http.MethodPut + " " + linkCARequestPath:
				reply = linkCARequestReply{CSR: csr}
			case http.MethodPut + " " + linkCAInstallPath, http.MethodPut + " " + linkCATrustPath:
				reply = struct{}{}
			default:
				http.NotFound(w, r)
				return
			}
			if err := json.NewEncoder(w).Encode(reply); err != nil {
				t.Error(err)
			}
		}))
		t.Cleanup(srv.Close)
		want := []string{
			"GET " + linkCAStatusPath + " region=eu",
			"PUT " + linkCARequestPath + " region=eu",
			"PUT " + linkCAInstallPath + " region=eu",
			"PUT " + linkCATrustPath + " region=eu",
		}
		takeCalls := func() []string {
			mu.Lock()
			defer mu.Unlock()
			got := calls
			calls = nil
			return got
		}

		client, err := api.NewClient(&api.Config{Address: srv.URL, Region: "eu"})
		if err != nil {
			t.Fatal(err)
		}
		apiStatus, err := client.MTLS().LinkCAStatus(nil)
		if err != nil {
			t.Fatal(err)
		}
		apiCSR, err := client.MTLS().LinkCARequest(nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := client.MTLS().LinkCAInstall("cert", "root", nil); err != nil {
			t.Fatal(err)
		}
		if err := client.MTLS().LinkCATrust(&api.LinkCATrustRequest{RemovePrevious: true}, nil); err != nil {
			t.Fatal(err)
		}
		sameCalls(t, takeCalls(), want)

		ours := linkCAClient{api: &gitops.HTTPClient{BaseURL: srv.URL, HTTP: srv.Client()}, region: "eu"}
		st, err := ours.status(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		ourCSR, err := ours.request(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := ours.install(t.Context(), []byte("cert"), []byte("root"), false); err != nil {
			t.Fatal(err)
		}
		if err := ours.trust(t.Context(), linkCATrust{RemovePrevious: true}); err != nil {
			t.Fatal(err)
		}
		sameCalls(t, takeCalls(), want)

		if apiCSR != csr || ourCSR != csr {
			t.Fatalf("CSR: api %q, deployer %q, want %q", apiCSR, ourCSR, csr)
		}
		if !reflect.DeepEqual(*apiStatus, status) || st.TrustDomain != status.TrustDomain || !st.NotAfter.Equal(status.NotAfter) ||
			st.RootFingerprint != status.RootFingerprint || !st.Installed {
			t.Fatalf("status: api %+v, deployer %+v, want %+v", *apiStatus, st, status)
		}
	})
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
