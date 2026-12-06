// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// riggerNodesFile is the values file of the nodes (rigger.pass_nodes) in
// the state of the deployer.
const riggerNodesFile = "deployer-nodes.vars.hcl"

// riggerNodesValues writes the nodes of the inventory as the variable
// deployer_nodes into the values file of the state and returns its path;
// a plan without pass_nodes removes the file of an earlier apply and
// returns "". A file, not a -var: one argument of a command is at most
// 128 KiB on Linux, and the stack may run on a server over SSH.
func (r *Runner) riggerNodesValues(rc *config.RiggerConfig) (string, error) {
	path, err := filepath.Abs(r.store.Path(riggerNodesFile))
	if err != nil {
		return "", err
	}
	if !rc.PassNodes {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		return "", nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, riggerNodesHCL(r.plan.RiggerNodes()), 0o600); err != nil {
		return "", fmt.Errorf("rigger: the values of the nodes: %w", err)
	}
	return path, nil
}

// riggerNodesHCL is the values file of the nodes: deployer_nodes, a map
// from the name of a node to its attributes, written by hclwrite, which
// escapes what a string must not be read as (quotes, ${ and %{).
func riggerNodesHCL(nodes []config.RiggerNode) []byte {
	byName := make(map[string]cty.Value, len(nodes))
	for _, n := range nodes {
		meta := cty.EmptyObjectVal
		if len(n.Meta) > 0 {
			attrs := make(map[string]cty.Value, len(n.Meta))
			for _, k := range slices.Sorted(maps.Keys(n.Meta)) {
				attrs[k] = cty.StringVal(n.Meta[k])
			}
			meta = cty.ObjectVal(attrs)
		}
		byName[n.Name] = cty.ObjectVal(map[string]cty.Value{
			"address":    cty.StringVal(n.Address),
			"host":       cty.StringVal(n.Host),
			"hostname":   cty.StringVal(n.Hostname),
			"datacenter": cty.StringVal(n.Datacenter),
			"server":     cty.BoolVal(n.Server),
			"client":     cty.BoolVal(n.Client),
			"role":       cty.StringVal(n.Role),
			"node_pool":  cty.StringVal(n.NodePool),
			"node_class": cty.StringVal(n.NodeClass),
			"meta":       meta,
		})
	}
	value := cty.EmptyObjectVal
	if len(byName) > 0 {
		value = cty.ObjectVal(byName)
	}

	f := hclwrite.NewEmptyFile()
	body := f.Body()
	body.AppendUnstructuredTokens(hclwrite.Tokens{{
		Type:  hclsyntax.TokenComment,
		Bytes: []byte("# Written by norca-deployer (rigger.pass_nodes): the nodes of the inventory.\n"),
	}})
	body.SetAttributeValue(config.RiggerNodesVar, value)
	return hclwrite.Format(f.Bytes())
}
