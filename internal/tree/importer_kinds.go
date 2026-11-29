// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"
)

// resourceLabel is a name as the label of a resource file of Rigger: lower
// case letters, digits, "-" and "_", starting with a letter or a digit, at
// most 63. The file of the resource has the same name.
var resourceLabelUnsafe = regexp.MustCompile(`[^a-z0-9_-]+`)

func resourceLabel(name string) string {
	s := strings.Trim(resourceLabelUnsafe.ReplaceAllString(strings.ToLower(name), "-"), "-_")
	if len(s) > 63 {
		s = strings.TrimRight(s[:63], "-_")
	}

	return s
}

// reservedGroup reports a group of object kinds that belong to Norca and
// its operators (norca.io, *.norca.io): their kinds and objects are made by
// the servers, never written in a tree.
func reservedGroup(group string) bool {
	return group == "norca.io" || strings.HasSuffix(group, ".norca.io")
}

func (im *Importer) admissionPolicies(ctx context.Context, out *Imported, owned map[string]bool) error {
	var list []map[string]any
	if err := getJSON(ctx, im.Client, "/v1/admission-policies?"+im.query(), &list); err != nil {
		return err
	}

	for _, p := range list {
		name, _ := p["Name"].(string)
		label := resourceLabel(name)

		switch {
		case owned[KindAdmissionPolicy+"//"+name]:
			out.skip("admission-policy %s: a release owns it", name)

			continue
		case label != name:
			out.skip("admission-policy %s: the name is no name of a resource file (lower case letters, digits, - and _): write it by hand", name)

			continue
		}

		data, err := renderObject("admission", name, p)
		if err != nil {
			return err
		}

		out.Files["global/admission-policies/"+name+".admission.hcl"] = data
	}

	return nil
}

func (im *Importer) objectKinds(ctx context.Context, out *Imported, owned map[string]bool) error {
	var list []map[string]any
	if err := getJSON(ctx, im.Client, "/v1/object-kinds?"+im.query(), &list); err != nil {
		return err
	}

	for _, k := range list {
		group, _ := k["Group"].(string)
		kind, _ := k["Kind"].(string)
		ref := group + "/" + kind

		switch {
		case reservedGroup(group):
			continue // a kind of Norca or of its operators
		case owned[KindObjectKind+"//"+ref] || owned[KindObjectKind+"//"+resourceLabel(kind+"-"+group)]:
			out.skip("object-kind %s: a release owns it", ref)

			continue
		}

		if hooks, _ := k["Webhooks"].([]any); len(hooks) > 0 {
			out.skip("object-kind %s: it has webhooks (their URLs and certificates): write it by hand", ref)

			continue
		}

		label := resourceLabel(kind + "-" + group)

		data, err := renderObjectKind(label, k)
		if err != nil {
			return err
		}

		out.Files["global/object-kinds/"+label+".kind.hcl"] = data
	}

	return nil
}

func (im *Importer) customObjects(ctx context.Context, out *Imported, owned map[string]bool) error {
	var kinds []struct {
		Group, Kind string
		Namespaced  bool
	}
	if err := getJSON(ctx, im.Client, "/v1/object-kinds?"+im.query(), &kinds); err != nil {
		return err
	}

	for _, k := range kinds {
		if reservedGroup(k.Group) {
			continue
		}

		ref := k.Group + "/" + k.Kind

		var list []map[string]any
		path := "/v1/objects/" + url.PathEscape(k.Group) + "/" + url.PathEscape(k.Kind) + "?" + im.query("namespace", "*")
		if err := getJSON(ctx, im.Client, path, &list); err != nil {
			return err
		}

		for _, obj := range list {
			name, _ := obj["Name"].(string)
			ns, _ := obj["Namespace"].(string)
			managedBy, _ := obj["ManagedBy"].(string)
			owners, _ := obj["Owners"].([]any)
			label := resourceLabel(name)

			switch {
			case owned[KindCustomObject+"/"+ns+"/"+name] || owned[KindCustomObject+"/"+ns+"/"+ref+"/"+name]:
				out.skip("object %s %s/%s: a release owns it", ref, ns, name)

				continue
			case managedBy != "" || len(owners) > 0:
				out.skip("object %s %s/%s: a controller manages it (managed by %q, %d owners)", ref, ns, name, managedBy, len(owners))

				continue
			case !k.Namespaced || !namespaceName.MatchString(ns):
				out.skip("object %s %s: the objects of a cluster kind have no namespace directory: write it by hand", ref, name)

				continue
			case label != name:
				out.skip("object %s %s/%s: the name is no name of a resource file (lower case letters, digits, - and _): write it by hand", ref, ns, name)

				continue
			}

			data, err := renderCustomObject(name, ref, obj)
			if err != nil {
				return err
			}

			out.Files["namespaces/"+ns+"/objects/"+name+".object.hcl"] = data
		}
	}

	return nil
}

// externalRegistration is an external service as the servers list it.
type externalRegistration struct {
	ServiceName, Namespace, Datacenter, Address string
	Port                                        int
	Tags                                        []string
	Meta                                        map[string]string
	External                                    *struct {
		Kind, LocalID           string
		CheckedBy               map[string]any
		Checks                  []map[string]any
		DeregisterCriticalAfter int64
	}
}

func (im *Importer) externalServices(ctx context.Context, out *Imported, owned map[string]bool) error {
	var list []externalRegistration
	if err := getJSON(ctx, im.Client, "/v1/services/external?"+im.query("namespace", "*"), &list); err != nil {
		return err
	}

	for _, reg := range list {
		name, ns, ext := reg.ServiceName, reg.Namespace, reg.External
		label := resourceLabel(name)

		switch {
		case ext == nil:
			continue
		case owned[KindExternalService+"/"+ns+"/"+name]:
			out.skip("external-service %s/%s: a release owns it", ns, name)

			continue
		case ext.Kind == "alias":
			out.skip("external-service %s/%s: an alias, whose target the list does not show: write it by hand", ns, name)

			continue
		case !namespaceName.MatchString(ns):
			out.skip("external-service %s/%s: the namespace is no name of a namespace directory", ns, name)

			continue
		case label != name:
			out.skip("external-service %s/%s: the name is no name of a resource file (lower case letters, digits, - and _): write it by hand", ns, name)

			continue
		}

		service := map[string]any{
			"Name": name, "Kind": ext.Kind, "Address": reg.Address, "Datacenter": reg.Datacenter,
			"Tags": reg.Tags, "Meta": reg.Meta, "CheckedBy": ext.CheckedBy,
		}
		if reg.Port != 0 {
			service["Port"] = reg.Port
		}
		if ext.LocalID != "" && ext.LocalID != name {
			service["ID"] = ext.LocalID
		}
		if len(ext.Checks) > 0 {
			checks := make([]any, len(ext.Checks))
			for i, c := range ext.Checks {
				checks[i] = c
			}
			service["Checks"] = checks
		}
		if ext.DeregisterCriticalAfter != 0 {
			service["DeregisterCriticalAfter"] = ext.DeregisterCriticalAfter
		}
		for k, v := range service {
			if empty(v) || isNilMap(v) {
				delete(service, k)
			}
		}

		data, err := renderObject("external", name, map[string]any{"Service": service})
		if err != nil {
			return err
		}

		out.Files["namespaces/"+ns+"/services/"+name+".external.hcl"] = data
	}

	return nil
}

// isNilMap reports a typed nil or empty map or slice that empty does not
// know (it knows the decoded JSON types).
func isNilMap(v any) bool {
	switch t := v.(type) {
	case map[string]string:
		return len(t) == 0
	case []string:
		return len(t) == 0
	}

	return false
}

// renderObjectKind writes an object kind in the form Norca reads it in a
// module: kind "<label>" { name = "<Kind>", group = ..., schema = ..., and
// the blocks of its rules, columns, scale, migration and limits }.
func renderObjectKind(label string, k map[string]any) ([]byte, error) {
	f := hclwrite.NewEmptyFile()
	body := f.Body().AppendNewBlock("kind", []string{label}).Body()

	str := func(key string) string { s, _ := k[key].(string); return s }
	body.SetAttributeValue("name", cty.StringVal(str("Kind")))
	body.SetAttributeValue("group", cty.StringVal(str("Group")))
	if d := str("Description"); d != "" {
		body.SetAttributeValue("description", cty.StringVal(d))
	}
	namespaced, _ := k["Namespaced"].(bool)
	body.SetAttributeValue("namespaced", cty.BoolVal(namespaced))
	if r, _ := k["Replicated"].(bool); r {
		body.SetAttributeValue("replicated", cty.True)
	}
	body.SetAttributeValue("schema", cty.StringVal(str("Schema")))

	setAttrs := func(b *hclwrite.Body, m map[string]any) error {
		for _, key := range slices.Sorted(maps.Keys(m)) {
			if empty(m[key]) {
				continue
			}
			v, err := ctyOf(m[key])
			if err != nil {
				return err
			}
			b.SetAttributeValue(snakeCase(key), v)
		}

		return nil
	}

	rules, _ := k["Rules"].([]any)
	for _, r := range rules {
		m, _ := r.(map[string]any)
		if err := setAttrs(body.AppendNewBlock("rule", nil).Body(), m); err != nil {
			return nil, err
		}
	}

	if cols, _ := k["Columns"].([]any); len(cols) > 0 {
		cb := body.AppendNewBlock("columns", nil).Body()
		for _, c := range cols {
			m, _ := c.(map[string]any)
			name, _ := m["Name"].(string)
			path, _ := m["Path"].(string)
			cb.AppendNewBlock("column", []string{name}).Body().SetAttributeValue("path", cty.StringVal(path))
		}
	}

	for _, block := range []struct{ field, name string }{{"Scale", "scale"}, {"Migration", "migration"}, {"Limits", "limits"}} {
		if m, _ := k[block.field].(map[string]any); len(m) > 0 {
			if err := setAttrs(body.AppendNewBlock(block.name, nil).Body(), m); err != nil {
				return nil, fmt.Errorf("object-kind %s: %s: %w", label, block.name, err)
			}
		}
	}

	return hclwrite.Format(f.Bytes()), nil
}

// renderCustomObject writes an object in the form Norca reads it in a
// module: object "<name>" { kind = "<group>/<Kind>", labels, spec }.
func renderCustomObject(name, ref string, obj map[string]any) ([]byte, error) {
	f := hclwrite.NewEmptyFile()
	body := f.Body().AppendNewBlock("object", []string{name}).Body()
	body.SetAttributeValue("kind", cty.StringVal(ref))

	for _, field := range []struct{ key, attr string }{{"Labels", "labels"}, {"Spec", "spec"}} {
		if empty(obj[field.key]) {
			continue
		}
		v, err := ctyOf(obj[field.key])
		if err != nil {
			return nil, fmt.Errorf("object %s: %s: %w", name, field.attr, err)
		}
		body.SetAttributeValue(field.attr, v)
	}

	return hclwrite.Format(f.Bytes()), nil
}
