// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/discovery"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// Node scaling: after apply the deployer writes what the node scaling
// operator (norca-nodescaler) needs to create nodes by itself. The operator
// signs the certificate of each node with the node CA and renders the agent
// configuration template below with the node's name, datacenter, pool,
// class and meta (see the package bootstrap of norca-platform).

// NodeScalingBootstrapPath is the path of the Variable with which the operator sets up a
// machine of the region. It has the key of the node CA.
func NodeScalingBootstrapPath(region string) string { return "nodescaler/bootstrap/" + region }

func nodeScalingNetworkPath(region string) string { return "nodescaler/network/" + region }

// joinRecordsPath is where the operator keeps a record of each machine whose certificate
// norca-join renews, under the name of the machine.
func joinRecordsPath(region string) string { return "nodescaler/join/" + region + "/" }

// nodeScalingNamespace is the namespace of the Variables of the operator.
func nodeScalingNamespace(plan *config.DeploymentPlan) string {
	if ns := plan.NodeScaling; ns != nil && ns.Namespace != "" {
		return ns.Namespace
	}
	return config.SystemNamespace
}

// variableStub is a Variable in a list, which has no items.
type variableStub struct {
	Path       string
	ModifyTime int64
}

// nodeScalingSettings are the client settings of a scaled node:
// node_scaling.client over client_defaults.
func nodeScalingSettings(plan *config.DeploymentPlan) *config.ClientSettings {
	cs := &config.ClientSettings{}
	if plan.NodeScaling != nil && plan.NodeScaling.Client != nil {
		c := *plan.NodeScaling.Client
		cs = &c
	}
	if d := plan.ClientDefaults; d != nil {
		cs = config.MergeClientSettings(d, cs)
	}
	return cs
}

// scaledNode is a scaled Linux node of plan, with the client settings its
// template gets.
func scaledNode(plan *config.DeploymentPlan) *config.NodeConfig {
	return &config.NodeConfig{Platform: "linux", ClientSettings: nodeScalingSettings(plan)}
}

// GenerateNodeTemplate returns the agent configuration template of a scaled
// Linux node. It is the configuration of a client of the plan without what
// belongs to one node: the name, datacenter, pool, class and meta are fields
// of the template, the TLS files are where the operator writes them, and the
// addresses are left to the agent, since the address of a machine that does
// not exist yet is not known. The agent takes the one in the range of the
// plan (network.cluster_network), or its private address.
func GenerateNodeTemplate(plan *config.DeploymentPlan) string {
	node := &config.NodeConfig{Platform: "linux"}
	paths := storage.ResolveNodePaths(node, plan)
	cs := nodeScalingSettings(plan)

	var sb strings.Builder
	sb.WriteString("# Norca agent configuration of a scaled node: a template of norca-deployer,\n")
	sb.WriteString("# rendered for each node by norca-nodescaler.\n\n")
	sb.WriteString("name       = {{hcl .Name}}\n")
	sb.WriteString("region     = {{hcl .Region}}\n")
	sb.WriteString("datacenter = {{hcl .Datacenter}}\n")
	sb.WriteString(fmt.Sprintf("data_dir   = %q\n", paths.DataDir))
	sb.WriteString("log_level  = \"INFO\"\n")
	writeLogFile(&sb, plan, paths)
	if drainsOnShutdown(scaledNode(plan), false) {
		// The service of a scaled machine is the one of an inventory
		// client (GenerateInstallScript): its stop sends SIGINT, a restart
		// of norca-deployer SIGTERM.
		sb.WriteString("\n# drain_on_shutdown: a stop with SIGINT (a reboot, systemctl stop) drains\n")
		sb.WriteString("# the node; a restart of norca-deployer sends SIGTERM and does not.\n")
		sb.WriteString(leaveOnInterruptLine + "\n")
	}
	sb.WriteString("\n")

	sb.WriteString("ports {\n")
	sb.WriteString(fmt.Sprintf("  http = %d\n", plan.Network.Ports.HTTP))
	sb.WriteString(fmt.Sprintf("  rpc  = %d\n", plan.Network.Ports.RPC))
	sb.WriteString(fmt.Sprintf("  serf = %d\n", plan.Network.Ports.Serf))
	busPort, busClusterPort := plan.Network.Ports.BusPorts()
	sb.WriteString(fmt.Sprintf("  bus  = %d\n", busPort))
	sb.WriteString(fmt.Sprintf("  bus_cluster = %d\n", busClusterPort))
	sb.WriteString("}\n\n")

	// Only for a range: nobody knows whether the machine gets a card with the name of the other keys of
	// network, and without it the agent would start with no address. hcl writes the template of the
	// agent as a text, so the operator does not run it.
	if card, ok := plan.AddressCard(scaledNode(plan)); ok && card.Network.IsValid() {
		sb.WriteString("advertise {\n")
		sb.WriteString(fmt.Sprintf("  http = {{hcl %q}}\n", discovery.ResolveAdvertiseAddress(plan, scaledNode(plan), plan.Network.Ports.HTTP)))
		sb.WriteString(fmt.Sprintf("  rpc  = {{hcl %q}}\n", discovery.ResolveAdvertiseAddress(plan, scaledNode(plan), plan.Network.Ports.RPC)))
		sb.WriteString("}\n\n")
	}

	sb.WriteString("tls {\n")
	sb.WriteString("  http = true\n")
	sb.WriteString("  rpc  = true\n\n")
	sb.WriteString("  ca_file   = {{hcl .CAFile}}\n")
	sb.WriteString("  cert_file = {{hcl .CertFile}}\n")
	sb.WriteString("  key_file  = {{hcl .KeyFile}}\n\n")
	sb.WriteString(fmt.Sprintf("  verify_server_hostname = %t\n", plan.Security.VerifiesServerHostname()))
	sb.WriteString(fmt.Sprintf("  verify_https_client    = %t\n", plan.Security.VerifyHTTPSClient))
	sb.WriteString("}\n\n")

	if plan.Security.ACL != nil && plan.Security.ACL.Enabled {
		sb.WriteString("acl {\n  enabled = true\n}\n\n")
	}
	// Consul is not set up on a scaled node: it would need a token of its own.
	writeConsul(&sb, nil, "")

	sb.WriteString("client {\n")
	sb.WriteString("  enabled    = true\n")
	sb.WriteString("  node_pool  = {{hcl .Pool}}\n")
	sb.WriteString("{{if .Class}}  node_class = {{hcl .Class}}\n{{end}}")
	sb.WriteString(fmt.Sprintf("  cni_path       = %q\n", paths.CNIBinDir))
	sb.WriteString(fmt.Sprintf("  cni_config_dir = %q\n", paths.CNIConfigDir))
	if cs.NetworkInterface != "" {
		sb.WriteString(fmt.Sprintf("  network_interface = %q\n", cs.NetworkInterface))
	}
	if cs.GCDiskUsageThreshold > 0 {
		sb.WriteString(fmt.Sprintf("  gc_disk_usage_threshold = %d\n", cs.GCDiskUsageThreshold))
	}
	if cs.MaxKillTimeout != "" {
		sb.WriteString(fmt.Sprintf("  max_kill_timeout = %q\n", cs.MaxKillTimeout))
	}
	if plan.Network.DynamicPorts != nil {
		minPort, maxPort := plan.DynamicPortRange()
		sb.WriteString(fmt.Sprintf("  min_dynamic_port = %d\n", minPort))
		sb.WriteString(fmt.Sprintf("  max_dynamic_port = %d\n", maxPort))
	}
	sb.WriteString("\n")
	retryJoin(&sb, plan, plan.Network.Ports.RPC)

	// The meta of the node: the node group's, and the marks of the operator.
	sb.WriteString("\n  meta {\n")
	sb.WriteString("{{range $k, $v := .Meta}}    {{hcl $k}} = {{hcl $v}}\n{{end}}")
	sb.WriteString("  }\n")
	// The meta of the plan's client settings is left out: a scaled node gets
	// its meta from its node group.
	labels := *cs
	labels.Meta = nil
	writeClientLabels(&sb, &labels)

	writeClientOptions(&sb, cs, false)
	// The host volumes, as on an inventory client; the install script of
	// the machine creates their directories.
	sb.WriteString(paths.GenerateHostVolumeBlocks(cs))
	writeClientNorcaBlocks(&sb, cs)
	writeExtra(&sb, cs.Extra)
	sb.WriteString("}\n")

	writePlugins(&sb, cs, false, "")
	return sb.String()
}

// errNoNodeCA is the error of a bootstrap Variable whose node CA was not
// made yet (pki issue-node-ca): the only one that leaves the Variable out
// with a warning.
var errNoNodeCA = errors.New("no node CA")

// nodeScalingBootstrap returns the items of the bootstrap Variable, or an
// error naming what is missing. trusted is the CA file of the machines: the
// one of the nodes, which has two CAs during a rotation.
func nodeScalingBootstrap(plan *config.DeploymentPlan, trusted []byte) (map[string]string, error) {
	region := plan.Metadata.Region
	prefix := filepath.Join(plan.BaseDir(), "certs", "node-ca-"+region)
	nodeCA, err := os.ReadFile(prefix + ".pem")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w for region %s (run `norca-deployer pki issue-node-ca`)", errNoNodeCA, region)
	}
	if err != nil {
		return nil, fmt.Errorf("the node CA of region %s: %w", region, err)
	}
	nodeKey, err := os.ReadFile(prefix + "-key.pem")
	if err != nil {
		return nil, fmt.Errorf("the key of the node CA of region %s: %w", region, err)
	}
	paths := storage.ResolveNodePaths(&config.NodeConfig{Platform: "linux"}, plan)
	items := map[string]string{
		"ca":           string(trusted),
		"node_ca":      string(nodeCA),
		"node_ca_key":  string(nodeKey),
		"agent_config": GenerateNodeTemplate(plan),
		"tls_dir":      paths.TLSDir,
		"config_file":  joinPath(paths, paths.ConfigDir, "norca.hcl"),
		"service":      "norca",
	}
	if v := plan.NodeScaling.Validity; v != "" {
		items["validity"] = v
	}
	// Written only when the plan sets it, so that a plan without the
	// machine block keeps the Variable it had (the operator's default is
	// the same path).
	if m := plan.NodeScaling.Machine; m != nil && m.JoinBinary != "" {
		items[JoinBinaryItem] = m.JoinBinary
	}
	td, err := plan.SPIFFETrustDomain()
	if err != nil {
		return nil, err
	}
	if td != nil {
		items["trust_domain"] = td.Host
	}
	return items, nil
}

// nodeScalingBootstrapItems returns the items of the bootstrap Variable and,
// with node_scaling.machine.install = boot, the install script, which the
// bootstrap of the operator runs at the first boot. The script is for the
// architecture of node_scaling.machine.arch: one Variable per region holds
// one script, so a region scales machines of one architecture at boot (an
// image built with install: image has no such limit).
func (r *Runner) nodeScalingBootstrapItems() (map[string]string, error) {
	items, err := nodeScalingBootstrap(r.plan, r.trustedCAs())
	if err != nil {
		return nil, err
	}
	if r.plan.NodeScaling.Machine.InstallAtBoot() {
		script, err := GenerateInstallScript(r.abortCtx(), r.plan, r.artifacts, MachineScriptOptions{Vault: r.vault})
		if err != nil {
			return nil, fmt.Errorf("the install script: %w", err)
		}
		items[InstallScriptItem] = script
	}
	return items, nil
}

// nodeScalingNetwork returns the items of the network Variable: the firewall
// ranges of the region, which the operator checks the network of a node
// group against.
func nodeScalingNetwork(plan *config.DeploymentPlan) map[string]string {
	items := map[string]string{"cluster_cidrs": "", "api_cidrs": ""}
	if fw := plan.Tuning.Firewall; fw != nil {
		items["cluster_cidrs"] = strings.Join(fw.ClusterCIDRs, ",")
		items["api_cidrs"] = strings.Join(fw.APICIDRs, ",")
	}
	return items
}

// maxVariableSize is the most a Norca Variable holds: its keys and values
// together (maxVariableSize in Norca's structs/variables.go).
const maxVariableSize = 64 << 10

// nodeScalingVariable is a Variable of the node scaling operator.
type nodeScalingVariable struct {
	namespace, path string
	items           map[string]string
}

func (v nodeScalingVariable) label() string { return "Variable " + v.namespace + "/" + v.path }

func (v nodeScalingVariable) body() map[string]any {
	return map[string]any{"Namespace": v.namespace, "Path": v.path, "Items": v.items}
}

func (r *Runner) nodeScalingMarker(v nodeScalingVariable) (string, func(string)) {
	return r.marker("nodescaler", v.namespace+"|"+v.path)
}

// nodeScalingVariables are the Variables that the plan gives the operator.
func (r *Runner) nodeScalingVariables() ([]nodeScalingVariable, error) {
	namespace, region := nodeScalingNamespace(r.plan), r.plan.Metadata.Region
	vars := []nodeScalingVariable{{namespace, nodeScalingNetworkPath(region), nodeScalingNetwork(r.plan)}}
	items, err := r.nodeScalingBootstrapItems()
	switch {
	case errors.Is(err, errNoNodeCA):
		r.printf("    [WARN] node_scaling: the bootstrap is not written: %v\n", err)
	case err != nil:
		return nil, fmt.Errorf("node_scaling: the bootstrap Variable: %w", err)
	default:
		vars = append(vars, nodeScalingVariable{namespace, NodeScalingBootstrapPath(region), items})
	}

	// Norca refuses a Variable whose keys and values are over 64 KiB
	// together; said before anything is sent, with what makes it large.
	for _, v := range vars {
		size := 0
		for k, item := range v.items {
			size += len(k) + len(item)
		}
		if size > maxVariableSize {
			hint := ""
			if _, ok := v.items[InstallScriptItem]; ok {
				hint = fmt.Sprintf(" (the install script of node_scaling.machine.install = boot is %d bytes of it: "+
					"build an image with install = image instead)", len(v.items[InstallScriptItem]))
			}
			return nil, fmt.Errorf("node_scaling: the Variable %s/%s is %d bytes, over the 64 KiB Norca takes%s", namespace, v.path, size, hint)
		}
	}
	return vars, nil
}

// publishNodeScaling writes the Variables of the node scaling operator. A
// Variable is written again only when its items changed since the last
// apply.
func (r *Runner) publishNodeScaling(first *target, token string) error {
	ns := r.plan.NodeScaling
	if ns == nil || !ns.Enabled {
		return nil
	}
	if acl := r.plan.Security.ACL; acl != nil && acl.Enabled && token == "" {
		r.printf("    [WARN] No management token: the node scaling Variables are not written\n")
		return nil
	}
	vars, err := r.nodeScalingVariables()
	if err != nil {
		return err
	}
	cli := first.cli(r, token)
	bootstrap := NodeScalingBootstrapPath(r.plan.Metadata.Region)
	if vars[len(vars)-1].path != bootstrap {
		if err := r.noBootstrap(nodeScalingVariable{namespace: vars[0].namespace, path: bootstrap}); err != nil {
			return err
		}
	}
	for _, v := range vars {
		label, body := v.label(), v.body()
		d := digest(body)
		prev, save := r.nodeScalingMarker(v)
		if prev == d && (v.path != bootstrap || !r.variableWaits()) {
			r.printf("    %s unchanged (skipped)\n", label)
			continue
		}
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		status, out, err := cli.writeSecret(secretWrite{label: label, path: "/v1/var/" + v.path + "?" + url.Values{"namespace": {v.namespace}}.Encode(),
			body: data, secrets: nodeScalingSecrets(v.items), look: lookAtVariable(v.namespace, v.path)})
		switch {
		case err != nil:
			return err
		case status != 200:
			return fmt.Errorf("%s: %s", label, out)
		}
		if v.path == bootstrap {
			if err := r.recordVariable(out, prev == ""); err != nil {
				return fmt.Errorf("%s: %w", label, err)
			}
		}
		save(d)
		r.printf("    [OK] %s written\n", label)
	}
	return nil
}

// nodeScalingSecretItems are the items of the node scaling Variables that
// are secrets. The others (paths, the service name, the agent template)
// stay readable in an error of the server.
var nodeScalingSecretItems = []string{"node_ca_key"}

// nodeScalingSecrets returns the secret items of a Variable, trimmed.
func nodeScalingSecrets(items map[string]string) []string {
	var secrets []string
	for _, k := range nodeScalingSecretItems {
		if v := strings.TrimSpace(items[k]); v != "" {
			secrets = append(secrets, v)
		}
	}
	return secrets
}
