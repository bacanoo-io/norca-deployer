// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/engine"
	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// planFlags are the flags of plan.
type planFlags struct {
	format    string
	offline   bool
	full      bool
	detailed  bool
	tokenFile string
}

// check refuses a command line that has no meaning. --offline reads no node, so it
// cannot answer what the other flags ask.
func (f *planFlags) check(cmd *cobra.Command) error {
	if err := checkFormat(f.format); err != nil {
		return err
	}
	if !f.offline {
		return nil
	}
	for _, name := range []string{"full", "detailed-exitcode", "token-file"} {
		if cmd.Flags().Changed(name) {
			return usageError{fmt.Errorf("--%s does not go with --offline, which reads no node", name)}
		}
	}
	return nil
}

// newPlanCmd builds the `plan` command.
func newPlanCmd() *cobra.Command {
	var flags planFlags
	var format *string // set below, read when the command runs
	planCmd := &cobra.Command{
		Use:   "plan",
		Short: "Show what apply would change on each node and in the cluster, and change nothing",
		Long: `plan connects to the nodes of the plan as apply does, compares them with the plan
and shows what an apply would change: the files, packages and commands of each node,
which agents restart, and the objects of the cluster. It changes nothing on a node, in
the cluster or beside the plan. Only the cache of the downloads can get new files.

The sign before a change:
  +  something new
  ~  something that changes
  -  something that goes (in the lines of a file: the line of the node)
  *  a command that runs
  ?  something that plan could not compare
  !  a place where an apply stops
In the part of the cluster, - with "not compared" is what each apply looks at anew.

The content of a secret is never shown, only that it differs.

The requests to the servers use the token of --token-file, else NORCA_TOKEN, else the
management token that apply stored. A smaller token needs operator:read, node:read and
the right to read the releases. The plan names what a token may not read.

Exit codes with --detailed-exitcode:
  0  nothing to change
  1  the command failed
  2  there are changes, or something was not reached or not compared; also a command
     line that plan cannot use, which prints an error
  3  an apply would stop, for example because a server was not reached
Without the flag, a plan that ran to its end has the exit code 0. An interrupt prints
what was read until then and ends with 130.

With --offline, plan connects to nothing. It shows the content of the plan and the nodes
that earlier applies installed.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			flags.format = *format
			if err := flags.check(cmd); err != nil {
				return err
			}
			plan, err := config.LoadFromFile(configFile)
			if err != nil {
				return err
			}
			vault, err := vaultIfAvailable()
			if err != nil {
				return err
			}
			if !flags.offline {
				return runPlan(cmd, plan, vault, &flags)
			}
			out := cmd.OutOrStdout()
			if flags.format == formatText {
				printPlan(out, plan, true)
			}
			report, err := engine.InventoryReport(plan, vault)
			if err != nil {
				return err
			}
			if flags.format == formatJSON {
				return writeJSON(out, buildPlanResult(plan, report))
			}
			printNodeStatus(out, report)
			return nil
		},
	}
	format = addOutputFlag(planCmd)
	fl := planCmd.Flags()
	fl.BoolVar(&flags.offline, "offline", false, "Connect to nothing: show the content of the plan and the nodes that earlier applies installed")
	fl.BoolVar(&flags.full, "full", false, "Show every line of a difference; without it a file has at most 40")
	fl.BoolVar(&flags.detailed, "detailed-exitcode", false, "Exit with 2 if there are changes or something was not compared, and with 3 if an apply would stop")
	fl.StringVar(&flags.tokenFile, "token-file", "", "File with the ACL token for the requests to the servers (default: NORCA_TOKEN, then the stored management token)")

	return planCmd
}

// planToken is the token for the requests of a plan. "" is the stored management token.
func planToken(file string) (string, error) {
	if file == "" {
		return strings.TrimSpace(os.Getenv("NORCA_TOKEN")), nil
	}
	data, err := os.ReadFile(file) //nolint:gosec // G304: the user names the file
	if err != nil {
		return "", fmt.Errorf("--token-file: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("--token-file: %s is empty", file)
	}
	return token, nil
}

// runPlan reads the nodes and the cluster and prints what an apply would change.
func runPlan(cmd *cobra.Command, plan *config.DeploymentPlan, vault *crypto.Vault, flags *planFlags) error {
	token, err := planToken(flags.tokenFile)
	if err != nil {
		return err
	}
	out, stderr := cmd.OutOrStdout(), cmd.ErrOrStderr()
	runner := engine.NewRunner(plan, vault)
	runner.PlanStacks = true
	runner.FullDiff = flags.full

	// An entry that fits no installed node is an error here, and for the preview a
	// reason for which an apply stops.
	report, reportErr := engine.InventoryReport(plan, vault)
	if flags.format == formatText {
		var head strings.Builder
		printPlan(&head, plan, false)
		if reportErr == nil {
			printNodeStatus(&head, report)
		}
		if _, err := io.WriteString(out, runner.HideSecrets()(head.String())); err != nil {
			return err
		}
	}

	ctx, stop := interruptReading(cmd.Context(), stderr)
	preview, err := runner.Preview(ctx, token)
	stop()
	read := newPlanReading(plan, preview, runner.Notes(), err)
	if read.err == nil && reportErr != nil && len(read.notes.Refusals) == 0 {
		read.err = reportErr
	}
	for _, w := range read.notes.Warnings {
		fmt.Fprintf(stderr, "[WARN] %s\n", w)
	}

	if flags.format == formatJSON {
		if reportErr != nil {
			report = unknownStatus(plan)
		}
		if err := writeReadJSON(out, buildReadResult(plan, report, read)); err != nil {
			return err
		}
	} else if read.err == nil || errors.Is(read.err, context.Canceled) {
		planText{w: out, full: flags.full}.write(read)
	}
	if read.err != nil {
		return read.err
	}
	if flags.detailed {
		return read.detailedExit()
	}
	return nil
}

// unknownStatus are the nodes of the plan when the nodes that earlier applies installed
// do not fit it.
func unknownStatus(plan *config.DeploymentPlan) []engine.NodeStatus {
	var res []engine.NodeStatus
	add := func(nodes []config.NodeConfig, role string) {
		for i := range nodes {
			res = append(res, engine.NodeStatus{Key: config.NodeKey(&nodes[i]), Host: nodes[i].Host, Role: role, Status: "unknown", Source: nodes[i].Source})
		}
	}
	add(plan.Inventory.Masters, config.RoleMaster)
	add(plan.Inventory.Clients, config.RoleClient)
	return res
}

// printPlan prints the content of the plan. The values of the metadata of the clients are
// only printed with meta: they can have a secret, which nothing marks as one.
func printPlan(out io.Writer, plan *config.DeploymentPlan, meta bool) {
	fmt.Fprintf(out, "=== Norca Deployment Plan (Dry-Run) ===\n")
	fmt.Fprintf(out, "Cluster Name:    %s (Region: %s, DC: %s)\n", plan.Metadata.Name, plan.Metadata.Region, plan.Metadata.Datacenter)
	fmt.Fprintf(out, "Norca Release:   %s (%s)\n", plan.Release.Version, plan.Release.Source)
	if plan.CNI != nil && plan.CNI.Install != nil && *plan.CNI.Install {
		fmt.Fprintf(out, "CNI Plugins:     %s (%s)\n", plan.CNI.Version, plan.CNI.Source)
	}
	fmt.Fprintf(out, "Rolling Restart: servers one by one, clients %d at a time (health timeout %ds)\n",
		plan.Upgrade.MaxParallelClients, plan.Upgrade.HealthTimeout)
	fmt.Fprintf(out, "Gossip Encrypt:  %t\n", plan.Security.GossipEncryptionKey != "")
	fmt.Fprintf(out, "Interface Match: Prefix: %q, Suffix: %q\n", plan.Network.InterfacePrefix, plan.Network.InterfaceSuffix)
	if plan.Network.BindAddress != "" {
		fmt.Fprintf(out, "Listen Address:  %s\n", plan.Network.BindAddress)
	} else {
		fmt.Fprintf(out, "Listen Address:  cluster address of each node (HTTP also on 127.0.0.1)\n")
	}
	printFirewall(out, plan)
	fmt.Fprintf(out, "mTLS Security:   %t (Dynamic Worker Pool cert: %t)\n", plan.Security.TLSEnabled, plan.Security.PKI != nil && plan.Security.PKI.GenerateWorkerPoolCert)
	if td, _ := plan.SPIFFETrustDomain(); td != nil {
		fmt.Fprintf(out, "SPIFFE IDs:      %s/norca/%s/<server|client>/<node>\n", td, plan.Metadata.Region)
	}
	fmt.Fprintf(out, "Master Nodes (%d nodes):\n", len(plan.Inventory.Masters))
	for _, m := range plan.Inventory.Masters {
		fmt.Fprintf(out, "  - %s (%s, %s, mode: %s)%s\n", m.Hostname, m.Host, m.Platform, m.Connection.Mode, nodeLabels(&m, plan, meta))
	}
	fmt.Fprintf(out, "Client Nodes (%d nodes):\n", len(plan.Inventory.Clients))
	for _, c := range plan.Inventory.Clients {
		fmt.Fprintf(out, "  - %s (%s, %s, mode: %s)%s\n", c.Hostname, c.Host, c.Platform, c.Connection.Mode, nodeLabels(&c, plan, meta))
	}
	if len(plan.NodePools) > 0 {
		fmt.Fprintf(out, "Node Pools (%d):\n", len(plan.NodePools))
		for _, np := range plan.NodePools {
			fmt.Fprintf(out, "  - %s: %s\n", np.Name, np.Description)
		}
	}
	namespaces := plan.EnsuredNamespaces()
	fmt.Fprintf(out, "Namespaces (%d):\n", len(namespaces))
	for _, ns := range namespaces {
		mode := ""
		if ns.Implicit {
			mode = " (always; created when missing)"
		}
		fmt.Fprintf(out, "  - %s: %s%s\n", ns.Name, ns.Description, mode)
	}
	if plan.Network.DynamicPorts != nil {
		lo, hi := plan.DynamicPortRange()
		fmt.Fprintf(out, "Dynamic Ports:   %d-%d\n", lo, hi)
	}
	if hp := plan.AptPackages(); hp != nil {
		fmt.Fprintf(out, "APT Repositories (%d):\n", len(hp.Repositories))
		for _, r := range hp.Repositories {
			fmt.Fprintf(out, "  - %s: %s %s %v %s\n", r.Name, r.URI, r.Suite, r.Components, rolesLabel(r.Roles, nil))
		}
		fmt.Fprintf(out, "Host Packages (%d):\n", len(hp.Install))
		for _, p := range hp.Install {
			version := p.Version
			if version == "" {
				version = "candidate"
			}
			fmt.Fprintf(out, "  - %s=%s hold=%t %s\n", p.Name, version, p.Hold, rolesLabel(p.Roles, p.Hosts))
		}
	}
	if hp := plan.DnfPackages(); hp != nil {
		fmt.Fprintf(out, "dnf Repositories (%d):\n", len(hp.Repositories))
		for _, r := range hp.Repositories {
			location := r.BaseURL
			if location == "" {
				location = "metalink " + r.Metalink
			}
			fmt.Fprintf(out, "  - %s: %s priority=%d %s\n", r.Name, location, r.Priority, rolesLabel(r.Roles, nil))
		}
		fmt.Fprintf(out, "Host Packages of dnf (%d):\n", len(hp.Install))
		for _, p := range hp.Install {
			version := p.Version
			if version == "" {
				version = "any"
			}
			fmt.Fprintf(out, "  - %s-%s hold=%t %s\n", p.Name, version, p.Hold, rolesLabel(p.Roles, p.Hosts))
		}
	}
	if hp := plan.ApkPackages(); hp != nil {
		fmt.Fprintf(out, "apk Repositories (%d):\n", len(hp.Repositories))
		for _, r := range hp.Repositories {
			tag := ""
			if r.Tagged {
				tag = "@norca-" + r.Name + " "
			}
			fmt.Fprintf(out, "  - %s: %s%s %s\n", r.Name, tag, r.URL, rolesLabel(r.Roles, nil))
		}
		fmt.Fprintf(out, "Host Packages of apk (%d):\n", len(hp.Install))
		for _, p := range hp.Install {
			name, version := p.Name, p.Version
			if p.Repository != "" {
				name += "@norca-" + p.Repository
			}
			if version == "" {
				version = "any"
			}
			fmt.Fprintf(out, "  - %s=%s hold=%t %s\n", name, version, p.Hold, rolesLabel(p.Roles, p.Hosts))
		}
	}
	if len(plan.Programs) > 0 {
		fmt.Fprintf(out, "Programs (%d):\n", len(plan.Programs))
		for _, p := range plan.Programs {
			source := p.File
			if source == "" {
				// The query of a URL can have a token.
				source, _, _ = strings.Cut(p.URL, "?")
			}
			fmt.Fprintf(out, "  - %s: %s %s\n", p.Name, source, rolesLabel(p.Roles, p.Hosts))
		}
	}
	if len(plan.Scripts) > 0 {
		fmt.Fprintf(out, "Scripts (%d):\n", len(plan.Scripts))
		for _, s := range plan.Scripts {
			source := s.Path
			if source == "" {
				source = "inline"
			}
			fmt.Fprintf(out, "  - %s [%s] %s always=%t %s\n", s.Name, s.Phase, source, s.Always, rolesLabel(s.Roles, s.Hosts))
		}
	}
	if acl := plan.Security.ACL; acl != nil && len(acl.Policies) > 0 {
		fmt.Fprintf(out, "ACL Policies (%d):\n", len(acl.Policies))
		for _, p := range acl.Policies {
			bound := ""
			if p.Job != nil {
				bound = fmt.Sprintf(" (job %s/%s)", p.Job.Namespace, p.Job.JobID)
			}
			fmt.Fprintf(out, "  - %s%s\n", p.Name, bound)
		}
	}
	if s := plan.Secrets; s != nil && len(s.Bootstrap) > 0 {
		fmt.Fprintf(out, "Bootstrap Secrets (%d, store %s):\n", len(s.Bootstrap), s.Store)
		for _, b := range s.Bootstrap {
			mode := "create once"
			if b.Overwrite {
				mode = "overwrite on change"
			}
			if b.Type == config.SecretTypeSecret && s.Store == config.SecretStoreExternal {
				mode = "skipped: external store"
			}
			fmt.Fprintf(out, "  - %s %s/%s [%s] (%s)\n", b.Type, b.Namespace, b.Path, strings.Join(sortedKeys(b.Items), ", "), mode)
		}
	}
	if bindings := plan.AllGitOpsBindings(); len(bindings) > 0 {
		fmt.Fprintf(out, "GitOps Bindings (%d):\n", len(bindings))
		for _, b := range bindings {
			repo := b.EffectiveRepo()
			if b.IsSource() {
				fmt.Fprintf(out, "  - %s: namespace=%s source=%s mode=%s prune=%t\n", b.Name, b.Namespace, gitops.BindingSource(&b), b.Mode(), b.Prune())
				continue
			}
			fmt.Fprintf(out, "  - %s: namespace=%s provider=%s url=%s branch=%s subpath=%s mode=%s prune=%t\n",
				b.Name, b.Namespace, b.EffectiveProvider(), gitops.SanitizeURL(repo.URL), repo.Branch, repo.Subpath, b.Mode(), b.Prune())
		}
	}
}

// printNodeStatus prints the plan compared with the nodes installed by earlier applies.
func printNodeStatus(out io.Writer, report []engine.NodeStatus) {
	fmt.Fprintf(out, "Node Status (%d):\n", len(report))
	for _, n := range report {
		source := ""
		if n.Source != "" {
			source = " (" + n.Source + ")"
		}
		fmt.Fprintf(out, "  - %-20s %-15s %-6s %s%s\n", n.Key, n.Host, n.Role, n.Status, source)
	}
}

func rolesLabel(roles, hosts []string) string {
	label := "(all nodes)"
	if len(roles) > 0 {
		label = fmt.Sprintf("(roles: %s)", strings.Join(roles, ", "))
	}
	if len(hosts) > 0 {
		label += fmt.Sprintf(" (hosts: %s)", strings.Join(hosts, ", "))
	}
	return label
}

// printFirewall summarizes who can reach the Norca ports.
func printFirewall(out io.Writer, plan *config.DeploymentPlan) {
	if !plan.Tuning.ApplyFirewallRules {
		fmt.Fprintf(out, "Firewall:        not managed\n")
		return
	}
	fw := plan.Tuning.Firewall
	if fw == nil {
		fw = &config.FirewallConfig{}
	}
	from := func(list []string) string {
		if len(list) == 0 {
			return "ANY source"
		}
		return strings.Join(list, ", ")
	}
	eph := fw.EphemeralCIDRs
	if len(eph) == 0 {
		eph = fw.ClusterCIDRs
	}
	fmt.Fprintf(out, "Firewall:        Linux nodes, default deny: %t\n", fw.DefaultDeny)
	fmt.Fprintf(out, "  HTTP API:      %s\n", from(fw.APICIDRs))
	fmt.Fprintf(out, "  RPC, Serf:     %s\n", from(fw.ClusterCIDRs))
	if plan.Tuning.OpenEphemeralPorts {
		fmt.Fprintf(out, "  Allocations:   %s\n", from(eph))
		if len(eph) > 0 {
			fmt.Fprintf(out, "  Bridge mode:   %s\n", bridgeModeFilter(fw.DefaultDeny))
		}
	}
}

// bridgeModeFilter says where the sources of the allocation ports limit
// bridge mode too: the forward rules of ufw and firewalld do not, as the
// client's CNI chain accepts every source first; the nftables table of the
// deployer does.
func bridgeModeFilter(defaultDeny bool) string {
	if defaultDeny {
		return "the same sources, by the nftables table " + firewall.NFTTable + " on nodes with nft (not filtered without nft)"
	}
	return "the same sources, by the nftables table " + firewall.NFTTable + " on nodes with nft whose ufw or firewalld " +
		"denies incoming traffic; not filtered elsewhere (set default_deny)"
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// nodeLabels describes the scheduling labels of a node that runs a client.
func nodeLabels(n *config.NodeConfig, plan *config.DeploymentPlan, meta bool) string {
	cs := n.ClientSettings
	if cs == nil {
		return ""
	}
	var parts []string
	parts = append(parts, "dc="+plan.NodeDatacenter(n))
	if cs.NodePool != "" {
		parts = append(parts, "pool="+cs.NodePool)
	}
	if cs.NodeClass != "" {
		parts = append(parts, "class="+cs.NodeClass)
	}
	for _, k := range sortedKeys(cs.Meta) {
		label := "meta." + k
		if meta {
			label += "=" + cs.Meta[k]
		}
		parts = append(parts, label)
	}
	return " [" + strings.Join(parts, " ") + "]"
}
