// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"fmt"
	"maps"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	// Secret and Variable paths, as Norca takes them (validSecretPath,
	// validVariablePath: no ".", so no segment is "." or ".."), without an
	// empty segment.
	secretPathRe = regexp.MustCompile(`^[a-zA-Z0-9_~-]+(/[a-zA-Z0-9_~-]+)*$`)
	itemNameRe   = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,128}$`)
	namespaceRe  = regexp.MustCompile(`^[a-zA-Z0-9-]{1,128}$`)
	generatedRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
)

// Prefixes of generated values (see BootstrapSecret).
const (
	GeneratePrefix   = "!generate:"
	NKeySeedPrefix   = "!nkey-seed:"
	NKeyPublicPrefix = "!nkey-public:"
)

// ParseGenerated parses "!generate:<name>[:<bytes>]".
func ParseGenerated(v string) (name string, size int, err error) {
	spec := strings.TrimPrefix(v, GeneratePrefix)
	name, sizeStr, hasSize := strings.Cut(spec, ":")
	size = 32
	if hasSize {
		if size, err = strconv.Atoi(sizeStr); err != nil || size < 16 || size > 512 {
			return "", 0, fmt.Errorf("%q: the size must be 16 to 512 bytes", v)
		}
	}
	if !generatedRe.MatchString(name) {
		return "", 0, fmt.Errorf("%q: the name must be lower case letters, digits and '-'", v)
	}
	return name, size, nil
}

// AtFilePrefix of a secret item value names a file; EscapedAtPrefix is a
// literal value that starts with "@" (see ValueFile).
const (
	AtFilePrefix    = "@"
	EscapedAtPrefix = "@@"
)

// ValueFile reports whether a secret item value names a file ("@path") and
// returns its path, relative to the plan. A value that starts with "@@" is
// no file: it is the literal text with the first "@" removed
// (UnescapeValue), the way to write a literal value that starts with "@".
func ValueFile(v string) (string, bool) {
	if strings.HasPrefix(v, EscapedAtPrefix) || !strings.HasPrefix(v, AtFilePrefix) {
		return "", false
	}
	return v[len(AtFilePrefix):], true
}

// UnescapeValue returns the literal of a secret item value that starts
// with "@@" ("@@dm1n" is "@dm1n"), and v as it is otherwise.
func UnescapeValue(v string) string {
	if strings.HasPrefix(v, EscapedAtPrefix) {
		return v[1:]
	}
	return v
}

// checkValue checks a value that may be generated; files ("@path") are
// allowed where fileOK.
func (p *DeploymentPlan) checkValue(what, v string, fileOK bool) error {
	switch {
	case strings.HasPrefix(v, GeneratePrefix):
		_, _, err := ParseGenerated(v)
		return err
	case strings.HasPrefix(v, NKeySeedPrefix), strings.HasPrefix(v, NKeyPublicPrefix):
		name := v[strings.Index(v, ":")+1:]
		if !generatedRe.MatchString(name) {
			return fmt.Errorf("%s: %q: the name must be lower case letters, digits and '-'", what, v)
		}
	case fileOK && strings.HasPrefix(v, AtFilePrefix):
		if file, ok := ValueFile(v); ok {
			if _, err := os.Stat(p.ResolveLocalPath(file)); err != nil {
				return fmt.Errorf("%s: %w", what, err)
			}
		}
	}
	return nil
}

func (p *DeploymentPlan) validateSecrets() error {
	s := p.Secrets
	if s == nil {
		return nil
	}
	switch s.Store {
	case SecretStoreBuiltin, SecretStoreExternal:
	default:
		return fmt.Errorf("secrets.store %q must be builtin or external", s.Store)
	}
	seen := map[string]bool{}
	for i, b := range s.Bootstrap {
		what := fmt.Sprintf("secrets.bootstrap[%d] (%s)", i, b.Path)
		switch b.Type {
		case SecretTypeSecret, SecretTypeVariable:
		default:
			return fmt.Errorf("%s: type %q must be secret or variable", what, b.Type)
		}
		// Norca's limits: 256 characters for a secret, 128 for a Variable.
		maxPath := 256
		if b.Type == SecretTypeVariable {
			maxPath = 128
		}
		if !secretPathRe.MatchString(b.Path) || len(b.Path) > maxPath {
			return fmt.Errorf("%s: invalid path: letters, digits, '_', '~', '-' and '/' between segments, at most %d characters", what, maxPath)
		}
		if !namespaceRe.MatchString(b.Namespace) {
			return fmt.Errorf("%s: invalid namespace %q", what, b.Namespace)
		}
		key := b.Type + "|" + b.Namespace + "|" + b.Path
		if seen[key] {
			return fmt.Errorf("%s: listed twice", what)
		}
		seen[key] = true
		if len(b.Items) == 0 {
			return fmt.Errorf("%s: items are required", what)
		}
		for _, k := range slices.Sorted(maps.Keys(b.Items)) {
			v := b.Items[k]
			if !itemNameRe.MatchString(k) {
				return fmt.Errorf("%s: invalid item name %s", what, shownKey(k, v))
			}
			if err := p.checkValue(what+" item "+k, v, true); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *DeploymentPlan) validateACLPolicies() error {
	a := p.Security.ACL
	if a == nil || len(a.Policies) == 0 {
		return nil
	}
	if !a.Enabled {
		return fmt.Errorf("security.acl.policies need security.acl.enabled")
	}
	seen := map[string]bool{}
	for i, pol := range a.Policies {
		what := withName(fmt.Sprintf("security.acl.policies[%d]", i), pol.Name)
		if !namespaceRe.MatchString(pol.Name) {
			return fmt.Errorf("%s: name must be letters, digits and '-'", what)
		}
		if seen[pol.Name] {
			return fmt.Errorf("%s: duplicate policy", what)
		}
		seen[pol.Name] = true
		if (pol.Rules == "") == (pol.RulesFile == "") {
			return fmt.Errorf("%s: exactly one of rules or rules_file is required", what)
		}
		if pol.RulesFile != "" {
			if _, err := os.Stat(p.ResolveLocalPath(pol.RulesFile)); err != nil {
				return fmt.Errorf("%s: %w", what, err)
			}
		}
		if j := pol.Job; j != nil {
			if j.JobID == "" || !namespaceRe.MatchString(j.Namespace) {
				return fmt.Errorf("%s: job needs job_id and a valid namespace", what)
			}
			if j.Task != "" && j.Group == "" {
				return fmt.Errorf("%s: job.task needs job.group", what)
			}
		}
	}
	return nil
}

// The namespace of the Norca operator modules: their jobs, their token
// Variables and their secrets are there by default, and they expect it to
// exist. apply always creates it.
const (
	SystemNamespace            = "norca-system"
	SystemNamespaceDescription = "Norca operators"
)

// maxNamespaceDescription is the longest description the servers accept.
const maxNamespaceDescription = 256

// EnsuredNamespace is a namespace apply creates.
type EnsuredNamespace struct {
	NamespaceConfig
	// Implicit marks norca-system when the plan does not list it: it is
	// created when missing and otherwise left as it is.
	Implicit bool
}

// EnsuredNamespaces returns the namespaces apply creates: norca-system
// first, unless the plan lists it, then those of the plan in their order.
func (p *DeploymentPlan) EnsuredNamespaces() []EnsuredNamespace {
	res := make([]EnsuredNamespace, 0, len(p.Namespaces)+1)
	listed := false
	for _, ns := range p.Namespaces {
		listed = listed || ns.Name == SystemNamespace
	}
	if !listed {
		res = append(res, EnsuredNamespace{
			Name: SystemNamespace, Description: SystemNamespaceDescription,
			Implicit: true,
		})
	}
	for _, ns := range p.Namespaces {
		res = append(res, EnsuredNamespace{NamespaceConfig: ns})
	}
	return res
}

// validateNamespaces checks the namespaces block.
func (p *DeploymentPlan) validateNamespaces() error {
	seen := map[string]bool{}
	for i, ns := range p.Namespaces {
		what := fmt.Sprintf("namespaces[%d] (%s)", i, ns.Name)
		if !namespaceRe.MatchString(ns.Name) {
			return fmt.Errorf("%s: name must be 1 to 128 letters, digits or '-'", what)
		}
		if seen[ns.Name] {
			return fmt.Errorf("%s: listed twice", what)
		}
		seen[ns.Name] = true
		if len(ns.Description) > maxNamespaceDescription {
			return fmt.Errorf("%s: description longer than %d characters", what, maxNamespaceDescription)
		}
		for k := range ns.Meta {
			if k == "" {
				return fmt.Errorf("%s: empty meta key", what)
			}
		}
	}
	return nil
}

// PolicyRules returns the rules of a policy.
func (p *DeploymentPlan) PolicyRules(pol *ACLPolicyConfig) (string, error) {
	if pol.Rules != "" {
		return pol.Rules, nil
	}
	data, err := os.ReadFile(p.ResolveLocalPath(pol.RulesFile))
	return string(data), err
}

var nodeScalingValidityRe = regexp.MustCompile(`^[1-9][0-9]*(d|h)$`)

// validateNodeScaling checks the node_scaling block.
func (p *DeploymentPlan) validateNodeScaling() error {
	ns := p.NodeScaling
	if ns == nil {
		return nil
	}
	// The machine block is checked even when node scaling is not enabled:
	// the install script of an image is generated from it.
	if err := p.validateNodeMachine(ns.Machine); err != nil {
		return err
	}
	if !ns.Enabled {
		return nil
	}
	if !p.Security.TLSEnabled {
		return fmt.Errorf("node_scaling: needs security.tls_enabled: a scaled node joins with a certificate of the node CA")
	}
	if ns.Validity != "" && !nodeScalingValidityRe.MatchString(ns.Validity) {
		return fmt.Errorf("node_scaling.validity: %q must be days (60d) or hours (720h)", ns.Validity)
	}
	if ns.Namespace != "" && !namespaceRe.MatchString(ns.Namespace) {
		return fmt.Errorf("node_scaling.namespace: %q is not a namespace name", ns.Namespace)
	}
	return nil
}

// JoinReleaseArchs are the architectures of norca-join in a release of
// norca-platform.
var JoinReleaseArchs = []string{"amd64", "arm64"}

// validateJoinDownload checks node_scaling.machine.join_download: a URL and
// its digest, or a release of norca-platform for an architecture it has
// (arch, the architecture of the machines; empty is amd64).
func validateJoinDownload(d *JoinDownload, arch string) error {
	if d == nil {
		return nil
	}
	const what = "node_scaling.machine.join_download"
	switch d.Source {
	case "", JoinDownloadURL:
		if d.Version != "" || d.DownloadBaseURL != "" {
			return fmt.Errorf("%s: version and download_base_url are for source official; source url takes url and checksum_sha256", what)
		}
		if u, err := url.Parse(d.URL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return fmt.Errorf("%s.url %s must be an http(s) URL", what, shownURL(d.URL))
		}
		if !sha256Re.MatchString(strings.ToLower(d.ChecksumSHA256)) {
			return fmt.Errorf("%s.checksum_sha256 must be 64 hex characters", what)
		}
	case JoinDownloadOfficial:
		if d.URL != "" || d.ChecksumSHA256 != "" {
			return fmt.Errorf("%s: source official takes a version, not url or checksum_sha256: "+
				"the URL and the digest come from the release (its norca-platform_<version>_SHA256SUMS)", what)
		}
		if !versionTagRe.MatchString(d.Version) {
			return fmt.Errorf("%s.version %q must look like v0.1.0", what, d.Version)
		}
		if u, err := url.Parse(d.DownloadBaseURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return fmt.Errorf("%s.download_base_url %s must be an http(s) URL", what, shownURL(d.DownloadBaseURL))
		}
		if arch != "" && !slices.Contains(JoinReleaseArchs, arch) {
			return fmt.Errorf("%s: the releases of norca-platform have norca-join for %s, not for the arch %s of the machines; "+
				"use source url with a build of your own", what, strings.Join(JoinReleaseArchs, " and "), arch)
		}
	default:
		return fmt.Errorf("%s.source %q must be url or official", what, d.Source)
	}
	return nil
}

// machinePathRe is an absolute path the bootstrap of the operator accepts in
// a systemd unit: no spaces and no quotes.
var machinePathRe = regexp.MustCompile(`^/[A-Za-z0-9_./+@-]+$`)

// validateNodeMachine checks the node_scaling.machine block.
func (p *DeploymentPlan) validateNodeMachine(m *NodeMachineConfig) error {
	if m == nil {
		return nil
	}
	switch m.Install {
	case "", MachineInstallImage, MachineInstallBoot:
	default:
		return fmt.Errorf("node_scaling.machine.install %q must be image or boot", m.Install)
	}
	switch m.Arch {
	case "", "amd64", "arm64", "arm", "386":
	default:
		return fmt.Errorf("node_scaling.machine.arch %q must be amd64, arm64, arm or 386", m.Arch)
	}
	if m.JoinBinary != "" && !machinePathRe.MatchString(m.JoinBinary) {
		return fmt.Errorf("node_scaling.machine.join_binary %q must be an absolute path without spaces or quotes", m.JoinBinary)
	}
	if err := validateJoinDownload(m.JoinDownload, m.Arch); err != nil {
		return err
	}
	if m.Install == MachineInstallBoot {
		// At boot the script downloads everything: a file on the deployer
		// machine is out of its reach.
		if p.Release.Source == ReleaseLocalPath {
			return fmt.Errorf("node_scaling.machine.install boot needs a release the machine can download " +
				"(release.source official, custom-url or host-package, not local-path); use install: image")
		}
		if c := p.CNI; c != nil && c.Install != nil && *c.Install && c.Source == ReleaseLocalPath {
			return fmt.Errorf("node_scaling.machine.install boot needs CNI plugins the machine can download " +
				"(cni.source official or custom-url, not local-path); use install: image")
		}
		// The script is in the user data of every machine: no
		// credentials of a repository a scaled client gets (apk takes
		// none at all).
		client := &NodeConfig{Platform: "linux"}
		if hp := p.HostPackages; hp != nil {
			var withAuth []string
			if hp.Apt != nil {
				for _, r := range hp.Apt.Repositories {
					if r.Auth != nil && AppliesTo(r.Roles, nil, client, false) {
						withAuth = append(withAuth, "host_packages.apt repository "+r.Name)
					}
				}
			}
			if hp.Dnf != nil {
				for _, r := range hp.Dnf.Repositories {
					if r.Auth != nil && AppliesTo(r.Roles, nil, client, false) {
						withAuth = append(withAuth, "host_packages.dnf repository "+r.Name)
					}
				}
			}
			if len(withAuth) > 0 {
				return fmt.Errorf("node_scaling.machine.install boot: %s has auth, and at boot the credentials would travel "+
					"in the user data of every machine; use install: image (or limit the repository to roles: [master])",
					strings.Join(withAuth, ", "))
			}
		}
	}
	return nil
}
