// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca-deployer/internal/engine"
)

// limitHelp is the part about the values of --limit in the help of a command.
const limitHelp = `A value of --limit is the hostname or the host of a node, or a list such as
role=client,datacenter=dc2 that must fit as a whole. Its keys are role (master or client),
datacenter and node_pool. The flag can be repeated, and the nodes of all values count. A
value that fits no node is an error.`

// addLimitFlag registers --limit on a command and returns the pointer to its values.
func addLimitFlag(cmd *cobra.Command, usage string) *[]string {
	values := new([]string)
	cmd.Flags().StringArrayVar(values, "limit", nil, usage+": a hostname or host, or role=, datacenter= and node_pool= (repeatable)")
	return values
}

// parseLimit reads the values of --limit. One that has no meaning is a wrong command line.
func parseLimit(values []string) (*engine.Limit, error) {
	limit, err := engine.ParseLimit(values)
	if err != nil {
		return nil, usageError{err}
	}
	return limit, nil
}

// limitedTo is the first line of a run with --limit. The names go through hide.
func limitedTo(sel *engine.Selection, hide func(string) string) string {
	names := make([]string, 0, len(sel.Names))
	for _, name := range sel.Names {
		names = append(names, hide(name))
	}
	return fmt.Sprintf("Limited to %s: %s\n", counted(len(names), "node"), strings.Join(names, ", "))
}

// limitReport leaves the nodes that a run with --limit is about, without those that leave the
// cluster. It is the same report without a limit.
func limitReport(report []engine.NodeStatus, sel *engine.Selection) []engine.NodeStatus {
	if sel == nil {
		return report
	}
	return slices.DeleteFunc(slices.Clone(report), func(n engine.NodeStatus) bool { return n.Remove || !sel.Keys[n.Key] })
}
