// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"
)

// The ACL roles, auth methods and binding rules, the node pools, the
// network policies and the service intentions of a region, written in the
// formats Rigger reads them in (the examples of the workbook): the ACL
// kinds and intentions as the fields of their API types in snake case, a
// node pool as norca node pool apply reads it, a network policy as norca
// network-policy apply does.

// usedLabels hands out the labels of the files of one directory: a name
// that is no label (upper case, dots) gets its label and keeps its name in
// a name attribute, and two names of one label get "-2", "-3".
type usedLabels map[string]bool

// label returns the label for base, "" when it has none.
func (u usedLabels) label(base string) string {
	base = resourceLabel(base)
	if base == "" {
		return ""
	}

	label := base
	for i := 2; u[label]; i++ {
		label = base + "-" + strconv.Itoa(i)
	}

	u[label] = true

	return label
}

// newResource starts the file of a resource: block "<label>" { name = ...
// when the name is not the label }.
func newResource(block, label, name string) (*hclwrite.File, *hclwrite.Body) {
	f := hclwrite.NewEmptyFile()
	body := f.Body().AppendNewBlock(block, []string{label}).Body()

	if name != "" && name != label {
		setString(body, "name", name)
	}

	return f, body
}

// apiRole is an ACL role as the API lists it.
type apiRole struct {
	Name, Description string
	Policies          []struct{ Name string }
}

func (im *Importer) roles(ctx context.Context, out *Imported, owned map[string]bool) error {
	var list []apiRole
	if err := getJSON(ctx, im.Client, "/v1/acl/roles?"+im.query(), &list); err != nil {
		return err
	}

	slices.SortFunc(list, func(a, b apiRole) int { return cmp.Compare(a.Name, b.Name) })

	used := usedLabels{}

	for _, role := range list {
		if owned[KindACLRole+"//"+role.Name] {
			out.skip("acl-role %s: a release owns it", role.Name)

			continue
		}

		label := used.label(role.Name)
		if label == "" {
			out.skip("acl-role %s: the name gives no name of a resource file: write it by hand", role.Name)

			continue
		}

		f, body := newResource("role", label, role.Name)
		setString(body, "description", role.Description)

		policies := make([]string, 0, len(role.Policies))
		for _, p := range role.Policies {
			policies = append(policies, p.Name)
		}

		body.SetAttributeValue("policies", stringList(policies))

		out.Files["global/acl/roles/"+label+".role.hcl"] = hclwrite.Format(f.Bytes())
	}

	return nil
}

// apiDuration is a duration of an auth method as the API writes it: a
// string ("1h0m0s", "" for none) or a number of nanoseconds.
type apiDuration string

func (d *apiDuration) UnmarshalJSON(data []byte) error {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}

	switch t := v.(type) {
	case string:
		*d = apiDuration(t)
	case float64:
		if t != 0 {
			*d = apiDuration(time.Duration(int64(t)).String())
		}
	}

	return nil
}

// apiAuthMethod is an auth method as the API writes it.
type apiAuthMethod struct {
	Name, Type, TokenLocality string
	MaxTokenTTL               apiDuration
	Default                   bool
	Config                    *struct {
		JWTValidationPubKeys                                []string
		JWKSURL, JWKSCACert, OIDCDiscoveryURL, OIDCClientID string
		OIDCClientSecret                                    string
		OIDCScopes, BoundAudiences, BoundIssuer             []string
		AllowedRedirectURIs, DiscoveryCaPem, SigningAlgs    []string
		ExpirationLeeway, NotBeforeLeeway, ClockSkewLeeway  apiDuration
		ClaimMappings, ListClaimMappings                    map[string]string
	}
}

// envUnsafe are the characters a name of an environment variable can't
// have.
var envUnsafe = regexp.MustCompile(`[^A-Z0-9]+`)

// secretEnvName is the environment variable the file of an auth method
// reads its client secret from: NORCA_AUTH_<METHOD>_CLIENT_SECRET.
func secretEnvName(method string) string {
	return "NORCA_AUTH_" + strings.Trim(envUnsafe.ReplaceAllString(strings.ToUpper(method), "_"), "_") + "_CLIENT_SECRET"
}

func (im *Importer) authMethods(ctx context.Context, out *Imported, owned map[string]bool) error {
	var list []struct{ Name string }
	if err := getJSON(ctx, im.Client, "/v1/acl/auth-methods?"+im.query(), &list); err != nil {
		return err
	}

	slices.SortFunc(list, func(a, b struct{ Name string }) int { return cmp.Compare(a.Name, b.Name) })

	used := usedLabels{}

	for _, stub := range list {
		if owned[KindACLAuthMethod+"//"+stub.Name] {
			out.skip("acl-auth-method %s: a release owns it", stub.Name)

			continue
		}

		var m apiAuthMethod
		if err := getJSON(ctx, im.Client, "/v1/acl/auth-method/"+url.PathEscape(stub.Name)+"?"+im.query(), &m); err != nil {
			return err
		}

		label := used.label(m.Name)
		if label == "" {
			out.skip("acl-auth-method %s: the name gives no name of a resource file: write it by hand", m.Name)

			continue
		}

		f, body := newResource("auth_method", label, m.Name)
		setString(body, "type", m.Type)
		setString(body, "token_locality", m.TokenLocality)
		setString(body, "max_token_ttl", string(m.MaxTokenTTL))

		if m.Default {
			body.SetAttributeValue("default", cty.True)
		}

		if c := m.Config; c != nil {
			cb := body.AppendNewBlock("config", nil).Body()
			setList(cb, "jwt_validation_pub_keys", c.JWTValidationPubKeys)
			setString(cb, "jwks_url", c.JWKSURL)
			setString(cb, "jwks_ca_cert", c.JWKSCACert)
			setString(cb, "oidc_discovery_url", c.OIDCDiscoveryURL)
			setString(cb, "oidc_client_id", c.OIDCClientID)

			// The secret never goes into a file: the deployer reads it from
			// the environment and sends it as a sensitive value.
			if c.OIDCClientSecret != "" {
				env := secretEnvName(m.Name)
				setString(cb, "oidc_client_secret", "!env:"+env)
				out.Warnings = append(out.Warnings, fmt.Sprintf("the client secret of the auth method %s is not written: its file reads it "+
					"from the environment variable %s; set it where the deployer runs, and allow it in values.env of the startup "+
					"configuration (norca-workbook.hcl)", m.Name, env))
			}

			setList(cb, "oidc_scopes", c.OIDCScopes)
			setList(cb, "bound_audiences", c.BoundAudiences)
			setList(cb, "bound_issuer", c.BoundIssuer)
			setList(cb, "allowed_redirect_uris", c.AllowedRedirectURIs)
			setList(cb, "discovery_ca_pem", c.DiscoveryCaPem)
			setList(cb, "signing_algs", c.SigningAlgs)
			setString(cb, "expiration_leeway", string(c.ExpirationLeeway))
			setString(cb, "not_before_leeway", string(c.NotBeforeLeeway))
			setString(cb, "clock_skew_leeway", string(c.ClockSkewLeeway))

			if len(c.ClaimMappings) > 0 {
				cb.SetAttributeValue("claim_mappings", stringMap(c.ClaimMappings))
			}

			if len(c.ListClaimMappings) > 0 {
				cb.SetAttributeValue("list_claim_mappings", stringMap(c.ListClaimMappings))
			}
		}

		out.Files["global/acl/auth-methods/"+label+".auth.hcl"] = hclwrite.Format(f.Bytes())
	}

	return nil
}

// apiBindingRule is a binding rule as the API writes it.
type apiBindingRule struct {
	ID, Description, AuthMethod, Selector, BindType, BindName string
}

// key is the name of the rule in a release: its auth method, bind type,
// bind name and the first 16 hex digits of the SHA-256 of its selector.
func (r *apiBindingRule) key() string {
	sum := sha256.Sum256([]byte(r.Selector))

	return r.AuthMethod + "/" + r.BindType + "/" + r.BindName + "/" + hex.EncodeToString(sum[:])[:16]
}

// base is what the label of the file of the rule is made of: its auth
// method and its bind name (its bind type when it has none).
func (r *apiBindingRule) base() string {
	return r.AuthMethod + "-" + cmp.Or(r.BindName, r.BindType)
}

func (im *Importer) bindingRules(ctx context.Context, out *Imported, owned map[string]bool) error {
	var list []struct{ ID string }
	if err := getJSON(ctx, im.Client, "/v1/acl/binding-rules?"+im.query(), &list); err != nil {
		return err
	}

	rules := make([]*apiBindingRule, 0, len(list))

	for _, stub := range list {
		var r apiBindingRule
		if err := getJSON(ctx, im.Client, "/v1/acl/binding-rule/"+url.PathEscape(stub.ID)+"?"+im.query(), &r); err != nil {
			return err
		}

		rules = append(rules, &r)
	}

	// A binding rule has no name: its file is named after its auth method
	// and bind name, in the order of their selectors.
	slices.SortFunc(rules, func(a, b *apiBindingRule) int {
		return cmp.Or(cmp.Compare(a.base(), b.base()), cmp.Compare(a.Selector, b.Selector), cmp.Compare(a.BindType, b.BindType))
	})

	used := usedLabels{}

	for _, r := range rules {
		what := strings.TrimSuffix(r.AuthMethod+"/"+r.BindType+"/"+r.BindName, "/")
		if owned[KindACLBindingRule+"//"+r.key()] {
			out.skip("acl-binding-rule %s: a release owns it", what)

			continue
		}

		label := used.label(r.base())
		if label == "" {
			out.skip("acl-binding-rule %s: it gives no name of a resource file: write it by hand", what)

			continue
		}

		f, body := newResource("binding_rule", label, "")
		setString(body, "description", r.Description)
		setString(body, "auth_method", r.AuthMethod)
		setString(body, "selector", r.Selector)
		setString(body, "bind_type", r.BindType)
		setString(body, "bind_name", r.BindName)

		out.Files["global/acl/binding-rules/"+label+".binding.hcl"] = hclwrite.Format(f.Bytes())
	}

	return nil
}

// builtinPools are the node pools of every cluster, never written in a
// tree.
var builtinPools = map[string]bool{"all": true, "default": true}

func (im *Importer) nodePools(ctx context.Context, out *Imported, owned map[string]bool) error {
	var list []struct {
		Name, Description      string
		Meta                   map[string]string
		SchedulerConfiguration *struct {
			SchedulerAlgorithm            string
			MemoryOversubscriptionEnabled *bool
		}
	}
	if err := getJSON(ctx, im.Client, "/v1/node/pools?"+im.query(), &list); err != nil {
		return err
	}

	used := usedLabels{}

	for _, p := range list {
		switch {
		case builtinPools[p.Name]:
			continue
		case owned[KindNodePool+"//"+p.Name]:
			out.skip("node-pool %s: a release owns it", p.Name)

			continue
		case !identifiers(p.Meta):
			out.skip("node-pool %s: a key of its meta is no name of an attribute, which its file can't hold: write it by hand", p.Name)

			continue
		}

		label := used.label(p.Name)
		if label == "" {
			out.skip("node-pool %s: the name gives no name of a resource file: write it by hand", p.Name)

			continue
		}

		f, body := newResource("node_pool", label, p.Name)
		setString(body, "description", p.Description)

		if len(p.Meta) > 0 {
			setAttributes(body.AppendNewBlock("meta", nil).Body(), p.Meta)
		}

		if sc := p.SchedulerConfiguration; sc != nil && (sc.SchedulerAlgorithm != "" || sc.MemoryOversubscriptionEnabled != nil) {
			sb := body.AppendNewBlock("scheduler_config", nil).Body()
			setString(sb, "scheduler_algorithm", sc.SchedulerAlgorithm)

			if sc.MemoryOversubscriptionEnabled != nil {
				sb.SetAttributeValue("memory_oversubscription_enabled", cty.BoolVal(*sc.MemoryOversubscriptionEnabled))
			}
		}

		out.Files["global/node-pools/"+label+".pool.hcl"] = hclwrite.Format(f.Bytes())
	}

	return nil
}

// apiNetworkPolicy is a network policy or an admin network policy as the
// API writes it.
type apiNetworkPolicy struct {
	Name, Namespace, Description, Enforcement string
	Priority                                  int
	Namespaces, DefaultDeny                   []string
	Selector                                  map[string]string
	Ingress, Egress                           []*apiNetworkRule
}

// apiNetworkRule is a rule of a network policy as the API writes it.
type apiNetworkRule struct {
	Name, Action string
	Peers        []*struct {
		CIDR, Except []string
		Namespace    string
		Selector     map[string]string
	}
	Ports []string
}

// writable reports whether the file format can hold the policy: the keys of
// its selectors are names of attributes of a block.
func (p *apiNetworkPolicy) writable() bool {
	if !identifiers(p.Selector) {
		return false
	}

	for _, rule := range slices.Concat(p.Ingress, p.Egress) {
		for _, peer := range rule.Peers {
			if !identifiers(peer.Selector) {
				return false
			}
		}
	}

	return true
}

// renderNetworkPolicy writes a policy in the file format of norca
// network-policy apply (with -admin when block is admin_network_policy),
// without the namespace (the directory's).
func renderNetworkPolicy(block, label string, p *apiNetworkPolicy) []byte {
	f, body := newResource(block, label, p.Name)
	setString(body, "description", p.Description)

	if p.Priority != 0 {
		body.SetAttributeValue("priority", cty.NumberIntVal(int64(p.Priority)))
	}

	setList(body, "namespaces", p.Namespaces)

	if len(p.Selector) > 0 {
		setAttributes(body.AppendNewBlock("selector", nil).Body(), p.Selector)
	}

	for _, dir := range []struct {
		name, peer string
		rules      []*apiNetworkRule
	}{{"ingress", "from", p.Ingress}, {"egress", "to", p.Egress}} {
		for _, rule := range dir.rules {
			rb := body.AppendNewBlock(dir.name, nil).Body()
			setString(rb, "name", rule.Name)
			setString(rb, "action", rule.Action)

			for _, peer := range rule.Peers {
				pb := rb.AppendNewBlock(dir.peer, nil).Body()
				setList(pb, "cidr", peer.CIDR)
				setList(pb, "except", peer.Except)
				setString(pb, "namespace", peer.Namespace)

				if len(peer.Selector) > 0 {
					setAttributes(pb.AppendNewBlock("selector", nil).Body(), peer.Selector)
				}
			}

			setList(rb, "ports", rule.Ports)
		}
	}

	setList(body, "default_deny", p.DefaultDeny)
	setString(body, "enforcement", p.Enforcement)

	return hclwrite.Format(f.Bytes())
}

func (im *Importer) adminNetworkPolicies(ctx context.Context, out *Imported, owned map[string]bool) error {
	var list []*apiNetworkPolicy
	if err := getJSON(ctx, im.Client, "/v1/admin-network-policies?"+im.query(), &list); err != nil {
		return err
	}

	used := usedLabels{}

	for _, p := range list {
		switch {
		case owned[KindAdminNetworkPolicy+"//"+p.Name]:
			out.skip("admin-network-policy %s: a release owns it", p.Name)

			continue
		case !p.writable():
			out.skip("admin-network-policy %s: a key of a selector is no name of an attribute, which its file can't hold: write it by hand", p.Name)

			continue
		}

		label := used.label(p.Name)
		if label == "" {
			out.skip("admin-network-policy %s: the name gives no name of a resource file: write it by hand", p.Name)

			continue
		}

		out.Files["global/network-policies/"+label+".admin-network.hcl"] = renderNetworkPolicy("admin_network_policy", label, p)
	}

	return nil
}

func (im *Importer) networkPolicies(ctx context.Context, out *Imported, owned map[string]bool) error {
	var list []*apiNetworkPolicy
	if err := getJSON(ctx, im.Client, "/v1/network-policies?"+im.query("namespace", "*"), &list); err != nil {
		return err
	}

	used := map[string]usedLabels{}

	for _, p := range list {
		ns := p.Namespace

		switch {
		case owned[KindNetworkPolicy+"/"+ns+"/"+p.Name]:
			out.skip("network-policy %s/%s: a release owns it", ns, p.Name)

			continue
		case !namespaceName.MatchString(ns):
			out.skip("network-policy %s/%s: the namespace is no name of a namespace directory", ns, p.Name)

			continue
		case !p.writable():
			out.skip("network-policy %s/%s: a key of a selector is no name of an attribute, which its file can't hold: write it by hand", ns, p.Name)

			continue
		}

		if used[ns] == nil {
			used[ns] = usedLabels{}
		}

		label := used[ns].label(p.Name)
		if label == "" {
			out.skip("network-policy %s/%s: the name gives no name of a resource file: write it by hand", ns, p.Name)

			continue
		}

		out.Files["namespaces/"+ns+"/network-policies/"+label+".network.hcl"] = renderNetworkPolicy("network_policy", label, p)
	}

	return nil
}

func (im *Importer) intentions(ctx context.Context, out *Imported, owned map[string]bool) error {
	var list []struct {
		Namespace, SourceNamespace, Source, Destination, Action, Description string
	}
	if err := getJSON(ctx, im.Client, "/v1/service-intentions?"+im.query("namespace", "*"), &list); err != nil {
		return err
	}

	used := map[string]usedLabels{}
	// "*", every service or namespace, is "any" in the name of a file.
	wildcard := func(s string) string {
		if s == "*" {
			return "any"
		}

		return s
	}

	for _, i := range list {
		ns, srcNS := i.Namespace, cmp.Or(i.SourceNamespace, i.Namespace)
		what := fmt.Sprintf("%s/%s -> %s/%s", srcNS, i.Source, ns, i.Destination)

		switch {
		case owned[KindServiceIntention+"/"+ns+"/"+srcNS+"/"+i.Source+"/"+i.Destination]:
			out.skip("service-intention %s: a release owns it", what)

			continue
		case !namespaceName.MatchString(ns):
			out.skip("service-intention %s: the namespace is no name of a namespace directory", what)

			continue
		}

		// An intention has no name: its file is named after its source and
		// destination.
		base := wildcard(i.Source) + "-to-" + wildcard(i.Destination)
		if srcNS != ns {
			base = wildcard(srcNS) + "-" + base
		}

		if used[ns] == nil {
			used[ns] = usedLabels{}
		}

		label := used[ns].label(base)
		if label == "" {
			out.skip("service-intention %s: it gives no name of a resource file: write it by hand", what)

			continue
		}

		f, body := newResource("intention", label, "")
		setString(body, "description", i.Description)

		if srcNS != ns {
			setString(body, "source_namespace", srcNS)
		}

		setString(body, "source", i.Source)
		setString(body, "destination", i.Destination)
		setString(body, "action", i.Action)

		out.Files["namespaces/"+ns+"/intentions/"+label+".intention.hcl"] = hclwrite.Format(f.Bytes())
	}

	return nil
}

// identifiers reports whether every key of m is a name of an attribute of
// HCL, which a block of them (meta, selector) needs.
func identifiers(m map[string]string) bool {
	for k := range m {
		if !hclsyntax.ValidIdentifier(k) {
			return false
		}
	}

	return true
}

// setAttributes writes a map as the attributes of a block, its keys sorted.
func setAttributes(b *hclwrite.Body, m map[string]string) {
	for _, k := range slices.Sorted(maps.Keys(m)) {
		b.SetAttributeValue(k, cty.StringVal(m[k]))
	}
}

func setList(b *hclwrite.Body, name string, v []string) {
	if len(v) > 0 {
		b.SetAttributeValue(name, stringList(v))
	}
}
