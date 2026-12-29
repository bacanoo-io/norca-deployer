// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// RiggerConfig is the rigger section of a plan: a stack of Rigger (design of
// Rigger, section 13.1), which the deployer packs and the servers apply once
// the cluster is up. The stack is a directory next to the plan (stack_dir),
// or its stack.hcl written in the plan (stack). The section also holds the
// GitOps bindings, which apply stacks of repositories (gitops); it may hold
// them alone.
type RiggerConfig struct {
	// StackDir is the directory of the stack, relative to the plan: its
	// stack.hcl, own modules, values and rigger.lock.hcl.
	StackDir string `yaml:"stack_dir,omitempty" json:"stack_dir,omitempty"`
	// Stack is the text of a stack.hcl, for a stack of modules from
	// registries only, written in the plan.
	Stack string `yaml:"stack,omitempty" json:"stack,omitempty" plan:"content"`
	// Values are value files of the stack, relative to the plan.
	Values []string `yaml:"values,omitempty" json:"values,omitempty"`
	// Vars are values of variables of the stack, as rigger's -var.
	Vars map[string]string `yaml:"vars,omitempty" json:"vars,omitempty"`
	// Prune uninstalls the releases the stack owns and no longer has.
	Prune bool `yaml:"prune,omitempty" json:"prune,omitempty"`
	// PassNodes gives the stack the nodes of the inventory as the variable
	// deployer_nodes (RiggerNodesVar), which the stack declares.
	PassNodes bool `yaml:"pass_nodes,omitempty" json:"pass_nodes,omitempty"`
	// SyncRegistries are the Rigger registries of the cluster that the
	// servers sync before the stack is applied (rigger registry sync), in
	// this order. The servers fetch the modules of a stack only from a
	// registry they have synced, and a new cluster has synced none.
	SyncRegistries []string `yaml:"sync_registries,omitempty" json:"sync_registries,omitempty"`
	// GitOps are the GitOps bindings: stacks in repositories, apart from
	// the stack of the plan and its settings above.
	GitOps *GitOpsConfig `yaml:"gitops,omitempty" json:"gitops,omitempty"`
	// Server is the rigger block written into the server block of every
	// server: the limits of what Rigger fetches and evaluates there. It
	// needs no stack.
	Server *RiggerServerConfig `yaml:"server,omitempty" json:"server,omitempty"`
}

// removedRiggerKeys are the keys of the section that chose where a stack
// was evaluated: every stack is evaluated by the servers now.
var removedRiggerKeys = []string{"run_on", "mode", "binary"}

// removedRiggerKey is the refusal of a key of removedRiggerKeys.
func removedRiggerKey(key string) error {
	return fmt.Errorf("rigger.%s is no longer supported: every stack is evaluated by the servers; remove it", key)
}

// HasStack reports whether the section has a stack of the plan; one with
// GitOps bindings only has none.
func (r *RiggerConfig) HasStack() bool { return r.StackDir != "" || r.Stack != "" }

// UnmarshalYAML reads the section and refuses a key it does not have: a
// key that is ignored would leave out a stack or a setting of it. A key
// that was removed is named as such.
func (r *RiggerConfig) UnmarshalYAML(node *yaml.Node) error {
	for _, kv := range mappingPairs(node) {
		if slices.Contains(removedRiggerKeys, kv.key.Value) {
			return removedRiggerKey(kv.key.Value)
		}
	}

	if err := knownKeys(node, reflect.TypeFor[RiggerConfig](), "rigger"); err != nil {
		return err
	}

	type plain RiggerConfig

	return node.Decode((*plain)(r))
}

// withoutStack reports a section of GitOps bindings or of the rigger block
// of the servers, without a stack of the plan and without a setting of one.
func (r *RiggerConfig) withoutStack() bool {
	return (r.GitOps != nil || r.Server != nil) && !r.HasStack() &&
		len(r.Values) == 0 && len(r.Vars) == 0 && !r.Prune && !r.PassNodes && len(r.SyncRegistries) == 0
}

// looksLikeDirectory reports a stack that is a name rather than the text of
// a stack.hcl: one line, without a block or an attribute.
func looksLikeDirectory(stack string) bool {
	s := strings.TrimSpace(stack)

	return s != "" && !strings.ContainsAny(s, "\n{=")
}

var riggerVarName = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// riggerRegistryName is the name of a registry as an argument of the
// program: it does not read as a flag.
var riggerRegistryName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// validateRigger checks the rigger section: one form of the stack, the
// names of the variables and of the registries.
func (p *DeploymentPlan) validateRigger() error {
	r := p.Rigger
	if r == nil {
		return nil
	}

	switch {
	case r.withoutStack():
		return nil
	case r.StackDir == "" && r.Stack == "":
		return errors.New("rigger: stack or stack_dir is required")
	case r.StackDir != "" && r.Stack != "":
		return errors.New("rigger: stack and stack_dir exclude each other")
	case looksLikeDirectory(r.Stack):
		return fmt.Errorf("rigger: stack is the text of a stack.hcl, and %s looks like a directory: a directory is stack_dir", shownName(r.Stack))
	// A stack declares its variables in variables.hcl, which a stack
	// written in the plan (its stack.hcl alone) has not: Rigger would refuse
	// every value of it as an undeclared variable.
	case r.Stack != "" && (len(r.Values) > 0 || len(r.Vars) > 0):
		return errors.New("rigger: values and vars need stack_dir: a stack written in the plan has only its stack.hcl, " +
			"and a stack declares its variables in variables.hcl; write the values into the module blocks of the stack, " +
			"or make it a directory with a variables.hcl")
	}

	for _, name := range slices.Sorted(maps.Keys(r.Vars)) {
		if !riggerVarName.MatchString(name) {
			return fmt.Errorf("rigger: %s is not the name of a variable", shownKey(name, r.Vars[name]))
		}
	}

	if err := p.validateRiggerNodes(); err != nil {
		return err
	}

	for i, name := range r.SyncRegistries {
		if !riggerRegistryName.MatchString(name) {
			return fmt.Errorf("rigger: sync_registries: %s is not the name of a registry", shownName(name))
		}

		if slices.Contains(r.SyncRegistries[:i], name) {
			return fmt.Errorf("rigger: sync_registries: %q is named twice", name)
		}
	}

	return nil
}
