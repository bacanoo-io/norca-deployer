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
		Long: `apply brings the nodes and the cluster to the state of the plan. It changes only what
differs. An agent restarts when one of these changes: its program, its certificate, its
configuration, its service, the files of the admission webhooks or the key that signs the
backups. It restarts too for a restart that an earlier apply left open and with
--force-restart, and an agent that does not run starts.

The command plan shows before what an apply would change. What each apply does without a
comparison, such as a script with always, runs again.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			plan, err := config.LoadFromFile(configFile)
			if err != nil {
				return fmt.Errorf("failed to load configuration: %w", err)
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
			runner.Adopt = applyAdopt
			runner.Abort = abort
			if err := runner.Apply(gentle); err != nil {
				return fmt.Errorf("deployment failed: %w", err)
			}
			return nil
		},
	}

	applyCmd.Flags().BoolVar(&forceRestart, "force-restart", false, "Restart every agent (rolling), even when nothing changed")
	applyCmd.Flags().BoolVar(&applyAdopt, "adopt", false,
		"Take over, in the rigger and workbook stages, the objects that exist and no release owns, and the releases another stack or manager owns (this run only)")

	return applyCmd
}
