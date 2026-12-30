// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca-deployer/internal/engine"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// newSendCACmd builds pki send-ca.
func newSendCACmd() *cobra.Command {
	var show bool
	var to []string
	cmd := &cobra.Command{
		Use:   "send-ca",
		Args:  usageArgs(cobra.NoArgs),
		Short: "Give the cluster CA to the machines outside the plan that need it",
		Long: "Gives the CAs that the nodes trust now to the machines in security.pki.ca_copies, over SSH. These\n" +
			"are machines that are no nodes of the plan: monitoring, a computer of an operator, a client that\n" +
			"somebody joined by hand. Run it at each step of a rotation of the CA (pki rotate-ca). Who has\n" +
			"the CAs already is left out, so you can run it again at any time. The key of the CA is never sent.\n\n" +
			"The file on a machine can have CAs of others too. They stay, and the output names them. Only the\n" +
			"CAs of this cluster are added and taken out, and text between the certificates stays too. A file\n" +
			"with a private key or a certificate that is not one of a CA is left alone. One copy of the\n" +
			"old file stays beside it, with .before-send-ca at the end of its name. If the entry has restart,\n" +
			"that service restarts after a change, if it runs.\n\n" +
			"A machine with client: true also gets a new certificate with its key when it needs one, as a\n" +
			"client of the inventory does. Then its agent restarts, and the command waits until it is healthy\n" +
			"and reaches the servers again. A client that does not reach them before is changed only when its\n" +
			"CA file explains that: it has an old CA of this cluster and none that the nodes trust. Its\n" +
			"configuration has to name a server of the plan then, as another cluster can have the same CA. One whose\n" +
			"agent uses other files or another region than the plan says is not changed. The clients come one\n" +
			"after the other. If one does not come back, no other client is changed, and the output has the\n" +
			"commands that bring the old files back. A rotation does not wait for a client that came back, so\n" +
			"it needs no apply --ca-rotation-confirm. The output says so when one still does.\n\n" +
			"With cli: true, a machine also gets certs/cli.pem and its key, beside its CA file. It is the\n" +
			"certificate of the operator for security.verify_https_client. The key goes only to machines with\n" +
			"this field, and never with --to. A file with one of these names that is not of this cluster is\n" +
			"left alone, and the output names it.\n\n" +
			"A machine that cannot be reached does not stop the others. The end names all that are missing, and\n" +
			"the exit code is 1 then.\n\n" +
			"--to sends the CA to other places than those of the plan, as [user@]host[:port]:/path. It can be\n" +
			"given more than once. Without a user, the login is that of the nodes. An IPv6 address needs\n" +
			"brackets: [2001:db8::7]:/etc/norca-ca.pem. C:\\certs\\norca-ca.pem is a path of a Windows machine.\n\n" +
			"--show changes nothing and needs no key. Its exit codes:\n" +
			"  0  every machine has the CA, and its copy of certs/cli.pem is the current one\n" +
			"  1  the command failed\n" +
			"  2  a machine is behind, or nobody could look at it; also a command line that send-ca cannot\n" +
			"     use, which prints an error",
		RunE: func(cmd *cobra.Command, _ []string) error {
			var copies []config.CACopyConfig
			for _, text := range to {
				c, err := config.ParseCACopyTarget(text)
				if err != nil {
					return usageError{fmt.Errorf("--to: %w", err)}
				}
				copies = append(copies, c)
			}
			plan, err := config.LoadFromFile(configFile)
			if err != nil {
				return err
			}
			vault, err := vaultIfAvailable()
			if err != nil {
				return err
			}
			runner := engine.NewRunner(plan, vault)
			if show {
				return showCACopies(cmd, runner, copies)
			}
			sig, release := notifyInterrupts()
			defer release()
			gentle, abort, stop := interruptContexts(cmd.Context(), sig, cmd.ErrOrStderr())
			defer stop()
			runner.Out, runner.Abort = cmd.OutOrStdout(), abort
			res, err := runner.SendCA(gentle, copies)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "[OK] All %d machines have the CA of the nodes.\n", len(res.Machines))
			return nil
		},
	}
	fl := cmd.Flags()
	fl.BoolVar(&show, "show", false, "Say who has which CA, and change nothing")
	fl.StringArrayVar(&to, "to", nil, "Send the CA to [user@]host[:port]:/path, and not to the machines of the plan (repeatable)")
	return cmd
}

func showCACopies(cmd *cobra.Command, runner *engine.Runner, copies []config.CACopyConfig) error {
	ctx, stop := interruptReading(cmd.Context(), cmd.ErrOrStderr())
	res, err := runner.ShowCA(ctx, copies)
	stop()
	if res == nil {
		return err
	}
	planText{w: cmd.ErrOrStderr(), full: true}.hostKeys(runner.Notes().NewHostKeys)
	for _, w := range res.Warnings {
		fmt.Fprintf(cmd.ErrOrStderr(), "[WARN] %s\n", w)
	}
	if writeErr := writeText(cmd.OutOrStdout(), func(w io.Writer) { printCACopies(w, res) }); writeErr != nil {
		return errors.Join(err, writeErr)
	}
	if err == nil && len(res.Missing()) > 0 {
		return errNeedsAttention
	}
	return err
}

func printCACopies(out io.Writer, res *engine.CACopies) {
	step := ""
	if res.Step != "" {
		step = fmt.Sprintf(" (step %q of the rotation)", res.Step)
	}
	fmt.Fprintf(out, "The nodes trust%s:\n  %s\n", step, strings.Join(res.CAs, "\n  "))
	for i := range res.Machines {
		m, mark := &res.Machines[i], "[OK]"
		if !m.Fine() {
			mark = "[WARN]"
		}
		fmt.Fprintf(out, "%s %s\n", mark, m)
		for _, line := range m.Lines() {
			fmt.Fprintf(out, "     %s\n", line)
		}
	}
	if missing := len(res.Missing()); missing > 0 {
		fmt.Fprintf(out, "%d of %d machines do not have the CA of the nodes. `norca-deployer pki send-ca` gives it to those that can be reached.\n",
			missing, len(res.Machines))
	}
}
