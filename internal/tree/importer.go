// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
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
	"unicode"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// importKinds are the kinds tree import writes by default; Variables only
// when asked for (their values would go into the tree in plain text), and
// the scheduler and autopilot configuration too (a file of them makes the
// workbook own every field it writes, which an import can't choose), and
// the keys of the Consul KV (an application may keep run-time state in
// them, and an imported key becomes the workbook's).
var importKinds = []string{KindNamespace, KindQuota, KindNodePool, KindACLPolicy, KindACLRole, KindACLAuthMethod,
	KindACLBindingRule, KindAdminNetworkPolicy, KindNetworkPolicy, KindServiceIntention, KindAdmissionPolicy,
	KindObjectKind, KindVolume, KindExternalService, KindCustomObject, KindJob}

// Importer reads the live objects of a region and writes them as the plain
// files of a tree (design §3, §12 T3-3), so that an existing platform can
// be taken over by the tree's releases.
type Importer struct {
	Client gitops.APIClient
	Region string
	// Kinds are the kinds to import; nil is the default set.
	Kinds map[string]bool
	// KVNamespace, KVPath and KVBackend name the key space of the
	// built-in Consul KV that --kind kv-entry imports (defaults: default,
	// consul/kv, auto).
	KVNamespace, KVPath, KVBackend string
}

// Imported is what an import wrote and what it left out, and why.
type Imported struct {
	// Files are the files by their paths below the root of the tree.
	Files map[string][]byte
	// Skipped are the objects that were not written, with the reason.
	Skipped []string
	// Warnings are what the person must know about what was written.
	Warnings []string
}

// refused is an answer of the servers that refuses a request: 4xx.
var refused = regexp.MustCompile(`^HTTP 4[0-9][0-9]: `)

// skippedNames are objects of the cluster that a tree never writes.
var skippedNames = map[string]bool{"namespace/default": true}

// Import reads the cluster. An object a release owns is left out: it is of
// its stack, and the servers would refuse to take it over.
func (im *Importer) Import(ctx context.Context) (*Imported, error) {
	out := &Imported{Files: map[string][]byte{}}

	kinds := im.Kinds
	if kinds == nil {
		kinds = map[string]bool{}
		for _, k := range importKinds {
			kinds[k] = true
		}
	}

	owned, err := im.owned(ctx)
	if err != nil {
		return nil, err
	}

	steps := []struct {
		kind string
		run  func(context.Context, *Imported, map[string]bool) error
	}{
		{KindSchedulerConfig, im.schedulerConfig},
		{KindAutopilotConfig, im.autopilotConfig},
		{KindNamespace, im.namespaces},
		{KindQuota, im.quotas},
		{KindNodePool, im.nodePools},
		{KindACLPolicy, im.policies},
		{KindACLRole, im.roles},
		{KindACLAuthMethod, im.authMethods},
		{KindACLBindingRule, im.bindingRules},
		{KindAdminNetworkPolicy, im.adminNetworkPolicies},
		{KindNetworkPolicy, im.networkPolicies},
		{KindServiceIntention, im.intentions},
		{KindAdmissionPolicy, im.admissionPolicies},
		{KindObjectKind, im.objectKinds},
		{KindVariable, im.variables},
		{KindKVEntry, im.kvEntries},
		{KindVolume, im.volumes},
		{KindExternalService, im.externalServices},
		{KindCustomObject, im.customObjects},
		{KindJob, im.jobs},
	}

	for _, step := range steps {
		if !kinds[step.kind] {
			continue
		}

		if err := step.run(ctx, out, owned); err != nil {
			// A kind the servers refuse to list (ACLs off, a kind of a
			// newer version) is left out; anything else stops the import.
			if refused.MatchString(err.Error()) {
				out.skip("the %s objects: the servers answer %v", step.kind, err)

				continue
			}

			return out, fmt.Errorf("importing the %s objects: %w", step.kind, err)
		}
	}

	if kinds[KindVariable] {
		out.Warnings = append(out.Warnings, "the items of the Variables are written in plain text: move the secret ones into secrets/ of their namespace before you commit the workbook")
	}

	return out, nil
}

// query is a query of the region with more values.
func (im *Importer) query(kv ...string) string {
	q := url.Values{}
	if im.Region != "" {
		q.Set("region", im.Region)
	}

	for i := 0; i+1 < len(kv); i += 2 {
		q.Set(kv[i], kv[i+1])
	}

	return q.Encode()
}

// owned is the set of the objects releases own, as type/namespace/name.
func (im *Importer) owned(ctx context.Context) (map[string]bool, error) {
	var releases []struct {
		Status struct {
			Resources []struct {
				Type      string `json:"type"`
				Namespace string `json:"namespace"`
				Name      string `json:"name"`
			} `json:"resources"`
		}
	}

	if err := getJSON(ctx, im.Client, "/v1/releases?"+im.query("namespace", "*"), &releases); err != nil {
		return nil, fmt.Errorf("the releases: %w", err)
	}

	out := map[string]bool{}

	for _, rel := range releases {
		for _, r := range rel.Status.Resources {
			out[resourceKind(r.Type)+"/"+r.Namespace+"/"+r.Name] = true
			out[resourceKind(r.Type)+"//"+r.Name] = true
		}
	}

	return out, nil
}

// skip records an object that is not written.
func (out *Imported) skip(format string, args ...any) {
	out.Skipped = append(out.Skipped, fmt.Sprintf(format, args...))
}

func (im *Importer) namespaces(ctx context.Context, out *Imported, owned map[string]bool) error {
	var list []map[string]any
	if err := getJSON(ctx, im.Client, "/v1/namespaces?"+im.query(), &list); err != nil {
		return err
	}

	labels := usedLabels{}

	for _, ns := range list {
		name, _ := ns["Name"].(string)

		switch {
		case skippedNames["namespace/"+name]:
			continue
		case name == config.SystemNamespace:
			// norca-deployer apply creates it for the operator modules,
			// which expect it: a workbook that owns it could delete it.
			out.skip("namespace %s: norca-deployer apply creates it for the operator modules", name)

			continue
		case owned[KindNamespace+"//"+name]:
			out.skip("namespace %s: a release owns it", name)

			continue
		}

		label := labels.label(name)
		if label == "" {
			out.skip("namespace %s: its name makes no name of a file", name)

			continue
		}

		data, err := renderObject("namespace", label, ns)
		if err != nil {
			return err
		}

		out.Files["cluster/namespaces/"+label+".namespace.hcl"] = data
	}

	return nil
}

func (im *Importer) quotas(ctx context.Context, out *Imported, owned map[string]bool) error {
	var list []*apiQuota
	if err := getJSON(ctx, im.Client, "/v1/quotas?"+im.query(), &list); err != nil {
		return err
	}

	for _, q := range list {
		if owned[KindQuota+"//"+q.Name] {
			out.skip("quota %s: a release owns it", q.Name)

			continue
		}

		// A quota is named by the label of its text, which is the name of
		// its file.
		if !objectName.MatchString(q.Name) {
			out.skip("quota %s: its name is no name of a file of Rigger (lower case letters, digits, - and _, at most 63), which names the quota: write it by hand", q.Name)

			continue
		}

		data, err := renderQuota(q)
		if err != nil {
			out.skip("quota %s: %v: write it by hand", q.Name, err)

			continue
		}

		out.Files["cluster/quotas/"+q.Name+".quota.hcl"] = data
	}

	return nil
}

func (im *Importer) policies(ctx context.Context, out *Imported, owned map[string]bool) error {
	var list []struct{ Name string }
	if err := getJSON(ctx, im.Client, "/v1/acl/policies?"+im.query(), &list); err != nil {
		return err
	}

	labels := usedLabels{}

	for _, stub := range list {
		if owned[KindACLPolicy+"//"+stub.Name] {
			out.skip("acl-policy %s: a release owns it", stub.Name)

			continue
		}

		var p map[string]any
		if err := getJSON(ctx, im.Client, "/v1/acl/policy/"+url.PathEscape(stub.Name)+"?"+im.query(), &p); err != nil {
			return err
		}

		// RulesJSON is made from Rules when a policy is read.
		delete(p, "RulesJSON")

		// The rules as a heredoc, which a review reads line by line,
		// when one keeps them byte for byte.
		var raw map[string]hclwrite.Tokens
		if rules, _ := p["Rules"].(string); rules != "" {
			if toks, ok := heredocTokens(rules); ok {
				raw = map[string]hclwrite.Tokens{"Rules": toks}
			}
		}

		label := labels.label(stub.Name)
		if label == "" {
			out.skip("acl-policy %s: its name makes no name of a file", stub.Name)

			continue
		}

		data, err := renderObjectWith("policy", label, p, raw)
		if err != nil {
			return err
		}

		out.Files["cluster/acl/policies/"+label+".acl.hcl"] = data
	}

	return nil
}

func (im *Importer) variables(ctx context.Context, out *Imported, owned map[string]bool) error {
	var list []struct{ Namespace, Path string }
	if err := getJSON(ctx, im.Client, "/v1/vars?"+im.query("namespace", "*"), &list); err != nil {
		return err
	}

	// Two paths of one file name (app/db, app-db) each get a hash of
	// their path in it, so that neither is lost.
	names := map[string]int{}
	for _, stub := range list {
		names[stub.Namespace+"/"+resourceLabel(stub.Path)]++
	}

	for _, stub := range list {
		if owned[KindVariable+"/"+stub.Namespace+"/"+stub.Path] {
			out.skip("variable %s/%s: a release owns it", stub.Namespace, stub.Path)

			continue
		}

		if strings.HasPrefix(stub.Path, "gitops/") {
			out.skip("variable %s/%s: the state of a GitOps binding, which the deployer writes", stub.Namespace, stub.Path)

			continue
		}

		if !namespaceName.MatchString(stub.Namespace) {
			out.skip("variable %s/%s: the namespace is no name of a namespace directory", stub.Namespace, stub.Path)

			continue
		}

		var v struct{ Items map[string]string }
		if err := getJSON(ctx, im.Client, "/v1/var/"+escapePath(stub.Path)+"?"+im.query("namespace", stub.Namespace), &v); err != nil {
			return err
		}

		items := map[string]any{}
		for k, val := range v.Items {
			items[k] = val
		}

		name := resourceLabel(stub.Path)
		if names[stub.Namespace+"/"+name] > 1 || name == "" {
			sum := sha256.Sum256([]byte(stub.Path))
			name = strings.TrimLeft(strings.TrimRight(name[:min(len(name), 54)], "-_")+"-"+hex.EncodeToString(sum[:4]), "-")
		}

		data, err := renderObject("variable", name, map[string]any{"Path": stub.Path, "Items": items})
		if err != nil {
			return err
		}

		out.Files["namespaces/"+stub.Namespace+"/variables/"+name+".var.hcl"] = data
	}

	return nil
}

func (im *Importer) jobs(ctx context.Context, out *Imported, owned map[string]bool) error {
	var list []struct {
		ID, Namespace, ParentID string
		Version                 uint64
	}
	if err := getJSON(ctx, im.Client, "/v1/jobs?"+im.query("namespace", "*"), &list); err != nil {
		return err
	}

	for _, j := range list {
		switch {
		case j.ParentID != "":
			continue // a launch of a periodic or a dispatched job
		case owned[KindJob+"/"+j.Namespace+"/"+j.ID]:
			out.skip("job %s/%s: a release owns it", j.Namespace, j.ID)

			continue
		case !namespaceName.MatchString(j.Namespace):
			out.skip("job %s/%s: the namespace is no name of a namespace directory", j.Namespace, j.ID)

			continue
		case !objectName.MatchString(j.ID):
			// The job is named by its source, whose label is the name of
			// its file.
			out.skip("job %s/%s: its name is no name of a file of Rigger (lower case letters, digits, - and _, at most 63), which names the job: write it by hand", j.Namespace, j.ID)

			continue
		}

		var sub struct {
			Source, Format string
			VariableFlags  map[string]string
			Variables      string
		}

		path := "/v1/job/" + url.PathEscape(j.ID) + "/submission?" + im.query("namespace", j.Namespace, "version", strconv.FormatUint(j.Version, 10))
		if err := getJSON(ctx, im.Client, path, &sub); err != nil || sub.Source == "" || sub.Format != "hcl2" {
			out.skip("job %s/%s: the servers keep no HCL source of it (submitted as JSON or through the API, or installed by a release of Rigger, which keeps none): write its file by hand", j.Namespace, j.ID)

			continue
		}

		// The source of a job submitted with values of its variables is
		// not the job: without them it is another job, or none. The values
		// are not written (they may be secrets), only the names of -var.
		if given := submittedValues(sub.VariableFlags, sub.Variables); given != "" {
			out.skip("job %s/%s: it was submitted with values of its variables (%s), which a job file of the workbook does not take: write its file by hand with the values in it", j.Namespace, j.ID, given)

			continue
		}

		out.Files["namespaces/"+j.Namespace+"/jobs/"+j.ID+".norca.hcl"] = []byte(sub.Source)
	}

	return nil
}

// submittedValues says which values of its variables a job was submitted
// with: the names of -var, a var file; "" for none.
func submittedValues(flags map[string]string, file string) string {
	var given []string
	if len(flags) > 0 {
		given = append(given, "-var "+strings.Join(slices.Sorted(maps.Keys(flags)), ", -var "))
	}

	if strings.TrimSpace(file) != "" {
		given = append(given, "a var file")
	}

	return strings.Join(given, " and ")
}

// escapePath escapes each segment of a slash-separated path for a URL:
// a ?, # or % of a Variable path is part of it, not of the URL.
func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}

	return strings.Join(parts, "/")
}

// leftOut are the fields of the API objects that are state, not desired
// content: indexes, hashes, times, the name (the label of the block).
var leftOut = map[string]bool{
	"Name": true, "ID": true, "CreateIndex": true, "ModifyIndex": true, "Hash": true,
	"CreateTime": true, "ModifyTime": true, "JobModifyIndex": true,
}

// heredocTokens are text as an indented heredoc (<<-EOT) of an attribute
// of a top-level block: every line indented by four spaces, which the
// heredoc strips again; a blank line stays empty, since HCL keeps the
// spaces of a line that has nothing else. ok is false for a text a heredoc
// would not give back byte for byte: one without a final newline, with a
// carriage return or a template sequence, or with a line that ends it.
func heredocTokens(text string) (hclwrite.Tokens, bool) {
	if !strings.HasSuffix(text, "\n") || strings.Contains(text, "\r") || strings.Contains(text, "${") || strings.Contains(text, "%{") {
		return nil, false
	}

	var b strings.Builder

	for line := range strings.SplitAfterSeq(text, "\n") {
		if line == "" {
			continue
		}

		if strings.TrimSpace(line) == "EOT" {
			return nil, false
		}

		if line != "\n" {
			b.WriteString("    ")
		}

		b.WriteString(line)
	}

	// <<- strips the indent the lines have in common and keeps that of a
	// line of white space only: a text whose lines are all indented, or
	// that has such a line, does not come back as it was. The heredoc is
	// read back, and is none unless it gives the text.
	if !heredocGivesBack(b.String(), text) {
		return nil, false
	}

	return hclwrite.Tokens{
		{Type: hclsyntax.TokenOHeredoc, Bytes: []byte("<<-EOT\n")},
		{Type: hclsyntax.TokenStringLit, Bytes: []byte(b.String())},
		{Type: hclsyntax.TokenCHeredoc, Bytes: []byte("  EOT")},
	}, true
}

// renderObject writes an API object as a block of the tree: its non-empty
// fields as attributes, named in snake_case as Rigger maps them onto the
// fields of the API types.
func renderObject(block, name string, obj map[string]any) ([]byte, error) {
	return renderObjectWith(block, name, obj, nil)
}

// renderObjectWith is renderObject with the fields of raw written as
// those tokens, in their place among the others.
func renderObjectWith(block, name string, obj map[string]any, raw map[string]hclwrite.Tokens) ([]byte, error) {
	f := hclwrite.NewEmptyFile()
	body := f.Body().AppendNewBlock(block, []string{name}).Body()

	// A name that is no label keeps itself in a name attribute, as the
	// roles do.
	if n, _ := obj["Name"].(string); n != "" && n != name {
		setString(body, "name", n)
	}

	for _, k := range slices.Sorted(maps.Keys(obj)) {
		if leftOut[k] || empty(obj[k]) {
			continue
		}

		if toks, ok := raw[k]; ok {
			body.SetAttributeRaw(snakeCase(k), toks)

			continue
		}

		v, err := ctyOf(cleanAPI(k, obj[k]))
		if err != nil {
			return nil, fmt.Errorf("%s %s: %s: %w", block, name, k, err)
		}

		body.SetAttributeValue(snakeCase(k), v)
	}

	return hclwrite.Format(f.Bytes()), nil
}

// nestedState are the fields of nested API objects that the servers write
// (the hash of a quota limit, indexes, times); a nested Name is content.
var nestedState = map[string]bool{"Hash": true, "CreateIndex": true, "ModifyIndex": true, "CreateTime": true, "ModifyTime": true}

// userData are the fields whose values are the user's own maps (labels,
// metadata, the spec of an object): their keys are kept as they are.
var userData = map[string]bool{"Meta": true, "Labels": true, "Spec": true}

// cleanAPI is a value of an API object for a file: the keys of its nested
// objects in snake_case, as Rigger maps them onto the fields of the API
// types, and their empty values left out; the user's maps as they are.
func cleanAPI(field string, v any) any {
	if userData[field] {
		return v
	}

	switch t := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, e := range t {
			if !empty(e) && !nestedState[k] {
				out[snakeCase(k)] = cleanAPI(k, e)
			}
		}

		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = cleanAPI(field, e)
		}

		return out
	}

	return v
}

// empty reports a value that is its zero: left out of a file.
func empty(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return t == ""
	case bool:
		return !t
	case float64:
		return t == 0
	case []any:
		return len(t) == 0
	case map[string]any:
		return len(t) == 0
	}

	return false
}

// ctyOf is the cty value of a decoded JSON value.
func ctyOf(v any) (cty.Value, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return cty.NilVal, err
	}

	t, err := ctyjson.ImpliedType(data)
	if err != nil {
		return cty.NilVal, err
	}

	return ctyjson.Unmarshal(data, t)
}

// snakeCase is a Go field name in snake_case: NodePoolConfiguration is
// node_pool_configuration, JobACL job_acl.
func snakeCase(s string) string {
	var b strings.Builder

	runes := []rune(s)

	for i, r := range runes {
		if unicode.IsUpper(r) && i > 0 {
			prevLower := unicode.IsLower(runes[i-1])
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])

			if prevLower || (nextLower && unicode.IsUpper(runes[i-1])) {
				b.WriteByte('_')
			}
		}

		b.WriteRune(unicode.ToLower(r))
	}

	return b.String()
}

// heredocGivesBack reports whether the indented heredoc of body, as
// heredocTokens writes it into a top-level block, reads back as text.
func heredocGivesBack(body, text string) bool {
	file, diags := hclsyntax.ParseConfig([]byte("b {\n  x = <<-EOT\n"+body+"  EOT\n}\n"), "heredoc", hcl.InitialPos)
	if diags.HasErrors() {
		return false
	}

	root, ok := file.Body.(*hclsyntax.Body)
	if !ok || len(root.Blocks) != 1 || root.Blocks[0].Body.Attributes["x"] == nil {
		return false
	}

	v, diags := root.Blocks[0].Body.Attributes["x"].Expr.Value(nil)

	return !diags.HasErrors() && v.Type() == cty.String && v.AsString() == text
}
