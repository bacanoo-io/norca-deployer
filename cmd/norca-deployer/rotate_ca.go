// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"io"
	"strings"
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
			"connects no node. The CA of today stays in use. The files of the next CA and the state of the\n" +
			"rotation (ca-rotation.json) are only in this directory, so keep a backup of it.\n\n" +
			"Each apply then does one step on all nodes, with a rolling restart of the agents:\n" +
			"  trust  the nodes trust both CAs, and the old one signs\n" +
			"  issue  the next CA signs\n" +
			"  drop   the nodes trust only the next CA, and the rotation ends\n" +
			"The next step begins when every node has the last one, in all regions with a list of installed\n" +
			"nodes in this directory. --show says which nodes are missing. An apply that comes too early does\n" +
			"its normal work. Before the step issue, --cancel gives the rotation up, and the next apply takes\n" +
			"the next CA from the nodes.\n\n" +
			"A plan with node_scaling cannot rotate its CA yet: its apply stops during a rotation.\n\n" +
			"If the plan names the CA with security.pki.ca_cert_path, the next CA is yours too: name its\n" +
			"files with --ca-cert and --ca-key. They are copied, and the files that the plan names are\n" +
			"never changed.\n\n" +
			"--lost-key is for a CA whose key nobody has any more. --immediately is for a stolen key: one\n" +
			"apply is to do all steps, and it waits for no machine that is not in the plan. This version of\n" +
			"norca-deployer does one step in each apply also then.",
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
					warnNodeScaling(out, plan, res)
				}
				return nil
			}
			res, err := engine.RotateCA(plan, vault, o, time.Now())
			if errors.Is(err, engine.ErrNotAgreed) {
				if !confirmWith(cmd, immediatelyQuestion(plan)) {
					return errors.New("nothing was prepared")
				}
				o.Yes = true
				res, err = engine.RotateCA(plan, vault, o, time.Now())
			}
			if err != nil {
				return err
			}
			switch {
			case res.Ended:
				fmt.Fprintln(out, "[OK] The rotation of the cluster CA is cancelled. No node knew the next CA, and its files are removed.")
				printCA(out, "next CA:", res.Next)
				return nil
			case o.Cancel:
				fmt.Fprintln(out, "[OK] The rotation of the cluster CA is given up. The next apply takes the next CA from the nodes.")
			default:
				fmt.Fprintln(out, "[OK] The rotation of the cluster CA is prepared. No node knows about it.")
			}
			printCARotation(out, res)
			if !o.Cancel {
				fmt.Fprintln(out, "  A plan in another directory that names this CA is not in this list of regions, and the rotation does not reach its nodes.")
				fmt.Fprintln(out, "  Keep a backup of this directory: the next CA and its key are nowhere else.")
				fmt.Fprintln(out, "  The next apply begins the rotation, and each apply does one step of three. Each step restarts the agents.")
			}
			if res.Immediately {
				fmt.Fprintln(out, "[WARN] This version of norca-deployer does one step in each apply, also with --immediately: apply three times")
			}
			warnNodeScaling(out, plan, res)
			return nil
		},
	}
	fl := cmd.Flags()
	fl.BoolVar(&show, "show", false, "Show the rotation and change nothing")
	fl.BoolVar(&o.Cancel, "cancel", false, "Give up the rotation")
	fl.StringVar(&o.CACert, "ca-cert", "", "Certificate file of the next CA, for a CA that the plan names")
	fl.StringVar(&o.CAKey, "ca-key", "", "Key file of the next CA, for a CA that the plan names")
	fl.BoolVar(&o.LostKey, "lost-key", false, "Nobody has the key of the CA of today")
	fl.BoolVar(&o.Immediately, "immediately", false, "All steps in one apply, for a stolen key: machines that are not in the plan lose the cluster")
	fl.BoolVar(&o.Yes, "yes", false, "Do not ask before --immediately")
	return cmd
}

// warnNodeScaling says that the applies of a plan stop, as those machines cannot follow a rotation.
func warnNodeScaling(out io.Writer, plan *config.DeploymentPlan, res *engine.CARotationReport) {
	if ns := plan.NodeScaling; ns != nil && ns.Enabled && !res.GivenUp() {
		fmt.Fprintln(out, "[WARN] A rotation of the cluster CA for a plan with node_scaling is not built yet: apply stops until "+
			"`norca-deployer pki rotate-ca --cancel`")
	}
}

// immediatelyQuestion says what a rotation without waiting costs.
func immediatelyQuestion(plan *config.DeploymentPlan) string {
	q := "One apply does all steps of the rotation, with three rolling restarts of the agents.\n" +
		"Machines that are not in the plan lose the cluster: those of node scaling, and clients that joined by themselves.\n"
	if k := plan.Keyring; k != nil && k.Seal == config.KeyringSealShares {
		q += fmt.Sprintf("The servers need %d unseals, one for each server after each restart.\n", 3*len(plan.Inventory.Masters))
	}
	return q + "Prepare it?"
}

func printCARotation(out io.Writer, res *engine.CARotationReport) {
	printCA(out, "old CA: ", res.Old)
	printCA(out, "next CA:", res.Next)
	fmt.Fprintf(out, "  regions: %s\n", strings.Join(res.Regions, ", "))
	if res.Immediately {
		fmt.Fprintln(out, "  all steps in one apply (--immediately)")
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

func printCA(out io.Writer, name string, ca engine.CAInfo) {
	fmt.Fprintf(out, "  %s %q, valid until %s\n           SHA-256 fingerprint %s\n", name, ca.Name, ca.NotAfter.Format(time.DateOnly), ca.Fingerprint)
}
