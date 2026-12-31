// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"io"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// selectedNodes is which nodes a block with hosts and node_pools selects, for -o json.
type selectedNodes struct {
	Block string   `json:"block"`
	Nodes []string `json:"nodes"`
	// LeftOut counts the nodes of its pools that the block cannot take, by the reason.
	LeftOut map[string]int `json:"left_out,omitempty"`
}

func selectedOf(plan *config.DeploymentPlan) []selectedNodes {
	var res []selectedNodes
	for _, s := range plan.SelectedNodes() {
		res = append(res, selectedNodes{Block: s.Block, Nodes: append([]string{}, s.Nodes...), LeftOut: s.LeftOut})
	}
	return res
}

// printSelected prints the number of the nodes that libvirt, vm and each entry of storage
// select, and the first names.
func printSelected(out io.Writer, plan *config.DeploymentPlan, hide func(string) string) {
	for i, s := range plan.SelectedNodes() {
		if i == 0 {
			fmt.Fprintf(out, "Selected Nodes:\n")
		}
		names := ""
		if len(s.Nodes) > 0 {
			hidden := make([]string, len(s.Nodes))
			for i, name := range s.Nodes {
				hidden[i] = hide(name)
			}
			names = " (" + config.FewNames(hidden) + ")"
		}
		leftOut := ""
		if len(s.LeftOut) > 0 {
			leftOut = ". Left out of its pools: " + s.LeftOut.String()
		}
		fmt.Fprintf(out, "  - %s: %s%s%s\n", hide(s.Block), counted(len(s.Nodes), "node"), names, leftOut)
	}
}
