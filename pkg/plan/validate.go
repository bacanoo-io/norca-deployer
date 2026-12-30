// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"cmp"
	"encoding/base64"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/api/mtls/linkca"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
)

const (
	// StateDirName holds the local state of the deployer next to the
	// configuration file: gossip key, management token, known_hosts and the
	// download cache.
	StateDirName = ".norca-deployer"

	DefaultCNIVersion = "v1.9.1"

	// GossipAutoGenerate generates the gossip key once and keeps it in the
	// state directory.
	GossipAutoGenerate = "AUTO_GENERATE"
)

// SSH host key checking modes.
const (
	HostKeyTOFU   = "tofu"
	HostKeyStrict = "strict"
	HostKeyOff    = "off"
)

var (
	versionTagRe = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.-]+)?$`)
	// releaseTagRe is the tag of a release of Norca or of the CNI plugins:
	// the download URL is <download_base_url>/<version>/, and the tags have
	// the v.
	releaseTagRe = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.-]+)?$`)
	sha256Re     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// locationNameRe is a region or a datacenter.
	locationNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
)

// CheckRegion says whether a cluster can have a region of this name.
func CheckRegion(name string) error {
	if !locationNameRe.MatchString(name) {
		return fmt.Errorf("%q must be letters, digits, '_', '.' or '-' (not first)", name)
	}
	return nil
}

// validateCluster checks the inventory, release, CNI, security and Rigger
// settings that the original validation did not cover.
func (p *DeploymentPlan) validateCluster() error {
	// The region names the file of the installed nodes
	// (nodes-<region>.json) and both go into the agent configuration.
	if err := CheckRegion(p.Metadata.Region); err != nil {
		return fmt.Errorf("metadata.region %w", err)
	}
	if !locationNameRe.MatchString(p.Metadata.Datacenter) {
		return fmt.Errorf("metadata.datacenter %q must be letters, digits, '_', '.' or '-' (not first)", p.Metadata.Datacenter)
	}
	if err := p.validateBastions(); err != nil {
		return err
	}
	seen := map[string]string{}
	reachedAt := reached{}
	check := func(role string, idx int, n *NodeConfig) error {
		what := nodeName(role, idx, n)
		if n.Datacenter != "" && !locationNameRe.MatchString(n.Datacenter) {
			return fmt.Errorf("%s: datacenter %q must be letters, digits, '_', '.' or '-' (not first)", what, n.Datacenter)
		}
		switch n.Platform {
		case "linux", "windows":
		default:
			return fmt.Errorf("%s: platform %q must be linux or windows", what, n.Platform)
		}
		switch n.Arch {
		case "amd64", "arm64", "arm", "386":
		default:
			return fmt.Errorf("%s: arch %q must be amd64, arm64, arm or 386", what, n.Arch)
		}
		switch n.Connection.Mode {
		case "local", "ssh":
		default:
			return fmt.Errorf("%s: connection.mode %s must be local or ssh", what, shownName(n.Connection.Mode))
		}
		switch n.Connection.HostKeyChecking {
		case HostKeyTOFU, HostKeyStrict, HostKeyOff:
		default:
			return fmt.Errorf("%s: connection.host_key_checking %s must be tofu, strict or off", what, shownName(n.Connection.HostKeyChecking))
		}
		if n.Platform == "windows" && n.Connection.Become {
			return fmt.Errorf("%s: become is not supported on Windows nodes (connect as an administrator)", what)
		}
		if err := validateBecome(&n.Connection); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		if err := n.Connection.validateTexts(); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		// The key for the certificate of a decommission entry may come from the
		// list of installed nodes; the engine checks the whole.
		if role != "decommission" {
			if err := n.Connection.ValidateLogin(); err != nil {
				return fmt.Errorf("%s: %w", what, err)
			}
		}
		if err := validateHostFacts(n); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		if err := cmp.Or(validateClusterInterface(n), validateClusterNetwork(n)); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		if err := reachedAt.add(p, what, n, role == "decommission"); err != nil {
			return err
		}
		// A node that leaves gets no rights any more.
		if role != "decommission" {
			if err := p.checkDirs(n); err != nil {
				return fmt.Errorf("%s: %w", what, err)
			}
			if err := p.checkWindowsVolumes(n); err != nil {
				return fmt.Errorf("%s: %w", what, err)
			}
		}
		if err := validateServerSettings(n.ServerSettings); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		for _, key := range nodeKeys(n) {
			if prev, ok := seen[key]; ok {
				return fmt.Errorf("%s: %q is also used by %s", what, key, prev)
			}
			seen[key] = what
		}
		return nil
	}
	for i := range p.Inventory.Masters {
		n := &p.Inventory.Masters[i]
		if err := check("master", i, n); err != nil {
			return err
		}
		if err := p.ValidateBastionOf(&n.Connection); err != nil {
			return fmt.Errorf("%s: %w", nodeName("master", i, n), err)
		}
	}
	for i := range p.Inventory.Clients {
		n := &p.Inventory.Clients[i]
		if err := check("client", i, n); err != nil {
			return err
		}
		if err := p.ValidateBastionOf(&n.Connection); err != nil {
			return fmt.Errorf("%s: %w", nodeName("client", i, n), err)
		}
	}
	// A node to decommission must not be in masters or clients any more
	// (the seen map reports it), and needs its hostname: the cluster knows
	// nodes by name.
	for i := range p.Inventory.Decommission {
		d := &p.Inventory.Decommission[i]
		what := placeOf(&d.NodeConfig, fmt.Sprintf("decommission[%d] (%s)", i, NodeKey(&d.NodeConfig)))
		if d.Host == "" && d.Hostname == "" {
			return fmt.Errorf("%s: host or hostname is required", nodeName("decommission", i, &d.NodeConfig))
		}
		// Role and connection may come from the list of installed nodes;
		// the engine checks that they are known.
		if d.Role != "" && d.Role != RoleMaster && d.Role != RoleClient {
			return fmt.Errorf("%s: role %q must be master or client", what, d.Role)
		}
		if d.Unreachable && d.PurgeData {
			return fmt.Errorf("%s: purge_data needs the machine, and unreachable: true says it is gone; remove one of them", what)
		}
		// The node keys the entry leaves empty come from the installed
		// node or the defaults of a node (SetNodeDefaults); the ones it
		// sets are checked.
		withDefaults := *d
		withDefaults.SetNodeDefaults()
		if err := p.validateBastionKeys(&withDefaults.Connection); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		// A machine that is gone may have left its port to another one, and
		// nothing connects to it.
		if d.Unreachable {
			withDefaults.Connection.ForwardPort = 0
		}
		if err := check("decommission", i, &withDefaults.NodeConfig); err != nil {
			return err
		}
	}

	// Release
	r := &p.Release
	switch r.Source {
	case ReleaseOfficial, ReleaseCustomURL:
		if !releaseTagRe.MatchString(r.Version) {
			return fmt.Errorf("release.version %q must look like v1.2.3", r.Version)
		}
		if err := checkDownloadBaseURL("release", r.Source, r.DownloadBaseURL); err != nil {
			return err
		}
	case ReleaseLocalPath:
		if r.LocalBinaryPath == "" {
			return fmt.Errorf("release.local_binary_path is required for source local-path")
		}
	case ReleaseHostPackage:
		for _, n := range append(append([]NodeConfig{}, p.Inventory.Masters...), p.Inventory.Clients...) {
			if n.Platform == "windows" {
				return fmt.Errorf("release.source host-package cannot install Windows nodes (%s)", placeOf(&n, n.Host))
			}
		}
		// Whether the block of every node's package manager installs it
		// for the node is checked with the facts of the nodes, before the
		// first change.
		if !p.hostPackageListed(r.Package) {
			return fmt.Errorf("release.source host-package: host_packages must install %q (in the block of the package manager of the nodes: host_packages.apt.install, host_packages.dnf.install, host_packages.apk.install)", r.Package)
		}
	default:
		return fmt.Errorf("release.source %q must be official, custom-url, local-path or host-package", r.Source)
	}
	if err := validateChecksums("release", r.ChecksumSHA256, r.ChecksumsSHA256, releasePlatformRe, "linux_amd64, linux_arm64_musl, windows_amd64"); err != nil {
		return err
	}

	// CNI
	if c := p.CNI; c != nil && c.Install != nil && *c.Install {
		switch c.Source {
		case ReleaseOfficial, ReleaseCustomURL:
			if !releaseTagRe.MatchString(c.Version) {
				return fmt.Errorf("cni.version %q must look like v1.9.1", c.Version)
			}
			if err := checkDownloadBaseURL("cni", c.Source, c.DownloadBaseURL); err != nil {
				return err
			}
		case ReleaseLocalPath:
			if c.LocalArchivePath == "" {
				return fmt.Errorf("cni.local_archive_path is required for source local-path")
			}
		default:
			return fmt.Errorf("cni.source %q must be official, custom-url or local-path", c.Source)
		}
		if err := validateChecksums("cni", c.ChecksumSHA256, c.ChecksumsSHA256, cniPlatformRe, "linux_amd64, linux_arm64"); err != nil {
			return err
		}
	}

	// Gossip key
	switch k := p.Security.GossipEncryptionKey; {
	case k == "", k == GossipAutoGenerate, strings.HasPrefix(k, crypto.EncryptedPrefix):
	case strings.HasPrefix(k, "!enc:"):
		return fmt.Errorf("security.gossip_encryption_key is not in the form %s... that norca-deployer secret encrypt writes", crypto.EncryptedPrefix)
	default:
		raw, err := base64.StdEncoding.DecodeString(k)
		if err != nil || (len(raw) != 16 && len(raw) != 24 && len(raw) != 32) {
			return fmt.Errorf("security.gossip_encryption_key must be AUTO_GENERATE, empty, or a base64 key of 16, 24 or 32 bytes")
		}
	}
	if p.Security.VerifyHTTPSClient && !p.Security.TLSEnabled {
		return fmt.Errorf("security.verify_https_client needs tls_enabled")
	}
	if err := p.validateRegionLinks(); err != nil {
		return err
	}

	if err := p.validateRigger(); err != nil {
		return err
	}
	if err := p.validateNodeScaling(); err != nil {
		return err
	}
	if err := p.validateNamespaces(); err != nil {
		return err
	}
	if err := p.validateSecrets(); err != nil {
		return err
	}
	if err := p.validateACLPolicies(); err != nil {
		return err
	}
	return nil
}

// validateRegionLinks checks security.region_links: AUTO_GENERATE with a
// ca_dir, or the files of a link root without one; and a region name that
// has a link trust domain, by the rule of the servers (linkca.TrustDomain).
func (p *DeploymentPlan) validateRegionLinks() error {
	rl := p.Security.RegionLinks
	if rl == nil {
		return nil
	}
	if _, err := linkca.TrustDomain(p.Metadata.Region); err != nil {
		return fmt.Errorf("metadata.region: security.region_links needs a region name that is one DNS label "+
			"of letters, digits and '-' (no '.' or '_'), the link trust domain of the region: %w", err)
	}
	switch _, _, files := linkRootFiles(rl.CA); {
	case rl.CA == LinkCAAutoGenerate:
		if strings.TrimSpace(rl.CADir) == "" {
			return fmt.Errorf("security.region_links.ca_dir is required with ca %s: the directory of the link root, "+
				"shared by the plans of every region", LinkCAAutoGenerate)
		}
	case files:
		if rl.CADir != "" {
			return fmt.Errorf("security.region_links.ca_dir is only for ca %s: with the files of a link root in ca, leave it out",
				LinkCAAutoGenerate)
		}
	default:
		return fmt.Errorf("security.region_links.ca %q must be %s or \"<certificate>,<key>\", the files of a link root",
			rl.CA, LinkCAAutoGenerate)
	}
	return rl.validateRotation()
}

// validateRotation checks the settings of the rotation of the link root:
// only with AUTO_GENERATE, the deployer rotates no root of files named in
// ca.
func (rl *RegionLinksConfig) validateRotation() error {
	if rl.CA != LinkCAAutoGenerate {
		for _, s := range []struct {
			key string
			set bool
		}{
			{"rotate_root_percent_left", rl.RotateRootPercentLeft != 0},
			{"activation_delay", rl.ActivationDelay != ""},
			{"previous_root_grace", rl.PreviousRootGrace != ""},
		} {
			if s.set {
				return fmt.Errorf("security.region_links.%s is only for ca %s: the deployer rotates no link root "+
					"whose files ca names", s.key, LinkCAAutoGenerate)
			}
		}
		return nil
	}
	if rl.RotateRootPercentLeft < 0 || rl.RotateRootPercentLeft > 99 {
		return fmt.Errorf("security.region_links.rotate_root_percent_left %d must be 1 to 99: the percent of the lifetime "+
			"of the link root left when the next root is prepared", rl.RotateRootPercentLeft)
	}
	for _, s := range [][2]string{
		{"activation_delay", rl.ActivationDelay},
		{"previous_root_grace", rl.PreviousRootGrace},
	} {
		if s[1] == "" {
			continue
		}
		if d, err := time.ParseDuration(s[1]); err != nil || d < 0 {
			return fmt.Errorf("security.region_links.%s %q must be a duration of zero or more, such as 720h or 90m", s[0], s[1])
		}
	}
	return nil
}

// checkDownloadBaseURL checks the download_base_url of the release or the
// CNI plugins (what): required for source custom-url, an http(s) URL with a
// host.
func checkDownloadBaseURL(what, source, raw string) error {
	if raw == "" && source == ReleaseCustomURL {
		return fmt.Errorf("%s.download_base_url is required for source custom-url", what)
	}
	if u, err := url.Parse(raw); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("%s.download_base_url %s must be an http(s) URL", what, shownURL(raw))
	}
	return nil
}

// NodeKey identifies a node in the list of installed nodes: its hostname
// (the node name in the cluster), or its host when it has no hostname.
func NodeKey(n *NodeConfig) string {
	if n.Hostname != "" {
		return n.Hostname
	}
	return n.Host
}

// EntryMeans says whether an entry of inventory.decommission is about the node with this name and
// this host. The name decides when the entry has one: the cluster knows the nodes by it, and
// another node can have the address by now. An entry that has only a host can have the name in it.
func EntryMeans(entry *NodeConfig, name, host string) bool {
	if entry.Hostname != "" {
		return entry.Hostname == name
	}
	return entry.Host != "" && (entry.Host == name || hostSpelling(entry.Host) == hostSpelling(host))
}

// nodeName names a node in an error about it: by its file and entry when it
// comes from inventory.dir, else by its role and its place in the plan.
func nodeName(role string, idx int, n *NodeConfig) string {
	name := fmt.Sprintf("%s[%d]", role, idx)
	if address := cmp.Or(n.Host, n.Hostname); address != "" {
		name += " (" + address + ")"
	}
	return placeOf(n, name)
}

// placeOf is the file and entry of a node from inventory.dir with its
// address, or inPlan, the words an error has for a node of the plan.
func placeOf(n *NodeConfig, inPlan string) string {
	if n.Source == "" {
		return inPlan
	}
	if address := cmp.Or(n.Host, n.Hostname); address != "" {
		return n.Source + " (" + address + ")"
	}
	return n.Source
}

// HasConnection reports whether the node entry sets how to connect to it
// (beyond the defaults).
func (c *ConnectionConfig) HasConnection() bool {
	return c.Mode == "local" || c.SSHUser != "" || c.HasLogin() || c.SSHCertificatePath != ""
}

// NodeDatacenter is the datacenter of a node.
func (p *DeploymentPlan) NodeDatacenter(n *NodeConfig) string {
	if n.Datacenter != "" {
		return n.Datacenter
	}
	return p.Metadata.Datacenter
}

// hostPackageListed reports whether a block of host_packages has the
// package.
func (p *DeploymentPlan) hostPackageListed(name string) bool {
	var lists [][]HostPackage
	if apt := p.AptPackages(); apt != nil {
		lists = append(lists, apt.Install)
	}
	if dnf := p.DnfPackages(); dnf != nil {
		lists = append(lists, dnf.Install)
	}
	if apk := p.ApkPackages(); apk != nil {
		lists = append(lists, apk.Install)
	}
	for _, list := range lists {
		for _, hp := range list {
			if hp.Name == name {
				return true
			}
		}
	}
	return false
}

// Escalation methods of connection.become_method.
const (
	BecomeSudo = "sudo"
	BecomeDoas = "doas"
)

func validateBecome(c *ConnectionConfig) error {
	switch c.BecomeMethod {
	case "":
	case BecomeSudo, BecomeDoas:
		if !c.Become {
			return fmt.Errorf("connection.become_method %s needs become: true", c.BecomeMethod)
		}
	default:
		return fmt.Errorf("connection.become_method %s must be sudo or doas", shownName(c.BecomeMethod))
	}
	if c.BecomeMethod == BecomeDoas && c.BecomePassword != "" {
		return fmt.Errorf("connection.become_password cannot be used with become_method doas: doas does not read a password; allow the user without one (permit nopass) or use sudo")
	}
	return nil
}

// validateHostFacts checks the overrides of the detection against the
// drivers the deployer has.
func validateHostFacts(n *NodeConfig) error {
	hf := n.HostFacts
	if hf == nil {
		return nil
	}
	if n.Platform == "windows" {
		return fmt.Errorf("host_facts are for Linux nodes")
	}
	switch hf.Family {
	case "", FamilyDebian, FamilyRHEL, FamilyAlpine:
	default:
		return fmt.Errorf("host_facts.family %q must be debian, rhel or alpine", hf.Family)
	}
	switch hf.PackageManager {
	case "", PackageManagerApt, PackageManagerDnf, PackageManagerApk, PackageManagerNone:
	default:
		return fmt.Errorf("host_facts.package_manager %q must be apt, dnf, apk or none", hf.PackageManager)
	}
	switch hf.Init {
	case "", InitSystemd, InitOpenRC:
	default:
		return fmt.Errorf("host_facts.init %q must be systemd or openrc", hf.Init)
	}
	return nil
}

// agentLogLevels are the log levels the Norca agent takes, in any case.
var agentLogLevels = []string{"TRACE", "DEBUG", "INFO", "WARN", "ERROR", "OFF"}

// validateServerSettings refuses what the Norca agent refuses at its start:
// a raft_multiplier outside 1 to 10, an unknown log level, a
// worker_shutdown_timeout that is no duration or is negative.
func validateServerSettings(s *ServerSettings) error {
	if s == nil {
		return nil
	}
	if s.RaftMultiplier != 0 && (s.RaftMultiplier < 1 || s.RaftMultiplier > 10) {
		return fmt.Errorf("server_settings.raft_multiplier %d must be 1 to 10", s.RaftMultiplier)
	}
	if s.LogLevel != "" && !slices.Contains(agentLogLevels, strings.ToUpper(s.LogLevel)) {
		return fmt.Errorf("server_settings.log_level %s must be one of %s", shownName(s.LogLevel), strings.Join(agentLogLevels, ", "))
	}
	if s.WorkerShutdownTimeout != "" {
		d, err := time.ParseDuration(s.WorkerShutdownTimeout)
		if err != nil {
			return fmt.Errorf("server_settings.worker_shutdown_timeout %s is not a duration such as \"30s\"", shownName(s.WorkerShutdownTimeout))
		}
		if d < 0 {
			return fmt.Errorf("server_settings.worker_shutdown_timeout %q must not be negative", s.WorkerShutdownTimeout)
		}
	}
	return nil
}

// nodeKeys are what tells a node apart: its host, hostname and cluster
// address, an IP address in one spelling and a name in lower case (DNS
// names have no case), each once (a host that is the hostname is one key).
func nodeKeys(n *NodeConfig) []string {
	var keys []string
	for _, k := range []string{n.Host, n.Hostname, n.ClusterAddress} {
		if k == "" {
			continue
		}
		if k = hostSpelling(k); !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	return keys
}

// hostSpelling is the one spelling of a host that comparisons use: that of
// an IP address, or a name in lower case.
func hostSpelling(host string) string {
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	return strings.ToLower(host)
}
