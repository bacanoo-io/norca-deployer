// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/hashicorp/cronexpr"
	"gopkg.in/yaml.v3"
)

// Format is the syntax of a plan.
type Format string

// The formats of a plan. They use the same keys; JSON is read as YAML.
const (
	FormatYAML Format = "yaml"
	FormatHCL  Format = "hcl"
	FormatJSON Format = "json"
)

// FormatOf returns the format of a plan file by its extension: .hcl is HCL,
// .json is JSON, anything else YAML.
func FormatOf(path string) Format {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".hcl":
		return FormatHCL
	case ".json":
		return FormatJSON
	}
	return FormatYAML
}

// LoadFromFile reads and validates a deployment plan configuration file:
// YAML (.yaml, .yml), HCL (.hcl) or JSON (.json). The formats use the same
// keys. Relative paths of the plan (scripts, key files) are resolved against
// the directory of the file.
func LoadFromFile(path string) (*DeploymentPlan, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read configuration file (%s): %w", path, err)
	}
	plan, err := parse(data, FormatOf(path), filepath.Dir(path), path)
	if err != nil {
		return nil, err
	}
	plan.sources.file = path
	plan.sources.add(path, data)
	return plan, nil
}

// Parse reads a plan from memory, applies the defaults and validates it:
// the way to embed the model in another program, which may hold the plan in
// a database, a request or a form instead of a file. baseDir is the
// directory relative paths of the plan are resolved against ("" for the
// working directory).
func Parse(data []byte, format Format, baseDir string) (*DeploymentPlan, error) {
	return parse(data, format, baseDir, "")
}

// parse is Parse of a plan that filename names in the errors that have a
// line ("" when it is no file).
func parse(data []byte, format Format, baseDir, filename string) (*DeploymentPlan, error) {
	plan := &DeploymentPlan{}
	if err := decodePlan(data, format, filename, plan); err != nil {
		if errors.Is(err, errParser) {
			return nil, fmt.Errorf("%s: %w", cmp.Or(filename, "plan"), err) // it has no other place
		}

		return nil, err
	}

	plan.baseDir = baseDir
	if err := plan.loadInventoryDir(); err != nil {
		return nil, err
	}
	// The values are in place of their references now. The plan does not keep
	// them a second time, where an output could show a secret.
	plan.unusedVariables, plan.vars = plan.vars.unused(), nil
	plan.SetDefaults()

	if err := plan.Validate(); err != nil {
		return nil, fmt.Errorf("configuration validation error: %w", err)
	}
	return plan, nil
}

// decodePlan reads the values of a plan of any format, without its defaults.
func decodePlan(data []byte, format Format, filename string, plan *DeploymentPlan) error {
	switch format {
	case FormatHCL:
		if err := decodeHCL(data, filename, plan); err != nil {
			return fmt.Errorf("invalid HCL syntax: %w", err)
		}
	case FormatYAML, FormatJSON, "":
		if format == FormatJSON {
			data = jsonEscapesForYAML(data)
		}
		if err := decodePlanYAML(data, plan); err != nil {
			return fmt.Errorf("invalid %s syntax: %w", strings.ToUpper(string(orYAML(format))), err)
		}
	default:
		return fmt.Errorf("unknown plan format %q (yaml, hcl or json)", format)
	}

	return nil
}

func orYAML(f Format) Format {
	if f == "" {
		return FormatYAML
	}
	return f
}

// packsKey is the key of the section of the pack manager, which Norca no
// longer has.
const packsKey = "packs"

// errPacksSection refuses a plan that has the packs key.
var errPacksSection = errors.New("packs: the pack manager is gone from Norca, modules of Rigger replace the packs: " +
	"write a rigger section (GitOps bindings go under rigger.gitops or the top-level gitops)")

// federationKey is the key of a block a plan may not have: every region is
// its own cluster, and a plan joins the servers of its own region only.
const federationKey = "federation"

// errFederationBlock refuses a plan that has the federation key.
var errFederationBlock = errors.New("federation is no longer supported: every region is its own cluster; " +
	"remove the federation block")

// libvirtKey is the key of the libvirt block of a plan.
const libvirtKey = "libvirt"

// UnmarshalYAML reads a plan, refuses a key it does not have and notes the
// packs and federation keys, with or without a value: a plan whose packs or
// federation were silently left out would look applied; Validate refuses it
// with its reason.
func (p *DeploymentPlan) UnmarshalYAML(node *yaml.Node) error {
	for _, kv := range mappingPairs(node) {
		switch _, known := fieldByTag(reflect.TypeFor[DeploymentPlan](), kv.key.Value); {
		case kv.key.Value == packsKey:
			p.hasPacksKey = true
		case kv.key.Value == federationKey:
			p.hasFederationKey = true
		case !known:
			return fmt.Errorf("plan (line %d): unknown key %q", kv.key.Line, kv.key.Value)
		case kv.key.Value == libvirtKey && resolveNode(kv.value).ShortTag() == "!!null":
			// Its presence turns libvirt on, but YAML reads an empty key
			// (its keys commented out) as "no libvirt", which removes it
			// from hosts set up before.
			return fmt.Errorf("libvirt (line %d): empty; write libvirt: {} for libvirt with its defaults, or leave the key out", kv.key.Line)
		}
	}

	type plain DeploymentPlan

	return node.Decode((*plain)(p))
}

// SaveToFile serializes the plan to YAML and writes it to disk. The file is
// private to the user because it can hold SSH and become credentials. The
// nodes that come from inventory.dir stay in their files: with a dir, nodes
// that were removed or changed in memory are not saved.
func (p *DeploymentPlan) SaveToFile(path string) error {
	written, err := p.withoutDirNodes()
	if err != nil {
		return fmt.Errorf("failed to write configuration file (%s): %w", path, err)
	}

	data, err := written.marshal()
	if err != nil {
		return fmt.Errorf("failed to serialize YAML: %w", err)
	}

	if err := os.WriteFile(path, data, 0600); err != nil {
		return fmt.Errorf("failed to write configuration file (%s): %w", path, err)
	}
	return nil
}

// marshal writes a plan as YAML that loads to the same plan. The YAML library
// writes a text of many lines as a block, also one that a block cannot hold
// (needsQuotes). In its style with braces it writes every such text in quotes,
// so the plan goes through that style first, and gets its blocks after it.
func (p *DeploymentPlan) marshal() ([]byte, error) {
	data, err := yaml.Marshal(struct {
		Plan *DeploymentPlan `yaml:"plan,flow"`
	}{p})
	if err != nil {
		return nil, err
	}

	doc, err := parseYAML(data)
	if err != nil {
		return nil, err
	}

	plan := childOf(resolveNode(doc), "plan")
	res := plan

	// In a loaded plan a text such as ${var.name} is one that stays. With
	// variables, which only a program can have put there, it is a reference.
	if len(p.Variables) == 0 {
		if res, err = escapeReferences(plan); err != nil {
			return nil, err
		}
	}

	if quoted := useBlocks(res); !quoted && res == plan {
		return yaml.Marshal(p) // the library writes it right, and with fewer quotes
	}

	return yaml.Marshal(res)
}

// useBlocks takes the style with braces from a document, and makes a block of
// each text of many lines that a block can hold. It reports whether another one
// stays in quotes.
func useBlocks(n *yaml.Node) (quoted bool) {
	switch {
	case n.Kind != yaml.ScalarNode:
		n.Style &^= yaml.FlowStyle
	case needsQuotes(n.Value):
		quoted = true
	case strings.Contains(n.Value, "\n"):
		n.Style = yaml.LiteralStyle
	}

	for _, c := range n.Content {
		quoted = useBlocks(c) || quoted
	}

	return quoted
}

// needsQuotes reports whether the YAML library writes a wrong block for a text
// of many lines. Only its beginning counts: of an empty line there the library
// loses the line break, for a space it writes a wrong indentation in a list,
// and it cannot read a tab. The last two letters are line breaks for it too.
func needsQuotes(text string) bool {
	return strings.Contains(text, "\n") && strings.IndexAny(text, " \t\n\u2028\u2029") == 0
}

// SetDefaults populates missing fields with recommended default values.
func (p *DeploymentPlan) SetDefaults() {
	if p.Version == "" {
		p.Version = "norca.io/v1alpha1"
	}
	if p.Kind == "" {
		p.Kind = "DeploymentPlan"
	}
	if p.Metadata.Name == "" {
		p.Metadata.Name = "norca-cluster"
	}
	if p.Metadata.Datacenter == "" {
		p.Metadata.Datacenter = "dc1"
	}
	if p.Metadata.Region == "" {
		p.Metadata.Region = defaultRegion
	}

	// Release defaults
	if p.Release.Version == "" {
		p.Release.Version = "v0.1.0"
	}
	if p.Release.Source == "" {
		p.Release.Source = "official"
	}
	// A custom-url source names its own URL; only the official one has a
	// default.
	if p.Release.DownloadBaseURL == "" && p.Release.Source == ReleaseOfficial {
		p.Release.DownloadBaseURL = "https://github.com/bacanoo-io/norca/releases/download"
	}
	if p.Release.Source == ReleaseHostPackage && p.Release.Package == "" {
		p.Release.Package = "norca"
	}

	// CNI plugin defaults
	if p.CNI == nil {
		p.CNI = &CNIConfig{}
	}
	if p.CNI.Install == nil {
		install := true
		p.CNI.Install = &install
	}
	if p.CNI.Version == "" {
		p.CNI.Version = DefaultCNIVersion
	}
	if p.CNI.Source == "" {
		p.CNI.Source = ReleaseOfficial
	}
	if p.CNI.DownloadBaseURL == "" && p.CNI.Source == ReleaseOfficial {
		p.CNI.DownloadBaseURL = "https://github.com/containernetworking/plugins/releases/download"
	}

	if ns := p.NodeScaling; ns != nil && ns.Machine != nil {
		if ns.Machine.Install == "" {
			ns.Machine.Install = MachineInstallImage
		}
		if ns.Machine.Arch == "" {
			ns.Machine.Arch = "amd64"
		}
		if d := ns.Machine.JoinDownload; d.Official() && d.DownloadBaseURL == "" {
			d.DownloadBaseURL = DefaultJoinDownloadBaseURL
		}
	}

	p.setConsulDefaults()

	// Rolling restart defaults
	if p.Upgrade.MaxParallelClients <= 0 {
		p.Upgrade.MaxParallelClients = 1
	}
	if p.Upgrade.HealthTimeout <= 0 {
		p.Upgrade.HealthTimeout = 180
	}

	// Every region is its own cluster with a token of its own: plans of
	// several regions in one directory must not read each other's token.
	if p.Security.ACL != nil && p.Security.ACL.ManagementTokenOutput == "" {
		p.Security.ACL.ManagementTokenOutput = StateDirName + "/management-token-" + p.Metadata.Region
	}
	if s := p.Security.PKI; s != nil && s.SPIFFE != nil && s.SPIFFE.Enabled && s.SPIFFE.TrustDomain == "" {
		s.SPIFFE.TrustDomain = strings.ToLower(p.Metadata.Name) + ".norca"
		s.SPIFFE.derived = true
	}
	if p.Secrets != nil {
		if p.Secrets.Store == "" {
			p.Secrets.Store = SecretStoreBuiltin
		}
		for i := range p.Secrets.Bootstrap {
			b := &p.Secrets.Bootstrap[i]
			if b.Type == "" {
				b.Type = SecretTypeSecret
			}
			if b.Namespace == "" {
				b.Namespace = "default"
			}
		}
	}
	if a := p.Security.ACL; a != nil {
		for i := range a.Policies {
			if j := a.Policies[i].Job; j != nil && j.Namespace == "" {
				j.Namespace = "default"
			}
		}
	}

	// Network defaults
	if p.Network.Ports.HTTP == 0 {
		p.Network.Ports.HTTP = 4646
	}
	if p.Network.Ports.RPC == 0 {
		p.Network.Ports.RPC = 4647
	}
	if p.Network.Ports.Serf == 0 {
		p.Network.Ports.Serf = 4648
	}
	if p.Network.AdvertiseMode == "" {
		p.Network.AdvertiseMode = "vpn_interface"
	}

	// Platform Path defaults
	if p.Paths.Linux == nil {
		p.Paths.Linux = &PathConfig{}
	}
	p.fillLinuxPathDefaults(p.Paths.Linux)

	if p.Paths.Windows == nil {
		p.Paths.Windows = &PathConfig{}
	}
	p.fillWindowsPathDefaults(p.Paths.Windows)

	// Tuning defaults
	if p.Tuning.CNIMTUMode == "" {
		p.Tuning.CNIMTUMode = "auto"
	}
	if p.Tuning.FileDescriptorLimit == 0 {
		p.Tuning.FileDescriptorLimit = 65536
	}

	// Inventory defaults; client_defaults first, so that the driver default
	// below only applies when neither sets drivers.
	p.applyClientDefaults()
	voterCount := p.voterMasters()
	for i := range p.Inventory.Masters {
		m := &p.Inventory.Masters[i]
		if m.Platform == "" {
			m.Platform = "linux"
		}
		if m.Arch == "" {
			m.Arch = "amd64"
		}
		if m.Connection.Mode == "" {
			m.Connection.Mode = "ssh"
		}
		if m.Connection.SSHPort == 0 {
			m.Connection.SSHPort = 22
		}
		if m.Connection.HostKeyChecking == "" {
			m.Connection.HostKeyChecking = HostKeyTOFU
		}
		if m.ServerSettings == nil {
			m.ServerSettings = &ServerSettings{}
		}
		if m.ServerSettings.BootstrapExpect == 0 {
			m.ServerSettings.BootstrapExpect = voterCount
		}
		if m.ServerSettings.RaftMultiplier == 0 {
			m.ServerSettings.RaftMultiplier = 1
		}
		if m.ServerSettings.LogLevel == "" {
			m.ServerSettings.LogLevel = "INFO"
		}
		// A master with client_settings runs a client, which gets the
		// default drivers like a dedicated client.
		if m.ClientSettings != nil && len(m.ClientSettings.Drivers) == 0 {
			m.ClientSettings.Drivers = DefaultDrivers()
		}
	}

	// A scaled node takes node_scaling.client over client_defaults; with
	// drivers in neither it gets the default ones.
	if ns := p.NodeScaling; ns != nil && (p.ClientDefaults == nil || len(p.ClientDefaults.Drivers) == 0) {
		if ns.Client == nil {
			ns.Client = &ClientSettings{}
		}
		if len(ns.Client.Drivers) == 0 {
			ns.Client.Drivers = DefaultDrivers()
		}
	}

	// The node keys of a decommission entry are completed from the list of
	// installed nodes first (by the engine), so that what the entry leaves
	// empty is the installed node's; SetNodeDefaults fills the rest then.
	for i := range p.Inventory.Decommission {
		d := &p.Inventory.Decommission[i]
		if d.DrainDeadline <= 0 {
			d.DrainDeadline = 600
		}
	}

	for i := range p.Inventory.Bastions {
		p.Inventory.Bastions[i].setDefaults()
	}

	for i := range p.Inventory.Clients {
		c := &p.Inventory.Clients[i]
		if c.Platform == "" {
			c.Platform = "linux"
		}
		if c.Arch == "" {
			c.Arch = "amd64"
		}
		if c.Connection.Mode == "" {
			c.Connection.Mode = "ssh"
		}
		if c.Connection.SSHPort == 0 {
			c.Connection.SSHPort = 22
		}
		if c.Connection.HostKeyChecking == "" {
			c.Connection.HostKeyChecking = HostKeyTOFU
		}
		if c.ClientSettings == nil {
			c.ClientSettings = &ClientSettings{}
		}
		if len(c.ClientSettings.Drivers) == 0 {
			c.ClientSettings.Drivers = DefaultDrivers()
		}
	}
}

// DefaultDrivers are the drivers of a client whose settings and
// client_defaults name none.
func DefaultDrivers() []string { return []string{"docker", "exec"} }

func (p *DeploymentPlan) fillLinuxPathDefaults(pc *PathConfig) {
	if pc.BinDir == "" {
		pc.BinDir = "/usr/local/bin"
	}
	if pc.ConfigDir == "" {
		pc.ConfigDir = "/etc/norca.d"
	}
	if pc.DataDir == "" {
		pc.DataDir = "/var/lib/norca"
	}
	if pc.LogDir == "" {
		pc.LogDir = "/var/log/norca"
	}
	if pc.TLSDir == "" {
		pc.TLSDir = "/etc/norca.d/tls"
	}
	if pc.CNIBinDir == "" {
		pc.CNIBinDir = "/opt/cni/bin"
	}
	if pc.CNIConfigDir == "" {
		pc.CNIConfigDir = "/opt/cni/config"
	}
	if pc.AppsDir == "" {
		pc.AppsDir = "/opt/norca/apps"
	}
	if pc.ProgramsDir == "" {
		pc.ProgramsDir = "/opt/norca/programs"
	}
}

func (p *DeploymentPlan) fillWindowsPathDefaults(pc *PathConfig) {
	if pc.BinDir == "" {
		pc.BinDir = `C:\Program Files\norca\bin`
	}
	if pc.ConfigDir == "" {
		pc.ConfigDir = `C:\ProgramData\norca\config`
	}
	if pc.DataDir == "" {
		pc.DataDir = `C:\ProgramData\norca\data`
	}
	if pc.LogDir == "" {
		pc.LogDir = `C:\ProgramData\norca\logs`
	}
	if pc.TLSDir == "" {
		pc.TLSDir = `C:\ProgramData\norca\config\tls`
	}
	if pc.CNIBinDir == "" {
		pc.CNIBinDir = `C:\Program Files\norca\cni`
	}
	if pc.CNIConfigDir == "" {
		pc.CNIConfigDir = `C:\ProgramData\norca\cni\config`
	}
	if pc.AppsDir == "" {
		pc.AppsDir = `C:\norca\apps`
	}
	if pc.ProgramsDir == "" {
		// Not below C:\norca: every user may change what is created in the
		// root of the drive without rights of its own.
		pc.ProgramsDir = `C:\norca-programs`
	}
}

// Warnings are what validate reports about a valid plan without refusing
// it: what only the facts of the nodes decide, which apply checks before it
// changes anything, the variables that nothing uses, the objects that belong
// in a workbook, and what only the servers decide, which the run of a GitOps
// binding asks them.
func (p *DeploymentPlan) Warnings() []string {
	res := p.variableWarnings()
	if w := p.hostPackagesWarning(); w != "" {
		res = append(res, w)
	}
	if w := p.driverWarning(); w != "" {
		res = append(res, w)
	}
	res = append(res, p.driverOptionWarnings()...)
	if w := p.keyringWarning(); w != "" {
		res = append(res, w)
	}
	if w := p.masterDrainWarning(); w != "" {
		res = append(res, w)
	}
	if w := p.windowsDrainWarning(); w != "" {
		res = append(res, w)
	}
	if w := p.programsWarning(); w != "" {
		res = append(res, w)
	}
	res = append(res, p.windowsVolumeWarnings()...)
	res = append(res, p.libvirtWarnings()...)
	res = append(res, p.autopilotWarnings()...)
	res = append(res, p.workbookWarnings()...)
	// What only the servers decide: a binding run asks them.
	return append(res, p.gitOpsWarnings()...)
}

// Validate verifies logical and structural requirements of the plan.
func (p *DeploymentPlan) Validate() error {
	if p.hasPacksKey {
		return errPacksSection
	}
	if p.hasFederationKey {
		return errFederationBlock
	}

	if len(p.Inventory.Masters) == 0 {
		if dir := p.Inventory.Dir; dir != "" {
			return fmt.Errorf("at least one master (server) node must be specified in the inventory: "+
				"no file of the region %q in %s has masters", p.Metadata.Region, dir)
		}

		return fmt.Errorf("at least one master (server) node must be specified in the inventory")
	}

	voterCount := p.voterMasters()
	if voterCount == 0 {
		return fmt.Errorf("at least one master must have the role %q", ServerRoleVoter)
	}
	for idx, m := range p.Inventory.Masters {
		if m.Host == "" {
			return fmt.Errorf("%s: 'host' field is required", nodeName(RoleMaster, idx, &m))
		}
		if m.ServerSettings == nil {
			continue
		}
		switch m.ServerSettings.Role {
		case "", ServerRoleVoter, ServerRoleStandby, ServerRoleObserver:
		default:
			return fmt.Errorf("%s: role %q must be %s, %s or %s", placeOf(&m, "master["+m.Host+"]"), m.ServerSettings.Role,
				ServerRoleVoter, ServerRoleStandby, ServerRoleObserver)
		}
		if m.ServerSettings.BootstrapExpect != voterCount {
			return fmt.Errorf("%s: bootstrap_expect (%d) does not match the number of masters with the role voter (%d)",
				placeOf(&m, "master["+m.Host+"]"), m.ServerSettings.BootstrapExpect, voterCount)
		}
	}

	for idx, c := range p.Inventory.Clients {
		if c.Host == "" {
			return fmt.Errorf("%s: 'host' field is required", nodeName(RoleClient, idx, &c))
		}
	}

	if err := p.validateAutopilot(); err != nil {
		return err
	}
	if err := p.validateBackup(); err != nil {
		return err
	}
	if err := p.validateMetricsStore(); err != nil {
		return err
	}
	if err := p.validateBus(); err != nil {
		return err
	}
	if err := p.validateRebalancer(); err != nil {
		return err
	}
	for _, validate := range []func() error{
		p.validateMTLS, p.validateKeyring, p.validateAdmission, p.validateAutoscaler,
		p.validateServerDiscovery, p.validateRiggerServer, p.validateSecretsServer,
	} {
		if err := validate(); err != nil {
			return err
		}
	}
	if err := p.validateConsul(); err != nil {
		return err
	}
	if err := p.validateHostPackages(); err != nil {
		return err
	}
	if err := p.validateScripts(); err != nil {
		return err
	}
	if err := p.validateCluster(); err != nil {
		return err
	}
	if err := p.validatePrograms(); err != nil {
		return err
	}
	if err := p.validateNetwork(); err != nil {
		return err
	}
	if err := p.validatePKI(); err != nil {
		return err
	}
	if err := p.validateSPIFFE(); err != nil {
		return err
	}
	if err := p.validateNodeSettings(); err != nil {
		return err
	}
	if err := p.validateHostsSection(); err != nil {
		return err
	}
	if err := p.validateLibvirt(); err != nil {
		return err
	}
	if err := p.validateGitOps(); err != nil {
		return err
	}

	return nil
}

// validateBackup mirrors the checks of the Norca server, which refuses to
// start with an invalid backup block.
func (p *DeploymentPlan) validateBackup() error {
	b := p.Backup
	if b == nil || !b.Enabled {
		return nil
	}
	if b.Destination.Name == "" {
		return fmt.Errorf("backup.destination.name is required")
	}
	if b.Schedule != "" {
		expr, err := cronexpr.Parse(b.Schedule)
		if err != nil {
			return fmt.Errorf("backup.schedule %q: %w", b.Schedule, err)
		}
		if expr.Next(time.Now().UTC()).IsZero() {
			return fmt.Errorf("backup.schedule %q never comes", b.Schedule)
		}
	}
	switch b.Destination.Type {
	case "", "s3":
		if b.Destination.Bucket == "" {
			return fmt.Errorf("backup.destination.bucket is required for an s3 destination")
		}
		if b.Destination.Path != "" {
			return fmt.Errorf("backup.destination.path is for a directory destination; an s3 destination takes bucket and prefix")
		}
	case "directory":
		if !strings.HasPrefix(b.Destination.Path, "/") && !filepath.IsAbs(b.Destination.Path) {
			return fmt.Errorf("backup.destination.path must be an absolute path for a directory destination")
		}
	default:
		return fmt.Errorf("backup.destination.type %q must be s3 or directory", b.Destination.Type)
	}
	if len(b.Encryption.Recipients) == 0 {
		return fmt.Errorf("backup.encryption.recipients: at least one age recipient is required (Norca encrypts every backup)")
	}
	return b.Signing.validate()
}

// validate refuses keys in the place of their files: a private key must not
// be in the plan, nor a part of it in an error.
func (s *BackupSigningConfig) validate() error {
	if s == nil {
		return nil
	}
	if strings.Contains(s.KeyFile, "-----BEGIN") {
		return fmt.Errorf("backup.signing.key_file must be the path of a file, not the key")
	}
	for _, f := range s.TrustedKeys {
		if f == "" {
			return fmt.Errorf("backup.signing.trusted_keys: an entry is empty")
		}
		if strings.Contains(f, "-----BEGIN") {
			return fmt.Errorf("backup.signing.trusted_keys must be the paths of files, not the keys")
		}
	}
	return nil
}

// Server roles of server_settings.role (norca server.role).
const (
	ServerRoleVoter    = "voter"
	ServerRoleStandby  = "standby"
	ServerRoleObserver = "observer"
)

// voterMasters returns the number of masters with the voter role (no role
// is the voter role): the servers that bootstrap the cluster.
func (p *DeploymentPlan) voterMasters() int {
	n := 0
	for _, m := range p.Inventory.Masters {
		if m.ServerSettings == nil || m.ServerSettings.Role == "" || m.ServerSettings.Role == ServerRoleVoter {
			n++
		}
	}
	return n
}
