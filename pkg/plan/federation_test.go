// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestValidateFederationReplicationTokenFile(t *testing.T) {
	cases := map[string]struct {
		region, authoritative, tokenFile string
		err                              string
	}{
		"authoritative":                 {region: "eu", authoritative: "eu"},
		"replica with token file":       {region: "us", authoritative: "eu", tokenFile: "t"},
		"replica without token file":    {region: "us", authoritative: "eu", err: "replication_token_file is required"},
		"authoritative with token file": {region: "eu", authoritative: "eu", tokenFile: "t", err: "replication_token_file is for replica regions"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := validPlan()
			p.Metadata.Region = tc.region
			p.Security.ACL = &ACLConfig{Enabled: true, AutoBootstrap: true}
			p.Federation = &Federation{AuthoritativeRegion: tc.authoritative, ReplicationTokenFile: tc.tokenFile}
			err := p.Validate()
			if tc.err == "" {
				if err != nil {
					t.Fatalf("valid plan rejected: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("err %v, want %q", err, tc.err)
			}
		})
	}
}

// fedPlan is a valid plan of the regional mode for the region "eu", whose
// federation is eu and us.
func fedPlan() *DeploymentPlan {
	p := validPlan()
	p.Metadata.Region = "eu"
	p.Security.TLSEnabled = true
	p.Security.ACL = &ACLConfig{Enabled: true, AutoBootstrap: true}
	p.Security.PKI = &PKIConfig{SPIFFE: &SPIFFEConfig{Enabled: true, TrustDomain: "fed.example.com"}}
	p.Federation = &Federation{Origin: "eu", Regions: []string{"eu", "us"}}
	p.SetDefaults()
	return p
}

func TestFederationMode(t *testing.T) {
	p := validPlan()
	if p.FederationMode() {
		t.Fatal("a plan without federation is in federation mode")
	}
	p.Federation = &Federation{AuthoritativeRegion: "eu"}
	if p.FederationMode() {
		t.Fatal("authoritative_region alone is the older mode")
	}
	p.Federation.Origin = "eu"
	if !p.FederationMode() {
		t.Fatal("origin set, no federation mode")
	}
}

func TestValidateFederationRegional(t *testing.T) {
	if err := fedPlan().Validate(); err != nil {
		t.Fatalf("valid plan rejected: %v", err)
	}
	cases := map[string]struct {
		mutate func(p *DeploymentPlan)
		err    string
	}{
		"authoritative region of another": {func(p *DeploymentPlan) { p.Federation.AuthoritativeRegion = "us" }, "authoritative_region"},
		"authoritative region own":        {func(p *DeploymentPlan) { p.Federation.AuthoritativeRegion = "eu" }, ""},
		"origin missing from regions":     {func(p *DeploymentPlan) { p.Federation.Regions = []string{"eu", "us"}; p.Federation.Origin = "ap" }, "regions must hold the origin"},
		"own region missing":              {func(p *DeploymentPlan) { p.Federation.Regions = []string{"us"}; p.Federation.Origin = "us" }, "regions must hold the region of the plan"},
		"region repeated":                 {func(p *DeploymentPlan) { p.Federation.Regions = []string{"eu", "us", "us"} }, "more than once"},
		"tls off":                         {func(p *DeploymentPlan) { p.Security.TLSEnabled = false }, "tls_enabled"},
		"acl off":                         {func(p *DeploymentPlan) { p.Security.ACL.Enabled = false }, "acl.enabled"},
		"no acl block":                    {func(p *DeploymentPlan) { p.Security.ACL = nil }, "acl.enabled"},
		"no trust domain":                 {func(p *DeploymentPlan) { p.Security.PKI.SPIFFE.TrustDomain = "" }, "trust_domain"},
		"no spiffe":                       {func(p *DeploymentPlan) { p.Security.PKI = nil }, "trust_domain"},
		"derived trust domain": {func(p *DeploymentPlan) {
			p.Security.PKI.SPIFFE.TrustDomain = ""
			p.SetDefaults()
		}, "trust_domain"},
		"negative weight": {func(p *DeploymentPlan) { p.Federation.Weight = -1 }, "weight"},
		"join without ca": {func(p *DeploymentPlan) {
			p.Federation.Join = []string{"10.0.0.9"}
			p.baseDir = "regions"
		}, "ca_cert_path"},
		"join with ca": {func(p *DeploymentPlan) {
			p.Federation.Join = []string{"10.0.0.9"}
			p.Security.PKI.CACertPath, p.Security.PKI.CAKeyPath = "certs/ca.pem", "certs/ca.key"
		}, ""},
		"cidrs and an address": {func(p *DeploymentPlan) { p.Federation.CIDRs = []string{"10.9.0.0/16", "198.51.100.7", "2001:db8::/32"} }, ""},
		"cidr not one":         {func(p *DeploymentPlan) { p.Federation.CIDRs = []string{"10.9.0.0/33"} }, "federation.cidrs"},
		"cidr of a shell":      {func(p *DeploymentPlan) { p.Federation.CIDRs = []string{"10.9.0.0/16; reboot"} }, "federation.cidrs"},
		"policy of the binding": {func(p *DeploymentPlan) {
			p.Security.ACL.Policies = []ACLPolicyConfig{{Name: FederationBindingName, Rules: `node { policy = "read" }`}}
		}, "federation-binding"},
		// apply writes the binding's token into that secret; a plan secret
		// there would overwrite it on every apply.
		"secret of the binding": {func(p *DeploymentPlan) {
			p.Secrets = &SecretsConfig{Store: SecretStoreBuiltin, Bootstrap: []BootstrapSecret{
				{Type: SecretTypeSecret, Namespace: SystemNamespace, Path: "gitops/federation/token", Items: map[string]string{"token": "x"}},
			}}
		}, "secrets.bootstrap[0] (gitops/federation/token)"},
		"variable at the binding's path": {func(p *DeploymentPlan) {
			p.Secrets = &SecretsConfig{Store: SecretStoreBuiltin, Bootstrap: []BootstrapSecret{
				{Type: SecretTypeVariable, Namespace: SystemNamespace, Path: "gitops/federation/token", Items: map[string]string{"a": "x"}},
			}}
		}, ""},
		"binding's path in another namespace": {func(p *DeploymentPlan) {
			p.Secrets = &SecretsConfig{Store: SecretStoreBuiltin, Bootstrap: []BootstrapSecret{
				{Type: SecretTypeSecret, Namespace: "default", Path: "gitops/federation/token", Items: map[string]string{"token": "x"}},
			}}
		}, ""},
		// The token no longer lives at the name of the policy.
		"secret at the policy's name": {func(p *DeploymentPlan) {
			p.Secrets = &SecretsConfig{Store: SecretStoreBuiltin, Bootstrap: []BootstrapSecret{
				{Type: SecretTypeSecret, Namespace: SystemNamespace, Path: FederationBindingName, Items: map[string]string{"token": "x"}},
			}}
		}, ""},
		// The federation listens on the leaf port even without
		// bus.leafnodes: it must be a port of its own.
		"leaf port of another service": {func(p *DeploymentPlan) { p.Network.Ports.BusLeafNode = p.Network.Ports.HTTP }, "bus_leafnode"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := fedPlan()
			tc.mutate(p)
			err := p.Validate()
			switch {
			case tc.err == "" && err != nil:
				t.Fatalf("valid plan rejected: %v", err)
			case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
				t.Fatalf("err %v, want %q", err, tc.err)
			}
		})
	}

	p := fedPlan()
	p.Federation.Join = []string{"10.0.0.9"}
	p.baseDir = "regions"
	if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "regions") {
		t.Fatalf("the error does not name the directory of the plan: %v", err)
	}
}

// pemBlock encodes der as a PEM block of type kind.
func pemBlock(kind string, der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
}

// newPublicKeyPEM is a new ECDSA P-256 public key in PEM, the form of the
// keys the configuration package is signed with.
func newPublicKeyPEM(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return pemBlock("PUBLIC KEY", der)
}

// The keys of the configuration binding: trusted_keys are files of PEM
// public keys, read relative to the plan, each holding one ECDSA key;
// apply_mode is apply or plan-only. A file that does not read or does not
// hold such a key is an error naming the file; apply_mode and adopt without
// trusted_keys, and any of them outside the regional mode, are refused.
func TestFederationBindingKeys(t *testing.T) {
	dir := t.TempDir()
	keyA, keyB := newPublicKeyPEM(t), newPublicKeyPEM(t)
	writeFile(t, dir, "keys/a.pub", keyA)
	// Line ends of Windows and space around the key read as the same key.
	writeFile(t, dir, "keys/b.pub", "\n"+strings.ReplaceAll(keyB, "\n", "\r\n")+"\r\n")
	writeFile(t, dir, "keys/garbage.pub", "not a key\n")
	writeFile(t, dir, "keys/two.pub", keyA+keyB)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaDER, err := x509.MarshalPKIXPublicKey(&rsaKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "keys/rsa.pub", pemBlock("PUBLIC KEY", rsaDER))
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	privDER, err := x509.MarshalECPrivateKey(ecKey)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "keys/private.key", pemBlock("EC PRIVATE KEY", privDER))

	cases := map[string]struct {
		mutate func(f *Federation)
		err    string
	}{
		"no binding keys":        {func(*Federation) {}, ""},
		"trusted keys":           {func(f *Federation) { f.TrustedKeys = []string{"keys/a.pub", "keys/b.pub"} }, ""},
		"plan-only and adopt":    {func(f *Federation) { f.TrustedKeys, f.ApplyMode, f.Adopt = []string{"keys/a.pub"}, "plan-only", true }, ""},
		"apply":                  {func(f *Federation) { f.TrustedKeys, f.ApplyMode = []string{"keys/a.pub"}, "apply" }, ""},
		"key file missing":       {func(f *Federation) { f.TrustedKeys = []string{"keys/a.pub", "keys/none.pub"} }, "federation.trusted_keys[1] keys/none.pub"},
		"key file of no key":     {func(f *Federation) { f.TrustedKeys = []string{"keys/garbage.pub"} }, "keys/garbage.pub"},
		"two keys in one file":   {func(f *Federation) { f.TrustedKeys = []string{"keys/two.pub"} }, "keys/two.pub"},
		"rsa key":                {func(f *Federation) { f.TrustedKeys = []string{"keys/rsa.pub"} }, "keys/rsa.pub"},
		"private key":            {func(f *Federation) { f.TrustedKeys = []string{"keys/private.key"} }, "keys/private.key"},
		"empty file name":        {func(f *Federation) { f.TrustedKeys = []string{""} }, "federation.trusted_keys[0]"},
		"unknown apply mode":     {func(f *Federation) { f.TrustedKeys, f.ApplyMode = []string{"keys/a.pub"}, "x" }, `federation.apply_mode "x"`},
		"apply mode without key": {func(f *Federation) { f.ApplyMode = "plan-only" }, "federation.apply_mode"},
		"adopt without key":      {func(f *Federation) { f.Adopt = true }, "federation.adopt"},
		// binding_without_keys is about a plan without keys: it needs none.
		"binding without keys warn":    {func(f *Federation) { f.BindingWithoutKeys = "warn" }, ""},
		"binding without keys refuse":  {func(f *Federation) { f.BindingWithoutKeys = "refuse" }, ""},
		"binding without keys, keys":   {func(f *Federation) { f.TrustedKeys, f.BindingWithoutKeys = []string{"keys/a.pub"}, "refuse" }, ""},
		"binding without keys unknown": {func(f *Federation) { f.BindingWithoutKeys = "error" }, `federation.binding_without_keys "error"`},
		"binding without keys outside the mode": {func(f *Federation) {
			f.Origin, f.AuthoritativeRegion, f.BindingWithoutKeys = "", "eu", "refuse"
		}, "binding_without_keys"},
		"outside the mode": {func(f *Federation) {
			f.Origin, f.AuthoritativeRegion, f.TrustedKeys = "", "eu", []string{"keys/a.pub"}
		}, "federation.origin"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := fedPlan()
			p.baseDir = dir
			tc.mutate(p.Federation)
			err := p.Validate()
			switch {
			case tc.err == "" && err != nil:
				t.Fatalf("valid plan rejected: %v", err)
			case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
				t.Fatalf("err %v, want %q", err, tc.err)
			}
		})
	}

	// The keys as the binding gets them: each one PEM block, in the order
	// of the plan, the same whatever the line ends of the file.
	p := fedPlan()
	p.baseDir = dir
	p.Federation.TrustedKeys = []string{"keys/b.pub", "keys/a.pub"}
	keys, err := p.FederationTrustedKeys()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(keys, []string{keyB, keyA}) {
		t.Fatalf("keys %q, want %q", keys, []string{keyB, keyA})
	}
	if got := p.FederationApplyMode(); got != GitOpsModeApply {
		t.Fatalf("default apply mode %q", got)
	}
	p.Federation.ApplyMode = GitOpsModePlanOnly
	if got := p.FederationApplyMode(); got != GitOpsModePlanOnly {
		t.Fatalf("apply mode %q", got)
	}

	// HCL takes the keys as well.
	hclText := `
metadata { region = "eu" }
inventory { masters { host = "10.0.0.1" } }
security {
  tls_enabled = true
  acl { enabled = true }
  pki { spiffe { enabled = true
 trust_domain = "fed.example.com" } }
}
federation {
  origin       = "eu"
  regions      = ["eu", "us"]
  trusted_keys = ["keys/a.pub"]
  apply_mode   = "plan-only"
  adopt        = true
  binding_without_keys = "refuse"
}
`
	p, err = Parse([]byte(hclText), FormatHCL, dir)
	if err != nil {
		t.Fatal(err)
	}
	if f := p.Federation; !slices.Equal(f.TrustedKeys, []string{"keys/a.pub"}) || f.ApplyMode != "plan-only" || !f.Adopt ||
		f.BindingWithoutKeys != BindingWithoutKeysRefuse {
		t.Fatalf("hcl binding keys: %+v", f)
	}
}

// A plan of the regional mode without trusted keys warns that apply writes
// no Binding and what it does about one the region has; a plan with keys,
// and one outside the mode, does not.
func TestFederationBindingWithoutKeys(t *testing.T) {
	warning := func(p *DeploymentPlan) string {
		for _, w := range p.Warnings() {
			if strings.Contains(w, "federation.trusted_keys") && strings.Contains(w, "binding_without_keys") {
				return w
			}
		}
		return ""
	}

	p := fedPlan()
	if got := p.FederationBindingWithoutKeys(); got != BindingWithoutKeysWarn {
		t.Fatalf("default %q", got)
	}
	w := warning(p)
	for _, want := range []string{"norca-system/federation", "apply goes on with a warning", `federation.binding_without_keys = "refuse"`} {
		if !strings.Contains(w, want) {
			t.Fatalf("no %q in the warning %q", want, w)
		}
	}

	p.Federation.BindingWithoutKeys = BindingWithoutKeysRefuse
	if got := p.FederationBindingWithoutKeys(); got != BindingWithoutKeysRefuse {
		t.Fatalf("refuse: %q", got)
	}
	// The nodes are set up by then: the refusal comes before the steps on
	// the running cluster, not before every change.
	if w := warning(p); !strings.Contains(w, "apply stops with an error before its steps on the running cluster (federation.binding_without_keys is refuse)") ||
		strings.Contains(w, "changes the region") {
		t.Fatalf("refuse: the warning %q", w)
	}

	p.Federation.TrustedKeys = []string{"keys/a.pub"}
	if w := warning(p); w != "" {
		t.Fatalf("with trusted keys: %q", w)
	}
	if w := warning(validPlan()); w != "" {
		t.Fatalf("outside the mode: %q", w)
	}
}

func TestFederationVerifyServerHostname(t *testing.T) {
	text := func(verify string) string {
		return fedPlanText("eu", "eu", "certs/ca.pem", verify)
	}
	hasWarning := func(p *DeploymentPlan) bool {
		for _, w := range p.Warnings() {
			if strings.Contains(w, "verify_server_hostname") {
				return true
			}
		}
		return false
	}

	// Not written: true in federation mode, no warning.
	p, err := Parse([]byte(text("")), FormatYAML, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !p.Security.VerifyServerHostname || hasWarning(p) {
		t.Fatalf("not written: verify %v, warning %v; want true, none", p.Security.VerifyServerHostname, hasWarning(p))
	}

	// Written false: stays false, and warns.
	p, err = Parse([]byte(text("verify_server_hostname: false")), FormatYAML, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if p.Security.VerifyServerHostname || !hasWarning(p) {
		t.Fatalf("written false: verify %v, warning %v; want false, a warning", p.Security.VerifyServerHostname, hasWarning(p))
	}

	// Written true: no warning.
	p, err = Parse([]byte(text("verify_server_hostname: true")), FormatYAML, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !p.Security.VerifyServerHostname || hasWarning(p) {
		t.Fatal("written true: want true and no warning")
	}

	// HCL records the key as well.
	hclText := `
metadata { region = "eu" }
inventory { masters { host = "10.0.0.1" } }
security {
  tls_enabled = true
  verify_server_hostname = false
  acl { enabled = true }
  pki { spiffe { enabled = true
 trust_domain = "fed.example.com" } }
}
federation {
  origin = "eu"
  regions = ["eu", "us"]
  weight = 2
  allowed_kinds = ["Foo"]
  cidrs = ["10.1.0.0/16"]
  labels = { tier = "a" }
}
`
	p, err = Parse([]byte(hclText), FormatHCL, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if p.Security.VerifyServerHostname || !hasWarning(p) {
		t.Fatal("hcl written false: want false and a warning")
	}
	if f := p.Federation; f.Weight != 2 || f.Labels["tier"] != "a" || len(f.AllowedKinds) != 1 || len(f.CIDRs) != 1 {
		t.Fatalf("hcl federation keys: %+v", f)
	}

	// Without federation mode the default stays false and nothing warns.
	q, err := Parse([]byte("inventory:\n  masters:\n    - host: 10.0.0.1\n"), FormatYAML, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if q.Security.VerifyServerHostname || hasWarning(q) {
		t.Fatal("a plan without federation mode changed")
	}
}

// With firewall rules and no federation.cidrs, apply opens the federation's
// ports to no network of the other regions: validate warns. With cidrs, with
// no firewall rules, and outside the mode it does not.
func TestFederationCIDRsWarning(t *testing.T) {
	warns := func(p *DeploymentPlan) bool {
		for _, w := range p.Warnings() {
			if strings.Contains(w, "federation.cidrs") {
				return true
			}
		}
		return false
	}
	p := fedPlan()
	p.Tuning.ApplyFirewallRules = true
	if !warns(p) {
		t.Fatalf("no warning about the empty federation.cidrs: %q", p.Warnings())
	}
	p.Federation.CIDRs = []string{"10.9.0.0/16"}
	if warns(p) {
		t.Fatal("a warning with federation.cidrs set")
	}
	p.Federation.CIDRs = nil
	p.Tuning.ApplyFirewallRules = false
	if warns(p) {
		t.Fatal("a warning without firewall rules")
	}
	p.Tuning.ApplyFirewallRules = true
	p.Federation.Origin = ""
	if warns(p) {
		t.Fatal("a warning outside the regional mode")
	}
}

// With trusted keys apply writes the configuration binding, whose kind a
// release of norca/norca-gitops registers: validate warns when the rigger
// stack of the plan, written in the plan or in stack_dir, has no module of
// it. A module of it (of the global registry or of a named one) does not
// warn, nor does a plan without trusted keys or a stack that does not read.
func TestFederationGitOpsModuleWarning(t *testing.T) {
	const gitopsModule = "module \"gitops\" {\n  source  = \"%s\"\n  version = \"~> 0.2\"\n}\n"
	stack := func(modules ...string) string {
		text := "rigger {\n  name      = \"operators\"\n  namespace = \"norca-system\"\n}\n"
		for _, m := range modules {
			text += m
		}
		return text
	}
	redis := "module \"cache\" {\n  source  = \"norca/redis\"\n  version = \"0.1.0\"\n}\n"
	commented := "# module \"gitops\" {\n#   source = \"norca/norca-gitops\"\n# }\n"

	dir := t.TempDir()
	writeFile(t, dir, "ops/stack.hcl", stack(redis, fmt.Sprintf(gitopsModule, "norca/norca-gitops")))
	writeFile(t, dir, "plain/stack.hcl", stack(redis))

	for name, tc := range map[string]struct {
		trusted bool
		rigger  *RiggerConfig
		warns   bool
	}{
		"no rigger section":            {trusted: true, warns: true},
		"stack without the module":     {trusted: true, rigger: &RiggerConfig{Stack: stack(redis, commented)}, warns: true},
		"stack with the module":        {trusted: true, rigger: &RiggerConfig{Stack: stack(fmt.Sprintf(gitopsModule, "norca/norca-gitops"))}},
		"module of a named registry":   {trusted: true, rigger: &RiggerConfig{Stack: stack(fmt.Sprintf(gitopsModule, "ops/norca-gitops"))}},
		"stack_dir with the module":    {trusted: true, rigger: &RiggerConfig{StackDir: "ops"}},
		"stack_dir without the module": {trusted: true, rigger: &RiggerConfig{StackDir: "plain"}, warns: true},
		"stack_dir that does not read": {trusted: true, rigger: &RiggerConfig{StackDir: "none"}},
		"stack that does not parse":    {trusted: true, rigger: &RiggerConfig{Stack: "module \"x\" {\n"}},
		"no trusted keys":              {rigger: &RiggerConfig{Stack: stack(redis)}},
	} {
		t.Run(name, func(t *testing.T) {
			p := fedPlan()
			p.baseDir = dir
			p.Rigger = tc.rigger
			if tc.trusted {
				p.Federation.TrustedKeys = []string{"keys/a.pub"}
			}

			warned := slices.ContainsFunc(p.Warnings(), func(w string) bool { return strings.Contains(w, "norca/norca-gitops") })
			if warned != tc.warns {
				t.Fatalf("warned %v, want %v: %q", warned, tc.warns, p.Warnings())
			}
		})
	}
}

// In the regional mode the management token of each region has a file of
// its own by default: the plans share the directory, and a region must not
// find (and bootstrap with) the token of another. Outside the mode, and when
// the plan names the file, the default does not apply.
func TestFederationManagementTokenOutput(t *testing.T) {
	parse := func(t *testing.T, text string) *DeploymentPlan {
		t.Helper()
		p, err := Parse([]byte(text), FormatYAML, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	eu := parse(t, fedPlanText("eu", "eu", "", "")).Security.ACL.ManagementTokenOutput
	us := parse(t, fedPlanText("us", "eu", "", "")).Security.ACL.ManagementTokenOutput
	if eu != StateDirName+"/management-token-eu" || us != StateDirName+"/management-token-us" {
		t.Fatalf("defaults %q and %q, want one file per region", eu, us)
	}

	plain := parse(t, "metadata:\n  region: eu\ninventory:\n  masters:\n    - host: 10.0.0.1\nsecurity:\n  acl:\n    enabled: true\n")
	if got := plain.Security.ACL.ManagementTokenOutput; got != StateDirName+"/management-token" {
		t.Fatalf("default outside the mode %q", got)
	}

	named := parse(t, strings.Replace(fedPlanText("us", "eu", "", ""), "    enabled: true\n", "    enabled: true\n    management_token_output: us.token\n", 1))
	if got := named.Security.ACL.ManagementTokenOutput; got != "us.token" {
		t.Fatalf("named file %q", got)
	}
}

// fedPlanText is a plan of the regional mode as YAML; verify is a line of
// the security block ("" for none).
func fedPlanText(region, origin, caCert, verify string) string {
	var b strings.Builder
	b.WriteString("metadata:\n  region: " + region + "\n")
	b.WriteString("inventory:\n  masters:\n    - host: 10.0.0.1\n")
	b.WriteString("security:\n  tls_enabled: true\n")
	if verify != "" {
		b.WriteString("  " + verify + "\n")
	}
	b.WriteString("  acl:\n    enabled: true\n  pki:\n")
	if caCert != "" {
		b.WriteString("    ca_cert_path: " + caCert + "\n    ca_key_path: " + strings.TrimSuffix(caCert, ".pem") + ".key\n")
	}
	b.WriteString("    spiffe:\n      enabled: true\n      trust_domain: fed.example.com\n")
	b.WriteString("federation:\n  origin: " + origin + "\n  regions: [eu, us, ap]\n")
	return b.String()
}

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCheckFederationDirectory(t *testing.T) {
	cert := "CERT-A"
	write3 := func(t *testing.T) string {
		dir := t.TempDir()
		writeFile(t, dir, "certs/ca.pem", cert)
		writeFile(t, dir, "certs/ca.key", "KEY")
		for _, r := range []string{"eu", "us", "ap"} {
			writeFile(t, dir, r+".yaml", fedPlanText(r, "eu", "certs/ca.pem", ""))
		}
		return dir
	}
	load := func(t *testing.T, dir, name string) (string, *DeploymentPlan) {
		path := filepath.Join(dir, name)
		p, err := LoadFromFile(path)
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		return path, p
	}

	t.Run("valid", func(t *testing.T) {
		dir := write3(t)
		path, p := load(t, dir, "eu.yaml")
		if err := CheckFederationDirectory(path, p); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("not federation mode", func(t *testing.T) {
		dir := t.TempDir()
		path := writeFile(t, dir, "a.yaml", "inventory:\n  masters:\n    - host: 10.0.0.1\n")
		p, err := LoadFromFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := CheckFederationDirectory(path, p); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("other origin", func(t *testing.T) {
		dir := write3(t)
		writeFile(t, dir, "us.yaml", fedPlanText("us", "us", "certs/ca.pem", ""))
		path, p := load(t, dir, "eu.yaml")
		err := CheckFederationDirectory(path, p)
		if err == nil || !strings.Contains(err.Error(), "origin") || !strings.Contains(err.Error(), "us.yaml") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("other regions", func(t *testing.T) {
		dir := write3(t)
		writeFile(t, dir, "ap.yaml", strings.Replace(fedPlanText("ap", "eu", "certs/ca.pem", ""), "[eu, us, ap]", "[eu, ap]", 1))
		path, p := load(t, dir, "eu.yaml")
		err := CheckFederationDirectory(path, p)
		if err == nil || !strings.Contains(err.Error(), "regions") || !strings.Contains(err.Error(), "ap.yaml") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("other trust domain", func(t *testing.T) {
		dir := write3(t)
		writeFile(t, dir, "us.yaml", strings.Replace(fedPlanText("us", "eu", "certs/ca.pem", ""), "fed.example.com", "other.example.com", 1))
		path, p := load(t, dir, "eu.yaml")
		err := CheckFederationDirectory(path, p)
		if err == nil || !strings.Contains(err.Error(), "trust_domain") || !strings.Contains(err.Error(), "us.yaml") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("other ca content", func(t *testing.T) {
		dir := write3(t)
		writeFile(t, dir, "us/ca.pem", "CERT-B")
		writeFile(t, dir, "us/ca.key", "KEY")
		writeFile(t, dir, "us.yaml", fedPlanText("us", "eu", "us/ca.pem", ""))
		path, p := load(t, dir, "eu.yaml")
		err := CheckFederationDirectory(path, p)
		if err == nil || !strings.Contains(err.Error(), "CA certificate") || !strings.Contains(err.Error(), "us.yaml") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("no ca", func(t *testing.T) {
		dir := write3(t)
		writeFile(t, dir, "us.yaml", fedPlanText("us", "eu", "", ""))
		path, p := load(t, dir, "eu.yaml")
		err := CheckFederationDirectory(path, p)
		if err == nil || !strings.Contains(err.Error(), "ca_cert_path") || !strings.Contains(err.Error(), "us.yaml") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("unreadable ca", func(t *testing.T) {
		dir := write3(t)
		writeFile(t, dir, "us.yaml", fedPlanText("us", "eu", "certs/none.pem", ""))
		path, p := load(t, dir, "eu.yaml")
		err := CheckFederationDirectory(path, p)
		if err == nil || !strings.Contains(err.Error(), "us.yaml") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("a plan that does not load", func(t *testing.T) {
		dir := write3(t)
		writeFile(t, dir, "us.yaml", fedPlanText("us", "eu", "certs/ca.pem", "")+"bogus_key: 1\n")
		path, p := load(t, dir, "eu.yaml")
		err := CheckFederationDirectory(path, p)
		if err == nil || !strings.Contains(err.Error(), "us.yaml") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("a file that is no federation plan is left alone", func(t *testing.T) {
		dir := write3(t)
		writeFile(t, dir, "notes.yaml", "just: [some, notes]\n")
		writeFile(t, dir, "plain.yml", "inventory:\n  masters:\n    - host: 10.0.0.2\n")
		path, p := load(t, dir, "eu.yaml")
		if err := CheckFederationDirectory(path, p); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("hcl plan of the directory", func(t *testing.T) {
		dir := write3(t)
		if err := os.Remove(filepath.Join(dir, "ap.yaml")); err != nil {
			t.Fatal(err)
		}
		writeFile(t, dir, "ap.hcl", `
metadata { region = "ap" }
inventory { masters { host = "10.0.0.3" } }
security {
  tls_enabled = true
  acl { enabled = true }
  pki {
    ca_cert_path = "certs/ca.pem"
    ca_key_path = "certs/ca.key"
    spiffe {
      enabled = true
      trust_domain = "other.example.com"
    }
  }
}
federation {
  origin = "eu"
  regions = ["eu", "us", "ap"]
}
`)
		path, p := load(t, dir, "eu.yaml")
		err := CheckFederationDirectory(path, p)
		if err == nil || !strings.Contains(err.Error(), "ap.hcl") {
			t.Fatalf("got %v", err)
		}
	})

	// Two regions that keep their management tokens in one file would
	// bootstrap the second with the first one's token.
	t.Run("a shared management token file", func(t *testing.T) {
		dir := write3(t)
		shared := func(region string) string {
			return strings.Replace(fedPlanText(region, "eu", "certs/ca.pem", ""),
				"    enabled: true\n", "    enabled: true\n    management_token_output: tokens/../.norca-deployer/mgmt\n", 1)
		}
		writeFile(t, dir, "eu.yaml", shared("eu"))
		writeFile(t, dir, "us.yaml", strings.Replace(shared("us"), "tokens/../", "", 1))
		path, p := load(t, dir, "eu.yaml")
		err := CheckFederationDirectory(path, p)
		if err == nil || !strings.Contains(err.Error(), "management_token_output") ||
			!strings.Contains(err.Error(), "eu.yaml") || !strings.Contains(err.Error(), "us.yaml") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("a region without a plan only warns", func(t *testing.T) {
		dir := write3(t)
		if err := os.Remove(filepath.Join(dir, "ap.yaml")); err != nil {
			t.Fatal(err)
		}
		path, p := load(t, dir, "eu.yaml")
		warnings, err := FederationDirectoryWarnings(path, p)
		if err != nil {
			t.Fatal(err)
		}
		if len(warnings) != 1 || !strings.Contains(warnings[0], "ap") {
			t.Fatalf("warnings %v", warnings)
		}
		if err := CheckFederationDirectory(path, p); err != nil {
			t.Fatal(err)
		}
	})
}

func TestTokenFileKey(t *testing.T) {
	cases := []struct {
		goos, a, b string
		same       bool
	}{
		{"linux", "/p/.norca-deployer/Mgmt", "/p/.norca-deployer/mgmt", false},
		{"windows", `C:\p\.norca-deployer\Mgmt`, `c:\p\.norca-deployer\mgmt`, true},
		{"darwin", "/p/.norca-deployer/Mgmt", "/p/.norca-deployer/mgmt", true},
		{"windows", `C:\p\a`, `C:\p\b`, false},
	}
	for _, c := range cases {
		if got := tokenFileKey(c.goos, c.a) == tokenFileKey(c.goos, c.b); got != c.same {
			t.Errorf("%s: %q and %q compare as one file: %v, want %v", c.goos, c.a, c.b, got, c.same)
		}
	}
}
