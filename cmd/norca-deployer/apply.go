// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca-deployer/internal/engine"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// applyFlags are the flags of apply that no other command has.
type applyFlags struct {
	limit        []string
	yes          bool
	startStopped bool
	confirmCA    string
	replace      bool
	afterRestore bool
}

// check refuses a command line that has no meaning.
func (f *applyFlags) check() error {
	limited := len(f.limit) > 0
	switch {
	case limited && f.confirmCA != "":
		return usageError{errors.New("--ca-rotation-confirm does not go with --limit, as a limited run begins no step of a rotation")}
	case limited && f.replace:
		return usageError{errors.New("--replace-machines does not go with --limit, which changes nothing in the cluster")}
	case f.confirmCA != "" && !slices.Contains(engine.CARotationConfirmSteps, f.confirmCA):
		return usageError{fmt.Errorf("--ca-rotation-confirm is the name of a step, %s, and not %q",
			strings.Join(engine.CARotationConfirmSteps, " or "), f.confirmCA)}
	case limited && applyAdopt:
		return usageError{errors.New("--adopt does not go with --limit, which leaves out the rigger and workbook stages")}
	case limited && f.afterRestore:
		return usageError{errors.New("--after-restore does not go with --limit, which leaves out the rigger stage")}
	case limited && f.startStopped:
		return usageError{errors.New("--start-stopped-cluster does not go with --limit, as all servers of a stopped cluster start together")}
	case !limited && f.yes:
		return usageError{errors.New("--yes goes with --limit only")}
	}
	return nil
}

// newApplyCmd builds the `apply` command.
func newApplyCmd() *cobra.Command {
	var flags applyFlags
	var limit *[]string // set below, read when the command runs
	applyCmd := &cobra.Command{
		Use:   "apply",
		Short: "Apply configuration and provision cluster nodes idempotently",
		Long: `apply brings the nodes and the cluster to the state of the plan. It changes only what
differs. An agent restarts when one of these changes: its program, its certificate, its
configuration, its service, the files of the admission webhooks, the key that signs the
backups or the login of a backup store. It restarts too for a restart that an earlier apply
left open and with --force-restart, and an agent that does not run starts.

The command plan shows before what an apply would change. What each apply does without a
comparison, such as a script with always, runs again. A workbook binding of the plan is
left to gitops daemon and gitops run, and apply says so. It also leaves out a GitOps
binding that is paused or outside its change window, or whose version an operator
rejected, and says what ends that. It leaves out the workbook of the plan while that is
paused (gitops pause --workbook).

After a restore, every apply for the region leaves out the Rigger stack of its plan until
one runs with --after-restore, in any directory. The releases of the backup are older than
the stack of the plan, so look at the output of plan first. With no stack in the plan, the
flag does nothing.

With --limit, apply prepares and restarts only the selected nodes, for example to repair
one machine. Nothing is changed on another node or in the cluster: no ACLs, namespaces,
secrets, stacks or bindings, and no node is decommissioned. The servers are read all the
same, as at least one must run, and as the others must be healthy before a server restarts.
A run about clients goes on without a server that does not answer, if most servers of the
plan answer and one of them knows a leader. It needs --yes then, as nobody knows the
release of that server. At its end the run says what is left, which an apply without
--limit does.

` + limitHelp + `

Servers are upgraded before clients. So a run with --limit is refused when it would give a
client a newer release than one of the servers runs. When the versions cannot be compared,
as with release.source local-path or host-package, it needs --yes.

An apply stops when an earlier one installed servers of the plan and no voter of the plan runs.
With --start-stopped-cluster it starts them. No apply starts a voter that has lost its state
while no voter runs and a standby or an observer still belongs to the cluster.

In a rotation of the cluster CA (pki rotate-ca), each apply does one step when every machine
followed the last one. The deployer cannot tell this of a client that somebody joined by hand.
Its apply names such machines and what they need, and the next step waits. When they have it,
run apply with --ca-rotation-confirm and the name of the step. It counts for this step and for
the machines that the cluster has now.

A machine of node scaling keeps the CAs that it was made with, so the next step waits until its
node group replaced it, which can take as long as its certificate is valid. With
--replace-machines the groups that have such machines replace all of theirs now, once in each
step, and the tasks on them move. A machine that boots when a step begins has the CAs from before
too. So the next step also waits for the join.deadline of the node groups and five minutes more.

If the rotation was begun with --immediately, one apply does all its steps, and none waits for the
machines outside the plan. The apply names those that lose the cluster. If other regions have the
same CA, it goes as far as it can and says which plans to apply next. It refuses --limit.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			flags.limit = *limit
			if err := flags.check(); err != nil {
				return err
			}
			nodes, err := parseLimit(flags.limit)
			if err != nil {
				return err
			}
			plan, err := config.LoadFromFile(configFile)
			if err != nil {
				return fmt.Errorf("failed to load configuration: %w", err)
			}
			selection, err := nodes.Select(plan)
			if err != nil {
				return err
			}
			if selection != nil {
				if _, err := fmt.Fprint(cmd.OutOrStdout(), limitedTo(selection, asItIs)); err != nil {
					return err
				}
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
			runner.Selection = selection
			runner.AcceptRelease = flags.yes
			runner.StartStoppedCluster = flags.startStopped
			runner.ConfirmCAStep = flags.confirmCA
			runner.ReplaceMachines = flags.replace
			runner.AfterRestore = flags.afterRestore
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
	limit = addLimitFlag(applyCmd, "Change only the selected nodes, and nothing in the cluster")
	applyCmd.Flags().BoolVar(&flags.yes, "yes", false, "With --limit: go on when nobody can tell whether a client gets a newer release than the servers run")
	applyCmd.Flags().BoolVar(&flags.startStopped, "start-stopped-cluster", false,
		"Start the servers of an installed cluster in which no voter runs, and keep the records of what was written to it")
	applyCmd.Flags().StringVar(&flags.confirmCA, "ca-rotation-confirm", "",
		"In a rotation of the cluster CA: say that the machines which the deployer cannot place followed this step (trust or issue)")
	applyCmd.Flags().BoolVar(&flags.replace, "replace-machines", false,
		"In a rotation of the cluster CA: node scaling replaces its machines from before the step now, and their tasks move")
	applyCmd.Flags().BoolVar(&flags.afterRestore, "after-restore", false,
		"After a restore: apply the Rigger stack of the plan again, which every apply leaves out until then")

	return applyCmd
}
