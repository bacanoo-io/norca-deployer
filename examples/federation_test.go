// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package examples_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log/slog"
	"math/big"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/cli/norcaapi"

	"github.com/bacanoo-io/norca-deployer/internal/engine"
	"github.com/bacanoo-io/norca-deployer/internal/federation"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// writeTestCA writes a CA certificate and its key as certs/ca.pem and
// certs/ca.key under dir. The example ships neither: the CA of a federation
// is the operator's.
func writeTestCA(t *testing.T, dir string) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "federation example CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}

	certs := filepath.Join(dir, "certs")
	if err := os.MkdirAll(certs, 0o750); err != nil {
		t.Fatal(err)
	}

	write := func(name, kind string, data []byte) {
		if err := os.WriteFile(filepath.Join(certs, name), pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: data}), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write("ca.pem", "CERTIFICATE", der)
	write("ca.key", "EC PRIVATE KEY", keyDER)
}

// writeTestSigningKey writes the public key the packages are signed with as
// federation.pub under dir, and returns it. The example ships none: the
// signing key of a federation is the operator's.
func writeTestSigningKey(t *testing.T, dir string) string {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	pub := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	if err := os.WriteFile(filepath.Join(dir, "federation.pub"), []byte(pub), 0o600); err != nil {
		t.Fatal(err)
	}

	return pub
}

// TestFederationExample_Renders loads the three plans of the example from a
// copy that has a generated CA, checks that they agree, that the servers get
// the federation block of origin eu, and that the package passes the check
// of a publish for every region.
func TestFederationExample_Renders(t *testing.T) {
	t.Parallel()

	src := filepath.Join("federation")
	dir := t.TempDir()

	if err := os.CopyFS(dir, os.DirFS(src)); err != nil {
		t.Fatal(err)
	}

	writeTestCA(t, dir)
	pub := writeTestSigningKey(t, dir)

	regions := []string{"eu", "us", "ap"}
	allowed := map[string][]string{}

	for _, region := range regions {
		t.Run("plan "+region, func(t *testing.T) {
			file := filepath.Join(dir, region+".hcl")

			p, err := config.LoadFromFile(file)
			if err != nil {
				t.Fatal(err)
			}

			if !p.FederationMode() || p.Federation.Origin != "eu" || p.Metadata.Region != region {
				t.Fatalf("federation %+v, region %q", p.Federation, p.Metadata.Region)
			}

			warnings, err := config.FederationDirectoryWarnings(file, p)
			if err != nil {
				t.Fatal(err)
			}

			if len(warnings) != 0 {
				t.Errorf("warnings: %v", warnings)
			}

			allowed[region] = p.Federation.AllowedKinds

			// The configuration binding trusts the signing key, and the
			// operator that runs it is a release of the plan's stack, in
			// norca-system of the region.
			keys, err := p.FederationTrustedKeys()
			if err != nil {
				t.Fatal(err)
			}

			if len(keys) != 1 || keys[0] != pub {
				t.Errorf("trusted keys %q, want the signing key", keys)
			}

			if p.FederationApplyMode() != config.GitOpsModeApply || p.Federation.Adopt {
				t.Errorf("apply mode %q, adopt %v", p.FederationApplyMode(), p.Federation.Adopt)
			}

			stack := ""
			if p.Rigger != nil {
				stack = p.Rigger.Stack
			}

			for _, want := range []string{`source  = "norca/norca-gitops"`, `namespace = "norca-system"`, `region    = "` + region + `"`} {
				if !strings.Contains(stack, want) {
					t.Errorf("the stack of the plan lacks %s:\n%s", want, stack)
				}
			}

			for i := range p.Inventory.Masters {
				node := &p.Inventory.Masters[i]
				text := engine.GenerateNorcaConfig(node, p, storage.ResolveNodePaths(node, p), true, engine.GenOptions{})

				if !strings.Contains(text, "federation {") || !strings.Contains(text, `origin        = "eu"`) {
					t.Errorf("the configuration of %s lacks the federation block of origin eu:\n%s", node.Hostname, text)
				}

				if strings.Contains(text, "authoritative_region") {
					t.Errorf("the configuration of %s has authoritative_region", node.Hostname)
				}
			}
		})
	}

	eng, err := federation.NewEngine(slog.New(slog.DiscardHandler), nil)
	if err != nil {
		t.Fatal(err)
	}

	v, diags := eng.VendorStack(t.Context(), os.DirFS(dir), "package")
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

	// Each region's federation run applies only this stack.
	if st.Name() != "federation" || st.Namespace() != "norca-system" {
		t.Errorf("the package is the stack %q in %q, want federation in norca-system", st.Name(), st.Namespace())
	}

	for _, region := range regions {
		t.Run("package "+region, func(t *testing.T) {
			var values rigger.Values

			if f, ok := files["regions/"+region+".vars.hcl"]; ok {
				values, diags = rigger.ParseValues(path.Join("regions", region+".vars.hcl"), f.Data)
				if diags.HasErrors() {
					t.Fatal(diags)
				}
			}

			check := rigger.FederationCheck{Fields: norcaapi.FederationFields{AllowedKinds: allowed[region]}}
			if diags := eng.CheckFederationStack(t.Context(), st, values, check); diags.HasErrors() {
				t.Fatal(diags)
			}
		})
	}

	// The package is also checked without the values of a region.
	if diags := eng.CheckFederationStack(t.Context(), st, nil, rigger.FederationCheck{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	if _, ok := files["regions/us.vars.hcl"]; !ok {
		t.Error("the vendored package lacks regions/us.vars.hcl")
	}
}
