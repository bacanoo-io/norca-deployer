// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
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
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// planFlags are the flags of plan.
type planFlags struct {
	format   string
	offline  bool
	full     bool
	detailed bool
	limit    []string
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
	for _, name := range []string{"full", "detailed-exitcode", "token-file", "limit"} {
		if cmd.Flags().Changed(name) {
			return usageError{fmt.Errorf("--%s does not go with --offline, which reads no node", name)}
		}
	}
	return nil
}

// newPlanCmd builds the `plan` command.
func newPlanCmd() *cobra.Command {
	var flags planFlags
	var format *string  // set below, read when the command runs
	var limit *[]string // this too
	planCmd := &cobra.Command{
		Use:   "plan",
		Short: "Show what apply would change on each node and in the cluster, and change nothing",
		Long: `plan connects to the nodes of the plan as apply does, compares them with the plan
and shows what an apply would change: the files, packages and commands of each node,
which agents restart, what goes from the machine of a node that leaves, and the objects
of the cluster. It changes nothing on a node, in the cluster or beside the plan, with two
exceptions. The cache of the downloads can get new files, and loses parts of downloads
that are older than a day. Private files, with the token of the requests to the servers,
are on the first server for the moment of a request. One can stay there if the connection
breaks, and a later request removes those that are older than an hour.

The sign before a change:
  +  something new
  ~  something that changes
  -  something that goes (in the lines of a file: the line of the node)
  *  a command that runs, or what each apply does anew without a comparison
  ?  something that plan could not compare
  !  a place where an apply stops

The content of a secret is never shown, only that it differs.

The requests to the servers use the token of --token-file, else NORCA_TOKEN, else the
management token that apply stored. A smaller token needs operator:read, node:read if an
entry of inventory.decommission has unreachable: true, and the right to read the namespaces
of the plan, to list the secrets and Variables of secrets.bootstrap, and to read the releases
of the Rigger stack and the jobs, Variables and secrets in it.
For the GitOps bindings it needs to read the Variables gitops/<binding>/status: they say
which bindings an apply leaves out, as they are paused or their version was rejected.
With --limit it needs only agent:read. The plan names what a token may not read.

Exit codes with --detailed-exitcode:
  0  nothing to change
  1  the command failed
  2  there are changes, or something was not reached or not compared; also a command
     line that plan cannot use, which prints an error
  3  an apply would stop at one of its checks, for example because a server was not
     reached, at a node that leaves and was not reached, or at an object of the cluster
An error at a server that was reached counts as not compared. An apply can stop there too.

Without the flag, a plan that ran to its end has the exit code 0. An interrupt prints
the nodes that were compared until then and ends with 130. The nodes are compared after
all of them answered or failed to, so an early interrupt shows no change.

With -o json an error has a document too, which has the key error. With --offline it has none.

With --limit, plan shows what an apply with the same --limit would change, and stops where
that apply stops. It compares the selected nodes, and reads the servers to know whether they
run. The cluster is left out, as such an apply changes nothing in it. The certificates and
keys beside the plan are there, as every apply looks after them.

` + limitHelp + `

With --offline, plan connects to nothing. It shows the content of the plan and the nodes
that earlier applies installed.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			flags.format, flags.limit = *format, *limit
			if err := flags.check(cmd); err != nil {
				return err
			}
			if !flags.offline {
				return runPlan(cmd, &flags)
			}
			plan, err := config.LoadFromFile(configFile)
			if err != nil {
				return err
			}
			vault, err := vaultIfAvailable()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if flags.format == formatText {
				if err := writeText(out, func(w io.Writer) { printPlan(w, plan, true, asItIs) }); err != nil {
					return err
				}
			}
			report, err := engine.InventoryReport(plan, vault)
			if err != nil {
				return err
			}
			if flags.format == formatJSON {
				return writeJSON(out, buildPlanResult(plan, report))
			}
			return writeText(out, func(w io.Writer) { printNodeStatus(w, report, asItIs) })
		},
	}
	format = addOutputFlag(planCmd)
	fl := planCmd.Flags()
	fl.BoolVar(&flags.offline, "offline", false, "Connect to nothing: show the content of the plan and the nodes that earlier applies installed")
	fl.BoolVar(&flags.full, "full", false, "Show every line of a difference; without it a file has at most 40")
	fl.BoolVar(&flags.detailed, "detailed-exitcode", false, "Exit with 2 if there are changes or something was not compared, and with 3 if an apply would stop")
	fl.String("token-file", "", "File with the ACL token for the requests to the servers (default: NORCA_TOKEN, then the stored management token)")
	limit = addLimitFlag(planCmd, "Show only what an apply with the same --limit would change")

	return planCmd
}

// planToken is the token for the requests of a command with the flag --token-file. "" is the
// stored management token. The file can be encrypted, as the token files of the plan can.
func planToken(cmd *cobra.Command, plan *config.DeploymentPlan, vault *crypto.Vault) (string, error) {
	file := cmd.Flags().Lookup("token-file")
	if !file.Changed {
		return strings.TrimSpace(os.Getenv("NORCA_TOKEN")), nil
	}
	name := file.Value.String()
	if name == "" {
		return "", errors.New("--token-file names no file") // an empty variable of a script
	}
	token, ok, err := state.OpenReadOnly(plan, vault).ReadUserSecret(name)
	switch {
	case err != nil:
		return "", fmt.Errorf("--token-file: %w", err)
	case !ok:
		return "", fmt.Errorf("--token-file: %s not found", name)
	case token == "":
		return "", fmt.Errorf("--token-file: %s is empty", name)
	}
	return token, nil
}

// writeText writes a text with one call, so that its error is not lost: a text that is cut
// looks like a whole one.
func writeText(out io.Writer, text func(io.Writer)) error {
	var b bytes.Buffer
	text(&b)
	_, err := out.Write(b.Bytes())
	return err
}

// runPlan reads the nodes and the cluster and prints what an apply would change.
func runPlan(cmd *cobra.Command, flags *planFlags) error {
	limit, err := parseLimit(flags.limit)
	if err != nil {
		return err
	}
	plan, vault, token, err := loadPlan(cmd)
	var selection *engine.Selection
	if err == nil {
		selection, err = limit.Select(plan)
	}
	if err != nil {
		if flags.format == formatJSON {
			read := newPlanReading(unknownStatus(plan), nil, engine.Preview{}, engine.Notes{}, err)
			return errors.Join(err, writeReadJSON(cmd.OutOrStdout(), buildReadResult(plan, unknownStatus(plan), read)))
		}
		return err
	}
	out, stderr := cmd.OutOrStdout(), cmd.ErrOrStderr()
	runner := engine.NewRunner(plan, vault)
	runner.PlanStacks = true
	runner.FullDiff = flags.full
	runner.Selection = selection

	// An entry that fits no installed node is an error here, and for the preview a
	// reason for which an apply stops.
	report, reportErr := engine.InventoryReport(plan, vault)
	report = limitReport(report, selection)
	nodes := limitReport(unknownStatus(plan), selection)
	if flags.format == formatText {
		err := writeText(out, func(w io.Writer) {
			hide := runner.HideSecrets()
			if selection != nil {
				fmt.Fprint(w, limitedTo(selection, hide))
			}
			printPlan(w, plan, false, hide)
			if reportErr == nil {
				printNodeStatus(w, report, hide)
			}
		})
		if err != nil {
			return err
		}
	}

	ctx, stop := interruptReading(cmd.Context(), stderr)
	preview, err := runner.Preview(ctx, token)
	stop()
	read := newPlanReading(nodes, report, preview, runner.Notes(), err)
	if selection != nil {
		read.limitedTo = selection.Names
	}
	if read.err == nil && reportErr != nil && len(read.notes.Refusals) == 0 {
		read.err = reportErr
	}
	for _, w := range read.notes.Warnings {
		fmt.Fprintf(stderr, "[WARN] %s\n", w)
	}

	if flags.format == formatJSON {
		if reportErr != nil {
			report = nodes
		}
		if err := writeReadJSON(out, buildReadResult(plan, report, read)); err != nil {
			return err
		}
	} else if read.err == nil || errors.Is(read.err, context.Canceled) {
		if err := writeText(out, func(w io.Writer) { planText{w: w, full: flags.full}.write(read) }); err != nil {
			return errors.Join(read.err, err)
		}
	}
	if read.err != nil {
		return read.err
	}
	if flags.detailed {
		return read.detailedExit()
	}
	return nil
}

// loadPlan reads the plan and the secrets of the command line. With an error the plan has
// what was read of it.
func loadPlan(cmd *cobra.Command) (plan *config.DeploymentPlan, vault *crypto.Vault, token string, err error) {
	if plan, err = config.LoadFromFile(configFile); err != nil {
		return &config.DeploymentPlan{}, nil, "", err
	}
	if vault, err = vaultIfAvailable(); err != nil {
		return plan, nil, "", err
	}
	token, err = planToken(cmd, plan, vault)
	return plan, vault, token, err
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

// asItIs is the hide of plan --offline, which prints the plan as it is.
func asItIs(s string) string { return s }

// printPlan prints the content of the plan. The values of the metadata of the clients are
// only printed offline: they can have a secret, which nothing marks as one. Each value of the
// plan that the user wrote goes through hide. The words of the program do not: a gap in them
// would tell a password that is such a word.
func printPlan(out io.Writer, plan *config.DeploymentPlan, offline bool, hide func(string) string) {
	fmt.Fprintf(out, "=== Norca Deployment Plan (Dry-Run) ===\n")
	fmt.Fprintf(out, "Cluster Name:    %s (Region: %s, DC: %s)\n", hide(plan.Metadata.Name), hide(plan.Metadata.Region), hide(plan.Metadata.Datacenter))
	fmt.Fprintf(out, "Norca Release:   %s (%s)\n", hide(plan.Release.Version), plan.Release.Source)
	if plan.CNI != nil && plan.CNI.Install != nil && *plan.CNI.Install {
		fmt.Fprintf(out, "CNI Plugins:     %s (%s)\n", hide(plan.CNI.Version), plan.CNI.Source)
	}
	fmt.Fprintf(out, "Rolling Restart: servers one by one, clients %d at a time (health timeout %ds)\n",
		plan.Upgrade.MaxParallelClients, plan.Upgrade.HealthTimeout)
	fmt.Fprintf(out, "Gossip Encrypt:  %t\n", plan.Security.GossipEncryptionKey != "")
	if plan.Network.ClusterNetwork != "" {
		fmt.Fprintf(out, "Cluster Network: %s\n", hide(plan.Network.ClusterNetwork))
	} else {
		fmt.Fprintf(out, "Interface Match: Prefix: %q, Suffix: %q\n", hide(plan.Network.InterfacePrefix), hide(plan.Network.InterfaceSuffix))
	}
	if plan.Network.BindAddress != "" {
		fmt.Fprintf(out, "Listen Address:  %s\n", hide(plan.Network.BindAddress))
	} else {
		fmt.Fprintf(out, "Listen Address:  cluster address of each node (HTTP also on 127.0.0.1)\n")
	}
	printFirewall(out, plan, hide)
	fmt.Fprintf(out, "mTLS Security:   %t (Dynamic Worker Pool cert: %t)\n", plan.Security.TLSEnabled, plan.Security.PKI != nil && plan.Security.PKI.GenerateWorkerPoolCert)
	if td, _ := plan.SPIFFETrustDomain(); td != nil {
		fmt.Fprintf(out, "SPIFFE IDs:      %s/norca/%s/<server|client>/<node>\n", hide(td.String()), hide(plan.Metadata.Region))
	}
	// A plan that reads the nodes has a list of the addresses below.
	address := func(n *config.NodeConfig) string {
		if from := addressLater(plan, n); from != "" && offline {
			return ", address: " + hide(from)
		}
		return ""
	}
	fmt.Fprintf(out, "Master Nodes (%d nodes):\n", len(plan.Inventory.Masters))
	for _, m := range plan.Inventory.Masters {
		fmt.Fprintf(out, "  - %s (%s, %s, mode: %s)%s%s\n", hide(m.Hostname), hide(m.Host), m.Platform, m.Connection.Mode, address(&m), nodeLabels(&m, plan, offline, hide))
	}
	fmt.Fprintf(out, "Client Nodes (%d nodes):\n", len(plan.Inventory.Clients))
	for _, c := range plan.Inventory.Clients {
		fmt.Fprintf(out, "  - %s (%s, %s, mode: %s)%s%s\n", hide(c.Hostname), hide(c.Host), c.Platform, c.Connection.Mode, address(&c), nodeLabels(&c, plan, offline, hide))
	}
	if len(plan.NodePools) > 0 {
		fmt.Fprintf(out, "Node Pools (%d):\n", len(plan.NodePools))
		for _, np := range plan.NodePools {
			fmt.Fprintf(out, "  - %s: %s\n", hide(np.Name), hide(np.Description))
		}
	}
	printSelected(out, plan, hide)
	namespaces := plan.EnsuredNamespaces()
	fmt.Fprintf(out, "Namespaces (%d):\n", len(namespaces))
	for _, ns := range namespaces {
		if ns.Implicit {
			fmt.Fprintf(out, "  - %s: %s (always; created when missing)\n", ns.Name, ns.Description)
			continue
		}
		fmt.Fprintf(out, "  - %s: %s\n", hide(ns.Name), hide(ns.Description))
	}
	if plan.Network.DynamicPorts != nil {
		lo, hi := plan.DynamicPortRange()
		fmt.Fprintf(out, "Dynamic Ports:   %d-%d\n", lo, hi)
	}
	if hp := plan.AptPackages(); hp != nil {
		fmt.Fprintf(out, "APT Repositories (%d):\n", len(hp.Repositories))
		for _, r := range hp.Repositories {
			fmt.Fprintf(out, "  - %s: %s %s %s %s\n", hide(r.Name), hide(r.URI), hide(r.Suite), hide(fmt.Sprint(r.Components)), rolesLabel(r.Roles, nil, hide))
		}
		fmt.Fprintf(out, "Host Packages (%d):\n", len(hp.Install))
		for _, p := range hp.Install {
			version := hide(p.Version)
			if version == "" {
				version = "candidate"
			}
			fmt.Fprintf(out, "  - %s=%s hold=%t %s\n", hide(p.Name), version, p.Hold, rolesLabel(p.Roles, p.Hosts, hide))
		}
	}
	if hp := plan.DnfPackages(); hp != nil {
		fmt.Fprintf(out, "dnf Repositories (%d):\n", len(hp.Repositories))
		for _, r := range hp.Repositories {
			location := hide(r.BaseURL)
			if location == "" {
				location = "metalink " + hide(r.Metalink)
			}
			fmt.Fprintf(out, "  - %s: %s priority=%d %s\n", hide(r.Name), location, r.Priority, rolesLabel(r.Roles, nil, hide))
		}
		fmt.Fprintf(out, "Host Packages of dnf (%d):\n", len(hp.Install))
		for _, p := range hp.Install {
			version := hide(p.Version)
			if version == "" {
				version = "any"
			}
			fmt.Fprintf(out, "  - %s-%s hold=%t %s\n", hide(p.Name), version, p.Hold, rolesLabel(p.Roles, p.Hosts, hide))
		}
	}
	if hp := plan.ApkPackages(); hp != nil {
		fmt.Fprintf(out, "apk Repositories (%d):\n", len(hp.Repositories))
		for _, r := range hp.Repositories {
			tag := ""
			if r.Tagged {
				tag = "@norca-" + hide(r.Name) + " "
			}
			fmt.Fprintf(out, "  - %s: %s%s %s\n", hide(r.Name), tag, hide(r.URL), rolesLabel(r.Roles, nil, hide))
		}
		fmt.Fprintf(out, "Host Packages of apk (%d):\n", len(hp.Install))
		for _, p := range hp.Install {
			name, version := hide(p.Name), hide(p.Version)
			if p.Repository != "" {
				name += "@norca-" + hide(p.Repository)
			}
			if version == "" {
				version = "any"
			}
			fmt.Fprintf(out, "  - %s=%s hold=%t %s\n", name, version, p.Hold, rolesLabel(p.Roles, p.Hosts, hide))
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
			fmt.Fprintf(out, "  - %s: %s %s\n", hide(p.Name), hide(source), rolesLabel(p.Roles, p.Hosts, hide))
		}
	}
	if len(plan.Scripts) > 0 {
		fmt.Fprintf(out, "Scripts (%d):\n", len(plan.Scripts))
		for _, s := range plan.Scripts {
			source := hide(s.Path)
			if source == "" {
				source = "inline"
			}
			fmt.Fprintf(out, "  - %s [%s] %s always=%t %s\n", hide(s.Name), s.Phase, source, s.Always, rolesLabel(s.Roles, s.Hosts, hide))
		}
	}
	if acl := plan.Security.ACL; acl != nil && len(acl.Policies) > 0 {
		fmt.Fprintf(out, "ACL Policies (%d):\n", len(acl.Policies))
		for _, p := range acl.Policies {
			bound := ""
			if p.Job != nil {
				bound = fmt.Sprintf(" (job %s/%s)", hide(p.Job.Namespace), hide(p.Job.JobID))
			}
			fmt.Fprintf(out, "  - %s%s\n", hide(p.Name), bound)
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
			fmt.Fprintf(out, "  - %s %s/%s [%s] (%s)\n", b.Type, hide(b.Namespace), hide(b.Path), hide(strings.Join(sortedKeys(b.Items), ", ")), mode)
		}
	}
	if bindings := plan.AllGitOpsBindings(); len(bindings) > 0 {
		fmt.Fprintf(out, "GitOps Bindings (%d):\n", len(bindings))
		for _, b := range bindings {
			repo := b.EffectiveRepo()
			if b.IsSource() {
				fmt.Fprintf(out, "  - %s: namespace=%s source=%s mode=%s prune=%t\n", hide(b.Name), hide(b.Namespace), hide(gitops.BindingSource(&b)), b.Mode(), b.Prune())
				continue
			}
			fmt.Fprintf(out, "  - %s: namespace=%s provider=%s url=%s branch=%s subpath=%s mode=%s prune=%t\n",
				hide(b.Name), hide(b.Namespace), b.EffectiveProvider(), hide(gitops.SanitizeURL(repo.URL)), hide(repo.Branch), hide(repo.Subpath), b.Mode(), b.Prune())
		}
	}
}

// printNodeStatus prints the plan compared with the nodes installed by earlier applies.
func printNodeStatus(out io.Writer, report []engine.NodeStatus, hide func(string) string) {
	fmt.Fprintf(out, "Node Status (%d):\n", len(report))
	for _, n := range report {
		source := ""
		if n.Source != "" {
			source = " (" + hide(n.Source) + ")"
		}
		fmt.Fprintf(out, "  - %-20s %-15s %-6s %s%s\n", hide(n.Key), hide(n.Host), n.Role, n.Status, source)
	}
}

func rolesLabel(roles, hosts []string, hide func(string) string) string {
	label := "(all nodes)"
	if len(roles) > 0 {
		label = fmt.Sprintf("(roles: %s)", strings.Join(roles, ", "))
	}
	if len(hosts) > 0 {
		label += fmt.Sprintf(" (hosts: %s)", hide(strings.Join(hosts, ", ")))
	}
	return label
}

// printFirewall summarizes who can reach the Norca ports.
func printFirewall(out io.Writer, plan *config.DeploymentPlan, hide func(string) string) {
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
		return hide(strings.Join(list, ", "))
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
		return
	}
	// ufw and firewalld do not close these ports, so the plan says who reaches them.
	reach := "ANY source, also on nodes whose ufw or firewalld denies incoming traffic (set default_deny)"
	if fw.DefaultDeny {
		reach = "only the sources of extra_ports, by the nftables table " + firewall.NFTTable + " on nodes with nft (not filtered without nft)"
	}
	fmt.Fprintf(out, "  Bridge mode:   %s\n", reach)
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
func nodeLabels(n *config.NodeConfig, plan *config.DeploymentPlan, meta bool, hide func(string) string) string {
	cs := n.ClientSettings
	if cs == nil {
		return ""
	}
	var parts []string
	parts = append(parts, "dc="+hide(plan.NodeDatacenter(n)))
	if cs.NodePool != "" {
		parts = append(parts, "pool="+hide(cs.NodePool))
	}
	if cs.NodeClass != "" {
		parts = append(parts, "class="+hide(cs.NodeClass))
	}
	for _, k := range sortedKeys(cs.Meta) {
		label := "meta." + hide(k)
		if meta {
			label += "=" + hide(cs.Meta[k])
		}
		parts = append(parts, label)
	}
	return " [" + strings.Join(parts, " ") + "]"
}
