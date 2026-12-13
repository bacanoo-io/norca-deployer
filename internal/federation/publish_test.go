// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package federation_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/bacanoo-io/norca/norca/api"
	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/fedpackage"
	"github.com/bacanoo-io/norca/rigger/sign"

	"github.com/bacanoo-io/norca-deployer/internal/federation"
)

// keyPassword is the password of the signing keys of the tests.
const keyPassword = "test password"

// fedStack is a configuration package at the root of its files: the stack
// federation of norca-system with the release ns of the local module that
// makes the namespace team, the module web of one job, which only the module
// blocks of extra use, and the files of more.
func fedStack(extra string, more map[string]string) fstest.MapFS {
	files := fstest.MapFS{
		"stack.hcl": {Data: []byte("rigger {\n  name      = \"federation\"\n  namespace = \"norca-system\"\n}\n\n" +
			"module \"ns\" {\n  source = \"./modules/ns\"\n}\n" + extra)},
		"modules/ns/metadata.hcl":       {Data: []byte("module {\n  name    = \"ns\"\n  version = \"1.0.0\"\n}\n")},
		"modules/ns/team.namespace.hcl": {Data: []byte("namespace \"team\" {\n  description = \"the team\"\n}\n")},
		"modules/web/metadata.hcl":      {Data: []byte("module {\n  name    = \"web\"\n  version = \"1.0.0\"\n}\n")},
		"modules/web/web.norca.hcl": {Data: []byte(`job "web" {
  datacenters = ["dc1"]

  group "web" {
    task "web" {
      driver = "mock_driver"
    }
  }
}
`)},
	}
	for name, text := range more {
		files[name] = &fstest.MapFile{Data: []byte(text)}
	}

	return files
}

// workerStack is fedStack with the release worker of the module web, which
// the variable enable_worker turns on, and the region files of regions
// (region name to the text of its file).
func workerStack(regions map[string]string) fstest.MapFS {
	more := map[string]string{"variables.hcl": "variable \"enable_worker\" {\n  default = false\n}\n"}
	for region, text := range regions {
		more["regions/"+region+".vars.hcl"] = text
	}

	return fedStack("\nmodule \"worker\" {\n  source  = \"./modules/web\"\n  enabled = var.enable_worker\n}\n", more)
}

// writeStack writes the files into a new directory and returns it.
func writeStack(t *testing.T, files fstest.MapFS) string {
	t.Helper()

	dir := t.TempDir()
	if err := os.CopyFS(dir, files); err != nil {
		t.Fatal(err)
	}

	return dir
}

// testKey is a signing key of the tests: its encrypted PEM and the PEM of
// its public key.
type testKey struct {
	pem       []byte
	publicPEM string
}

func newTestKey(t *testing.T) testKey {
	t.Helper()

	key, err := sign.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	text, err := sign.MarshalPrivateKey(key, []byte(keyPassword))
	if err != nil {
		t.Fatal(err)
	}

	pub, err := sign.MarshalPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	return testKey{pem: text, publicPEM: string(pub)}
}

func newEngine(t *testing.T) *rigger.Engine {
	t.Helper()

	eng, err := federation.NewEngine(slog.New(slog.DiscardHandler), nil)
	if err != nil {
		t.Fatal(err)
	}

	return eng
}

// testLineage is the lineage of the config of the fake origin.
const testLineage = "6f1c0c1e-5a0b-4d0e-9d3a-0a1b2c3d4e5f"

// fakeAPI is the federation endpoints of a region that is the origin, whose
// next pair is next. It records the publishes.
type fakeAPI struct {
	current   api.FederationCurrent
	published []*api.FederationPublishRequest
}

func newFakeAPI(next api.FederationPair) *fakeAPI {
	return &fakeAPI{current: api.FederationCurrent{
		Region: "us", Origin: "us", Regions: []string{"eu", "us"}, Next: next, Lineage: testLineage,
	}}
}

func (f *fakeAPI) Current(*api.QueryOptions) (*api.FederationCurrent, *api.QueryMeta, error) {
	c := f.current

	return &c, &api.QueryMeta{}, nil
}

func (f *fakeAPI) Publish(req *api.FederationPublishRequest, _ *api.WriteOptions) (*api.FederationPublishResponse, *api.WriteMeta, error) {
	f.published = append(f.published, req)

	return &api.FederationPublishResponse{
		Pointer: api.FederationPointer{
			Epoch: req.Epoch, Version: req.Version, Digest: req.Digest,
			Object: fmt.Sprintf("%d.%d-%s", req.Epoch, req.Version, req.Digest),
		},
		Warnings: []string{"a warning of the server"},
	}, &api.WriteMeta{}, nil
}

func (f *fakeAPI) History(*api.QueryOptions) ([]*api.FederationHistoryItem, *api.QueryMeta, error) {
	return nil, nil, errors.New("History is not used by a publish")
}

func (f *fakeAPI) OriginCheck(*api.WriteOptions) (*api.FederationOriginCheck, *api.WriteMeta, error) {
	return nil, nil, errors.New("OriginCheck is not used by a publish")
}

func (f *fakeAPI) Binding(context.Context) (*federation.BindingView, error) {
	return nil, errors.New("Binding is not used by a publish")
}

// publish publishes the stack of dir with key through fake.
func publish(t *testing.T, fake *fakeAPI, key testKey, o federation.PublishOptions) (*api.FederationPublishResponse, error) {
	t.Helper()

	o.KeyPEM, o.KeyPassword = key.pem, []byte(keyPassword)
	p := &federation.Publisher{Engine: newEngine(t), API: fake}

	return p.Publish(t.Context(), o)
}

// vendoredDigest is the digest of the stack of dir vendored and loaded from
// the vendored files, at their root.
func vendoredDigest(t *testing.T, dir string) string {
	t.Helper()

	eng := newEngine(t)

	v, diags := eng.VendorStack(t.Context(), os.DirFS(dir), ".")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	files := fstest.MapFS{}
	for name, data := range v.Files {
		files[name] = &fstest.MapFile{Data: data}
	}

	st, diags := eng.LoadStack(t.Context(), files, ".")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	digest, err := st.Digest()
	if err != nil {
		t.Fatal(err)
	}

	return digest
}

func TestPublish_SendsNextPair(t *testing.T) {
	t.Parallel()

	dir := writeStack(t, fedStack("", nil))
	key := newTestKey(t)
	fake := newFakeAPI(api.FederationPair{Epoch: 2, Version: 7})

	resp, err := publish(t, fake, key, federation.PublishOptions{Dir: dir, Message: "the team namespace"})
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}

	if len(fake.published) != 1 {
		t.Fatalf("%d publishes, want 1", len(fake.published))
	}

	req := fake.published[0]
	if req.Epoch != 2 || req.Version != 7 {
		t.Errorf("published as %d.%d, want 2.7", req.Epoch, req.Version)
	}

	if req.Message != "the team namespace" {
		t.Errorf("message %q, want %q", req.Message, "the team namespace")
	}

	if !slices.Equal(req.PublicKeys, []string{key.publicPEM}) {
		t.Errorf("public keys %q, want the key's", req.PublicKeys)
	}

	if want := vendoredDigest(t, dir); req.Digest != want {
		t.Errorf("digest %s, want the vendored stack's %s", req.Digest, want)
	}

	// The server's view: the envelope's stack loads at the root of its
	// files with the digest of the request, and the signature signs that
	// digest for the pair 2.7 and no other.
	archive, sigs, err := fedpackage.Read(req.Package)
	if err != nil {
		t.Fatalf("fedpackage.Read: %v", err)
	}

	st, diags := newEngine(t).LoadStackFiles(t.Context(), archive)
	if diags.HasErrors() {
		t.Fatalf("LoadStackFiles: %v", diags)
	}

	if st.Dir() != "." {
		t.Errorf("the stack of the package is in %q, want the root", st.Dir())
	}

	if digest, err := st.Digest(); err != nil || digest != req.Digest {
		t.Errorf("the stack of the package has the digest %s (%v), want %s", digest, err, req.Digest)
	}

	pub, err := sign.ParsePublicKey([]byte(key.publicPEM))
	if err != nil {
		t.Fatal(err)
	}

	if signers := sign.VerifyStatement(req.Digest, "federation", "2.7", testLineage, sigs, []sign.PublicKey{pub}); !slices.Equal(signers, []string{pub.ID}) {
		t.Errorf("signers for 2.7 of the lineage of the origin: %q, want %q", signers, pub.ID)
	}

	if signers := sign.VerifyStatement(req.Digest, "federation", "2.6", testLineage, sigs, []sign.PublicKey{pub}); len(signers) != 0 {
		t.Errorf("signers for 2.6: %q, want none", signers)
	}

	// The statement is bound to the config it was published in: it does
	// not count for the same pair of a config made again.
	const other = "0b7e4c52-91aa-4f6d-8c11-7d2e5f3a9b60"
	if signers := sign.VerifyStatement(req.Digest, "federation", "2.7", other, sigs, []sign.PublicKey{pub}); len(signers) != 0 {
		t.Errorf("signers for 2.7 of another lineage: %q, want none", signers)
	}

	if resp.Pointer.Epoch != 2 || resp.Pointer.Version != 7 || resp.Pointer.Digest != req.Digest {
		t.Errorf("pointer %+v, want 2.7 with the digest of the request", resp.Pointer)
	}
}

func TestPublish_RegionFileRefused(t *testing.T) {
	t.Parallel()

	dir := writeStack(t, workerStack(map[string]string{
		"eu": "enable_worker = false\n",
		"us": "enable_worker = true\n",
	}))
	fake := newFakeAPI(api.FederationPair{Epoch: 1, Version: 1})

	_, err := publish(t, fake, newTestKey(t), federation.PublishOptions{Dir: dir})
	if err == nil {
		t.Fatal("Publish of a package whose region file turns on a job: no error")
	}

	t.Logf("the refusal: %v", err)

	if !strings.Contains(err.Error(), "region us") || strings.Contains(err.Error(), "region eu") {
		t.Errorf("error %q, want one that names the region us only", err)
	}

	if len(fake.published) != 0 {
		t.Errorf("%d publishes, want none", len(fake.published))
	}
}

// Each region's federation run applies only the stack federation of the
// namespace norca-system: a publish refuses another stack before it sends
// anything, with the message of the servers.
func TestPublish_StackRefused(t *testing.T) {
	t.Parallel()

	const defaultBlock = "rigger {\n  name      = \"federation\"\n  namespace = \"norca-system\"\n}\n"

	cases := []struct {
		name  string
		block string
		want  string
	}{
		{
			name:  "another name",
			block: "rigger {\n  name      = \"federation-config\"\n  namespace = \"norca-system\"\n}\n",
			want: `the stack of the package is "federation-config" in the namespace "norca-system": ` +
				`a federation stack is "federation" in the namespace "norca-system"`,
		},
		{
			name:  "another namespace",
			block: "rigger {\n  name      = \"federation\"\n  namespace = \"default\"\n}\n",
			want: `the stack of the package is "federation" in the namespace "default": ` +
				`a federation stack is "federation" in the namespace "norca-system"`,
		},
		{
			name:  "no namespace",
			block: "rigger {\n  name = \"federation\"\n}\n",
			want: `the stack of the package is "federation" in the namespace "default": ` +
				`a federation stack is "federation" in the namespace "norca-system"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			files := fedStack("", nil)
			files["stack.hcl"].Data = []byte(strings.Replace(string(files["stack.hcl"].Data), defaultBlock, tc.block, 1))
			fake := newFakeAPI(api.FederationPair{Epoch: 1, Version: 1})

			_, err := publish(t, fake, newTestKey(t), federation.PublishOptions{Dir: writeStack(t, files)})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Publish: %v, want an error with %q", err, tc.want)
			}

			if len(fake.published) != 0 {
				t.Errorf("%d publishes, want none", len(fake.published))
			}
		})
	}
}

func TestPublish_DigestCoversRegionFiles(t *testing.T) {
	t.Parallel()

	digest := func(euFile string) string {
		dir := writeStack(t, workerStack(map[string]string{"eu": euFile, "us": "enable_worker = false\n"}))
		fake := newFakeAPI(api.FederationPair{Epoch: 1, Version: 1})

		if _, err := publish(t, fake, newTestKey(t), federation.PublishOptions{Dir: dir}); err != nil {
			t.Fatalf("Publish: %v", err)
		}

		if len(fake.published) != 1 {
			t.Fatalf("%d publishes, want 1", len(fake.published))
		}

		return fake.published[0].Digest
	}

	before := digest("enable_worker = false\n")
	after := digest("enable_worker = false\n# eu keeps the worker off\n")

	if before == after {
		t.Errorf("the digest %s did not change with the file of the region eu", before)
	}
}

func TestPublish_TooLarge(t *testing.T) {
	t.Parallel()

	// Random bytes do not compress: 18 files of 512 KiB make an archive of
	// some 9 MiB, above the 8 MiB of an envelope.
	more := map[string]string{}

	for i := range 18 {
		data := make([]byte, 512<<10)
		if _, err := rand.Read(data); err != nil {
			t.Fatal(err)
		}

		more[fmt.Sprintf("files/blob-%02d.bin", i)] = string(data)
	}

	dir := writeStack(t, fedStack("", more))
	fake := newFakeAPI(api.FederationPair{Epoch: 1, Version: 1})

	_, err := publish(t, fake, newTestKey(t), federation.PublishOptions{Dir: dir})
	if !errors.Is(err, fedpackage.ErrPackage) {
		t.Errorf("Publish of a package above %d bytes: %v, want %v", fedpackage.MaxBytes, err, fedpackage.ErrPackage)
	}

	if len(fake.published) != 0 {
		t.Errorf("%d publishes, want none", len(fake.published))
	}
}

func TestPublish_AllowedKinds(t *testing.T) {
	t.Parallel()

	stack := fedStack("\nmodule \"dns\" {\n  source = \"./modules/dns\"\n}\n", map[string]string{
		"modules/dns/metadata.hcl":   "module {\n  name    = \"dns\"\n  version = \"1.0.0\"\n}\n",
		"modules/dns/www.object.hcl": "object \"www\" {\n  kind = \"example.io/DNSRecord\"\n  spec = { target = \"10.0.0.1\" }\n}\n",
	})
	dir := writeStack(t, stack)
	key := newTestKey(t)

	refused := newFakeAPI(api.FederationPair{Epoch: 1, Version: 1})
	if _, err := publish(t, refused, key, federation.PublishOptions{Dir: dir}); err == nil || !strings.Contains(err.Error(), "DNSRecord") {
		t.Errorf("Publish of an object of a kind not allowed: %v, want an error that names DNSRecord", err)
	}

	if len(refused.published) != 0 {
		t.Errorf("%d publishes of the refused package, want none", len(refused.published))
	}

	allowed := newFakeAPI(api.FederationPair{Epoch: 1, Version: 1})
	if _, err := publish(t, allowed, key, federation.PublishOptions{Dir: dir, AllowedKinds: []string{"DNSRecord"}}); err != nil {
		t.Errorf("Publish with DNSRecord allowed: %v", err)
	}

	if len(allowed.published) != 1 {
		t.Errorf("%d publishes with DNSRecord allowed, want 1", len(allowed.published))
	}
}

func TestPublish_NotOrigin(t *testing.T) {
	t.Parallel()

	fake := newFakeAPI(api.FederationPair{Epoch: 1, Version: 3})
	fake.current.Region = "eu"

	_, err := publish(t, fake, newTestKey(t), federation.PublishOptions{Dir: writeStack(t, fedStack("", nil))})
	if err == nil || !strings.Contains(err.Error(), "origin us") {
		t.Errorf("Publish in a region that is not the origin: %v, want an error that names the origin us", err)
	}

	if len(fake.published) != 0 {
		t.Errorf("%d publishes, want none", len(fake.published))
	}
}

// A package is signed for the lineage of the config of the origin: without
// one nothing is signed, and with -lineage only for the lineage asked.
func TestPublish_Lineage(t *testing.T) {
	t.Parallel()

	const other = "0b7e4c52-91aa-4f6d-8c11-7d2e5f3a9b60"

	for name, tc := range map[string]struct {
		reported, asked string
		want            string
	}{
		"the origin reports none":        {want: "reports no lineage"},
		"another one than asked":         {reported: testLineage, asked: other, want: "has the lineage " + testLineage + ", not " + other},
		"the one asked":                  {reported: testLineage, asked: testLineage},
		"none asked, the one of the day": {reported: other},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := newFakeAPI(api.FederationPair{Epoch: 1, Version: 3})
			fake.current.Lineage = tc.reported

			_, err := publish(t, fake, newTestKey(t), federation.PublishOptions{Dir: writeStack(t, fedStack("", nil)), Lineage: tc.asked})
			if tc.want == "" {
				if err != nil || len(fake.published) != 1 {
					t.Fatalf("Publish: %v, %d publishes; want one", err, len(fake.published))
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Publish: %v, want an error with %q", err, tc.want)
			}

			if len(fake.published) != 0 {
				t.Errorf("%d publishes, want none", len(fake.published))
			}
		})
	}
}

func TestPublish_ZeroNext(t *testing.T) {
	t.Parallel()

	fake := newFakeAPI(api.FederationPair{})
	fake.current.Warnings = []string{"no version can be published: the next pair would overflow", "second"}

	_, err := publish(t, fake, newTestKey(t), federation.PublishOptions{Dir: writeStack(t, fedStack("", nil))})
	if err == nil || !strings.Contains(err.Error(), "would overflow") || !strings.Contains(err.Error(), "second") {
		t.Errorf("Publish with the zero next pair: %v, want an error with the server's warnings", err)
	}

	if len(fake.published) != 0 {
		t.Errorf("%d publishes, want none", len(fake.published))
	}
}

func TestPublish_ReturnsCurrentWarnings(t *testing.T) {
	t.Parallel()

	fake := newFakeAPI(api.FederationPair{Epoch: 1, Version: 2})
	fake.current.Warnings = []string{"a warning of current"}

	resp, err := publish(t, fake, newTestKey(t), federation.PublishOptions{Dir: writeStack(t, fedStack("", nil))})
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{"a warning of current", "a warning of the server"}; !slices.Equal(resp.Warnings, want) {
		t.Errorf("warnings %q, want %q", resp.Warnings, want)
	}
}

func TestPublish_WrongPassword(t *testing.T) {
	t.Parallel()

	fake := newFakeAPI(api.FederationPair{Epoch: 1, Version: 1})
	p := &federation.Publisher{Engine: newEngine(t), API: fake}

	_, err := p.Publish(t.Context(), federation.PublishOptions{
		Dir: writeStack(t, fedStack("", nil)), KeyPEM: newTestKey(t).pem, KeyPassword: []byte("not the password"),
	})
	if !errors.Is(err, sign.ErrPassword) {
		t.Errorf("Publish with the wrong password: %v, want %v", err, sign.ErrPassword)
	}

	if len(fake.published) != 0 {
		t.Errorf("%d publishes, want none", len(fake.published))
	}
}

func TestPublish_VendorOut(t *testing.T) {
	t.Parallel()

	dir := writeStack(t, workerStack(map[string]string{"eu": "enable_worker = false\n"}))
	out := filepath.Join(t.TempDir(), "vendored")
	fake := newFakeAPI(api.FederationPair{Epoch: 1, Version: 1})

	if _, err := publish(t, fake, newTestKey(t), federation.PublishOptions{Dir: dir, VendorOut: out}); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	// The directory written is the stack published: the same digest.
	if got, want := vendoredDigest(t, out), fake.published[0].Digest; got != want {
		t.Errorf("the stack of -vendor-out has the digest %s, want the published %s", got, want)
	}

	if _, err := os.Stat(filepath.Join(out, "regions", "eu.vars.hcl")); err != nil {
		t.Errorf("the region file in -vendor-out: %v", err)
	}

	// A directory that holds files already is not written into.
	again := newFakeAPI(api.FederationPair{Epoch: 1, Version: 2})
	if _, err := publish(t, again, newTestKey(t), federation.PublishOptions{Dir: dir, VendorOut: out}); err == nil {
		t.Error("Publish into a -vendor-out that is not empty: no error")
	}

	if len(again.published) != 0 {
		t.Errorf("%d publishes with a -vendor-out that is not empty, want none", len(again.published))
	}
}
