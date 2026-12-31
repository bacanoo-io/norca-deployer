// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca-deployer/internal/engine"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The output formats of the commands that report on a plan. Text is for people;
// JSON is for scripts, which cannot parse the text.
const (
	formatText = "text"
	formatJSON = "json"
)

// addOutputFlag registers -o/--output on a command and returns the pointer to
// the value.
func addOutputFlag(cmd *cobra.Command) *string {
	format := new(string)
	cmd.Flags().StringVarP(format, "output", "o", formatText, "Output format: text or json")
	return format
}

// checkFormat rejects an unknown output format as a usage error.
func checkFormat(format string) error {
	switch format {
	case formatText, formatJSON:
		return nil
	}
	return usageError{fmt.Errorf("unknown output format %q (use %s or %s)", format, formatText, formatJSON)}
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// validateResult is the JSON output of `validate`. On an invalid plan it is
// printed too (valid: false, with the error), so that a script reading stdout
// does not get an empty document; the exit code is 1 as well.
type validateResult struct {
	Valid   bool   `json:"valid"`
	Error   string `json:"error,omitempty"`
	Cluster string `json:"cluster,omitempty"`
	Region  string `json:"region,omitempty"`
	Masters int    `json:"masters"`
	Clients int    `json:"clients"`
	// Warnings are what only the facts of the nodes decide, which apply
	// checks; the plan is valid with them.
	Warnings []string `json:"warnings,omitempty"`
	// Addresses are the nodes whose address is on a network card, which only an apply reads.
	Addresses []cardNode `json:"addresses,omitempty"`
	// Selected are the nodes that libvirt, vm and the entries of storage select.
	Selected []selectedNodes `json:"selected_nodes,omitempty"`
}

// cardNode is a node whose address in the cluster is on a network card.
type cardNode struct {
	Key         string `json:"key"`
	AddressFrom string `json:"address_from"`
}

// cardNodes are the nodes of a plan whose address is on a network card. Nothing is read.
func cardNodes(plan *config.DeploymentPlan) []cardNode {
	var res []cardNode
	for _, nodes := range [][]config.NodeConfig{plan.Inventory.Masters, plan.Inventory.Clients} {
		for i := range nodes {
			if from := addressLater(plan, &nodes[i]); from != "" {
				res = append(res, cardNode{config.NodeKey(&nodes[i]), from})
			}
		}
	}
	return res
}

// addressLater says that the address of a node is on a network card, which a command that
// connects to nothing cannot read. It is "" for another node.
func addressLater(plan *config.DeploymentPlan, n *config.NodeConfig) string {
	card, ok := plan.AddressCard(n)
	if !ok {
		return ""
	}
	return card.String() + ", read at apply"
}

// planResult is the JSON output of `plan`.
type planResult struct {
	Cluster    string       `json:"cluster"`
	Region     string       `json:"region"`
	Datacenter string       `json:"datacenter"`
	Release    releaseInfo  `json:"release"`
	Masters    []nodeInfo   `json:"masters"`
	Clients    []nodeInfo   `json:"clients"`
	Nodes      []nodeStatus `json:"nodes"`
	// Selected are the nodes that libvirt, vm and the entries of storage select.
	Selected []selectedNodes `json:"selected_nodes,omitempty"`
}

type releaseInfo struct {
	Version string `json:"version"`
	Source  string `json:"source"`
}

type nodeInfo struct {
	Hostname string `json:"hostname"`
	Host     string `json:"host"`
	Platform string `json:"platform"`
	Mode     string `json:"mode"`
	// Source is the file and entry of a node from inventory.dir.
	Source string `json:"source,omitempty"`
}

// nodeStatus is a node of the plan compared with the nodes installed by
// earlier applies: new, installed, decommission, or missing from the plan.
type nodeStatus struct {
	Key    string `json:"key"`
	Host   string `json:"host"`
	Role   string `json:"role"`
	Status string `json:"status"`
	// Source is the file and entry of a node from inventory.dir.
	Source string `json:"source,omitempty"`
	// Address is the address in the cluster of a node whose plan names a network card,
	// AddressFrom where it is from, and AddressBefore the one that it had before, if it
	// was another one (engine.NodePlan). Without a connection only AddressFrom is known.
	Address       string `json:"address,omitempty"`
	AddressFrom   string `json:"address_from,omitempty"`
	AddressBefore string `json:"address_before,omitempty"`
}

func nodeInfos(nodes []config.NodeConfig) []nodeInfo {
	res := make([]nodeInfo, 0, len(nodes))
	for _, n := range nodes {
		res = append(res, nodeInfo{Hostname: n.Hostname, Host: n.Host, Platform: n.Platform, Mode: n.Connection.Mode, Source: n.Source})
	}
	return res
}

func buildPlanResult(plan *config.DeploymentPlan, report []engine.NodeStatus) planResult {
	res := planResult{
		Cluster:    plan.Metadata.Name,
		Region:     plan.Metadata.Region,
		Datacenter: plan.Metadata.Datacenter,
		Release:    releaseInfo{Version: plan.Release.Version, Source: plan.Release.Source},
		Masters:    nodeInfos(plan.Inventory.Masters),
		Clients:    nodeInfos(plan.Inventory.Clients),
		Nodes:      make([]nodeStatus, 0, len(report)),
		Selected:   selectedOf(plan),
	}
	from := map[string]string{}
	for _, n := range cardNodes(plan) {
		from[n.Key] = n.AddressFrom
	}
	for _, n := range report {
		res.Nodes = append(res.Nodes, nodeStatus{Key: n.Key, Host: n.Host, Role: n.Role, Status: n.Status, Source: n.Source, AddressFrom: from[n.Key]})
	}
	return res
}
