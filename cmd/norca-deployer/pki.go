// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca-deployer/internal/engine"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// newPkiCmd builds the `pki` command group (issue-intermediate, issue-node-ca).
func newPkiCmd() *cobra.Command {
	pkiCmd := asGroup(&cobra.Command{
		Use:   "pki",
		Short: "Manage certificates of the cluster CA",
	})
	inter := engine.IntermediateOptions{}
	interCmd := &cobra.Command{
		Use:   "issue-intermediate",
		Args:  usageArgs(cobra.NoArgs),
		Short: "Issue an intermediate CA signed by the cluster CA (for a system with a PKI of its own)",
		Long: "Issues an intermediate CA signed by the cluster CA, with the SPIFFE trust domain of the plan\n" +
			"as URI SAN, into certs/<name>-ca.pem, <name>-ca-key.pem and <name>-ca-chain.pem.\n" +
			"A PKI that must chain up to the cluster CA signs with it.",
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			plan, err := config.LoadFromFile(configFile)
			if err != nil {
				return err
			}
			inter.Force = force
			if inter.Vault, err = vaultIfAvailable(); err != nil {
				return err
			}
			warning, err := engine.SignerWarning(plan, inter.Vault)
			if err != nil {
				return err
			}
			files, err := engine.IssueIntermediate(plan, inter)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "[OK] Intermediate CA %q issued:\n", inter.Name)
			for _, f := range files {
				fmt.Fprintf(out, "  %s\n", f)
			}
			if warning != "" {
				fmt.Fprintf(out, "[WARN] %s\n", warning)
			}
			return nil
		},
	}
	interCmd.Flags().StringVar(&inter.Name, "name", "", "Name of the intermediate, e.g. mesh (required)")
	interCmd.Flags().IntVar(&inter.Years, "years", 5, "Validity in years")
	interCmd.Flags().IntVar(&inter.MaxPathLen, "max-path-len", 1, "CA levels allowed below the intermediate")
	interCmd.Flags().BoolVar(&force, "force", false, "Replace an existing intermediate of the same name")
	_ = interCmd.MarkFlagRequired("name")
	pkiCmd.AddCommand(interCmd)

	nodeCA := engine.NodeCAOptions{}
	nodeCACmd := &cobra.Command{
		Use:   "issue-node-ca",
		Args:  usageArgs(cobra.NoArgs),
		Short: "Issue the name-constrained intermediate CA of a region for nodes that join by themselves",
		Long: "Issues an intermediate CA signed by the cluster CA that may only sign client certificates of\n" +
			"one region (client.<region>.norca, localhost, 127.0.0.1 and URIs of the SPIFFE trust domain),\n" +
			"into certs/node-ca-<region>.pem, node-ca-<region>-key.pem and node-ca-<region>-chain.pem.\n" +
			"An operator that creates nodes (autoscaling) signs their certificates with it, so the key of\n" +
			"the cluster CA stays with the deployer. It cannot sign a server certificate.\n" +
			"There is no revocation: the validity of the node CA (180 days by default, --days) is the bound\n" +
			"on what a stolen key is worth, and it cannot reach beyond the cluster CA.",
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			plan, err := config.LoadFromFile(configFile)
			if err != nil {
				return err
			}
			nodeCA.Force = force
			if nodeCA.Vault, err = vaultIfAvailable(); err != nil {
				return err
			}
			warning, err := engine.SignerWarning(plan, nodeCA.Vault)
			if err != nil {
				return err
			}
			files, err := engine.IssueNodeCA(plan, nodeCA)
			if err != nil {
				return err
			}
			fmt.Fprintln(out, "[OK] Node CA issued:")
			for _, f := range files {
				fmt.Fprintf(out, "  %s\n", f)
			}
			if warning != "" {
				fmt.Fprintf(out, "[WARN] %s\n", warning)
			}
			return nil
		},
	}
	nodeCACmd.Flags().StringVar(&nodeCA.Region, "region", "", "Region of the nodes (default: metadata.region of the plan)")
	nodeCACmd.Flags().IntVar(&nodeCA.Days, "days", 0, fmt.Sprintf("Validity in days (default %d if neither --days nor --years is given)", engine.DefaultNodeCADays))
	nodeCACmd.Flags().IntVar(&nodeCA.Years, "years", 0, "Validity in years (instead of --days)")
	nodeCACmd.Flags().BoolVar(&force, "force", false, "Replace an existing node CA of the region")
	pkiCmd.AddCommand(nodeCACmd)
	pkiCmd.AddCommand(newRotateCACmd(), newSendCACmd(), newRotateLinkRootCmd())

	return pkiCmd
}

// newRotateLinkRootCmd builds pki rotate-link-root.
func newRotateLinkRootCmd() *cobra.Command {
	var immediately bool
	cmd := &cobra.Command{
		Use:   "rotate-link-root",
		Args:  usageArgs(cobra.NoArgs),
		Short: "Start a rotation of the link root of region links (security.region_links.ca AUTO_GENERATE)",
		Long: "Starts a rotation of the link root in ca_dir, on the deployer machine only.\n\n" +
			"By default it prepares the next root now (link-root-next.pem and link-root-next.key), which becomes\n" +
			"the root after security.region_links.activation_delay (default 720h): what apply and gitops daemon do\n" +
			"on their own when a third of the lifetime of the root is left. Commit ca_dir, then apply every region\n" +
			"(or let its daemon run) before the activation, so that each trusts the next root; the first run after\n" +
			"the activation switches the region, and its previous root stays trusted for a day and\n" +
			"previous_root_grace more. If the key of the root is encrypted, the next root needs the same master key.\n\n" +
			"With --immediately (a compromised root) it replaces the root at once and gives up a next root. Each\n" +
			"region moves to the new root at its next apply or daemon pass, and drops the old roots from its link\n" +
			"bundle at once: the links between a region that moved and one that has not fail until every region\n" +
			"has moved. Apply every region right after it.",
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			plan, err := config.LoadFromFile(configFile)
			if err != nil {
				return err
			}
			vault, err := vaultIfAvailable()
			if err != nil {
				return err
			}
			res, err := engine.RotateLinkRoot(plan, vault, immediately, time.Now())
			if err != nil {
				return err
			}
			if immediately {
				fmt.Fprintf(out, "[OK] Link root replaced at once: the new root has the SHA-256 fingerprint %s\n", res.Fingerprint)
				for _, fp := range res.Replaced {
					fmt.Fprintf(out, "  replaced: %s\n", fp)
				}
				fmt.Fprintln(out, "[WARN] The links between a region that moved to the new root and one that has not fail: "+
					"commit ca_dir and apply every region now")
			} else {
				fmt.Fprintf(out, "[OK] Next link root prepared (SHA-256 fingerprint %s): it becomes the root on %s\n",
					res.Fingerprint, res.ActivateAt.Format(time.RFC3339))
				fmt.Fprintln(out, "  Commit ca_dir, and apply every region (or let its gitops daemon run) before then.")
			}
			for _, f := range res.Files {
				fmt.Fprintf(out, "  %s\n", f)
			}
			if vault == nil {
				fmt.Fprintln(out, "[WARN] The new link root key is stored UNENCRYPTED (the next apply with a master key encrypts it; "+
					"'secret create-key' creates one)")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&immediately, "immediately", false,
		"Replace the root at once (a compromised root): links fail until every region is applied")
	return cmd
}
