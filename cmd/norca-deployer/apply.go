// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca-deployer/internal/engine"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// newApplyCmd builds the `apply` command.
func newApplyCmd() *cobra.Command {
	applyCmd := &cobra.Command{
		Use:   "apply",
		Short: "Apply configuration and provision cluster nodes idempotently",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			plan, err := config.LoadFromFile(configFile)
			if err != nil {
				return fmt.Errorf("failed to load configuration: %w", err)
			}

			// The plans of the federation in this directory must agree.
			dirWarnings, err := config.FederationDirectoryWarnings(configFile, plan)
			if err != nil {
				return fmt.Errorf("invalid configuration: %w", err)
			}
			for _, w := range dirWarnings {
				fmt.Fprintf(cmd.ErrOrStderr(), "[WARN] %s\n", w)
			}

			// The first interrupt finishes the node being restarted and stops;
			// the second cuts what is in progress.
			sig, release := notifyInterrupts()
			defer release()
			gentle, abort, stop := interruptContexts(cmd.Context(), sig, cmd.ErrOrStderr())
			defer stop()

			vault, err := vaultIfAvailable()
			if err != nil {
				return err
			}
			runner := engine.NewRunner(plan, vault)
			runner.ForceRestart = forceRestart
			runner.Abort = abort
			if err := runner.Apply(gentle); err != nil {
				return fmt.Errorf("deployment failed: %w", err)
			}
			return nil
		},
	}

	applyCmd.Flags().BoolVar(&forceRestart, "force-restart", false, "Restart every agent (rolling), even when nothing changed")

	return applyCmd
}
