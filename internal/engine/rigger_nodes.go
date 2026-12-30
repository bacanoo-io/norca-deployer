// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"

	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// riggerNodesFile is the values file of the nodes that an earlier
// deployer wrote into its state; the nodes go with the values now.
const riggerNodesFile = "deployer-nodes.vars.hcl"

// riggerNodes is the value of the variable deployer_nodes, the nodes of the
// inventory, as JSON values are; nil without pass_nodes. The values file of
// an earlier deployer in the state is removed.
func (r *Runner) riggerNodes(rc *config.RiggerConfig) (any, error) {
	if r.reading == nil {
		if err := os.Remove(r.store.Path(riggerNodesFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}

	if !rc.PassNodes {
		return nil, nil
	}

	for _, n := range planNodes(r.plan) {
		if key := config.NodeKey(n.NodeConfig); r.addrs.unknown[key] && r.firstWarning("deployer_nodes\x00"+key) {
			card, _ := r.plan.AddressCard(n.NodeConfig)
			r.printf("    [WARN] rigger: the address of %s (%s) is not known, as it was not read: deployer_nodes has its host %s\n", key, card, n.Host)
		}
	}

	v := riggerNodesValue(r.plan.RiggerNodes())

	raw, err := ctyjson.Marshal(v, v.Type())
	if err != nil {
		return nil, fmt.Errorf("rigger: the values of the nodes: %w", err)
	}

	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("rigger: the values of the nodes: %w", err)
	}

	return out, nil
}

// riggerNodesValue is the value of deployer_nodes: a map from the name of a
// node to its attributes.
func riggerNodesValue(nodes []config.RiggerNode) cty.Value {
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
	if len(byName) == 0 {
		return cty.EmptyObjectVal
	}

	return cty.ObjectVal(byName)
}
