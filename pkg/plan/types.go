// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"cmp"
	"path/filepath"
	"strings"
	"time"
)

// DeploymentPlan represents the entire cluster deployment plan.
type DeploymentPlan struct {
	Version  string         `yaml:"version" json:"version"`
	Kind     string         `yaml:"kind" json:"kind"`
	Metadata MetadataConfig `yaml:"metadata" json:"metadata"`
	// Variables are values that the plan and the files of its inventory
	// directory use as "${var.name}": texts, numbers, booleans and lists of
	// them. They are put in place of their references while a plan is
	// loaded, and a loaded plan has none here.
	Variables map[string]any `yaml:"variables,omitempty" json:"variables,omitempty"`

	Release  ReleaseConfig  `yaml:"release" json:"release"`
	Paths    PlatformPaths  `yaml:"paths,omitempty" json:"paths,omitempty"`
	Tuning   TuningConfig   `yaml:"tuning,omitempty" json:"tuning,omitempty"`
	Network  NetworkConfig  `yaml:"network" json:"network"`
	Security SecurityConfig `yaml:"security" json:"security"`
	Backup   *BackupConfig  `yaml:"backup,omitempty" json:"backup,omitempty"`
	// Autopilot is the standby part of the autopilot configuration of the
	// region: target_voters and the failover times of standby servers.
	Autopilot *AutopilotConfig `yaml:"autopilot,omitempty" json:"autopilot,omitempty"`
	// MetricsStore is the metrics_store block of every server.
	MetricsStore *MetricsStoreConfig `yaml:"metrics_store,omitempty" json:"metrics_store,omitempty"`
	// Bus is the bus block of every server: settings of the system bus.
	Bus *BusConfig `yaml:"bus,omitempty" json:"bus,omitempty"`
	// Rebalancer is the rebalancer block of every server: the rebalancer of
	// the leader that drains the nodes of fragmented pools.
	Rebalancer *RebalancerConfig `yaml:"rebalancer,omitempty" json:"rebalancer,omitempty"`
	// MTLS is the mtls block of every server: the native mTLS certificate
	// authority of the region.
	MTLS *MTLSConfig `yaml:"mtls,omitempty" json:"mtls,omitempty"`
	// Keyring is the keyring block of every server: the seal of the
	// keyring.
	Keyring *KeyringConfig `yaml:"keyring,omitempty" json:"keyring,omitempty"`
	// Admission is the admission block of every server: the admission
	// webhooks, with their files uploaded to the servers.
	Admission *AdmissionConfig `yaml:"admission,omitempty" json:"admission,omitempty"`
	// Autoscaler is the autoscaler block of every server: the built-in
	// autoscaler of the leader.
	Autoscaler *AutoscalerConfig `yaml:"autoscaler,omitempty" json:"autoscaler,omitempty"`
	// NativeServiceDiscovery is the native_service_discovery block of every
	// server.
	NativeServiceDiscovery *ServerDiscoveryConfig `yaml:"native_service_discovery,omitempty" json:"native_service_discovery,omitempty"`
	// Tree is a tree of norca-deployer workbook that apply applies after the
	// rigger section (platform-management-design.md §3).
	Tree *TreeStage `yaml:"workbook,omitempty" json:"workbook,omitempty"`
	// Rigger is a stack of Rigger, the package manager of Norca, and the
	// GitOps bindings (rigger.gitops).
	Rigger *RiggerConfig `yaml:"rigger,omitempty" json:"rigger,omitempty"`
	// GitOps are GitOps bindings, as rigger.gitops.
	GitOps       *GitOpsConfig  `yaml:"gitops,omitempty" json:"gitops,omitempty"`
	CNI          *CNIConfig     `yaml:"cni,omitempty" json:"cni,omitempty"`
	Upgrade      UpgradeConfig  `yaml:"upgrade,omitempty" json:"upgrade,omitempty"`
	Consul       *ConsulConfig  `yaml:"consul,omitempty" json:"consul,omitempty"`
	HostPackages *HostPackages  `yaml:"host_packages,omitempty" json:"host_packages,omitempty"`
	Libvirt      *LibvirtConfig `yaml:"libvirt,omitempty" json:"libvirt,omitempty"`
	// Storage are file systems that the deployer makes on empty disks of the
	// nodes and mounts.
	Storage []StorageConfig `yaml:"storage,omitempty" json:"storage,omitempty"`
	// Hosts are names written into /etc/hosts of the Linux nodes.
	Hosts   *HostsConfig   `yaml:"hosts,omitempty" json:"hosts,omitempty"`
	Scripts []ScriptConfig `yaml:"scripts,omitempty" json:"scripts,omitempty"`
	// Programs are standalone programs placed on the nodes.
	Programs []ProgramConfig `yaml:"programs,omitempty" json:"programs,omitempty"`
	Secrets  *SecretsConfig  `yaml:"secrets,omitempty" json:"secrets,omitempty"`
	// ClientDefaults are merged into the client_settings of every node
	// that runs a client; the node's own settings win.
	ClientDefaults *ClientSettings `yaml:"client_defaults,omitempty" json:"client_defaults,omitempty"`
	// NodePools describes node pools (created after the cluster is up; a
	// pool named by a node is also created when the node registers).
	NodePools []NodePoolConfig `yaml:"node_pools,omitempty" json:"node_pools,omitempty"`
	// Namespaces are created after the cluster is up, before the secrets
	// and the Rigger stack. The namespace of the Norca operators
	// (norca-system) is always created; these are added to it.
	Namespaces []NamespaceConfig `yaml:"namespaces,omitempty" json:"namespaces,omitempty"`
	// NodeScaling publishes what the node scaling operator needs to create
	// nodes by itself: the bootstrap template of the region and the
	// firewall ranges.
	NodeScaling *NodeScalingConfig `yaml:"node_scaling,omitempty" json:"node_scaling,omitempty"`
	Inventory   InventoryConfig    `yaml:"inventory" json:"inventory"`

	// baseDir is the directory of the loaded configuration file; relative
	// script paths are resolved against it.
	baseDir string

	// sources are the files that the plan was made of (SourceChanged).
	sources planSources

	// hasPacksKey notes that the loaded plan has the packs key, the section
	// of the pack manager Norca no longer has. Validate refuses such a plan.
	hasPacksKey bool

	// hasFederationKey notes that the loaded plan has the federation key.
	// Validate refuses such a plan: every region is its own cluster.
	hasFederationKey bool

	// vars are the variables of the plan while it is loaded, nil after that.
	vars *variables

	// unusedVariables are the names of the variables that nothing used.
	unusedVariables []string

	// dirDriverOptions are the driver options that the nodes of a role have
	// from the defaults of inventory.dir and from client_defaults.
	dirDriverOptions map[string]*DriverOptions
}

// AllGitOpsBindings returns the GitOps bindings of rigger.gitops and of the
// top-level gitops.
func (p *DeploymentPlan) AllGitOpsBindings() []GitOpsBinding {
	var res []GitOpsBinding
	if p.Rigger != nil {
		res = append(res, p.Rigger.GitOps.AllBindings()...)
	}
	return append(res, p.GitOps.AllBindings()...)
}

// Node roles used by the role filters of host packages and scripts.
const (
	RoleMaster = "master"
	RoleClient = "client"
)

// Script phases, in execution order on a node.
const (
	PhasePreInstall   = "pre_install"   // after connecting, before tuning and directories
	PhasePostPackages = "post_packages" // after the host packages are installed
	PhasePostInstall  = "post_install"  // after the Norca service is (re)started
)

// HostPackages installs packages on the Linux nodes before the Norca agent is
// configured: one block per package manager. A node takes only the block of
// its package manager (detected, or host_facts.package_manager).
type HostPackages struct {
	// UpdateCache refreshes the package index before installing (default
	// true).
	UpdateCache *bool `yaml:"update_cache,omitempty" json:"update_cache,omitempty"`
	// LockTimeout is the wait for the lock of the package manager in
	// seconds (default 300).
	LockTimeout int `yaml:"lock_timeout,omitempty" json:"lock_timeout,omitempty"`

	// Apt are the packages of the nodes whose package manager is apt
	// (Debian, Ubuntu).
	Apt *AptPackages `yaml:"apt,omitempty" json:"apt,omitempty"`
	// Dnf are the packages of the nodes whose package manager is dnf
	// (RHEL, Rocky Linux, AlmaLinux).
	Dnf *DnfPackages `yaml:"dnf,omitempty" json:"dnf,omitempty"`
	// Apk are the packages of the nodes whose package manager is apk
	// (Alpine).
	Apk *ApkPackages `yaml:"apk,omitempty" json:"apk,omitempty"`

	// The keys below are refused by Validate, with the reason: the lists
	// of earlier plans moved into apt. They are fields so that YAML and HCL
	// do not drop them silently.
	MovedRepositories []any `yaml:"repositories,omitempty" json:"repositories,omitempty"`
	MovedInstall      []any `yaml:"install,omitempty" json:"install,omitempty"`
}

// AptPackages are the APT repositories and the packages of the nodes whose
// package manager is apt.
type AptPackages struct {
	Repositories []AptRepository `yaml:"repositories,omitempty" json:"repositories,omitempty"`
	Install      []HostPackage   `yaml:"install,omitempty" json:"install,omitempty"`
}

// AptRepository is written as a deb822 source with its own keyring
// (/etc/apt/sources.list.d/norca-<name>.sources, /etc/apt/keyrings/norca-<name>.asc).
type AptRepository struct {
	Name          string   `yaml:"name" json:"name"`
	URI           string   `yaml:"uri" json:"uri"`
	Suite         string   `yaml:"suite" json:"suite"`                                     // e.g. "bookworm" or "stable"; "./" for flat repositories
	Components    []string `yaml:"components,omitempty" json:"components,omitempty"`       // e.g. ["main"]; empty for flat repositories
	Architectures []string `yaml:"architectures,omitempty" json:"architectures,omitempty"` // e.g. ["amd64"]; empty = all
	Key           string   `yaml:"key,omitempty" json:"key,omitempty"`                     // ASCII-armored public key (inline)
	KeyFile       string   `yaml:"key_file,omitempty" json:"key_file,omitempty"`           // ASCII-armored or binary key on the deployer machine
	Roles         []string `yaml:"roles,omitempty" json:"roles,omitempty"`                 // "master", "client"; empty = all nodes

	// PinPriority writes an APT preference for the packages of this
	// repository (/etc/apt/preferences.d/norca-<name>.pref); 0 = no pin.
	// A priority above 1000 also allows downgrades to the versions of
	// this repository.
	PinPriority int      `yaml:"pin_priority,omitempty" json:"pin_priority,omitempty"`
	PinPackages []string `yaml:"pin_packages,omitempty" json:"pin_packages,omitempty"` // default: all packages ("*")
	// PinRelease pins by release fields (e.g. "n=bookworm-backports" or
	// "o=Vendor,a=stable") instead of the origin host. An origin pin applies
	// to every repository on the same host.
	PinRelease string `yaml:"pin_release,omitempty" json:"pin_release,omitempty"`

	// Auth is written to /etc/apt/auth.conf.d/norca-<name>.conf (0600).
	Auth *RepositoryAuth `yaml:"auth,omitempty" json:"auth,omitempty"`
}

// RepositoryAuth are the credentials of a repository.
type RepositoryAuth struct {
	Username string `yaml:"username" json:"username"`
	Password string `yaml:"password" json:"password"` // may be an !enc:v1 secret
}

// DnfPackages are the dnf repositories and the packages of the nodes whose
// package manager is dnf.
type DnfPackages struct {
	Repositories []DnfRepository `yaml:"repositories,omitempty" json:"repositories,omitempty"`
	Install      []HostPackage   `yaml:"install,omitempty" json:"install,omitempty"`
}

// DnfRepository is written as a repository file with its own key
// (/etc/yum.repos.d/norca-<name>.repo with gpgcheck=1,
// /etc/pki/rpm-gpg/norca-<name>.asc).
type DnfRepository struct {
	Name string `yaml:"name" json:"name"`
	// BaseURL or Metalink locate the repository; the dnf variables
	// $releasever and $basearch may be used.
	BaseURL  string   `yaml:"baseurl,omitempty" json:"baseurl,omitempty"`
	Metalink string   `yaml:"metalink,omitempty" json:"metalink,omitempty"`
	Key      string   `yaml:"key,omitempty" json:"key,omitempty"`           // ASCII-armored OpenPGP public key (inline)
	KeyFile  string   `yaml:"key_file,omitempty" json:"key_file,omitempty"` // ASCII-armored OpenPGP public key on the deployer machine
	Roles    []string `yaml:"roles,omitempty" json:"roles,omitempty"`       // "master", "client"; empty = all nodes

	// Priority is the priority= of the repository, 1 to 99: a lower number
	// wins over the repositories with a higher one (dnf's default is 99);
	// 0 = not set.
	Priority int `yaml:"priority,omitempty" json:"priority,omitempty"`
	// Include limits the packages taken from the repository
	// (includepkgs=); Exclude hides packages of it (excludepkgs=). Names
	// and globs.
	Include []string `yaml:"include,omitempty" json:"include,omitempty"`
	Exclude []string `yaml:"exclude,omitempty" json:"exclude,omitempty"`

	// Auth is written into the repository file (username=, password=),
	// which is then readable by root only (0600).
	Auth *RepositoryAuth `yaml:"auth,omitempty" json:"auth,omitempty"`
}

// ApkPackages are the apk repositories and the packages of the nodes whose
// package manager is apk.
type ApkPackages struct {
	Repositories []ApkRepository `yaml:"repositories,omitempty" json:"repositories,omitempty"`
	Install      []HostPackage   `yaml:"install,omitempty" json:"install,omitempty"`
}

// ApkRepository is a line of /etc/apk/repositories.d/norca.list, the file of
// the deployer's repositories (written whole); its key goes into
// /etc/apk/keys under its own name, by which apk finds the key of a
// signature.
type ApkRepository struct {
	Name string `yaml:"name" json:"name"`
	// URL is the repository: the directory above <arch>/APKINDEX.tar.gz,
	// e.g. https://dl-cdn.alpinelinux.org/alpine/v3.22/community.
	URL string `yaml:"url" json:"url"`
	// KeyFile is the RSA public key (PEM) that signs the index, on the
	// deployer machine; it is installed under its file name (e.g.
	// packager-6165ee59.rsa.pub). Key is such a key inline, named by
	// KeyName. Neither: the repository is signed by a key apk has already
	// (the keys of Alpine).
	KeyFile string `yaml:"key_file,omitempty" json:"key_file,omitempty"`
	Key     string `yaml:"key,omitempty" json:"key,omitempty"`
	KeyName string `yaml:"key_name,omitempty" json:"key_name,omitempty"`
	// Tagged writes the repository as @norca-<name>: apk takes a package
	// from it only when the package names it (repository of the package).
	Tagged bool     `yaml:"tagged,omitempty" json:"tagged,omitempty"`
	Roles  []string `yaml:"roles,omitempty" json:"roles,omitempty"` // "master", "client"; empty = all nodes

	// Auth is refused by Validate, with the reason: apk reads credentials
	// only from the URL in its repositories files, which every user can
	// read. It is a field so that YAML and HCL do not drop it silently.
	Auth *RepositoryAuth `yaml:"auth,omitempty" json:"auth,omitempty"`
}

// HostPackage is installed from the repositories of its block, or from a
// local package file that the deployer copies to the node (File).
type HostPackage struct {
	Name string `yaml:"name" json:"name"`
	// File is a local .deb (apt), .rpm (dnf) or .apk (apk) on the deployer
	// machine; {arch} is replaced by the architecture name of the block's
	// manager (amd64 / x86_64).
	File   string `yaml:"file,omitempty" json:"file,omitempty"`
	SHA256 string `yaml:"sha256,omitempty" json:"sha256,omitempty"` // expected digest of File
	// Version is the exact version: a Debian version for apt (empty = the
	// candidate version), [epoch:]version-release for dnf, version-rN for
	// apk (empty = the version the manager finds when the package is
	// missing).
	Version string `yaml:"version,omitempty" json:"version,omitempty"`
	// Hold keeps the package at its version: apt-mark hold for apt, a
	// versionlock entry for dnf, the version in /etc/apk/world for apk.
	Hold bool `yaml:"hold,omitempty" json:"hold,omitempty"`
	// Repository (apk only) is the tagged repository of the block the
	// package is taken from (name@norca-<repository>).
	Repository string   `yaml:"repository,omitempty" json:"repository,omitempty"`
	Roles      []string `yaml:"roles,omitempty" json:"roles,omitempty"` // "master", "client"; empty = all nodes
	Hosts      []string `yaml:"hosts,omitempty" json:"hosts,omitempty"` // host or hostname; empty = all nodes of the roles
}

// ScriptConfig is a script run on the nodes at a given phase.
type ScriptConfig struct {
	Name  string `yaml:"name" json:"name"`
	Phase string `yaml:"phase" json:"phase"` // pre_install, post_packages, post_install
	// Interpreter runs the script: bash or sh on Linux nodes, powershell
	// (Windows PowerShell 5.1) on Windows nodes. Empty: bash on Linux and
	// powershell on Windows. A script runs only on the nodes of the
	// platform of its interpreter.
	Interpreter string `yaml:"interpreter,omitempty" json:"interpreter,omitempty"`
	// Families limits the script to nodes of these families (debian, rhel,
	// alpine, windows); empty: every node.
	Families []string          `yaml:"families,omitempty" json:"families,omitempty"`
	Path     string            `yaml:"path,omitempty" json:"path,omitempty"`       // local file, relative to the configuration file
	Inline   string            `yaml:"inline,omitempty" json:"inline,omitempty"`   // script body
	Roles    []string          `yaml:"roles,omitempty" json:"roles,omitempty"`     // "master", "client"; empty = all nodes
	Hosts    []string          `yaml:"hosts,omitempty" json:"hosts,omitempty"`     // host or hostname; empty = all nodes of the roles
	Env      map[string]string `yaml:"env,omitempty" json:"env,omitempty"`         // values may be !enc:v1 secrets
	Always   bool              `yaml:"always,omitempty" json:"always,omitempty"`   // run on every apply, not only when the script or env changed
	Timeout  int               `yaml:"timeout,omitempty" json:"timeout,omitempty"` // seconds (default 600)
	// Programs are programs of the plan that the script uses: it runs again
	// when one of them has a new version.
	Programs []string `yaml:"programs,omitempty" json:"programs,omitempty"`
}

type MetadataConfig struct {
	Name       string `yaml:"name" json:"name"`
	Datacenter string `yaml:"datacenter" json:"datacenter"`
	Region     string `yaml:"region" json:"region"`
}

type ReleaseConfig struct {
	Version string `yaml:"version" json:"version"`
	Source  string `yaml:"source,omitempty" json:"source,omitempty"` // official, custom-url, local-path, host-package
	// ChecksumSHA256 is the digest of one archive: valid only while the
	// plan needs the archive of one platform. ChecksumsSHA256 gives one
	// per platform (linux_amd64, linux_arm64_musl, windows_amd64: the names
	// of the release archives); a platform it lacks is checked with the
	// SHA256SUMS of the release. Not both.
	ChecksumSHA256  string            `yaml:"checksum_sha256,omitempty" json:"checksum_sha256,omitempty"`
	ChecksumsSHA256 map[string]string `yaml:"checksums_sha256,omitempty" json:"checksums_sha256,omitempty"`
	DownloadBaseURL string            `yaml:"download_base_url,omitempty" json:"download_base_url,omitempty"`
	// LocalBinaryPath is the norca binary or a release archive (.tar.gz,
	// .zip) on the deployer machine; {os} and {arch} are replaced.
	LocalBinaryPath string `yaml:"local_binary_path,omitempty" json:"local_binary_path,omitempty"`
	// Package is the host package that provides the binary for source
	// host-package (default "norca").
	Package string `yaml:"package,omitempty" json:"package,omitempty"`
}

// Release sources.
const (
	ReleaseOfficial    = "official"     // GitHub release archive, verified with SHA256SUMS
	ReleaseCustomURL   = "custom-url"   // same layout under download_base_url
	ReleaseLocalPath   = "local-path"   // local binary or archive copied to the nodes
	ReleaseHostPackage = "host-package" // installed by host_packages; only checked
)

// CNIConfig installs the CNI reference plugins on Linux clients.
type CNIConfig struct {
	Install          *bool  `yaml:"install,omitempty" json:"install,omitempty"` // default true
	Version          string `yaml:"version,omitempty" json:"version,omitempty"` // default v1.9.1
	Source           string `yaml:"source,omitempty" json:"source,omitempty"`   // official, custom-url, local-path
	DownloadBaseURL  string `yaml:"download_base_url,omitempty" json:"download_base_url,omitempty"`
	LocalArchivePath string `yaml:"local_archive_path,omitempty" json:"local_archive_path,omitempty"` // {arch} is replaced
	// ChecksumSHA256 and ChecksumsSHA256 as in ReleaseConfig; the keys of
	// the map are linux_<arch>.
	ChecksumSHA256  string            `yaml:"checksum_sha256,omitempty" json:"checksum_sha256,omitempty"`
	ChecksumsSHA256 map[string]string `yaml:"checksums_sha256,omitempty" json:"checksums_sha256,omitempty"`
}

// ConsulConfig wires the agents to a Consul agent on every node, such as
// the one of the consul module. Without it the agents do not use Consul: they
// do not register themselves there and do not look up servers there.
type ConsulConfig struct {
	// Address of the HTTP API of the local Consul agent (default
	// 127.0.0.1:8500).
	Address string `yaml:"address,omitempty" json:"address,omitempty"`
	// AutoAdvertise registers the agents as Consul services (default
	// true). The servers are still joined by the plan, not through Consul.
	AutoAdvertise *bool `yaml:"auto_advertise,omitempty" json:"auto_advertise,omitempty"`
	// TokenFile is a local file with the Consul ACL token of the agents
	// (relative to the plan); needed when Consul's ACLs deny by default.
	TokenFile string `yaml:"token_file,omitempty" json:"token_file,omitempty"`
	// DNSForwarding makes the Linux nodes resolve the Consul domain
	// through the DNS interface of the local Consul agent.
	DNSForwarding *ConsulDNSForwarding `yaml:"dns_forwarding,omitempty" json:"dns_forwarding,omitempty"`
}

// ConsulDNSForwarding is conditional DNS forwarding on the Linux nodes: the
// local Consul agent answers the Consul domain, every other name keeps being
// answered by the resolver the host has. The deployer configures a local
// resolver that is there already (systemd-resolved or dnsmasq); it never
// installs one.
type ConsulDNSForwarding struct {
	// Enabled writes the configuration; false (or no block) removes what an
	// earlier apply wrote.
	Enabled bool `yaml:"enabled" json:"enabled"`
	// Address is the DNS interface of the Consul agent, host:port with an IP
	// host (default 127.0.0.1:8600).
	Address string `yaml:"address,omitempty" json:"address,omitempty"`
	// Domain is the domain that is forwarded (default consul).
	Domain string `yaml:"domain,omitempty" json:"domain,omitempty"`
	// Method is the resolver: auto (default), systemd-resolved or dnsmasq.
	Method string `yaml:"method,omitempty" json:"method,omitempty"`
	// Docker lets containers on the docker bridge resolve the domain too
	// (systemd-resolved only): resolved listens on the docker0 address and
	// the Docker daemon gives that address to its containers.
	Docker bool `yaml:"docker,omitempty" json:"docker,omitempty"`
}

// Resolvers of consul.dns_forwarding.method.
const (
	DNSMethodAuto     = "auto"
	DNSMethodResolved = "systemd-resolved"
	DNSMethodDnsmasq  = "dnsmasq"
)

// Defaults of consul.dns_forwarding.
const (
	DefaultConsulDNSAddress = "127.0.0.1:8600"
	DefaultConsulDNSDomain  = "consul"
)

// UpgradeConfig controls the rolling restart of changed nodes.
type UpgradeConfig struct {
	MaxParallelClients int `yaml:"max_parallel_clients,omitempty" json:"max_parallel_clients,omitempty"` // default 1
	HealthTimeout      int `yaml:"health_timeout,omitempty" json:"health_timeout,omitempty"`             // seconds, default 180
}

// PlatformPaths allows overriding paths for Linux and Windows platforms.
type PlatformPaths struct {
	Linux   *PathConfig `yaml:"linux,omitempty" json:"linux,omitempty"`
	Windows *PathConfig `yaml:"windows,omitempty" json:"windows,omitempty"`
}

type PathConfig struct {
	BinDir       string `yaml:"bin_dir,omitempty" json:"bin_dir,omitempty"`
	ConfigDir    string `yaml:"config_dir,omitempty" json:"config_dir,omitempty"`
	DataDir      string `yaml:"data_dir,omitempty" json:"data_dir,omitempty"`
	LogDir       string `yaml:"log_dir,omitempty" json:"log_dir,omitempty"`
	TLSDir       string `yaml:"tls_dir,omitempty" json:"tls_dir,omitempty"`
	CNIBinDir    string `yaml:"cni_bin_dir,omitempty" json:"cni_bin_dir,omitempty"`
	CNIConfigDir string `yaml:"cni_config_dir,omitempty" json:"cni_config_dir,omitempty"`
	AppsDir      string `yaml:"apps_dir,omitempty" json:"apps_dir,omitempty"`
	// ProgramsDir is where the programs go, a directory of its own.
	ProgramsDir string `yaml:"programs_dir,omitempty" json:"programs_dir,omitempty"`
}

type TuningConfig struct {
	ApplySysctl         bool   `yaml:"apply_sysctl" json:"apply_sysctl"`
	ApplyFirewallRules  bool   `yaml:"apply_firewall_rules" json:"apply_firewall_rules"`
	OpenEphemeralPorts  bool   `yaml:"open_ephemeral_ports" json:"open_ephemeral_ports"`     // 20000-32000
	CNIMTUMode          string `yaml:"cni_mtu_mode,omitempty" json:"cni_mtu_mode,omitempty"` // "auto", "1420", "1500"
	SetupLogrotate      bool   `yaml:"setup_logrotate" json:"setup_logrotate"`
	WindowsLongPaths    bool   `yaml:"windows_long_paths" json:"windows_long_paths"`
	FileDescriptorLimit int    `yaml:"file_descriptor_limit,omitempty" json:"file_descriptor_limit,omitempty"`
	// Firewall restricts the sources of the rules of apply_firewall_rules
	// (Linux nodes only).
	Firewall *FirewallConfig `yaml:"firewall,omitempty" json:"firewall,omitempty"`
}

// FirewallConfig limits who can reach the Norca ports. An empty list allows
// any source.
type FirewallConfig struct {
	// ClusterCIDRs is the network of the nodes: RPC and Serf (and the
	// allocation ports by default).
	ClusterCIDRs []string `yaml:"cluster_cidrs,omitempty" json:"cluster_cidrs,omitempty"`
	// APICIDRs may reach the HTTP API and UI of the servers (operators,
	// load balancers).
	APICIDRs []string `yaml:"api_cidrs,omitempty" json:"api_cidrs,omitempty"`
	// LeafNodeCIDRs may attach leaf nodes to the system bus of the servers
	// (bus.leafnodes); default api_cidrs.
	LeafNodeCIDRs []string `yaml:"leafnode_cidrs,omitempty" json:"leafnode_cidrs,omitempty"`
	// EphemeralCIDRs may reach the allocation ports 20000-32000 on the
	// clients; default cluster_cidrs. Use 0.0.0.0/0 for public services.
	EphemeralCIDRs []string `yaml:"ephemeral_cidrs,omitempty" json:"ephemeral_cidrs,omitempty"`
	// DefaultDeny turns on ufw with incoming traffic denied unless allowed
	// (firewalld denies by default). The SSH ports are always allowed.
	DefaultDeny bool `yaml:"default_deny,omitempty" json:"default_deny,omitempty"`
	// ExtraPorts opens static ports of workloads (e.g. NATS 4222), which
	// are outside the allocation range.
	ExtraPorts []FirewallPort `yaml:"extra_ports,omitempty" json:"extra_ports,omitempty"`
	// MigrateCIDRs may reach the direct migration port of the clients of a
	// datacenter (network.ports.alloc_migrate), by datacenter. Without an
	// entry the sources are the addresses of the clients of that
	// datacenter in the plan: never another datacenter.
	MigrateCIDRs map[string][]string `yaml:"migrate_cidrs,omitempty" json:"migrate_cidrs,omitempty"`
}

// FirewallPort is a static port or range opened on some nodes.
type FirewallPort struct {
	Port  string   `yaml:"port" json:"port"`                       // "4222" or "4222-4223"
	Proto string   `yaml:"proto,omitempty" json:"proto,omitempty"` // tcp (default), udp or both
	CIDRs []string `yaml:"cidrs,omitempty" json:"cidrs,omitempty"` // default cluster_cidrs; empty there too: any
	Roles []string `yaml:"roles,omitempty" json:"roles,omitempty"` // default [client]
}

type NetworkConfig struct {
	VPN             *VPNConfig `yaml:"vpn,omitempty" json:"vpn,omitempty"`
	InterfacePrefix string     `yaml:"interface_prefix,omitempty" json:"interface_prefix,omitempty"` // e.g. "wg", "tun", "tailscale", "eth"
	InterfaceSuffix string     `yaml:"interface_suffix,omitempty" json:"interface_suffix,omitempty"` // e.g. "vpn", "cluster", "0"
	// ClusterNetwork is NodeConfig.ClusterNetwork for all nodes, and for the machines of the node scaling
	// operator too. It cannot stand beside InterfacePrefix, InterfaceSuffix, or a card of VPN.
	ClusterNetwork string `yaml:"cluster_network,omitempty" json:"cluster_network,omitempty"`
	// BindAddress is the listen address of HTTP, RPC and Serf. Empty (the
	// default): each node listens on its cluster address only, and HTTP also
	// on 127.0.0.1 for the local CLI. With a wildcard Serf still listens only at
	// the address of the network card, if the plan names one (AddressCard).
	BindAddress   string      `yaml:"bind_address,omitempty" json:"bind_address,omitempty"`
	AdvertiseMode string      `yaml:"advertise_mode" json:"advertise_mode"` // "vpn_interface", "default_interface", "specific_ip"
	Ports         PortsConfig `yaml:"ports" json:"ports"`
	// DynamicPorts is the range of the dynamic allocation ports (default
	// 20000-32000); the firewall opens the same range.
	DynamicPorts *PortRange `yaml:"dynamic_ports,omitempty" json:"dynamic_ports,omitempty"`
}

// PortRange is an inclusive port range.
type PortRange struct {
	Min int `yaml:"min" json:"min"`
	Max int `yaml:"max" json:"max"`
}

type VPNConfig struct {
	Enabled           bool   `yaml:"enabled" json:"enabled"`
	InterfaceName     string `yaml:"interface_name,omitempty" json:"interface_name,omitempty"`     // wg0, tailscale0, tun0
	InterfacePrefix   string `yaml:"interface_prefix,omitempty" json:"interface_prefix,omitempty"` // e.g. "wg", "tun"
	InterfaceSuffix   string `yaml:"interface_suffix,omitempty" json:"interface_suffix,omitempty"` // e.g. "vpn"
	FallbackToDefault bool   `yaml:"fallback_to_default" json:"fallback_to_default"`
	CIDRFilter        string `yaml:"cidr_filter,omitempty" json:"cidr_filter,omitempty"`
}

type PortsConfig struct {
	HTTP int `yaml:"http" json:"http"` // 4646
	RPC  int `yaml:"rpc" json:"rpc"`   // 4647
	Serf int `yaml:"serf" json:"serf"` // 4648

	// Bus and BusCluster are the ports of the system bus of the servers
	// (embedded NATS): client connections and the routes between the
	// servers; 4649 and 4650 when 0.
	Bus        int `yaml:"bus,omitempty" json:"bus,omitempty"`
	BusCluster int `yaml:"bus_cluster,omitempty" json:"bus_cluster,omitempty"`
	// BusLeafNode is the port of the leaf nodes of the system bus, used
	// when bus.leafnodes is set; 4652 when 0.
	BusLeafNode int `yaml:"bus_leafnode,omitempty" json:"bus_leafnode,omitempty"`
	// AllocMigrate is the port on which a client takes the ephemeral disk
	// data of an allocation directly from the client of its previous node
	// (client.alloc_migrate.port); 4651 when 0.
	AllocMigrate int `yaml:"alloc_migrate,omitempty" json:"alloc_migrate,omitempty"`
}

// Default ports of the system bus of the servers and of the direct
// migration of allocation data between clients.
const (
	DefaultBusPort          = 4649
	DefaultBusClusterPort   = 4650
	DefaultAllocMigratePort = 4651
	DefaultBusLeafNodePort  = 4652
)

// AllocMigratePort returns the effective port of the direct migration of
// allocation data between the clients of a datacenter.
func (p PortsConfig) AllocMigratePort() int {
	if p.AllocMigrate == 0 {
		return DefaultAllocMigratePort
	}
	return p.AllocMigrate
}

// BusLeafNodePort returns the effective port of the leaf nodes of the bus.
func (p PortsConfig) BusLeafNodePort() int {
	if p.BusLeafNode == 0 {
		return DefaultBusLeafNodePort
	}
	return p.BusLeafNode
}

// BusPorts returns the effective ports of the system bus.
func (p PortsConfig) BusPorts() (bus, cluster int) {
	bus, cluster = p.Bus, p.BusCluster
	if bus == 0 {
		bus = DefaultBusPort
	}
	if cluster == 0 {
		cluster = DefaultBusClusterPort
	}
	return bus, cluster
}

type SecurityConfig struct {
	TLSEnabled               bool `yaml:"tls_enabled" json:"tls_enabled"`
	AutoGenerateCertificates bool `yaml:"auto_generate_certificates" json:"auto_generate_certificates"`
	// VerifyServerHostname has the agents check the role in the RPC
	// certificates: server.<region>.norca for the servers (Raft, server
	// RPCs) and client.<region>.norca for the clients. Unset means true:
	// with false any certificate of the cluster CA, a client's or the
	// worker pool certificate too, is accepted as a server's. Read it with
	// VerifiesServerHostname.
	VerifyServerHostname *bool `yaml:"verify_server_hostname,omitempty" json:"verify_server_hostname,omitempty"`
	// VerifyHTTPSClient requires a client certificate on the HTTP API; the
	// deployer then issues certs/cli.pem for operators.
	VerifyHTTPSClient bool `yaml:"verify_https_client,omitempty" json:"verify_https_client,omitempty"`
	// GossipEncryptionKey: AUTO_GENERATE (kept in .norca-deployer/), a
	// base64 key (may be an !enc:v1 secret), or empty for no encryption.
	GossipEncryptionKey string     `yaml:"gossip_encryption_key" json:"gossip_encryption_key"`
	PKI                 *PKIConfig `yaml:"pki,omitempty" json:"pki,omitempty"`
	ACL                 *ACLConfig `yaml:"acl,omitempty" json:"acl,omitempty"`
	// RegionLinks has the deployer keep the link CA of region links: the
	// link root that the regions share and the intermediate of this
	// region, signed by it and renewed before it expires.
	RegionLinks *RegionLinksConfig `yaml:"region_links,omitempty" json:"region_links,omitempty"`
}

// VerifiesServerHostname returns verify_server_hostname of the agents: true
// unless the plan sets it to false.
func (s *SecurityConfig) VerifiesServerHostname() bool {
	return s.VerifyServerHostname == nil || *s.VerifyServerHostname
}

// RegionLinksConfig is security.region_links, the link CA of region links.
type RegionLinksConfig struct {
	// CA is AUTO_GENERATE, a link root that apply creates once in CADir,
	// or "<certificate>,<key>", the files of an existing link root (the
	// key may be encrypted with the master key). Relative paths are
	// relative to the plan.
	CA string `yaml:"ca" json:"ca"`
	// CADir is where AUTO_GENERATE keeps the link root (link-root.pem and
	// link-root.key), relative to the plan: a directory that the plans of
	// every region share. A rotation of the link root keeps its next root
	// and its state there too.
	CADir string `yaml:"ca_dir,omitempty" json:"ca_dir,omitempty"`

	// The rotation of an AUTO_GENERATE link root, which apply and gitops
	// daemon do on their own.
	//
	// RotateRootPercentLeft is how much of the lifetime of the link root is
	// left, in percent, when the next root is prepared: 1 to 99, default a
	// third of the lifetime, the rule of the workload CA of the servers.
	RotateRootPercentLeft int `yaml:"rotate_root_percent_left,omitempty" json:"rotate_root_percent_left,omitempty"`
	// ActivationDelay is how long after its preparation the next root
	// becomes the root (a Go duration, default 720h, 30 days): every region
	// must be applied, or run its daemon, within it, so that each trusts
	// the next root before any region switches to it.
	ActivationDelay string `yaml:"activation_delay,omitempty" json:"activation_delay,omitempty"`
	// PreviousRootGrace is added to the longest lifetime of a link
	// certificate (24 hours) after the switch before the previous root
	// leaves the link bundles (a Go duration, default 1h).
	PreviousRootGrace string `yaml:"previous_root_grace,omitempty" json:"previous_root_grace,omitempty"`
}

// The defaults of the rotation of the link root.
const (
	DefaultLinkActivationDelay   = 30 * 24 * time.Hour
	DefaultLinkPreviousRootGrace = time.Hour
)

// RotateRootWhenLeft returns how much of a link root that lives lifetime is
// left when its next root is prepared.
func (rl *RegionLinksConfig) RotateRootWhenLeft(lifetime time.Duration) time.Duration {
	if rl.RotateRootPercentLeft <= 0 {
		return lifetime / 3
	}
	return lifetime / 100 * time.Duration(rl.RotateRootPercentLeft)
}

// LinkActivationDelay returns activation_delay, or its default.
func (rl *RegionLinksConfig) LinkActivationDelay() time.Duration {
	return durationOr(rl.ActivationDelay, DefaultLinkActivationDelay)
}

// LinkPreviousRootGrace returns previous_root_grace, or its default.
func (rl *RegionLinksConfig) LinkPreviousRootGrace() time.Duration {
	return durationOr(rl.PreviousRootGrace, DefaultLinkPreviousRootGrace)
}

// durationOr parses a Go duration that validation has checked; empty is
// def.
func durationOr(s string, def time.Duration) time.Duration {
	if s == "" {
		return def
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return def
	}
	return d
}

// Link root files and the AUTO_GENERATE value of security.region_links.
const (
	// LinkCAAutoGenerate has apply create the link root in ca_dir.
	LinkCAAutoGenerate = "AUTO_GENERATE"
	// LinkRootCertFile and LinkRootKeyFile are the files of the link root
	// in ca_dir. The key is encrypted with the master key when one exists.
	LinkRootCertFile = "link-root.pem"
	LinkRootKeyFile  = "link-root.key"
	// LinkNextRootCertFile and LinkNextRootKeyFile are the next root of a
	// rotation in ca_dir, and LinkRotationFile its state: when the next
	// root becomes the root, the previous root that the regions still
	// trust and when it leaves, and the roots a one-step rotation
	// replaced.
	LinkNextRootCertFile = "link-root-next.pem"
	LinkNextRootKeyFile  = "link-root-next.key"
	LinkRotationFile     = "link-rotation.json"
)

// linkRootFiles splits the value of security.region_links.ca that names the
// files of a link root: "<certificate>,<key>", both set.
func linkRootFiles(ca string) (cert, key string, ok bool) {
	cert, key, ok = strings.Cut(ca, ",")
	cert, key = strings.TrimSpace(cert), strings.TrimSpace(key)
	if !ok || cert == "" || key == "" || strings.Contains(key, ",") {
		return "", "", false
	}
	return cert, key, true
}

// LinkRootPaths returns the files of the link root of security.region_links
// on the deployer machine, and whether they are the ones AUTO_GENERATE keeps
// in ca_dir (which apply may create). The plan must have region_links.
func (p *DeploymentPlan) LinkRootPaths() (cert, key string, auto bool) {
	rl := p.Security.RegionLinks
	if rl.CA == LinkCAAutoGenerate {
		dir := p.ResolveLocalPath(rl.CADir)
		return filepath.Join(dir, LinkRootCertFile), filepath.Join(dir, LinkRootKeyFile), true
	}
	cert, key, _ = linkRootFiles(rl.CA)
	return p.ResolveLocalPath(cert), p.ResolveLocalPath(key), false
}

// LinkCADir returns the ca_dir of an AUTO_GENERATE link root on the deployer
// machine; "" with the files of a link root in ca.
func (p *DeploymentPlan) LinkCADir() string {
	rl := p.Security.RegionLinks
	if rl == nil || rl.CA != LinkCAAutoGenerate {
		return ""
	}
	return p.ResolveLocalPath(rl.CADir)
}

type PKIConfig struct {
	CACertPath              string   `yaml:"ca_cert_path,omitempty" json:"ca_cert_path,omitempty"`
	CAKeyPath               string   `yaml:"ca_key_path,omitempty" json:"ca_key_path,omitempty"`
	GenerateWorkerPoolCert  bool     `yaml:"generate_worker_pool_cert" json:"generate_worker_pool_cert"`
	ServerAdditionalDNSSANs []string `yaml:"server_additional_dns_sans,omitempty" json:"server_additional_dns_sans,omitempty"`
	ServerAdditionalIPSANs  []string `yaml:"server_additional_ip_sans,omitempty" json:"server_additional_ip_sans,omitempty"`
	// SPIFFE adds SPIFFE IDs (URI SANs) to the certificates, so that SPIFFE
	// consumers can identify the nodes and find the trust
	// domain in the chain.
	SPIFFE *SPIFFEConfig `yaml:"spiffe,omitempty" json:"spiffe,omitempty"`
	// DistrustedCAFiles are PEM files (on the deployer machine) of CA
	// certificates the servers no longer trust, such as a node CA whose key
	// was lost: a client whose chain has one of their public keys is
	// refused (the tls distrusted_ca_file of the servers).
	DistrustedCAFiles []string `yaml:"distrusted_ca_files,omitempty" json:"distrusted_ca_files,omitempty"`
}

// SPIFFEConfig sets the trust domain of the cluster certificates. The node
// certificates get spiffe://<trust_domain>/norca/<region>/<server|client>/<node>.
type SPIFFEConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// TrustDomain, e.g. "prod.example.com"; default "<metadata.name>.norca".
	// Changing it re-issues every node certificate.
	TrustDomain string `yaml:"trust_domain,omitempty" json:"trust_domain,omitempty"`

	// derived notes a trust domain SetDefaults made of metadata.name, for
	// an error that names the key the user wrote.
	derived bool
}

type ACLConfig struct {
	Enabled               bool   `yaml:"enabled" json:"enabled"`
	AutoBootstrap         bool   `yaml:"auto_bootstrap" json:"auto_bootstrap"`
	ManagementTokenOutput string `yaml:"management_token_output,omitempty" json:"management_token_output,omitempty"`
	// Policies are created or updated after the bootstrap, in the region
	// of the plan.
	Policies []ACLPolicyConfig `yaml:"policies,omitempty" json:"policies,omitempty"`
}

// ACLPolicyConfig is an ACL policy, optionally bound to a job so that the
// job's workload identity gets it (e.g. a service archiving the events).
type ACLPolicyConfig struct {
	Name        string `yaml:"name" json:"name"`
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	// Rules inline, or RulesFile relative to the plan.
	Rules     string        `yaml:"rules,omitempty" json:"rules,omitempty" plan:"content"`
	RulesFile string        `yaml:"rules_file,omitempty" json:"rules_file,omitempty"`
	Job       *ACLPolicyJob `yaml:"job,omitempty" json:"job,omitempty"`
}

// ACLPolicyJob binds a policy to the workload identities of a job.
type ACLPolicyJob struct {
	Namespace string `yaml:"namespace,omitempty" json:"namespace,omitempty"` // default "default"
	JobID     string `yaml:"job_id" json:"job_id"`
	Group     string `yaml:"group,omitempty" json:"group,omitempty"`
	Task      string `yaml:"task,omitempty" json:"task,omitempty"`
}

// Secret stores of SecretsConfig.Store.
const (
	SecretStoreBuiltin  = "builtin"
	SecretStoreExternal = "external"
)

// SecretsConfig lists secrets and Variables written after the cluster is up
// (before the Rigger stack and the GitOps bindings, whose releases may read
// them).
type SecretsConfig struct {
	// Store: builtin (default) writes the secrets into Norca's built-in
	// secret store. external: the jobs read secrets from an external store
	// (e.g. Vault), which must be set up first; the entries of type secret
	// are skipped, Variables are still written.
	Store     string            `yaml:"store,omitempty" json:"store,omitempty"`
	Bootstrap []BootstrapSecret `yaml:"bootstrap,omitempty" json:"bootstrap,omitempty"`
	// Server is the secrets block written into the server block of every
	// server: the audit file and the limits of the built-in store.
	Server *SecretsServerConfig `yaml:"server,omitempty" json:"server,omitempty"`
}

// Kinds of BootstrapSecret.Type.
const (
	SecretTypeSecret   = "secret"
	SecretTypeVariable = "variable"
)

// BootstrapSecret is one secret or Variable. Item values may be plain,
// "!enc:v1:..." (encrypted with the master key), "@path" (a file relative to
// the plan), "@@text" (the literal "@text"), "!generate:<name>[:<bytes>]" (random, generated once and kept
// in .norca-deployer/generated/), "!nkey-seed:<name>" or
// "!nkey-public:<name>" (a NATS user NKey pair, generated once).
type BootstrapSecret struct {
	Type      string            `yaml:"type,omitempty" json:"type,omitempty"` // secret (default) or variable
	Path      string            `yaml:"path" json:"path"`
	Namespace string            `yaml:"namespace,omitempty" json:"namespace,omitempty"` // default "default"
	Items     map[string]string `yaml:"items" json:"items"`
	// Overwrite writes a new version when the items in the plan changed;
	// without it an existing secret or Variable is never touched.
	Overwrite bool `yaml:"overwrite,omitempty" json:"overwrite,omitempty"`
}

type BackupConfig struct {
	Enabled     bool                    `yaml:"enabled" json:"enabled"`
	Schedule    string                  `yaml:"schedule" json:"schedule"`
	Destination BackupDestinationConfig `yaml:"destination" json:"destination"`
	Encryption  BackupEncryptionConfig  `yaml:"encryption" json:"encryption"`
	Retention   *BackupRetentionConfig  `yaml:"retention,omitempty" json:"retention,omitempty"`

	// PreferObserver makes the leader ask an observer server (server_settings
	// role observer) to take the scheduled and manual backups.
	PreferObserver bool `yaml:"prefer_observer,omitempty" json:"prefer_observer,omitempty"`

	Signing *BackupSigningConfig `yaml:"signing,omitempty" json:"signing,omitempty"`
}

// BackupSigningConfig signs the backups, so that a server can tell one of its
// region from one that somebody else wrote to the destination. The files are
// on the machine of the deployer, relative to the plan.
type BackupSigningConfig struct {
	// KeyFile is the private key, encrypted with the master key or not. It is
	// uploaded to every server.
	KeyFile string `yaml:"key_file,omitempty" json:"key_file,omitempty"`
	// TrustedKeys are files with the public keys of which one must have
	// signed a backup that the servers have no record of.
	TrustedKeys []string `yaml:"trusted_keys,omitempty" json:"trusted_keys,omitempty"`
}

type BackupDestinationConfig struct {
	Name           string `yaml:"name" json:"name"`
	Type           string `yaml:"type" json:"type"`                     // s3, directory
	Path           string `yaml:"path,omitempty" json:"path,omitempty"` // absolute path for type "directory"
	Endpoint       string `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	Bucket         string `yaml:"bucket,omitempty" json:"bucket,omitempty"`
	Prefix         string `yaml:"prefix,omitempty" json:"prefix,omitempty"`
	ForcePathStyle bool   `yaml:"force_path_style,omitempty" json:"force_path_style,omitempty"`
}

type BackupEncryptionConfig struct {
	Recipients []string `yaml:"recipients,omitempty" json:"recipients,omitempty"`
}

type BackupRetentionConfig struct {
	KeepHourly  int `yaml:"keep_hourly,omitempty" json:"keep_hourly,omitempty"`
	KeepDaily   int `yaml:"keep_daily,omitempty" json:"keep_daily,omitempty"`
	KeepWeekly  int `yaml:"keep_weekly,omitempty" json:"keep_weekly,omitempty"`
	KeepMonthly int `yaml:"keep_monthly,omitempty" json:"keep_monthly,omitempty"`
}

// GitOpsConfig defines continuous GitOps reconcilers and bindings.
type GitOpsConfig struct {
	Enabled          bool            `yaml:"enabled" json:"enabled"`
	LogBufferSize    int             `yaml:"log_buffer_size,omitempty" json:"log_buffer_size,omitempty"`
	DebounceDuration string          `yaml:"debounce_duration,omitempty" json:"debounce_duration,omitempty"`
	Bindings         []GitOpsBinding `yaml:"bindings,omitempty" json:"bindings,omitempty"`
	Binding          []GitOpsBinding `yaml:"binding,omitempty" json:"binding,omitempty"`
	// NodeDriftInterval makes the daemon compare the installed nodes with
	// the plan, as the command plan does, when it starts and again this long
	// after the end of each check: a duration of at least 10m, such as "6h".
	// It reports the nodes that differ, and changes nothing. The daemon then
	// needs the SSH keys of the nodes and the master key. Empty is off.
	NodeDriftInterval string `yaml:"node_drift_interval,omitempty" json:"node_drift_interval,omitempty"`
	// Notifications (notification blocks in HCL) are the outgoing webhooks
	// of the daemon.
	Notifications []GitOpsNotification `yaml:"notifications,omitempty" json:"notifications,omitempty"`
	Notification  []GitOpsNotification `yaml:"notification,omitempty" json:"notification,omitempty"`
}

// AllBindings returns the GitOps bindings regardless of syntax; none when
// GitOps is not enabled.
func (g *GitOpsConfig) AllBindings() []GitOpsBinding {
	if g == nil || !g.Enabled {
		return nil
	}
	res := append([]GitOpsBinding{}, g.Bindings...)
	res = append(res, g.Binding...)
	return res
}

// GitOpsBinding ties a stack directory of a Git repository to a namespace
// and a region: the servers there apply the stack (a stack of Rigger, sent
// to them as files). The stack names its releases, and sets atomic and
// max_history per module, in its stack.hcl.
type GitOpsBinding struct {
	Name string `yaml:"name" json:"name"`
	// Namespace and Region are where the stack is sent: those of the rigger
	// block of its stack.hcl, or the servers refuse it. Empty is the
	// default namespace, and the region of the server that is asked.
	Namespace string `yaml:"namespace,omitempty" json:"namespace,omitempty"`
	Region    string `yaml:"region,omitempty" json:"region,omitempty"`
	// Values are values of the variables of the stack.
	Values map[string]any `yaml:"values,omitempty" json:"values,omitempty"`
	// SecretValues are the strings of Values that ResolvedGitOpsBindings
	// decrypted (or took from the generated secrets): a run redacts them
	// from what it reports.
	SecretValues []string `yaml:"-" json:"-"`
	// WrittenValues are Values as they were written, once Values has the secrets in
	// their place; nil before that. Two bindings are compared by them, so that no
	// secret goes into the comparison (gitops.deployPrint).
	WrittenValues any `yaml:"-" json:"-"`
	// Source makes the binding one of a published stack
	// (gitops-rigger-design.md 5.2 (b)): <namespace>/<name> in the global
	// registry, <name> in another registry the servers have synced. The
	// servers fetch it and check its signatures; the binding has no
	// repository. Version is a constraint (default: the newest), Registry
	// the registry (default global).
	Source   string `yaml:"source,omitempty" json:"source,omitempty"`
	Version  string `yaml:"version,omitempty" json:"version,omitempty"`
	Registry string `yaml:"registry,omitempty" json:"registry,omitempty"`
	// ValuesFiles are values files (*.vars.hcl) of the fetched subpath,
	// merged in their order; Values win per variable
	// (gitops-rigger-design.md 5.10). RegionPlaceholder in an entry is the
	// region of the run, and a trailing ? makes the file optional
	// (ValuesFile).
	ValuesFiles []string `yaml:"values_files,omitempty" json:"values_files,omitempty"`
	// SyncRegistries are the registries the servers sync before the plan,
	// in this order.
	SyncRegistries []string `yaml:"sync_registries,omitempty" json:"sync_registries,omitempty"`

	// Provider settings
	// Provider is the forge API the binding uses (archive, status, webhook
	// signature): forgejo, gitea, github or gitlab; default the name of the
	// repository block. Any provider goes with any block, which holds the
	// URL, the credentials and the other repository settings.
	Provider string        `yaml:"provider,omitempty" json:"provider,omitempty"`
	Forgejo  *RepoConfig   `yaml:"forgejo,omitempty" json:"forgejo,omitempty"`
	Gitea    *RepoConfig   `yaml:"gitea,omitempty" json:"gitea,omitempty"`
	GitHub   *GitHubConfig `yaml:"github,omitempty" json:"github,omitempty"`
	GitLab   *GitLabConfig `yaml:"gitlab,omitempty" json:"gitlab,omitempty"`

	// Webhook trigger settings
	Webhook *WebhookConfig `yaml:"webhook,omitempty" json:"webhook,omitempty"`

	// Verify requires a signed commit or tag
	Verify *VerifyConfig `yaml:"verify,omitempty" json:"verify,omitempty"`

	// Policy is what a run does with the stack.
	Policy *GitOpsPolicy `yaml:"policy,omitempty" json:"policy,omitempty"`

	// Tree makes the binding a tree binding: its subpath is the root of a
	// tree of norca-deployer workbook (workbook.hcl), and a run applies every stack
	// of the tree in order (platform-management-design.md §11).
	Tree *GitOpsTree `yaml:"workbook,omitempty" json:"workbook,omitempty"`
}

// GitOpsTree is the tree block of a binding. It has no keys: what the tree
// means is in its workbook.hcl, what the run may do in the policy.
type GitOpsTree struct{}

// IsTree reports whether the binding applies a whole tree.
func (b *GitOpsBinding) IsTree() bool { return b.Tree != nil }

// GitOpsPolicy is what a run of a binding does with its stack.
type GitOpsPolicy struct {
	// Mode is apply (the default): the servers apply the stack; or
	// plan-only: they plan it, and the run logs the plan.
	Mode string `yaml:"mode,omitempty" json:"mode,omitempty"`
	// Prune uninstalls the releases the stack owns and no longer has.
	Prune bool `yaml:"prune,omitempty" json:"prune,omitempty"`
	// PruneData allows, with Prune, the deletes of data: of the secrets of a
	// namespace that is deleted and, of a workbook binding, of Variables, CSI
	// volumes and Consul KV keys (--prune-data of the workbook commands).
	PruneData bool `yaml:"prune_data,omitempty" json:"prune_data,omitempty"`
	// Full sends every stack of a run without asking the servers first
	// which of them changed since their last apply; without it a run sends
	// only those.
	Full bool `yaml:"full,omitempty" json:"full,omitempty"`
	// PollInterval is how often the daemon asks the Git host for the head
	// of the branch or tag, next to the webhook (default 60s; "off" polls
	// never).
	PollInterval string `yaml:"poll_interval,omitempty" json:"poll_interval,omitempty"`
	// MaxFailures is how many failed runs in a row make the binding
	// Degraded: it keeps watching and stops retrying (default 3).
	MaxFailures *int `yaml:"max_failures,omitempty" json:"max_failures,omitempty"`
	// AutoApply, of a tree binding, are the kinds (identifiers and groups
	// of the tree) a stack's plan may change to be applied by the run;
	// another stack is planned and left for a tree apply, and the stacks
	// after it wait too. Unset applies every stack; [] none. A pointer, so
	// that a save keeps [] apart from unset (omitempty drops an empty list).
	AutoApply *[]string `yaml:"auto_apply,omitempty" json:"auto_apply,omitempty"`
	// Drift is what the daemon does when a release of the stack drifted
	// (gitops-rigger-design.md 5.5): report (default) or heal, which rolls
	// each drifted release back to its deployed revision (applying the
	// same commit again would change nothing: the servers skip a release
	// whose inputs did not change). A tree binding names the kinds it heals
	// in Heal instead.
	Drift string `yaml:"drift,omitempty" json:"drift,omitempty"`
	// Heal, of a tree binding, are the kinds whose drift is healed: a stack
	// is applied again when every drifted resource of it is of one of them.
	Heal []string `yaml:"heal,omitempty" json:"heal,omitempty"`
	// DriftInterval is how often the daemon asks the servers for the drift
	// of the binding's releases (default 5m, at least 1m; "off" never).
	DriftInterval string `yaml:"drift_interval,omitempty" json:"drift_interval,omitempty"`
	// CancelOnShutdown cancels the running operation of the binding when
	// the daemon stops; by default it runs on.
	CancelOnShutdown bool `yaml:"cancel_on_shutdown,omitempty" json:"cancel_on_shutdown,omitempty"`
	// Test is off (default) or after-apply: the tests of every release an
	// applied operation installed or upgraded run after it, and a failed
	// one fails the run (gitops-rigger-design.md 5.10).
	Test string `yaml:"test,omitempty" json:"test,omitempty"`
	// OnTestFailure is report (default) or rollback: a failed test also
	// rolls the upgraded releases back to their revision before the run.
	OnTestFailure string `yaml:"on_test_failure,omitempty" json:"on_test_failure,omitempty"`
	// Window is the change window (ChangeWindow): outside it a run only
	// plans, and a run when it opens applies; drift is not healed.
	// gitops sync applies outside it too. Unset applies at any time.
	Window string `yaml:"window,omitempty" json:"window,omitempty"`
}

// The values of a policy's test and on_test_failure.
const (
	GitOpsTestOff        = "off"
	GitOpsTestAfterApply = "after-apply"
	GitOpsOnTestReport   = "report"
	GitOpsOnTestRollback = "rollback"
)

// TestsAfterApply reports whether a stack binding tests the releases an
// apply changed.
func (b *GitOpsBinding) TestsAfterApply() bool {
	return b.Policy != nil && b.Policy.Test == GitOpsTestAfterApply
}

// RollsBackTests reports whether a failed test rolls the releases back.
func (b *GitOpsBinding) RollsBackTests() bool {
	return b.TestsAfterApply() && b.Policy.OnTestFailure == GitOpsOnTestRollback
}

// The values of a policy's drift.
const (
	GitOpsDriftReport = "report"
	GitOpsDriftHeal   = "heal"
	// DefaultGitOpsDriftInterval is the drift timer of the servers.
	DefaultGitOpsDriftInterval = 5 * time.Minute
	MinGitOpsDriftInterval     = time.Minute
)

// DriftInterval returns how often the drift of the binding is looked at; 0
// never.
func (b *GitOpsBinding) DriftInterval() time.Duration {
	if b.Policy == nil || b.Policy.DriftInterval == "" {
		return DefaultGitOpsDriftInterval
	}
	if b.Policy.DriftInterval == GitOpsPollOff {
		return 0
	}
	d, err := time.ParseDuration(b.Policy.DriftInterval)
	if err != nil {
		return DefaultGitOpsDriftInterval
	}
	return d
}

// Heals reports whether a stack binding heals its drift.
func (b *GitOpsBinding) Heals() bool {
	return b.Policy != nil && b.Policy.Drift == GitOpsDriftHeal
}

// The defaults of a policy.
const (
	DefaultGitOpsPollInterval = 60 * time.Second
	DefaultGitOpsMaxFailures  = 3
	// MinGitOpsPollInterval keeps a poll from hammering the Git host.
	MinGitOpsPollInterval = 10 * time.Second
	// GitOpsPollOff turns the poll off.
	GitOpsPollOff = "off"
)

// PollInterval returns how often the binding is polled; 0 when never.
func (b *GitOpsBinding) PollInterval() time.Duration {
	if b.Policy == nil || b.Policy.PollInterval == "" {
		return DefaultGitOpsPollInterval
	}
	if b.Policy.PollInterval == GitOpsPollOff {
		return 0
	}
	d, err := time.ParseDuration(b.Policy.PollInterval)
	if err != nil {
		return DefaultGitOpsPollInterval
	}
	return d
}

// MaxFailures returns how many failed runs in a row make the binding
// Degraded; 0 never.
func (b *GitOpsBinding) MaxFailures() int {
	if b.Policy == nil || b.Policy.MaxFailures == nil {
		return DefaultGitOpsMaxFailures
	}
	return *b.Policy.MaxFailures
}

// The values of the mode of a policy.
const (
	GitOpsModeApply    = "apply"
	GitOpsModePlanOnly = "plan-only"
)

// GitOpsVerifyRule is the rule of a binding whose runs send its stack to
// the servers to apply it, or to plan it unattended (a webhook, the poll).
// Servers that evaluate the code of a stack in their own process end with
// a stack that exhausts their memory or overflows its call stack, and
// running every push would put that within reach of everyone who can push:
// they are sent only what a signed commit or tag vouches for. Servers that
// evaluate stacks in a process of their own (Rigger 4.6d) lose only that
// process, so they are sent an unsigned stack too. Validation can't know
// the servers: the run asks them (GET /v1/rigger/info).
const GitOpsVerifyRule = "needs a verify block with public_keys unless the servers evaluate stacks in a process of their own " +
	"(GET /v1/rigger/info reports the evaluation mode \"process\"), checked when the binding runs"

// DefaultGitOpsRegistry is the registry of a published stack by default.
const DefaultGitOpsRegistry = "global"

// IsSource reports whether the binding is one of a published stack.
func (b *GitOpsBinding) IsSource() bool { return b.Source != "" }

// RegistryName returns the registry of a published stack.
func (b *GitOpsBinding) RegistryName() string {
	if b.Registry == "" {
		return DefaultGitOpsRegistry
	}
	return b.Registry
}

// Mode returns the mode of the binding: the one of its policy, apply when
// the policy names none.
func (b *GitOpsBinding) Mode() string {
	if b.Policy != nil && b.Policy.Mode != "" {
		return b.Policy.Mode
	}
	return GitOpsModeApply
}

// PlanOnly reports whether a run of the binding stops after the plan.
func (b *GitOpsBinding) PlanOnly() bool { return b.Mode() == GitOpsModePlanOnly }

// Prune reports whether an apply uninstalls the releases the stack owns and
// no longer has.
func (b *GitOpsBinding) Prune() bool { return b.Policy != nil && b.Policy.Prune }

// PruneData reports whether an apply may delete data, as the secrets of a
// namespace that goes: only one that prunes does.
func (b *GitOpsBinding) PruneData() bool { return b.Prune() && b.Policy.PruneData }

// Full reports whether a run sends every stack without asking the servers
// which of them changed.
func (b *GitOpsBinding) Full() bool { return b.Policy != nil && b.Policy.Full }

// VerifyConfig requires a stack to come from a commit or tag signed with one
// of the keys. The block turns it on; enabled = false turns it off.
type VerifyConfig struct {
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`

	// PublicKeys are armored PGP public keys, or !file: paths of them.
	PublicKeys []string `yaml:"public_keys,omitempty" json:"public_keys,omitempty"`
}

// Active reports whether signatures are required.
func (v *VerifyConfig) Active() bool {
	return v != nil && (v.Enabled == nil || *v.Enabled)
}

// EffectiveProvider returns the canonical provider name for this binding.
func (b *GitOpsBinding) EffectiveProvider() string {
	if b.Provider != "" {
		return strings.ToLower(b.Provider)
	}
	if b.Gitea != nil {
		return "gitea"
	}
	if b.GitHub != nil {
		return "github"
	}
	if b.GitLab != nil {
		return "gitlab"
	}
	return "forgejo"
}

// EffectiveAPIURL returns the API URL of a GitHub or GitLab binding.
func (b *GitOpsBinding) EffectiveAPIURL() string {
	switch {
	case b.EffectiveProvider() == "github" && b.GitHub != nil:
		return b.GitHub.APIURL
	case b.EffectiveProvider() == "gitlab" && b.GitLab != nil:
		return b.GitLab.APIURL
	}
	return ""
}

// EffectiveRepo returns the repository configuration for this binding: the
// one of its repository block, whichever provider it names (the provider
// decides the API, the block holds the repository). An empty one when the
// binding has no block.
func (b *GitOpsBinding) EffectiveRepo() *RepoConfig {
	if _, repo := b.RepoBlock(); repo != nil {
		return repo
	}
	return &RepoConfig{}
}

// RepoBlock returns the name of the repository block of the binding
// (forgejo, gitea, github or gitlab) and its repository settings; "" and
// nil without one. Validation allows exactly one block.
func (b *GitOpsBinding) RepoBlock() (string, *RepoConfig) {
	switch {
	case b.Forgejo != nil:
		return "forgejo", b.Forgejo
	case b.Gitea != nil:
		return "gitea", b.Gitea
	case b.GitHub != nil:
		return "github", &b.GitHub.RepoConfig
	case b.GitLab != nil:
		return "gitlab", &b.GitLab.RepoConfig
	}
	return "", nil
}

// RepoConfig defines common repository settings for Forgejo and Gitea.
type RepoConfig struct {
	URL                string `yaml:"url" json:"url"`
	Branch             string `yaml:"branch,omitempty" json:"branch,omitempty"`
	Ref                string `yaml:"ref,omitempty" json:"ref,omitempty"`
	Subpath            string `yaml:"subpath,omitempty" json:"subpath,omitempty"`
	AuthSecret         string `yaml:"auth_secret,omitempty" json:"auth_secret,omitempty"`
	SSHPrivateKey      string `yaml:"ssh_private_key,omitempty" json:"ssh_private_key,omitempty"`
	KnownHosts         string `yaml:"known_hosts,omitempty" json:"known_hosts,omitempty"`
	InsecureSkipVerify bool   `yaml:"insecure_skip_verify,omitempty" json:"insecure_skip_verify,omitempty"`
	CACertPEM          string `yaml:"ca_cert_pem,omitempty" json:"ca_cert_pem,omitempty"`
}

// GitHubConfig defines settings for GitHub Cloud or GitHub Enterprise Server.
type GitHubConfig struct {
	RepoConfig `yaml:",inline"`
	APIURL     string `yaml:"api_url,omitempty" json:"api_url,omitempty"`
}

// GitLabConfig defines settings for GitLab Cloud or Self-Managed.
type GitLabConfig struct {
	RepoConfig  `yaml:",inline"`
	ProjectPath string `yaml:"project_path,omitempty" json:"project_path,omitempty"`
	// APIURL is the API of a GitLab that does not serve it at the root of
	// its host, such as one under a path prefix.
	APIURL string `yaml:"api_url,omitempty" json:"api_url,omitempty"`
}

// WebhookConfig defines webhook callback authentication and filtering.
type WebhookConfig struct {
	SecretKey      string   `yaml:"secret_key,omitempty" json:"secret_key,omitempty"`
	Events         []string `yaml:"events,omitempty" json:"events,omitempty"`
	FilterBranches []string `yaml:"filter_branches,omitempty" json:"filter_branches,omitempty"`
	FilterTags     []string `yaml:"filter_tags,omitempty" json:"filter_tags,omitempty"`
}

type InventoryConfig struct {
	// Dir is a directory with the nodes of every region, in place of the
	// lists below. The loader fills them from the files of the region of
	// the plan (loadInventoryDir).
	Dir     string       `yaml:"dir,omitempty" json:"dir,omitempty"`
	Masters []NodeConfig `yaml:"masters,omitempty" json:"masters,omitempty"`
	Clients []NodeConfig `yaml:"clients,omitempty" json:"clients,omitempty"`
	// Decommission lists nodes that apply takes out of the cluster and
	// uninstalls. A node that is only deleted from masters/clients is not
	// uninstalled: apply finds it in the list of installed nodes
	// (.norca-deployer/nodes-<region>.json) and stops until it is listed
	// here.
	Decommission []DecommissionNode `yaml:"decommission,omitempty" json:"decommission,omitempty"`
	// Bastions are the machines through which the deployer reaches nodes
	// that are not open to it (connection.bastion).
	Bastions []BastionConfig `yaml:"bastions,omitempty" json:"bastions,omitempty"`
}

// DecommissionNode is a node to remove: clients are drained and purged,
// servers are removed from Raft and Serf; then Norca is uninstalled.
type DecommissionNode struct {
	NodeConfig `yaml:",inline"`
	// Role is the role the node had: master or client.
	Role string `yaml:"role" json:"role"`
	// DrainDeadline is the drain deadline of a client in seconds (default
	// 600); allocations still running then are stopped.
	DrainDeadline int `yaml:"drain_deadline,omitempty" json:"drain_deadline,omitempty"`
	// PurgeData also deletes data_dir, log_dir and apps_dir.
	PurgeData bool `yaml:"purge_data,omitempty" json:"purge_data,omitempty"`
	// Unreachable marks a machine that is gone for good: it is taken out
	// of the cluster without a connection to it, and Norca is not
	// uninstalled from it. Without it a node that cannot be reached fails
	// the decommission.
	Unreachable bool `yaml:"unreachable,omitempty" json:"unreachable,omitempty"`
}

// SetNodeDefaults fills the node keys the entry leaves empty with the
// defaults of a node (linux, amd64, ssh on port 22, tofu). SetDefaults of the
// plan leaves them empty: the engine first takes them from the installed
// node, which a default would hide.
func (d *DecommissionNode) SetNodeDefaults() {
	if d.Platform == "" {
		d.Platform = "linux"
	}
	if d.Arch == "" {
		d.Arch = "amd64"
	}
	if d.Connection.Mode == "" {
		d.Connection.Mode = "ssh"
	}
	if d.Connection.SSHPort == 0 {
		d.Connection.SSHPort = 22
	}
	if d.Connection.HostKeyChecking == "" {
		d.Connection.HostKeyChecking = HostKeyTOFU
	}
}

type NodeConfig struct {
	Host     string `yaml:"host" json:"host"`
	Hostname string `yaml:"hostname" json:"hostname"`
	Platform string `yaml:"platform" json:"platform"` // linux, windows
	Arch     string `yaml:"arch" json:"arch"`         // amd64, arm64, arm
	// ClusterAddress is the address other nodes reach this node on (e.g.
	// its VPN address) when it differs from the SSH host; used for
	// retry_join and the server certificate.
	ClusterAddress string `yaml:"cluster_address,omitempty" json:"cluster_address,omitempty"`
	// ClusterInterface is the exact name of the network card with that address, such as wg0. The
	// deployer reads the address there. ClusterAddress wins over it (AddressCard).
	ClusterInterface string `yaml:"cluster_interface,omitempty" json:"cluster_interface,omitempty"`
	// ClusterNetwork is the IPv4 range of the network with that address, such as 10.8.0.0/16, for
	// machines whose provider gives the card its name. A node has only one of this and
	// ClusterInterface.
	ClusterNetwork string `yaml:"cluster_network,omitempty" json:"cluster_network,omitempty"`
	// Datacenter overrides metadata.datacenter for this node.
	Datacenter     string           `yaml:"datacenter,omitempty" json:"datacenter,omitempty"`
	Connection     ConnectionConfig `yaml:"connection" json:"connection"`
	ServerSettings *ServerSettings  `yaml:"server_settings,omitempty" json:"server_settings,omitempty"`
	ClientSettings *ClientSettings  `yaml:"client_settings,omitempty" json:"client_settings,omitempty"`
	PathOverrides  *PathConfig      `yaml:"path_overrides,omitempty" json:"path_overrides,omitempty"`
	// HostFacts overrides what the deployer detects on a Linux node; set a
	// key only when the detection is wrong.
	HostFacts *HostFacts `yaml:"host_facts,omitempty" json:"host_facts,omitempty"`
	// Libvirt overrides the migration address of this node when the top-level
	// libvirt block selects it.
	Libvirt *NodeLibvirt `yaml:"libvirt,omitempty" json:"libvirt,omitempty"`
	// StorageDevices are the disks of this node for entries of storage, by
	// the name of the entry. They win over the device of the entry.
	StorageDevices map[string]string `yaml:"storage_devices,omitempty" json:"storage_devices,omitempty"`

	// Source is the file and entry of a node that comes from inventory.dir
	// ("../inventory/us-east/clients-web.hcl: clients[1]"), empty for a
	// node of the plan. It is not part of the node: no file and no list of
	// installed nodes has it.
	Source string `yaml:"-" json:"-"`
	// FoundAddress is the address that the deployer read on the card of the node (AddressCard) in
	// this run. It is no part of the node either. Address has it for the readers.
	FoundAddress string `yaml:"-" json:"-"`
}

// HostFacts are the facts of a node that the plan may set instead of the
// detection: every key is optional.
type HostFacts struct {
	Family         string `yaml:"family,omitempty" json:"family,omitempty"`                   // debian, rhel, alpine
	PackageManager string `yaml:"package_manager,omitempty" json:"package_manager,omitempty"` // apt, dnf, apk, none
	Init           string `yaml:"init,omitempty" json:"init,omitempty"`                       // systemd, openrc
}

// The values of host_facts.
const (
	FamilyDebian = "debian"
	FamilyRHEL   = "rhel"
	FamilyAlpine = "alpine"

	PackageManagerApt  = "apt"
	PackageManagerDnf  = "dnf"
	PackageManagerApk  = "apk"
	PackageManagerNone = "none"

	InitSystemd = "systemd"
	InitOpenRC  = "openrc"
)

type ConnectionConfig struct {
	Mode             string `yaml:"mode" json:"mode"` // local, ssh
	SSHUser          string `yaml:"ssh_user,omitempty" json:"ssh_user,omitempty"`
	SSHPassword      string `yaml:"ssh_password,omitempty" json:"ssh_password,omitempty"`
	SSHKeyPath       string `yaml:"ssh_key_path,omitempty" json:"ssh_key_path,omitempty"`
	SSHKeyPassphrase string `yaml:"ssh_key_passphrase,omitempty" json:"ssh_key_passphrase,omitempty"`
	SSHPrivateKey    string `yaml:"ssh_private_key,omitempty" json:"ssh_private_key,omitempty"`
	// SSHAgent signs with the keys of the SSH agent of the operator. A public
	// key in SSHKeyPath selects one of them.
	SSHAgent bool `yaml:"ssh_agent,omitempty" json:"ssh_agent,omitempty"`
	// SSHCertificatePath is the file of a user certificate. Its key is that of
	// SSHKeyPath or SSHPrivateKey, or a key of the agent.
	SSHCertificatePath string `yaml:"ssh_certificate_path,omitempty" json:"ssh_certificate_path,omitempty"`
	SSHPort            int    `yaml:"ssh_port,omitempty" json:"ssh_port,omitempty"`
	Become             bool   `yaml:"become,omitempty" json:"become,omitempty"`
	// BecomeMethod is how become gets root: sudo or doas. Empty: sudo when
	// the node has it, else doas.
	BecomeMethod   string `yaml:"become_method,omitempty" json:"become_method,omitempty"`
	BecomePassword string `yaml:"become_password,omitempty" json:"become_password,omitempty"`
	// HostKeyChecking: tofu (default; records unknown keys in
	// .norca-deployer/known_hosts and rejects changed ones), strict (the
	// key must already be known), off.
	HostKeyChecking string `yaml:"host_key_checking,omitempty" json:"host_key_checking,omitempty"`
	KnownHostsFile  string `yaml:"known_hosts_file,omitempty" json:"known_hosts_file,omitempty"`
	// Bastion is the name of the bastion (inventory.bastions) through which
	// the deployer reaches the node. nil says nothing, and a decommission
	// entry then takes the one of the installed node; "" is a direct
	// connection, also when the defaults have a bastion.
	Bastion *string `yaml:"bastion,omitempty" json:"bastion,omitempty"`
	// ForwardPort is the port of the bastion that leads to the SSH server of
	// the node. The deployer connects to it and does not log in to the
	// bastion. SSHPort stays the port on the node.
	ForwardPort int `yaml:"forward_port,omitempty" json:"forward_port,omitempty"`
}

type ServerSettings struct {
	// Role is the role of the server in the Raft cluster: voter (the
	// default), standby or observer (norca server.role). Only voter-role
	// servers count for bootstrap_expect.
	Role            string `yaml:"role,omitempty" json:"role,omitempty"`
	BootstrapExpect int    `yaml:"bootstrap_expect" json:"bootstrap_expect"`
	RaftMultiplier  int    `yaml:"raft_multiplier,omitempty" json:"raft_multiplier,omitempty"`
	LogLevel        string `yaml:"log_level,omitempty" json:"log_level,omitempty"`
	// WorkerShutdownTimeout is how long the server waits for its scheduling
	// workers when it shuts down (norca server.worker_shutdown_timeout): a
	// duration, "0" for no wait. Empty leaves the agent default, 30s.
	WorkerShutdownTimeout string `yaml:"worker_shutdown_timeout,omitempty" json:"worker_shutdown_timeout,omitempty"`
	// Extra is HCL appended inside the server block of norca.hcl.
	Extra string `yaml:"extra,omitempty" json:"extra,omitempty" plan:"content"`
}

type ClientSettings struct {
	NetworkInterface string   `yaml:"network_interface,omitempty" json:"network_interface,omitempty"`
	CNISubnet        string   `yaml:"cni_subnet,omitempty" json:"cni_subnet,omitempty"`
	CNIPlugins       []string `yaml:"cni_plugins,omitempty" json:"cni_plugins,omitempty"`
	Drivers          []string `yaml:"drivers,omitempty" json:"drivers,omitempty"` // docker, exec, raw_exec
	EnableRawExec    bool     `yaml:"enable_raw_exec" json:"enable_raw_exec"`
	// RawExecAllowedDevices are the devices raw_exec tasks may use beyond
	// the default ones where cgroups filter devices (Norca raw_exec
	// allowed_devices): paths under /dev, e.g. /dev/fuse, or "*".
	RawExecAllowedDevices []string `yaml:"raw_exec_allowed_devices,omitempty" json:"raw_exec_allowed_devices,omitempty"`
	// DriverOptions are what the jobs may ask of the other drivers.
	DriverOptions        *DriverOptions `yaml:"driver_options,omitempty" json:"driver_options,omitempty"`
	GCDiskUsageThreshold int            `yaml:"gc_disk_usage_threshold,omitempty" json:"gc_disk_usage_threshold,omitempty"`
	// MaxKillTimeout caps the kill_timeout of the tasks of the client (Norca
	// client.max_kill_timeout): a Go duration.
	MaxKillTimeout    string             `yaml:"max_kill_timeout,omitempty" json:"max_kill_timeout,omitempty"`
	NativeAppVolumes  *NativeAppVolumes  `yaml:"native_app_volumes,omitempty" json:"native_app_volumes,omitempty"`
	CustomHostVolumes []HostVolumeConfig `yaml:"custom_host_volumes,omitempty" json:"custom_host_volumes,omitempty"`

	// NodeClass and Meta are the scheduling labels of the node: jobs select
	// nodes with constraint, affinity, spread or separate on
	// ${node.class} and ${meta.<key>}.
	NodeClass string            `yaml:"node_class,omitempty" json:"node_class,omitempty"`
	NodePool  string            `yaml:"node_pool,omitempty" json:"node_pool,omitempty"`
	Meta      map[string]string `yaml:"meta,omitempty" json:"meta,omitempty"`
	// HostNetworks are named networks that job ports can be bound to.
	HostNetworks []HostNetworkConfig `yaml:"host_networks,omitempty" json:"host_networks,omitempty"`
	// Reserved resources are kept for the operating system and the
	// services outside Norca.
	Reserved        *ReservedConfig        `yaml:"reserved,omitempty" json:"reserved,omitempty"`
	DrainOnShutdown *DrainOnShutdownConfig `yaml:"drain_on_shutdown,omitempty" json:"drain_on_shutdown,omitempty"`
	// The Norca blocks of the client: the defaults of its service lookups,
	// its usage reports, its use of the system bus and its DNS server.
	NativeServiceDiscovery *ClientDiscoveryConfig `yaml:"native_service_discovery,omitempty" json:"native_service_discovery,omitempty"`
	Usage                  *ClientUsageConfig     `yaml:"usage,omitempty" json:"usage,omitempty"`
	Bus                    *ClientBusConfig       `yaml:"bus,omitempty" json:"bus,omitempty"`
	DNS                    *ClientDNSConfig       `yaml:"dns,omitempty" json:"dns,omitempty"`
	// AllocMigrate is the client's choice of how it takes the ephemeral
	// disk data of a migrating allocation.
	AllocMigrate *AllocMigrateSettings `yaml:"alloc_migrate,omitempty" json:"alloc_migrate,omitempty"`
	// Extra is HCL appended inside the client block of norca.hcl, for
	// settings the deployer does not model.
	Extra string `yaml:"extra,omitempty" json:"extra,omitempty" plan:"content"`
}

// HostNetworkConfig is a client host_network block.
type HostNetworkConfig struct {
	Name          string `yaml:"name" json:"name"`
	Interface     string `yaml:"interface,omitempty" json:"interface,omitempty"`
	CIDR          string `yaml:"cidr,omitempty" json:"cidr,omitempty"`
	ReservedPorts string `yaml:"reserved_ports,omitempty" json:"reserved_ports,omitempty"`
}

// ReservedConfig is the client reserved block.
type ReservedConfig struct {
	CPU           int    `yaml:"cpu,omitempty" json:"cpu,omitempty"`       // MHz
	Memory        int    `yaml:"memory,omitempty" json:"memory,omitempty"` // MB
	Disk          int    `yaml:"disk,omitempty" json:"disk,omitempty"`     // MB
	ReservedPorts string `yaml:"reserved_ports,omitempty" json:"reserved_ports,omitempty"`
}

// DrainOnShutdownConfig drains the node when the agent stops (e.g. on a
// reboot), so that its allocations move first.
type DrainOnShutdownConfig struct {
	Deadline         string `yaml:"deadline,omitempty" json:"deadline,omitempty"` // e.g. "1h" (default 1h)
	Force            bool   `yaml:"force,omitempty" json:"force,omitempty"`
	IgnoreSystemJobs bool   `yaml:"ignore_system_jobs,omitempty" json:"ignore_system_jobs,omitempty"`
}

// AllocMigrateSettings is the client alloc_migrate block. The port is
// network.ports.alloc_migrate.
type AllocMigrateSettings struct {
	// Mode is auto (the default of the agent), direct (only from the
	// client of the previous node, in the same datacenter) or relay (always
	// through the servers).
	Mode string `yaml:"mode,omitempty" json:"mode,omitempty"`
}

// AllocMigrateModes are the values of client_settings.alloc_migrate.mode.
var AllocMigrateModes = []string{"auto", "direct", "relay"}

// NodePoolConfig describes a node pool.
type NodePoolConfig struct {
	Name        string            `yaml:"name" json:"name"`
	Description string            `yaml:"description,omitempty" json:"description,omitempty"`
	Meta        map[string]string `yaml:"meta,omitempty" json:"meta,omitempty"`
}

// NamespaceConfig describes a namespace.
type NamespaceConfig struct {
	Name        string            `yaml:"name" json:"name"`
	Description string            `yaml:"description,omitempty" json:"description,omitempty"`
	Meta        map[string]string `yaml:"meta,omitempty" json:"meta,omitempty"`
}

type NativeAppVolumes struct {
	EnableDefaults bool `yaml:"enable_defaults" json:"enable_defaults"` // bin, work, config, data
}

type HostVolumeConfig struct {
	Name     string `yaml:"name" json:"name"`
	Path     string `yaml:"path" json:"path"`
	ReadOnly bool   `yaml:"read_only" json:"read_only"`
	Owner    string `yaml:"owner,omitempty" json:"owner,omitempty"`
	Mode     string `yaml:"mode,omitempty" json:"mode,omitempty"`
}

// NodeScalingConfig is the node_scaling block: the deployer writes, after
// apply, the Variables the node scaling operator (norca-nodescaler) reads:
// nodescaler/bootstrap/<region> (the cluster CA, the node CA of the region
// and its key, the agent configuration template of a scaled node) and
// nodescaler/network/<region> (the firewall ranges). The node CA is issued
// with `pki issue-node-ca`.
type NodeScalingConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`

	// Namespace of the Variables (default "norca-system", the namespace of
	// the operator modules). The bootstrap Variable holds the key of the node
	// CA: only the operator may read it.
	Namespace string `yaml:"namespace,omitempty" json:"namespace,omitempty"`

	// Validity of a node certificate, in days ("60d", the default) or
	// hours ("720h").
	Validity string `yaml:"validity,omitempty" json:"validity,omitempty"`

	// Client are the client settings of a scaled node (drivers, raw_exec,
	// extra, reserved resources, host networks), over client_defaults.
	// The node pool, class and meta come from the node group.
	Client *ClientSettings `yaml:"client,omitempty" json:"client,omitempty"`

	// Machine is what a scaled machine needs on its disk: the install script
	// of `node-scaling install-script` and where norca-join is.
	Machine *NodeMachineConfig `yaml:"machine,omitempty" json:"machine,omitempty"`
}

// NodeMachineConfig is the node_scaling.machine block: how the norca binary,
// the CNI plugins, norca-join, the directories and the unit of the agent get
// onto a scaled machine. One install script does it, generated from the plan
// (`norca-deployer node-scaling install-script`).
type NodeMachineConfig struct {
	// Install is when the script runs: "image" (default), when the image of
	// the provider is built, or "boot", at the first boot: apply writes the
	// script into the bootstrap Variable and the bootstrap of the operator
	// runs it before it starts norca-join or the agent.
	Install string `yaml:"install,omitempty" json:"install,omitempty"`

	// Arch is the architecture of the machines (amd64 by default): the
	// script of the bootstrap Variable is for this one.
	Arch string `yaml:"arch,omitempty" json:"arch,omitempty"`

	// JoinBinary is where norca-join is on the machines (default
	// /usr/local/bin/norca-join). It is written into the bootstrap Variable
	// only when set.
	JoinBinary string `yaml:"join_binary,omitempty" json:"join_binary,omitempty"`

	// JoinDownload is where the script downloads norca-join from; without
	// it the script only checks that the binary is there.
	JoinDownload *JoinDownload `yaml:"join_download,omitempty" json:"join_download,omitempty"`
}

// JoinDownload is where the install script downloads norca-join from: a
// URL and its digest (source url, the default), or a release of
// norca-platform named by its version (source official).
type JoinDownload struct {
	// Source is url (the default) or official.
	Source string `yaml:"source,omitempty" json:"source,omitempty"`

	// URL and ChecksumSHA256 are the binary and its digest (source url).
	URL            string `yaml:"url,omitempty" json:"url,omitempty"`
	ChecksumSHA256 string `yaml:"checksum_sha256,omitempty" json:"checksum_sha256,omitempty"`

	// Version is the release of norca-platform (source official): the
	// script downloads norca-join_<version>_linux_<arch> of the release,
	// whose digest the deployer reads from its
	// norca-platform_<version>_SHA256SUMS. The same static binary serves
	// glibc and musl (Alpine) machines.
	Version string `yaml:"version,omitempty" json:"version,omitempty"`
	// DownloadBaseURL is where the releases are (source official; default
	// DefaultJoinDownloadBaseURL): <base>/v<version>/<file>, the layout of
	// GitHub releases, which a mirror keeps.
	DownloadBaseURL string `yaml:"download_base_url,omitempty" json:"download_base_url,omitempty"`
}

// The sources of node_scaling.machine.join_download.
const (
	// JoinDownloadURL is a URL and its digest.
	JoinDownloadURL = "url"
	// JoinDownloadOfficial is a release of norca-platform (ReleaseOfficial).
	JoinDownloadOfficial = ReleaseOfficial
)

// DefaultJoinDownloadBaseURL is where the releases of norca-platform are.
const DefaultJoinDownloadBaseURL = "https://github.com/bacanoo-io/norca-platform/releases/download"

// Official reports whether norca-join comes from a release of
// norca-platform.
func (d *JoinDownload) Official() bool {
	return d != nil && d.Source == JoinDownloadOfficial
}

// The install modes of node_scaling.machine.
const (
	MachineInstallImage = "image"
	MachineInstallBoot  = "boot"
)

// DefaultJoinBinary is where norca-join is on a machine by default (the
// default of the operator too).
const DefaultJoinBinary = "/usr/local/bin/norca-join"

// JoinBinaryPath is where norca-join is on the machines.
func (m *NodeMachineConfig) JoinBinaryPath() string {
	if m == nil || m.JoinBinary == "" {
		return DefaultJoinBinary
	}
	return m.JoinBinary
}

// InstallAtBoot reports whether the install script runs at the first boot.
func (m *NodeMachineConfig) InstallAtBoot() bool {
	return m != nil && m.Install == MachineInstallBoot
}

// MachineArch is the architecture of the scaled machines.
func (m *NodeMachineConfig) MachineArch() string {
	if m == nil || m.Arch == "" {
		return "amd64"
	}
	return m.Arch
}

// TreeStage is the tree line of a plan: apply applies the tree as its last
// stage, with the management token of the plan.
type TreeStage struct {
	// Path is the root of the tree (its workbook.hcl), relative to the plan.
	Path string `yaml:"path" json:"path"`
	// Config is a startup configuration of the tree commands, relative to
	// the plan: its values block and limits.
	Config string `yaml:"config,omitempty" json:"config,omitempty"`
	// Region is the region of the stacks (default global).
	Region string `yaml:"region,omitempty" json:"region,omitempty"`
	// Mode is apply (default) or plan-only.
	Mode string `yaml:"mode,omitempty" json:"mode,omitempty"`
	// Prune allows deletes; PruneJobs and PruneData those of jobs and of
	// Variables, CSI volumes, Consul KV keys and the secrets of a deleted
	// namespace too.
	Prune     bool `yaml:"prune,omitempty" json:"prune,omitempty"`
	PruneJobs bool `yaml:"prune_jobs,omitempty" json:"prune_jobs,omitempty"`
	PruneData bool `yaml:"prune_data,omitempty" json:"prune_data,omitempty"`
}

// WorkbookStatus is the name with which the workbook of a plan keeps a pause in the cluster, beside
// the status of the bindings. No binding can have it, as their names begin with a letter or a digit.
const WorkbookStatus = "_workbook"

// WorkbookBinding is the workbook of the plan as a GitOps binding, nil without one. No commit
// belongs to it, and only an apply runs it.
func (p *DeploymentPlan) WorkbookBinding() *GitOpsBinding {
	ts := p.Tree
	if ts == nil {
		return nil
	}
	return &GitOpsBinding{Name: WorkbookStatus, Region: cmp.Or(ts.Region, p.Metadata.Region), Tree: &GitOpsTree{},
		Policy: &GitOpsPolicy{Mode: cmp.Or(ts.Mode, GitOpsModeApply), Prune: ts.Prune, PruneData: ts.PruneData}}
}
