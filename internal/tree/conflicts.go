// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// PlanConflicts are the objects a node plan and a tree both claim (design
// §3): an ACL policy of security.acl.policies, a secret or Variable of
// secrets.bootstrap, a namespace or node pool apply creates, a stack of the
// rigger section. Two tools must never
// fight over one object, so each is an error of validate. The stacks of the
// plan's GitOps bindings are in their repositories and are not looked at.
func PlanConflicts(t *Tree, stacks []*Stack, p *config.DeploymentPlan) error {
	var errs []error

	if acl := p.Security.ACL; acl != nil {
		names := treePolicies(t)
		for _, pol := range acl.Policies {
			if file, ok := names[pol.Name]; ok {
				errs = append(errs, fmt.Errorf("the ACL policy %s is in security.acl.policies of the plan and in %s of the workbook: move it to one of them", pol.Name, file))
			}
		}
	}

	if sec := p.Secrets; sec != nil {
		secrets, variables := treeSecrets(t), treeVariables(t)
		for _, s := range sec.Bootstrap {
			ns := s.Namespace
			if ns == "" {
				ns = "default"
			}

			where := secrets
			if s.Type == config.SecretTypeVariable {
				where = variables
			}

			if file, ok := where[ns+"/"+s.Path]; ok {
				errs = append(errs, fmt.Errorf("the %s %s/%s is in secrets.bootstrap of the plan and in %s of the workbook: move it to one of them", bootstrapKind(s), ns, s.Path, file))
			}
		}
	}

	// A namespace the plan lists is apply's (its description and meta);
	// norca-system, which apply creates for the operator modules, is
	// never a workbook's: removing its file with --prune would delete it.
	namespaces := treeNamespaces(t)
	for _, ns := range p.EnsuredNamespaces() {
		if file, ok := namespaces[ns.Name]; ok {
			errs = append(errs, fmt.Errorf("the namespace %s is created by apply of the plan and in %s of the workbook: keep it in one of them", ns.Name, file))
		}
	}

	// A node pool the plan lists is apply's too (its description and meta).
	pools := treeNodePools(t)
	for _, np := range p.NodePools {
		if file, ok := pools[np.Name]; ok {
			errs = append(errs, fmt.Errorf("the node pool %s is created by apply of the plan and in %s of the workbook: keep it in one of them", np.Name, file))
		}
	}

	if name, err := planStack(p); err != nil {
		errs = append(errs, err)
	} else if name != "" && slices.ContainsFunc(stacks, func(s *Stack) bool { return s.Name == name }) {
		errs = append(errs, fmt.Errorf("the stack %s is the stack of the plan's rigger section and a stack of the workbook: a stack has one owner", name))
	}

	return errors.Join(errs...)
}

// bootstrapKind is what a bootstrap entry writes.
func bootstrapKind(s config.BootstrapSecret) string {
	if s.Type == config.SecretTypeVariable {
		return "Variable"
	}

	return "secret"
}

// planStack is the name of the stack of the plan's rigger section: the
// name of the rigger block of its stack.hcl; "" without a stack.
func planStack(p *config.DeploymentPlan) (string, error) {
	r := p.Rigger
	if r == nil || !r.HasStack() {
		return "", nil
	}

	data := []byte(r.Stack)

	if r.StackDir != "" {
		dir := r.StackDir
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(p.BaseDir(), dir)
		}

		var err error
		if data, err = os.ReadFile(filepath.Join(dir, "stack.hcl")); err != nil {
			return "", fmt.Errorf("the stack of the plan's rigger section: %w", err)
		}
	}

	sh, err := readShape(&WrittenStack{Name: "plan", Files: map[string][]byte{"stack.hcl": data}})
	switch {
	case err != nil:
		return "", fmt.Errorf("the stack of the plan's rigger section: %w", err)
	case sh == nil || sh.name == "":
		return "", errors.New("the stack of the plan's rigger section: its rigger block has no name")
	}

	return sh.name, nil
}

// blockOf is the label of the first block of a file and its attribute
// name, when it is a plain string.
func blockOf(f File, attr string) (label, value string) {
	file, diags := hclsyntax.ParseConfig(f.Data, f.Path, hcl.InitialPos)
	if diags.HasErrors() {
		return "", ""
	}

	body, ok := file.Body.(*hclsyntax.Body)
	if !ok || len(body.Blocks) == 0 {
		return "", ""
	}

	b := body.Blocks[0]
	if len(b.Labels) > 0 {
		label = b.Labels[0]
	}

	return label, literal(b.Body.Attributes[attr])
}

// treeNamespaces are the names of the namespaces of the tree, by the file
// that has each.
func treeNamespaces(t *Tree) map[string]string {
	return clusterNames(t, KindNamespace)
}

// treePolicies are the names of the ACL policies of the tree, by the file
// that has each.
func treePolicies(t *Tree) map[string]string {
	return clusterNames(t, KindACLPolicy)
}

// treeNodePools are the names of the node pools of the tree, by the file
// that has each.
func treeNodePools(t *Tree) map[string]string {
	return clusterNames(t, KindNodePool)
}

// clusterNames are the names of the objects of a kind in cluster/, by the
// file that has each: the name attribute, else the label of the block.
func clusterNames(t *Tree, kind string) map[string]string {
	out := map[string]string{}

	for _, f := range t.Cluster {
		if f.Kind != kind {
			continue
		}

		label, name := blockOf(f, "name")
		out[strings.TrimSpace(firstNonEmpty(name, label, f.Name))] = f.Path
	}

	return out
}

// PlanObjects are the objects the apply of a node plan creates that a
// workbook may declare too, as "<kind>/<name>" with the kinds of the
// release API: its namespaces (norca-system included), node pools and the
// ACL policies of security.acl.policies. Nil without a plan.
func PlanObjects(p *config.DeploymentPlan) map[string]bool {
	if p == nil {
		return nil
	}

	out := map[string]bool{}

	for _, ns := range p.EnsuredNamespaces() {
		out[KindNamespace+"/"+ns.Name] = true
	}

	for _, np := range p.NodePools {
		out[KindNodePool+"/"+np.Name] = true
	}

	if acl := p.Security.ACL; acl != nil {
		for _, pol := range acl.Policies {
			out[KindACLPolicy+"/"+pol.Name] = true
		}
	}

	return out
}

// treeSecrets are the secrets of the tree as namespace/path.
func treeSecrets(t *Tree) map[string]string {
	out := map[string]string{}

	for _, ns := range t.Namespaces {
		for _, f := range ns.Secrets {
			out[ns.Name+"/"+f.Name] = f.Path
		}
	}

	return out
}

// treeVariables are the Variables of the tree as namespace/path: the path
// attribute, else the label of the block.
func treeVariables(t *Tree) map[string]string {
	out := map[string]string{}

	for _, ns := range t.Namespaces {
		for _, f := range ns.Files {
			if f.Kind != KindVariable {
				continue
			}

			label, path := blockOf(f, "path")
			out[ns.Name+"/"+firstNonEmpty(path, label, f.Name)] = f.Path
		}
	}

	return out
}

// firstNonEmpty is the first value that is not empty.
func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}

	return ""
}
