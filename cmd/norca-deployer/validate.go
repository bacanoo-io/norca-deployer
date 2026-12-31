// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"

	"github.com/spf13/cobra"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// newValidateCmd builds the `validate` command.
func newValidateCmd() *cobra.Command {
	var format *string // set below, read when the command runs
	validateCmd := &cobra.Command{
		Use:   "validate",
		Short: "Validate configuration syntax and logical constraints",
		Long: `Checks the syntax and the logical constraints of the plan, and prints warnings. It also shows
which nodes the blocks libvirt, vm and storage select. It connects to nothing. What only a node can
tell, such as its operating system, is checked by plan and apply.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkFormat(*format); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			plan, err := config.LoadFromFile(configFile)
			if err != nil {
				if *format == formatJSON {
					_ = writeJSON(out, validateResult{Error: err.Error()})
				}
				return fmt.Errorf("invalid configuration: %w", err)
			}
			// What only the facts of the nodes decide: apply checks it.
			warnings := plan.Warnings()
			if *format == formatJSON {
				return writeJSON(out, validateResult{
					Valid: true, Cluster: plan.Metadata.Name, Region: plan.Metadata.Region,
					Masters: len(plan.Inventory.Masters), Clients: len(plan.Inventory.Clients),
					Warnings: warnings, Addresses: cardNodes(plan), Selected: selectedOf(plan),
				})
			}
			for _, w := range warnings {
				fmt.Fprintf(cmd.ErrOrStderr(), "[WARN] %s\n", w)
			}
			fmt.Fprintf(out, "[OK] Configuration is valid! (cluster: %s, masters: %d, clients: %d)\n",
				plan.Metadata.Name, len(plan.Inventory.Masters), len(plan.Inventory.Clients))
			printSelected(out, plan, asItIs)
			return nil
		},
	}
	format = addOutputFlag(validateCmd)

	return validateCmd
}
