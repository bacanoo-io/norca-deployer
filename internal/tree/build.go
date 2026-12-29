// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca-deployer/internal/hclerror"
	"github.com/bacanoo-io/norca-deployer/internal/values"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// SharedStack is the reserved name of the generated stack of shared/, the
// objects of the region that are not inside a namespace (design §4.1); its
// release has the same name.
const SharedStack = "workbook-shared"

// The reserved names of the other generated stacks (design §4.1):
// workbook-ns-<ns> for namespaces/<ns>/, whose release is workbook-<ns>.
const (
	namespacePrefix = "workbook-ns-"
	releasePrefix   = "workbook-"
)

// NamespaceStack is the name of the generated stack of a namespace
// directory.
func NamespaceStack(namespace string) string { return namespacePrefix + namespace }

// IsGeneratedStack reports whether name is the name of a generated stack:
// workbook-shared or the stack of a namespace directory.
func IsGeneratedStack(name string) bool {
	return name == SharedStack || strings.HasPrefix(name, namespacePrefix)
}

// secretVarPrefix starts the names of the stack variables that carry the
// resolved values of secret items; they are sensitive and travel only in
// the values of the request, never in the files of the stack.
const secretVarPrefix = "workbook_secret_"

// Stack is a Rigger stack built from a tree, ready to be sent to the
// servers as files (design §4.1).
type Stack struct {
	// Name is the name of the stack; Namespace and Region those of its
	// rigger block, where the request goes.
	Name      string
	Namespace string
	Region    string
	// Files are the files of the stack by their paths below its directory.
	Files map[string][]byte
	// Values are the values of its variables: the resolved secret items.
	Values map[string]any
	// Sensitive are the resolved secret values, to be redacted from what
	// the servers answer.
	Sensitive []string
	// release is the release of a generated stack; "" for a written one.
	release string
	// stackVars are the sensitive variables of the stack, in order;
	// moduleVars those of them its implicit module takes too.
	stackVars, moduleVars []string
	// plainVars are the variables of the stack and of its implicit module
	// that carry a value resolved here but are not sensitive to the
	// servers: the decrypted values of Consul KV entries, which a kv_entry
	// takes only as plain values (they are stored in the key and in the
	// revisions). They are still redacted from what the deployer shows.
	plainVars []string
	// warnings are what the build found odd, for the warnings of the
	// workbook.
	warnings []string
	// sources are the paths in the workbook of the files of a generated
	// stack's module, by their paths in the stack, for the errors.
	sources map[string]string
}

// SourceOf is the path a file of the stack has in the workbook, else its
// path in the stack below the stack's name.
func (s *Stack) SourceOf(name string) string {
	if p, ok := s.sources[name]; ok {
		return p
	}

	return s.Name + "/" + name
}

// secretFile is a secret manifest of namespaces/<ns>/secrets/ (design §8).
type secretFile struct {
	Items     map[string]string `yaml:"items"`
	Overwrite bool              `yaml:"overwrite"`
}

// Build builds the stacks of a tree for a region, in the order they are
// applied: workbook-shared from shared/, workbook-ns-<ns> from each
// namespaces/<ns>/, and each written stack of stacks/ with the modules of
// modules/ it uses and its values, runValues (the values of the region)
// over its values/default.vars.hcl. The value forms are resolved with r;
// a value the servers generate ("!generate:name") is written as it is. A
// value of the run that no written stack declares is warned about in
// t.Warnings.
func Build(t *Tree, region string, runValues map[string]any, r *values.Resolver) ([]*Stack, error) {
	var (
		stacks []*Stack
		errs   []error
	)

	if len(t.Shared) > 0 || (t.KV != nil && len(t.KV.Entries) > 0) {
		s, err := buildStack(SharedStack, SharedStack, t.Manifest.Tree.Namespace, region, t.Shared, nil, r, t.KV)
		if err != nil {
			errs = append(errs, err)
		} else {
			stacks = append(stacks, s)
		}
	}

	for _, ns := range t.Namespaces {
		if len(ns.Files) == 0 && len(ns.Secrets) == 0 {
			continue
		}

		s, err := buildStack(namespacePrefix+ns.Name, releasePrefix+ns.Name, ns.Name, region, ns.Files, ns.Secrets, r, nil)
		if err != nil {
			errs = append(errs, err)
		} else {
			stacks = append(stacks, s)
		}
	}

	used := map[string]bool{}

	for _, ws := range t.Stacks {
		s, err := buildWritten(t, ws, region, runValues, r, used)
		if err != nil {
			errs = append(errs, err)
		} else {
			stacks = append(stacks, s)
		}
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	for _, s := range stacks {
		t.Warnings = append(t.Warnings, s.warnings...)
	}

	t.Warnings = append(t.Warnings, unusedValues(runValues, used)...)

	return order(stacks, t.Manifest.StackOrder)
}

// order puts the stacks in the order of design §4.1: workbook-shared first, then
// those named in stack_order, in that order, then the other generated
// namespace stacks in name order, then the other written stacks.
func order(stacks []*Stack, stackOrder []string) ([]*Stack, error) {
	byName := map[string]*Stack{}
	for _, s := range stacks {
		byName[s.Name] = s
	}

	var out []*Stack

	if s := byName[SharedStack]; s != nil {
		out = append(out, s)
		delete(byName, SharedStack)
	}

	var errs []error

	for _, name := range stackOrder {
		s := byName[name]
		if s == nil {
			errs = append(errs, fmt.Errorf("stack_order: %s is not a stack of the workbook", name))

			continue
		}

		out = append(out, s)
		delete(byName, name)
	}

	rest := make([]string, 0, len(byName))
	for name := range byName {
		rest = append(rest, name)
	}

	slices.SortFunc(rest, func(a, b string) int {
		// Generated namespace stacks before written ones, then by name.
		ga, gb := strings.HasPrefix(a, namespacePrefix), strings.HasPrefix(b, namespacePrefix)
		switch {
		case ga && !gb:
			return -1
		case gb && !ga:
			return 1
		}

		return strings.Compare(a, b)
	})

	for _, name := range rest {
		out = append(out, byName[name])
	}

	return out, errors.Join(errs...)
}

// MaxReleaseResources is the most resources the servers take in one
// release (Norca structs.MaxReleaseResources); a generated stack is one
// release.
const MaxReleaseResources = 256

// buildStack builds one generated stack: stack.hcl with one module block,
// the implicit module of the plain files below modules/<release>/ (and of
// the Consul KV entries kv, for workbook-shared), and the secret blocks and
// their sensitive variables.
func buildStack(name, release, namespace, region string, files, secrets []File, r *values.Resolver, kv *KV) (*Stack, error) {
	s := &Stack{Name: name, Namespace: namespace, Region: region, Files: map[string][]byte{}, Values: map[string]any{}, release: release}
	moduleDir := "modules/" + release

	byName := map[string]string{}
	s.sources = byName

	var errs []error

	// The servers refuse a release of more resources (Norca
	// structs.MaxReleaseResources): say so before anything is sent.
	objects := len(files)
	if kv != nil {
		objects += len(kv.Entries)
	}

	if objects > MaxReleaseResources {
		errs = append(errs, fmt.Errorf("the stack %s has %d objects, and its release %s can hold at most %d: move some of them into a written stack (stacks/)",
			name, objects, release, MaxReleaseResources))
	}

	for _, f := range files {
		target := moduleDir + "/" + path.Base(f.Path)

		if other, ok := byName[target]; ok {
			errs = append(errs, fmt.Errorf("%s and %s are both the %s %q of the stack %s", other, f.Path, f.Kind, f.Name, name))

			continue
		}

		byName[target] = f.Path

		data := f.Data

		var err error

		switch f.Kind {
		case KindACLAuthMethod:
			data, err = s.authMethodSecret(f, r)
		case KindVolume:
			data, err = s.volumeSecrets(f, r)
		}

		if err != nil {
			errs = append(errs, err)

			continue
		}

		s.Files[target] = data
	}

	if kv != nil {
		if err := s.kvEntries(moduleDir, kv, r, byName); err != nil {
			errs = append(errs, err)
		}
	}

	s.Files[moduleDir+"/metadata.hcl"] = metadataHCL(release)

	// The values the module takes from the stack: the client secrets of
	// its auth methods and the secrets of its CSI volumes, each a
	// sensitive variable of the stack and of the module, and the decrypted
	// values of its Consul KV entries (plain variables).
	moduleValues := slices.Concat(s.moduleVars, s.plainVars)
	if len(moduleValues) > 0 {
		s.Files[moduleDir+"/variables.hcl"] = slices.Concat(sensitiveVariablesHCL(s.moduleVars, true),
			plainVariablesHCL(s.plainVars, len(s.moduleVars) > 0))
	}

	s.Files["stack.hcl"] = stackHCL(name, release, namespace, region, moduleValues)

	if len(secrets) > 0 {
		secretsHCL, err := s.secretBlocks(secrets, r)
		if err != nil {
			errs = append(errs, err)
		} else {
			s.Files["secrets.hcl"] = secretsHCL
		}
	}

	if len(s.stackVars) > 0 || len(s.plainVars) > 0 {
		s.Files["variables.hcl"] = slices.Concat(sensitiveVariablesHCL(s.stackVars, false),
			plainVariablesHCL(s.plainVars, len(s.stackVars) > 0))
	}

	return s, errors.Join(errs...)
}

// sensitiveVar makes a sensitive variable of the stack for a value
// resolved here, so that the value travels only in the values of the
// request, and returns its name.
func (s *Stack) sensitiveVar(v string) string {
	name := fmt.Sprintf("%s%d", secretVarPrefix, len(s.stackVars)+1)
	s.stackVars = append(s.stackVars, name)
	s.Values[name] = v
	s.Sensitive = append(s.Sensitive, v)

	return name
}

// sensitiveVariablesHCL declares the sensitive variables names, as strings
// for a module.
func sensitiveVariablesHCL(names []string, typed bool) []byte {
	f := hclwrite.NewEmptyFile()

	for i, name := range names {
		if i > 0 {
			f.Body().AppendNewline()
		}

		b := f.Body().AppendNewBlock("variable", []string{name}).Body()
		if typed {
			b.SetAttributeTraversal("type", hcl.Traversal{hcl.TraverseRoot{Name: "string"}})
		}

		b.SetAttributeValue("sensitive", cty.True)
	}

	return hclwrite.Format(f.Bytes())
}

// authMethodSecret is an auth method file whose OIDC client secret, when
// it is a value form (an environment variable, a file, an encrypted
// value), is resolved here and handed to the module as a sensitive value,
// never written into the files of the stack (design §8, the client secret
// is write-only). A secret in plain text stays, with a warning: it is in
// the workbook already. The servers can't generate a client secret.
func (s *Stack) authMethodSecret(f File, r *values.Resolver) ([]byte, error) {
	file, diags := hclwrite.ParseConfig(f.Data, f.Path, hcl.InitialPos)
	if diags.HasErrors() {
		return nil, hclerror.First(diags)
	}

	var cfg *hclwrite.Body

	for _, b := range file.Body().Blocks() {
		if b.Type() != "auth_method" {
			continue
		}

		if c := b.Body().FirstMatchingBlock("config", nil); c != nil {
			cfg = c.Body()
		}

		if err := s.authConfigElsewhere(f.Path, r, b.Body()); err != nil {
			return nil, err
		}
	}

	if cfg == nil {
		return f.Data, nil
	}

	changed, err := s.sensitiveAttribute(f.Path, r, cfg, oidcClientSecret, oidcClientSecret, "the client secret of an auth method")
	if err != nil || !changed {
		return f.Data, err
	}

	return file.Bytes(), nil
}

// volumeSecrets is a CSI volume file whose secrets, each a value form,
// are resolved here and handed to the module as sensitive values, as the
// client secret of an auth method (the servers never store them in a
// revision of the release). Its other attributes are sent as they are.
func (s *Stack) volumeSecrets(f File, r *values.Resolver) ([]byte, error) {
	file, diags := hclwrite.ParseConfig(f.Data, f.Path, hcl.InitialPos)
	if diags.HasErrors() {
		return nil, hclerror.First(diags)
	}

	var (
		changed bool
		errs    []error
	)

	for _, vol := range file.Body().Blocks() {
		if vol.Type() != "volume" {
			continue
		}

		if attr := vol.Body().GetAttribute("secrets"); attr != nil {
			errs = append(errs, s.secretsAttribute(f.Path, r, attr))
		}

		for _, b := range vol.Body().Blocks() {
			if b.Type() != "secrets" {
				continue
			}

			// The attributes in order, so that the variables are
			// numbered the same on every run.
			names := slices.Sorted(maps.Keys(b.Body().Attributes()))

			for _, name := range names {
				c, err := s.sensitiveAttribute(f.Path, r, b.Body(), name, "secrets."+name, "the secrets."+name+" of a CSI volume")
				changed = changed || c

				errs = append(errs, err)
			}
		}
	}

	if err := errors.Join(errs...); err != nil || !changed {
		return f.Data, err
	}

	return file.Bytes(), nil
}

// secretsAttribute checks the secrets of a CSI volume written as an object
// attribute (secrets = { ... }), which is sent as it is: a value form in it
// would reach the servers as its own text, so it is refused (the block form
// takes value forms); a text in plain text is taken with a warning.
func (s *Stack) secretsAttribute(path string, r *values.Resolver, attr *hclwrite.Attribute) error {
	expr, diags := hclsyntax.ParseExpression(attr.Expr().BuildTokens(nil).Bytes(), path, hcl.InitialPos)
	if diags.HasErrors() {
		return fmt.Errorf("%s: secrets: %w", path, hclerror.First(diags))
	}

	v, diags := expr.Value(nil)
	if diags.HasErrors() || !v.IsWhollyKnown() || v.IsNull() || !v.Type().IsObjectType() && !v.Type().IsMapType() {
		// Not a literal object: the evaluation of the module decides.
		return nil
	}

	secrets := map[string]cty.Value{}
	for it := v.ElementIterator(); it.Next(); {
		k, e := it.Element()
		secrets[k.AsString()] = e
	}

	for _, name := range slices.Sorted(maps.Keys(secrets)) {
		e := secrets[name]
		if e.IsNull() || e.Type() != cty.String {
			continue
		}

		hint := fmt.Sprintf("write the secrets of a CSI volume as a block (secrets { %s = ... })", name)
		if err := s.unresolvedSecret(path, r, "secrets."+name, e.AsString(), hint); err != nil {
			return err
		}
	}

	return nil
}

// authConfigElsewhere checks the client secret of an auth method written
// where the deployer does not resolve it, as an object attribute (config =
// { ... }) or in a dynamic "config" block: both are sent as they are, so a
// value form would reach the servers as its own text (the ciphertext, or
// "!env:NAME", as the client secret). It is refused; a text in plain text
// is taken with a warning. An expression that is no literal is left to the
// module.
func (s *Stack) authConfigElsewhere(path string, r *values.Resolver, auth *hclwrite.Body) error {
	const hint = "write the config of an auth method as a block (config { " + oidcClientSecret + " = ... })"

	if attr := auth.GetAttribute("config"); attr != nil {
		if v, ok := literalValue(path, attr); ok {
			if e, ok := elementOf(v, oidcClientSecret); ok && !e.IsNull() && e.Type() == cty.String {
				if err := s.unresolvedSecret(path, r, oidcClientSecret, e.AsString(), hint); err != nil {
					return err
				}
			}
		}
	}

	for _, d := range auth.Blocks() {
		if d.Type() != "dynamic" || len(d.Labels()) != 1 || d.Labels()[0] != "config" {
			continue
		}

		content := d.Body().FirstMatchingBlock("content", nil)
		if content == nil {
			continue
		}

		if attr := content.Body().GetAttribute(oidcClientSecret); attr != nil {
			if v, ok := literalValue(path, attr); ok && v.Type() == cty.String {
				if err := s.unresolvedSecret(path, r, oidcClientSecret, v.AsString(), hint); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

// literalValue is the value of an attribute when it is a literal, wholly
// known and not null.
func literalValue(path string, attr *hclwrite.Attribute) (cty.Value, bool) {
	expr, diags := hclsyntax.ParseExpression(attr.Expr().BuildTokens(nil).Bytes(), path, hcl.InitialPos)
	if diags.HasErrors() {
		return cty.NilVal, false
	}

	v, diags := expr.Value(nil)
	if diags.HasErrors() || !v.IsWhollyKnown() || v.IsNull() {
		return cty.NilVal, false
	}

	return v, true
}

// elementOf is the element key of an object or a map value.
func elementOf(v cty.Value, key string) (cty.Value, bool) {
	switch {
	case v.Type().IsObjectType() && v.Type().HasAttribute(key):
		return v.GetAttr(key), true
	case v.Type().IsMapType() && v.HasIndex(cty.StringVal(key)).True():
		return v.Index(cty.StringVal(key)), true
	}

	return cty.NilVal, false
}

// unresolvedSecret checks a secret written where it is sent as it is: a
// value form (or a generated value) is refused with hint, which says where
// to write it to give one; a text in plain text is taken with a warning.
func (s *Stack) unresolvedSecret(path string, r *values.Resolver, label, raw, hint string) error {
	resolved, err := r.Resolve(raw)
	if values.IsGenerated(raw) || err != nil || resolved != raw {
		return fmt.Errorf("%s: %s: %s to give a value form", path, label, hint)
	}

	s.warnings = append(s.warnings, fmt.Sprintf("%s: the %s is in plain text in the workbook; give it as \"!env:NAME\", \"@file\" or an encrypted value", path, label))

	return nil
}

// sensitiveAttribute resolves the attribute name of body, called label in
// messages, when it is a value form: its value becomes a sensitive
// variable of the stack and of the module, and the attribute refers to it
// (changed is then true). A text in plain text stays, with a warning; an
// expression that is no literal text is left to the module; a generated
// value is refused, as the servers can't generate what.
func (s *Stack) sensitiveAttribute(path string, r *values.Resolver, body *hclwrite.Body, name, label, what string) (bool, error) {
	attr := body.GetAttribute(name)
	if attr == nil {
		return false, nil
	}

	expr, diags := hclsyntax.ParseExpression(attr.Expr().BuildTokens(nil).Bytes(), path, hcl.InitialPos)
	if diags.HasErrors() {
		return false, fmt.Errorf("%s: %s: %w", path, label, hclerror.First(diags))
	}

	v, diags := expr.Value(nil)
	if diags.HasErrors() || !v.IsKnown() || v.IsNull() || v.Type() != cty.String {
		// Not a literal text: the evaluation of the module decides.
		return false, nil
	}

	raw := v.AsString()
	if values.IsGenerated(raw) {
		return false, fmt.Errorf("%s: %s: the servers can't generate %s", path, label, what)
	}

	resolved, err := r.Resolve(raw)
	if err != nil {
		return false, fmt.Errorf("%s: %s: %w", path, label, err)
	}

	if resolved == raw {
		s.warnings = append(s.warnings, fmt.Sprintf("%s: the %s is in plain text in the workbook; give it as \"!env:NAME\", \"@file\" or an encrypted value", path, label))

		return false, nil
	}

	varName := s.sensitiveVar(resolved)
	s.moduleVars = append(s.moduleVars, varName)
	body.SetAttributeRaw(name, hclwrite.TokensForTraversal(hcl.Traversal{hcl.TraverseRoot{Name: "var"}, hcl.TraverseAttr{Name: varName}}))

	return true, nil
}

// oidcClientSecret is the attribute of the client secret in the config
// block of an auth method file.
const oidcClientSecret = "oidc_client_secret" //nolint:gosec // G101: the name of an attribute, no credential

// stackHCL is the stack.hcl of a generated stack; moduleValues are the
// sensitive variables of the stack its module takes under the same names.
func stackHCL(name, release, namespace, region string, moduleValues []string) []byte {
	f := hclwrite.NewEmptyFile()
	body := f.Body()

	rig := body.AppendNewBlock("rigger", nil).Body()
	rig.SetAttributeValue("name", cty.StringVal(name))
	rig.SetAttributeValue("namespace", cty.StringVal(namespace))
	rig.SetAttributeValue("region", cty.StringVal(region))

	body.AppendNewline()

	mod := body.AppendNewBlock("module", []string{release}).Body()
	mod.SetAttributeValue("source", cty.StringVal("./modules/"+release))

	if len(moduleValues) > 0 {
		items := make([]hclwrite.ObjectAttrTokens, 0, len(moduleValues))
		for _, v := range moduleValues {
			items = append(items, hclwrite.ObjectAttrTokens{
				Name:  hclwrite.TokensForIdentifier(v),
				Value: hclwrite.TokensForTraversal(hcl.Traversal{hcl.TraverseRoot{Name: "var"}, hcl.TraverseAttr{Name: v}}),
			})
		}

		mod.AppendNewline()
		mod.SetAttributeRaw("values", hclwrite.TokensForObject(items))
	}

	return hclwrite.Format(f.Bytes())
}

// emptyStackHCL is the stack.hcl of a generated stack whose directory is
// gone: the rigger block alone.
func emptyStackHCL(name, namespace, region string) []byte {
	f := hclwrite.NewEmptyFile()

	rig := f.Body().AppendNewBlock("rigger", nil).Body()
	rig.SetAttributeValue("name", cty.StringVal(name))
	rig.SetAttributeValue("namespace", cty.StringVal(namespace))
	rig.SetAttributeValue("region", cty.StringVal(region))

	return hclwrite.Format(f.Bytes())
}

// metadataHCL is the metadata.hcl of the implicit module of a generated
// stack: a module of the stack's own needs no version (design §13.4).
func metadataHCL(release string) []byte {
	f := hclwrite.NewEmptyFile()
	f.Body().AppendNewBlock("module", nil).Body().SetAttributeValue("name", cty.StringVal(release))

	return hclwrite.Format(f.Bytes())
}

// secretBlocks is secrets.hcl of the secrets of a namespace: a secret block
// per manifest, and a sensitive variable of the stack for each item whose
// value is resolved here, so that the value travels only in the values of
// the request (design §13.4, row 2).
func (s *Stack) secretBlocks(secrets []File, r *values.Resolver) ([]byte, error) {
	sf := hclwrite.NewEmptyFile()

	var errs []error

	for _, f := range secrets {
		var m secretFile
		if err := config.DecodeInto(f.Data, config.FormatHCL, &m); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", f.Path, err))

			continue
		}

		if len(m.Items) == 0 {
			errs = append(errs, fmt.Errorf("%s: a secret has items", f.Path))

			continue
		}

		var items []hclwrite.ObjectAttrTokens

		add := func(key string, value hclwrite.Tokens) {
			items = append(items, hclwrite.ObjectAttrTokens{Name: hclwrite.TokensForValue(cty.StringVal(key)), Value: value})
		}

		for _, key := range slices.Sorted(maps.Keys(m.Items)) {
			raw := m.Items[key]

			if values.IsGenerated(raw) {
				add(key, hclwrite.TokensForValue(cty.StringVal(raw)))

				continue
			}

			v, err := r.Resolve(raw)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: item %s: %w", f.Path, key, err))

				continue
			}

			if v == raw {
				// Plain text: it is in the tree already.
				add(key, hclwrite.TokensForValue(cty.StringVal(v)))

				continue
			}

			varName := s.sensitiveVar(v)
			add(key, hclwrite.TokensForTraversal(hcl.Traversal{hcl.TraverseRoot{Name: "var"}, hcl.TraverseAttr{Name: varName}}))
		}

		block := sf.Body().AppendNewBlock("secret", []string{f.Name}).Body()
		block.SetAttributeRaw("items", hclwrite.TokensForObject(items))

		if m.Overwrite {
			block.SetAttributeValue("overwrite", cty.True)
		}

		sf.Body().AppendNewline()
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	return hclwrite.Format(sf.Bytes()), nil
}
