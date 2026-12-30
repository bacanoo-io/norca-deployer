// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca-deployer/internal/engine"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// newRotateCACmd builds pki rotate-ca.
func newRotateCACmd() *cobra.Command {
	var o engine.RotateCAOptions
	var show bool
	cmd := &cobra.Command{
		Use:   "rotate-ca",
		Args:  usageArgs(cobra.NoArgs),
		Short: "Prepare, show or cancel a rotation of the cluster CA",
		Long: "Prepares the rotation of the cluster CA. It makes the next CA in certs/ next to the plan and\n" +
			"changes no node. The CA of today stays in use. The files of the next CA and the state\n" +
			"of the rotation (ca-rotation.json) are only in this directory, so keep a backup of it, and make\n" +
			"a new one after each step.\n\n" +
			"Each apply then does one step on all nodes, with a rolling restart of the agents:\n" +
			"  trust  the nodes trust both CAs, and the old one signs\n" +
			"  issue  the next CA signs\n" +
			"  drop   the nodes trust only the next CA, and the rotation ends\n" +
			"The next step begins when every node has the last one, in all regions with a list of installed\n" +
			"nodes in this directory. --show says which nodes are missing. An apply that comes too early does\n" +
			"its normal work. Before the step issue, --cancel gives the rotation up, and the next apply takes\n" +
			"the next CA from the nodes. The next CA and its key go to certs/retired/, and are never deleted.\n" +
			"--cancel looks at the nodes first: it refuses if an agent uses the next CA already, and asks if\n" +
			"no node answers, if a server does not, or if it does not know the nodes of another region.\n\n" +
			"--step-from-nodes is for an older copy of this directory that is all you have left. It reads the\n" +
			"CA files of the nodes of the region, asks, and writes their step into ca-rotation.json. Every\n" +
			"server and more than half of all nodes have to answer, and the key of the next CA has to be here.\n" +
			"If the nodes are in the middle of a step, it takes that step, and the next apply gives it to the\n" +
			"others. The step has to be later than the one in the file. Then apply the plan again, and the\n" +
			"plan of each other region too.\n\n" +
			"The machines outside the plan have to follow each step too: those of node scaling, and clients that\n" +
			"somebody joined by hand. An apply names those that are behind. See apply --help for\n" +
			"--replace-machines and --ca-rotation-confirm.\n\n" +
			"If the plan names the CA with security.pki.ca_cert_path, the next CA is yours too: name its\n" +
			"files with --ca-cert and --ca-key. They are copied, and the files that the plan names are\n" +
			"never changed. The plan names the old CA up to the step trust, either of the two at issue, and\n" +
			"the next one at drop. This also counts for the step that --step-from-nodes finds.\n\n" +
			"--lost-key is for a CA whose key nobody has any more. Nothing can be issued before the step issue\n" +
			"then: no new node, and no certificate for a server with another address. An apply that needs one\n" +
			"stops before the first change. A certificate that is still valid stays in use, so the step issue\n" +
			"has to be done before the first one ends. The command reads that time from the nodes. plan, apply,\n" +
			"status and --show name it too. A node whose certificate ended can leave the cluster and come back at\n" +
			"the step issue: apply says how. The cluster stops when the certificates of most servers end. Only\n" +
			"the key of the old CA or a new cluster is left then.\n\n" +
			"--immediately is for a stolen key: one\n" +
			"apply does all steps that are left, and it waits for no machine that is not in the plan. If an\n" +
			"apply stops, the next one goes on in the same way. The command looks at the cluster, says which\n" +
			"machines lose it, and asks. It works during a rotation too, from the present step on. There is\n" +
			"no way back to one step in each apply.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if show && (o != engine.RotateCAOptions{}) {
				return usageError{errors.New("--show goes with no other option")}
			}
			if err := o.Check(); err != nil {
				return usageError{err}
			}
			out := cmd.OutOrStdout()
			plan, err := config.LoadFromFile(configFile)
			if err != nil {
				return err
			}
			vault, err := vaultIfAvailable()
			if err != nil {
				return err
			}
			if show {
				res, err := engine.ShowCARotation(plan, vault)
				switch {
				case err != nil:
					return err
				case res == nil:
					fmt.Fprintln(out, "There is no rotation of the cluster CA.")
				default:
					fmt.Fprintf(out, "A rotation of the cluster CA has begun on %s and is at the step %q.\n",
						res.StartedAt.Local().Format(time.DateTime), res.Step)
					printCARotation(out, res)
				}
				return nil
			}
			if o.Cancel || o.FromNodes {
				return changeRotation(cmd, engine.NewRunner(plan, vault), o)
			}
			runner := engine.NewRunner(plan, vault)
			ctx, ask, stop := askAfterReading(cmd, runner, o.Yes)
			defer stop()
			res, err := runner.RotateCA(ctx, o, time.Now(), ask)
			if err != nil {
				return err
			}
			if res.Hurried {
				fmt.Fprintf(out, "[OK] The next apply does all steps of the rotation that are left (%s). The rotation is at the step %q.\n",
					strings.Join(res.StepsLeft, ", "), res.Step)
				printCARotation(out, res)
				return nil
			}
			fmt.Fprintln(out, "[OK] The rotation of the cluster CA is prepared. No node knows about it.")
			printCARotation(out, res)
			fmt.Fprintln(out, "  A plan in another directory that names this CA is not in this list of regions, and the rotation does not reach its nodes.")
			fmt.Fprintln(out, "  Keep a backup of this directory: the next CA and its key are nowhere else.")
			if res.Immediately {
				fmt.Fprintln(out, "  The next apply does all three steps. Each step restarts the agents.")
			} else {
				fmt.Fprintln(out, "  The next apply begins the rotation, and each apply does one step of three. Each step restarts the agents.")
			}
			return nil
		},
	}
	fl := cmd.Flags()
	fl.BoolVar(&show, "show", false, "Show the rotation and change nothing")
	fl.BoolVar(&o.Cancel, "cancel", false, "Give up the rotation")
	fl.BoolVar(&o.FromNodes, "step-from-nodes", false, "Take the step of the rotation from the nodes, for an older copy of this directory")
	fl.StringVar(&o.CACert, "ca-cert", "", "Certificate file of the next CA, for a CA that the plan names")
	fl.StringVar(&o.CAKey, "ca-key", "", "Key file of the next CA, for a CA that the plan names")
	fl.BoolVar(&o.LostKey, "lost-key", false, "Nobody has the key of the CA of today")
	fl.BoolVar(&o.Immediately, "immediately", false, "All steps in one apply, for a stolen key: machines that are not in the plan lose the cluster")
	fl.BoolVar(&o.Yes, "yes", false, "Do not ask before --immediately, --cancel and --step-from-nodes")
	return cmd
}

// changeRotation runs --cancel or --step-from-nodes. Both look at the nodes before they change the
// files.
func changeRotation(cmd *cobra.Command, runner *engine.Runner, o engine.RotateCAOptions) error {
	out := cmd.OutOrStdout()
	ctx, ask, stop := askAfterReading(cmd, runner, o.Yes)
	defer stop()
	if o.FromNodes {
		res, err := runner.StepFromNodes(ctx, ask)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "[OK] The rotation of the cluster CA is at the step %q now, as on the nodes. Apply the plan of each region again.\n", res.Step)
		printCARotation(out, res)
		fmt.Fprintf(out, "  %s\n", engine.OldBackups)
		return nil
	}
	res, err := runner.CancelCARotation(ctx, ask)
	switch {
	case err != nil:
		return err
	case res.Ended:
		fmt.Fprintln(out, "[OK] The rotation of the cluster CA is cancelled. No apply gave the next CA to a node.")
		printCA(out, "next CA:", res.Next)
		for _, w := range res.Warnings {
			fmt.Fprintf(out, "[WARN] %s\n", w)
		}
	default:
		fmt.Fprintln(out, "[OK] The rotation of the cluster CA is given up. The next apply takes the next CA from the nodes.")
		printCARotation(out, res)
	}
	printRetired(out, res)
	fmt.Fprintf(out, "  %s\n", engine.OldBackups)
	return nil
}

// askAfterReading is the question of a command that looks at the nodes first. The context ends the
// look with an interrupt.
func askAfterReading(cmd *cobra.Command, runner *engine.Runner, yes bool) (context.Context, engine.AskUser, func()) {
	stderr := cmd.ErrOrStderr()
	ctx, stop := interruptReading(cmd.Context(), stderr)
	stop = sync.OnceFunc(stop)
	return ctx, func(found []string, question string) bool {
		stop() // the question ends with an interrupt as each other one does
		planText{w: stderr, full: true}.hostKeys(runner.Notes().NewHostKeys)
		mark := "  "
		if question == "" {
			mark = "[WARN] "
		}
		for _, line := range found {
			fmt.Fprintln(stderr, mark+line)
		}
		return yes || question == "" || confirmWith(cmd, question+" [y/N]")
	}, stop
}

func printCARotation(out io.Writer, res *engine.CARotationReport) {
	printCA(out, "old CA: ", res.Old)
	printCA(out, "next CA:", res.Next)
	fmt.Fprintf(out, "  regions: %s\n", strings.Join(res.Regions, ", "))
	if res.Immediately {
		fmt.Fprintln(out, "  all steps in one apply (--immediately)")
		if res.Step != "cancel" {
			fmt.Fprintln(out, "  A stolen key is good until the step drop is done on all nodes. Close the ports of the cluster to strangers until then.")
			fmt.Fprintf(out, "  After the end of the rotation, put %s into security.pki.distrusted_ca_files and apply.\n", res.OldAfter)
		}
	}
	if res.LostKey {
		fmt.Fprintln(out, "  the key of the old CA is lost (--lost-key): no node can be added until the next CA signs")
	}
	if res.Configured {
		fmt.Fprintln(out, "  a plan names the files of the CA (security.pki.ca_cert_path), and they are never changed")
	}
	for _, f := range res.Files {
		fmt.Fprintf(out, "  %s\n", f)
	}
	for _, w := range res.Waits {
		fmt.Fprintf(out, "  the next step waits: %s\n", w)
	}
	if res.PlainKey {
		fmt.Fprintln(out, "[WARN] The key of the next CA is stored UNENCRYPTED (create a master key with 'secret create-key')")
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(out, "[WARN] %s\n", w)
	}
}

// printRetired says where a cancel put the next CA.
func printRetired(out io.Writer, res *engine.CARotationReport) {
	fmt.Fprintln(out, "  The next CA and its key are kept:")
	for _, f := range res.Retired {
		fmt.Fprintf(out, "  %s\n", f)
	}
}

func printCA(out io.Writer, name string, ca engine.CAInfo) {
	fmt.Fprintf(out, "  %s %q, valid until %s\n           SHA-256 fingerprint %s\n", name, ca.Name, ca.NotAfter.Format(time.DateOnly), ca.Fingerprint)
}
