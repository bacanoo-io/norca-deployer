// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/hashicorp/hcl"
	"gopkg.in/yaml.v3"
)

// FederationBindingName names the ACL policy and the token that apply makes
// in the regional mode for the region's configuration binding.
const FederationBindingName = "federation-binding"

// FederationBinding is the name of the configuration binding of a region:
// the Binding object of norca-gitops, in the namespace SystemNamespace, that
// applies the configuration package of the federation.
const FederationBinding = "federation"

// FederationSyncCommand applies the package of the configuration binding:
// its first package, which a run only plans, and any package while its
// policy only plans. FederationPruneCommand runs it once with prune-guarded,
// so that the servers make the changes its runs hold.
const (
	FederationSyncCommand  = "norca-deployer gitops sync --object " + SystemNamespace + "/" + FederationBinding
	FederationPruneCommand = FederationSyncCommand + " --prune-guarded"
)

// FederationTokenSecret is the path of the secret, in the namespace
// SystemNamespace, that holds the token the configuration binding applies
// with (item SecretTokenItem). It is below gitops/<name of the Binding>/,
// where a Binding names its secrets.
const FederationTokenSecret = "gitops/" + FederationBinding + "/token"

// SecretTokenItem is the item of a Norca secret that holds a token of the
// Norca API: the secret of the configuration binding (FederationTokenSecret)
// and the token secrets a Binding of the operator names. It lives here, in
// a package without Norca imports, so that the norca-deployer binary can
// write the binding's secret without linking the Norca API client.
const SecretTokenItem = "token"

// FederationMode reports whether the plan is in the regional mode of the
// federation: every region is its own cluster, the origin region publishes
// the configuration package and the other regions mirror it.
func (p *DeploymentPlan) FederationMode() bool {
	return p.Federation != nil && p.Federation.Origin != ""
}

// defaultManagementTokenOutput is the default of
// security.acl.management_token_output. In the regional mode every region
// keeps its management token in a file of its own
// (.norca-deployer/management-token-<region>): the plans of the federation
// share one directory, a management token is valid in one region only, and
// a region that found another region's token would bootstrap its ACLs with
// it, so that one secret would be root in every region.
func (p *DeploymentPlan) defaultManagementTokenOutput() string {
	if p.FederationMode() {
		return StateDirName + "/management-token-" + p.Metadata.Region
	}
	return StateDirName + "/management-token"
}

// validateRegionalFederation checks the federation block of the regional
// mode; a plan outside it may only not set the keys of the configuration
// binding.
func (p *DeploymentPlan) validateRegionalFederation() error {
	if !p.FederationMode() {
		if f := p.Federation; f != nil && (len(f.TrustedKeys) > 0 || f.ApplyMode != "" || f.Adopt || f.BindingWithoutKeys != "") {
			return errors.New("federation.trusted_keys, apply_mode, adopt and binding_without_keys configure the configuration binding of the regional mode: they need federation.origin")
		}
		return nil
	}
	f := p.Federation
	region := p.Metadata.Region

	if f.AuthoritativeRegion != "" && f.AuthoritativeRegion != region {
		return fmt.Errorf("federation.authoritative_region %q must be empty or the region of the plan (%q) in the regional mode: the regions do not replicate ACLs", f.AuthoritativeRegion, region)
	}
	if !slices.Contains(f.Regions, f.Origin) {
		return fmt.Errorf("federation.regions must hold the origin %q", f.Origin)
	}
	if !slices.Contains(f.Regions, region) {
		return fmt.Errorf("federation.regions must hold the region of the plan (%q)", region)
	}
	seen := map[string]bool{}
	for _, r := range f.Regions {
		if !locationNameRe.MatchString(r) {
			return fmt.Errorf("federation.regions: %q must be letters, digits, '_', '.' or '-' (not first)", r)
		}
		if seen[r] {
			return fmt.Errorf("federation.regions lists %q more than once", r)
		}
		seen[r] = true
	}
	if !p.Security.TLSEnabled {
		return errors.New("federation.origin needs security.tls_enabled")
	}
	if a := p.Security.ACL; a == nil || !a.Enabled {
		return errors.New("federation.origin needs security.acl.enabled")
	}
	if k := p.Security.PKI; k == nil || k.SPIFFE == nil || k.SPIFFE.TrustDomain == "" || k.SPIFFE.derived {
		return errors.New("federation.origin needs security.pki.spiffe.trust_domain, the same in every region (it is not derived from metadata.name)")
	}
	if f.Weight < 0 {
		return fmt.Errorf("federation.weight %d must be 0 or more", f.Weight)
	}
	for _, c := range f.CIDRs {
		if _, _, err := net.ParseCIDR(c); err != nil && net.ParseIP(c) == nil {
			return fmt.Errorf("federation.cidrs: %q is not a CIDR or an IP address", c)
		}
	}
	for _, pol := range p.Security.ACL.Policies {
		if pol.Name == FederationBindingName {
			return fmt.Errorf("security.acl.policies: the policy %q is the one apply makes for the configuration binding in the regional mode; name yours otherwise", pol.Name)
		}
	}
	if s := p.Secrets; s != nil {
		// apply keeps the binding's token in this secret; a plan secret
		// there would overwrite it on every apply, and the next apply would
		// make another management token.
		for i, b := range s.Bootstrap {
			ns := b.Namespace
			if ns == "" {
				ns = "default"
			}
			if b.Type != SecretTypeVariable && ns == SystemNamespace && b.Path == FederationTokenSecret {
				return fmt.Errorf("secrets.bootstrap[%d] (%s): the secret %s/%s holds the token apply makes for the configuration binding in the regional mode; use another path", i, b.Path, SystemNamespace, FederationTokenSecret)
			}
		}
	}
	if err := p.validateFederationBinding(); err != nil {
		return err
	}
	if len(f.Join) > 0 && (p.Security.PKI.CACertPath == "") {
		// Without its own CA the deployer would generate one, and the
		// regions would not trust each other.
		dir := p.baseDir
		if dir == "" {
			dir = "."
		}
		return fmt.Errorf("federation.join needs security.pki.ca_cert_path (and ca_key_path): without them this region generates its own CA, which the other regions do not trust; put the CA of the federation next to the plan, in %s", dir)
	}
	return nil
}

// validateFederationBinding checks the keys of the configuration binding:
// apply_mode is apply or plan-only, apply_mode and adopt come with
// trusted_keys, binding_without_keys is warn or refuse (it is about a plan
// without trusted_keys, and needs none), and every file of trusted_keys
// reads as one key.
func (p *DeploymentPlan) validateFederationBinding() error {
	f := p.Federation
	switch f.BindingWithoutKeys {
	case "", BindingWithoutKeysWarn, BindingWithoutKeysRefuse:
	default:
		return fmt.Errorf("federation.binding_without_keys %q is not %s or %s", f.BindingWithoutKeys, BindingWithoutKeysWarn, BindingWithoutKeysRefuse)
	}
	switch f.ApplyMode {
	case "", GitOpsModeApply, GitOpsModePlanOnly:
	default:
		return fmt.Errorf("federation.apply_mode %q is not %s or %s", f.ApplyMode, GitOpsModeApply, GitOpsModePlanOnly)
	}
	if len(f.TrustedKeys) == 0 && (f.ApplyMode != "" || f.Adopt) {
		return errors.New("federation.apply_mode and federation.adopt need federation.trusted_keys: without them apply writes no configuration binding")
	}
	_, err := p.FederationTrustedKeys()
	return err
}

// FederationTrustedKeys reads the files of federation.trusted_keys, in their
// order: the PEM public keys the configuration binding trusts, each encoded
// anew, so that the binding gets the same text whatever the line ends of the
// file. A file must hold one ECDSA public key in PEM (a PUBLIC KEY block),
// the keys packages are signed with, and nothing else; the error of a file
// that does not read or holds anything else names it.
func (p *DeploymentPlan) FederationTrustedKeys() ([]string, error) {
	if p.Federation == nil {
		return nil, nil
	}
	keys := make([]string, 0, len(p.Federation.TrustedKeys))
	for i, file := range p.Federation.TrustedKeys {
		key, err := p.readTrustedKey(file)
		if err != nil {
			return nil, fmt.Errorf("federation.trusted_keys[%d] %s: %w", i, file, err)
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// readTrustedKey reads one file of federation.trusted_keys.
func (p *DeploymentPlan) readTrustedKey(file string) (string, error) {
	if file == "" {
		return "", errors.New("no file named")
	}
	data, err := os.ReadFile(p.ResolveLocalPath(file))
	if err != nil {
		return "", err
	}
	block, rest := pem.Decode(data)
	switch {
	case block == nil:
		return "", errors.New("no PEM block")
	case block.Type != "PUBLIC KEY":
		return "", fmt.Errorf("a PEM block of %s, not a PUBLIC KEY", block.Type)
	case len(bytes.TrimSpace(rest)) != 0:
		return "", errors.New("more than one key: give each key a file of its own")
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return "", err
	}
	if _, ok := pub.(*ecdsa.PublicKey); !ok {
		return "", fmt.Errorf("a %T, not an ECDSA public key", pub)
	}
	return string(pem.EncodeToMemory(block)), nil
}

// The values of federation.binding_without_keys.
const (
	BindingWithoutKeysWarn   = "warn"
	BindingWithoutKeysRefuse = "refuse"
)

// FederationBindingWithoutKeys is what apply does about a federation
// Binding of a region whose plan gives no trusted keys:
// federation.binding_without_keys, warn when not set.
func (p *DeploymentPlan) FederationBindingWithoutKeys() string {
	if p.Federation == nil || p.Federation.BindingWithoutKeys == "" {
		return BindingWithoutKeysWarn
	}
	return p.Federation.BindingWithoutKeys
}

// FederationBindingWarning is what a plan of the regional mode without
// trusted keys says before an apply, which alone can read the region: apply
// writes no configuration binding, and what it does when the region has
// one. It is "" for any other plan.
func (p *DeploymentPlan) FederationBindingWarning() string {
	if !p.FederationMode() || len(p.Federation.TrustedKeys) > 0 {
		return ""
	}
	then := "apply goes on with a warning (federation.binding_without_keys = \"" + BindingWithoutKeysRefuse + "\" makes it an error)"
	if p.FederationBindingWithoutKeys() == BindingWithoutKeysRefuse {
		then = "apply stops with an error before its steps on the running cluster (federation.binding_without_keys is " + BindingWithoutKeysRefuse + ")"
	}
	return "the plan gives no federation.trusted_keys: apply writes no configuration binding. When the region has a federation Binding " +
		SystemNamespace + "/" + FederationBinding + ", it keeps applying the packages signed by the keys of that object, which the plan does not name, and " +
		then + ". To have the plan own the keys, name the key files in federation.trusted_keys; to stop the region applying the configuration package, remove the object: " +
		FederationBindingDeleteCommand
}

// FederationBindingDeleteCommand removes the configuration binding of a
// region on purpose.
const FederationBindingDeleteCommand = "norca object delete -namespace " + SystemNamespace + " gitops.norca.io/Binding " + FederationBinding

// FederationApplyMode is the policy mode of the configuration binding:
// federation.apply_mode, apply when not set.
func (p *DeploymentPlan) FederationApplyMode() string {
	if p.Federation == nil || p.Federation.ApplyMode == "" {
		return GitOpsModeApply
	}
	return p.Federation.ApplyMode
}

// federationWarnings are the findings about the federation block that do not
// refuse the plan.
func (p *DeploymentPlan) federationWarnings() []string {
	if !p.FederationMode() {
		return nil
	}
	var res []string
	if p.verifyHostnameWritten && !p.Security.VerifyServerHostname {
		res = append(res, "security.verify_server_hostname is false in the regional mode: the servers of the regions do not check the names in each other's certificates (the default is true)")
	}
	if p.Tuning.ApplyFirewallRules && len(p.Federation.CIDRs) == 0 {
		res = append(res, "federation.cidrs is empty while tuning.apply_firewall_rules is on: apply opens the Serf WAN, RPC and bus leaf ports to no network of the other regions, so where the firewall denies by default (firewalld, or tuning.firewall.default_deny) the regions cannot reach each other; list the networks of the other regions' servers in federation.cidrs")
	}
	if w := p.FederationBindingWarning(); w != "" {
		res = append(res, w)
	}
	if len(p.Federation.TrustedKeys) > 0 && p.riggerStackLacks(gitOpsModule) {
		res = append(res, "federation.trusted_keys is set but the rigger stack of the plan has no module of norca/"+gitOpsModule+": apply writes the configuration binding after the stack, and only a release of that module registers its kind gitops.norca.io/Binding and runs it; add the module to the rigger stack, or the step fails on a cluster where no release of it runs")
	}
	return res
}

// gitOpsModule is the registry module whose release is norca-gitops: it
// registers the kind of the configuration binding and runs the binding.
const gitOpsModule = "norca-gitops"

// CheckFederationDirectory checks that the plans of the directory of planPath
// that are in the regional mode agree with self (the loaded plan of planPath):
// the same origin, the same set of regions, the same trust domain and a CA
// certificate file of the same content, and each region its own file of the
// management token (security.acl.management_token_output). The errors name
// the plan files that disagree. A plan of the directory that is in the
// regional mode and does not load is an error that names its file. A plan
// that is not in the regional mode is left alone, as is a file that is no
// plan.
func CheckFederationDirectory(planPath string, self *DeploymentPlan) error {
	_, err := FederationDirectoryWarnings(planPath, self)
	return err
}

// FederationDirectoryWarnings is CheckFederationDirectory that also returns
// its warnings: a region of the list that has no plan in the directory.
func FederationDirectoryWarnings(planPath string, self *DeploymentPlan) ([]string, error) {
	if self == nil || !self.FederationMode() {
		return nil, nil
	}
	dir := filepath.Dir(planPath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("federation: read the directory of the plan: %w", err)
	}
	selfName := filepath.Base(planPath)
	selfInfo, _ := os.Stat(planPath)

	type member struct {
		name string
		plan *DeploymentPlan
	}
	members := []member{{selfName, self}}
	for _, e := range entries {
		ext := strings.ToLower(filepath.Ext(e.Name()))
		if e.IsDir() || (ext != ".yaml" && ext != ".yml" && ext != ".hcl") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		if info, err := os.Stat(path); err == nil && selfInfo != nil && os.SameFile(info, selfInfo) {
			continue
		}
		p, err := LoadFromFile(path)
		if err != nil {
			// A file that does not load is left alone when it plainly is no
			// plan of the federation.
			if mode, perr := probeFederationOrigin(path); perr == nil && !mode {
				continue
			}
			return nil, fmt.Errorf("federation: %s does not load, so its agreement with %s cannot be checked: %w", e.Name(), selfName, err)
		}
		if p.FederationMode() {
			members = append(members, member{e.Name(), p})
		}
	}

	selfCA, err := federationCA(self)
	if err != nil {
		return nil, fmt.Errorf("federation: %s: %w", selfName, err)
	}
	byRegion := map[string]string{}
	byTokenFile := map[string]string{}
	for _, m := range members {
		if prev, ok := byRegion[m.plan.Metadata.Region]; ok {
			return nil, fmt.Errorf("federation: %s and %s are both the plan of region %q", prev, m.name, m.plan.Metadata.Region)
		}
		byRegion[m.plan.Metadata.Region] = m.name
		if file := managementTokenFile(m.plan); file != "" {
			key := tokenFileKey(runtime.GOOS, file)
			if prev, ok := byTokenFile[key]; ok {
				return nil, fmt.Errorf("federation: %s and %s keep their management tokens in one file (security.acl.management_token_output %s): a management token is valid in one region only, and the second region would bootstrap its ACLs with the first one's token; give each region a file of its own (the default does)", prev, m.name, file)
			}
			byTokenFile[key] = m.name
		}
		if m.plan == self {
			continue
		}
		f, sf := m.plan.Federation, self.Federation
		if f.Origin != sf.Origin {
			return nil, fmt.Errorf("federation: %s has origin %q, %s has %q: every plan of the federation names the same origin", m.name, f.Origin, selfName, sf.Origin)
		}
		if !sameSet(f.Regions, sf.Regions) {
			return nil, fmt.Errorf("federation: %s has regions %v, %s has %v: every plan of the federation lists the same regions", m.name, f.Regions, selfName, sf.Regions)
		}
		if td, std := m.plan.Security.PKI.SPIFFE.TrustDomain, self.Security.PKI.SPIFFE.TrustDomain; td != std {
			return nil, fmt.Errorf("federation: %s has security.pki.spiffe.trust_domain %q, %s has %q: every plan of the federation has the same trust domain", m.name, td, selfName, std)
		}
		ca, err := federationCA(m.plan)
		if err != nil {
			return nil, fmt.Errorf("federation: %s: %w", m.name, err)
		}
		if !bytes.Equal(ca, selfCA) {
			return nil, fmt.Errorf("federation: the CA certificate of %s (%s) differs from the one of %s (%s): every plan of the federation names the same CA", m.name, m.plan.Security.PKI.CACertPath, selfName, self.Security.PKI.CACertPath)
		}
	}

	var warnings []string
	for _, r := range self.Federation.Regions {
		if _, ok := byRegion[r]; !ok {
			warnings = append(warnings, fmt.Sprintf("federation: region %q of federation.regions has no plan in %s", r, dir))
		}
	}
	return warnings, nil
}

// managementTokenFile is the file of the plan's management token, absolute
// and cleaned so that two plans compare by the file they name, or "" when
// the plan has no ACL block.
func managementTokenFile(p *DeploymentPlan) string {
	a := p.Security.ACL
	if a == nil || a.ManagementTokenOutput == "" {
		return ""
	}
	path := p.ResolveLocalPath(a.ManagementTokenOutput)
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	return filepath.Clean(path)
}

// tokenFileKey is the key under which two token files compare as one. The
// file systems of Windows and macOS ignore case by default, so there
// `Mgmt` and `mgmt` name one file.
func tokenFileKey(goos, file string) string {
	if goos == "windows" || goos == "darwin" {
		return strings.ToLower(file)
	}
	return file
}

// federationCA reads the CA certificate file the plan names, with its line
// ends and surrounding space normalized, so that the files compare by
// content.
func federationCA(p *DeploymentPlan) ([]byte, error) {
	k := p.Security.PKI
	if k == nil || k.CACertPath == "" {
		return nil, errors.New("security.pki.ca_cert_path is required: every plan of the federation names the same CA certificate")
	}
	data, err := os.ReadFile(p.ResolveLocalPath(k.CACertPath))
	if err != nil {
		return nil, fmt.Errorf("security.pki.ca_cert_path: %w", err)
	}
	return bytes.TrimSpace(bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))), nil
}

// sameSet reports whether both lists hold the same strings, in any order.
func sameSet(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(slices.Compact(a), slices.Compact(b))
}

// probeFederationOrigin reads a file that did not load as a plan, as far as it
// shows federation.origin: whether it is set. An error says the file cannot be
// read that far, and so cannot be told from a plan of the federation.
func probeFederationOrigin(path string) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	if FormatOf(path) == FormatHCL {
		var raw map[string]any
		if err := hcl.Decode(&raw, string(data)); err != nil {
			return false, err
		}
		return hclFederationOrigin(raw["federation"]), nil
	}
	var probe struct {
		Federation *struct {
			Origin string `yaml:"origin"`
		} `yaml:"federation"`
	}
	if err := yaml.Unmarshal(data, &probe); err != nil {
		if _, ok := errors.AsType[*yaml.TypeError](err); ok {
			return false, nil
		}
		return false, err
	}
	return probe.Federation != nil && probe.Federation.Origin != "", nil
}

// hclFederationOrigin reports whether the federation block the generic HCL
// decoder returned (a list of objects) sets an origin.
func hclFederationOrigin(v any) bool {
	switch t := v.(type) {
	case map[string]any:
		o, _ := t["origin"].(string)
		return o != ""
	case []map[string]any:
		return slices.ContainsFunc(t, func(m map[string]any) bool { return hclFederationOrigin(m) })
	case []any:
		return slices.ContainsFunc(t, hclFederationOrigin)
	}
	return false
}
