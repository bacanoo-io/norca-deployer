// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidateBecomeMethodAndHostFacts(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(n *NodeConfig)
		err    string // "" is valid
	}{
		{"sudo", func(n *NodeConfig) { n.Connection.Become, n.Connection.BecomeMethod = true, BecomeSudo }, ""},
		{"doas", func(n *NodeConfig) { n.Connection.Become, n.Connection.BecomeMethod = true, BecomeDoas }, ""},
		{"sudo with a password", func(n *NodeConfig) {
			n.Connection.Become, n.Connection.BecomeMethod, n.Connection.BecomePassword = true, BecomeSudo, "pw"
		}, ""},
		{"doas with a password", func(n *NodeConfig) {
			n.Connection.Become, n.Connection.BecomeMethod, n.Connection.BecomePassword = true, BecomeDoas, "pw"
		}, "become_password cannot be used with become_method doas"},
		{"unknown method", func(n *NodeConfig) { n.Connection.Become, n.Connection.BecomeMethod = true, "su" }, "must be sudo or doas"},
		{"method without become", func(n *NodeConfig) { n.Connection.BecomeMethod = BecomeDoas }, "needs become: true"},
		{"all facts", func(n *NodeConfig) {
			n.HostFacts = &HostFacts{Family: FamilyDebian, PackageManager: PackageManagerApt, Init: InitSystemd}
		}, ""},
		{"no package manager", func(n *NodeConfig) { n.HostFacts = &HostFacts{PackageManager: PackageManagerNone} }, ""},
		{"rhel family", func(n *NodeConfig) { n.HostFacts = &HostFacts{Family: FamilyRHEL} }, ""},
		{"unknown family", func(n *NodeConfig) { n.HostFacts = &HostFacts{Family: "arch"} }, "must be debian, rhel or alpine"},
		{"dnf", func(n *NodeConfig) { n.HostFacts = &HostFacts{Family: FamilyRHEL, PackageManager: PackageManagerDnf} }, ""},
		{"apk and openrc", func(n *NodeConfig) {
			n.HostFacts = &HostFacts{Family: FamilyAlpine, PackageManager: PackageManagerApk, Init: InitOpenRC}
		}, ""},
		{"unknown package manager", func(n *NodeConfig) { n.HostFacts = &HostFacts{PackageManager: "pacman"} }, "must be apt, dnf, apk or none"},
		{"unknown init", func(n *NodeConfig) { n.HostFacts = &HostFacts{Init: "runit"} }, "must be systemd or openrc"},
		{"windows", func(n *NodeConfig) { n.Platform, n.HostFacts = "windows", &HostFacts{Family: FamilyDebian} }, "for Linux nodes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := validPlan()
			tt.mutate(&p.Inventory.Masters[0])
			err := p.Validate()
			switch {
			case tt.err == "" && err != nil:
				t.Fatalf("valid plan rejected: %v", err)
			case tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)):
				t.Fatalf("got %v, want an error with %q", err, tt.err)
			}
		})
	}
}

// The release and the CNI plugins are downloaded from
// <download_base_url>/<version>/: the version is a tag with its v, and a
// custom-url source has a URL of its own.
func TestReleaseAndCNISources(t *testing.T) {
	tests := []struct {
		name, plan, err string
	}{
		{"official", "", ""},
		{"release version without v", "release: {version: 0.3.0}\n", `release.version "0.3.0" must look like v1.2.3`},
		{"cni version without v", "cni: {version: 1.9.1}\n", `cni.version "1.9.1" must look like v1.9.1`},
		{"release custom-url without url", "release: {source: custom-url}\n", "release.download_base_url is required for source custom-url"},
		{"release custom-url", "release: {source: custom-url, download_base_url: https://mirror.example/norca}\n", ""},
		{"cni custom-url without url", "cni: {source: custom-url}\n", "cni.download_base_url is required for source custom-url"},
		{"cni url", "cni: {source: custom-url, download_base_url: not-a-url}\n", `cni.download_base_url "not-a-url" must be an http(s) URL`},
		{"cni custom-url", "cni: {source: custom-url, download_base_url: https://mirror.example/cni}\n", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := Parse([]byte("inventory:\n  masters:\n    - host: 10.0.0.1\n"+tt.plan), FormatYAML, "")
			if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Fatalf("got %v, want %q", err, tt.err)
			}
			if tt.name == "official" && (p.Release.DownloadBaseURL == "" || p.CNI.DownloadBaseURL == "") {
				t.Fatal("the official source has no URL")
			}
		})
	}
}

// A plan with several errors reports the same first one on every run: the
// checks that range over a map take its keys in order.
func TestFirstErrorIsStable(t *testing.T) {
	tests := map[string]func(p *DeploymentPlan){
		"meta keys": func(p *DeploymentPlan) {
			p.Inventory.Masters[0].ClientSettings = &ClientSettings{Meta: map[string]string{"b ad": "", "a bad": "", "c bad": "", "d bad": ""}}
		},
		"node pool meta": func(p *DeploymentPlan) {
			p.NodePools = []NodePoolConfig{{Name: "p", Meta: map[string]string{"b ad": "", "a bad": "", "c bad": "", "d bad": ""}}}
		},
		"script env": func(p *DeploymentPlan) {
			p.Scripts[0].Env = map[string]string{"B-X": "", "A-X": "", "C-X": "", "D-X": ""}
		},
		"secret items": func(p *DeploymentPlan) {
			p.Secrets = &SecretsConfig{Store: SecretStoreBuiltin, Bootstrap: []BootstrapSecret{{
				Type: SecretTypeSecret, Path: "a/b", Namespace: "default",
				Items: map[string]string{"b bad": "x", "a bad": "x", "c bad": "x", "d bad": "x"},
			}}}
		},
		"rigger vars": func(p *DeploymentPlan) {
			p.Rigger = &RiggerConfig{StackDir: "s", Vars: map[string]string{"B": "", "A": "", "C": "", "D": ""}}
		},
		"firewall lists": func(p *DeploymentPlan) {
			p.Tuning.Firewall = &FirewallConfig{ClusterCIDRs: []string{"x"}, APICIDRs: []string{"x"}, LeafNodeCIDRs: []string{"x"}, EphemeralCIDRs: []string{"x"}}
		},
		"dnf urls": func(p *DeploymentPlan) {
			p.HostPackages.Dnf = &DnfPackages{Repositories: []DnfRepository{{Name: "d", BaseURL: "ftp://x", Metalink: "ftp://y", Key: testKey}}}
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			first := ""
			for range 50 {
				p := validPlan()
				mutate(p)
				err := p.Validate()
				if err == nil {
					t.Fatal("no error")
				}
				if first == "" {
					first = err.Error()
				}
				if err.Error() != first {
					t.Fatalf("first error %q, then %q", first, err.Error())
				}
			}
		})
	}
}

// Fields that end up in file names, the agent configuration or the
// selection of nodes are checked.
func TestFieldsThatWereNotChecked(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(p *DeploymentPlan)
		err    string
	}{
		{"bind address", func(p *DeploymentPlan) { p.Network.BindAddress = "not an ip" }, "network.bind_address"},
		{"bind address ip", func(p *DeploymentPlan) { p.Network.BindAddress = "0.0.0.0" }, ""},
		{"bind address template", func(p *DeploymentPlan) { p.Network.BindAddress = `{{ GetPrivateIP }}` }, ""},
		{"region", func(p *DeploymentPlan) { p.Metadata.Region = "../../x" }, "metadata.region"},
		{"datacenter", func(p *DeploymentPlan) { p.Metadata.Datacenter = "a b" }, "metadata.datacenter"},
		{"datacenter of a node", func(p *DeploymentPlan) { p.Inventory.Masters[0].Datacenter = "a/b" }, "datacenter"},
		{"region with a dot", func(p *DeploymentPlan) { p.Metadata.Region = "eu-west.1" }, ""},
		{"driver name", func(p *DeploymentPlan) {
			p.Inventory.Masters[0].ClientSettings = &ClientSettings{Drivers: []string{"docker,exec"}}
		}, "drivers"},
		{"host volume without name", func(p *DeploymentPlan) {
			p.Inventory.Masters[0].ClientSettings = &ClientSettings{CustomHostVolumes: []HostVolumeConfig{{Path: "/data"}}}
		}, "custom_host_volumes[0]"},
		{"host volume relative path", func(p *DeploymentPlan) {
			p.Inventory.Masters[0].ClientSettings = &ClientSettings{CustomHostVolumes: []HostVolumeConfig{{Name: "data", Path: "data"}}}
		}, "custom_host_volumes[0]"},
		{"host volume on windows", func(p *DeploymentPlan) {
			p.Inventory.Masters[0].ClientSettings = &ClientSettings{CustomHostVolumes: []HostVolumeConfig{{Name: "data", Path: `C:\data`}}}
		}, ""},
		{"host volume", func(p *DeploymentPlan) {
			p.Inventory.Masters[0].ClientSettings = &ClientSettings{CustomHostVolumes: []HostVolumeConfig{{Name: "data", Path: "/data"}}}
		}, ""},
		{"script hosts", func(p *DeploymentPlan) { p.Scripts[0].Hosts = []string{"nope"} }, `scripts[0]: hosts[0]: "nope"`},
		{"script hosts of the plan", func(p *DeploymentPlan) { p.Scripts[0].Hosts = []string{"10.0.0.1"} }, ""},
		{"package hosts", func(p *DeploymentPlan) { p.HostPackages.Apt.Install[0].Hosts = []string{"nope"} }, `host_packages.apt.install[0]: hosts[0]: "nope"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := validPlan()
			tt.mutate(p)
			err := p.Validate()
			if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Fatalf("got %v, want %q", err, tt.err)
			}
		})
	}

	// A driver that is no built-in driver of Norca may be a plugin: a
	// warning, not an error.
	p := validPlan()
	p.Inventory.Masters[0].ClientSettings = &ClientSettings{Drivers: []string{"docker", "bogus"}}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if w := strings.Join(p.Warnings(), "\n"); !strings.Contains(w, `"bogus"`) {
		t.Fatalf("warnings %q", w)
	}
}

// unreachable: true takes a machine that is gone for good out of the cluster
// without uninstalling Norca from it; purge_data needs the machine.
func TestValidateDecommissionUnreachable(t *testing.T) {
	plan, err := loadBody(t, "plan.yaml", `
metadata: {name: prod, region: eu}
inventory:
  masters: [{host: 10.0.0.1, hostname: s1}]
  decommission:
    - {hostname: w2, unreachable: true}
`)
	if err != nil {
		t.Fatal(err)
	}
	if d := plan.Inventory.Decommission[0]; !d.Unreachable {
		t.Fatalf("unreachable not read: %+v", d)
	}
	plan.Inventory.Decommission[0].PurgeData = true
	if err := plan.Validate(); err == nil || !strings.Contains(err.Error(), "purge_data") {
		t.Fatalf("unreachable with purge_data: %v", err)
	}
}

// A node whose host is its hostname is no duplicate of itself; two nodes
// of one name still are (doc/errors.md 3.2).
func TestValidateHostEqualToItsHostname(t *testing.T) {
	p := validPlan()
	p.Inventory.Masters = []NodeConfig{{Host: "node1.example.com", Hostname: "node1.example.com", ClusterAddress: "10.0.0.1"}}
	p.SetDefaults()
	if err := p.Validate(); err != nil {
		t.Fatalf("rejected: %v", err)
	}

	p.Inventory.Clients = []NodeConfig{{Host: "10.0.0.9", Hostname: "node1.example.com"}}
	p.SetDefaults()
	if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "is also used by master[0]") {
		t.Fatalf("err = %v, want the duplicate", err)
	}
}

// What the Norca agent refuses at its start is refused before the install
// (doc/errors.md 3.5).
func TestValidateWhatTheAgentRefuses(t *testing.T) {
	backup := func() *BackupConfig {
		return &BackupConfig{Enabled: true, Destination: BackupDestinationConfig{Name: "s3", Bucket: "bkt"},
			Encryption: BackupEncryptionConfig{Recipients: []string{goodRecipient}}}
	}
	for name, tc := range map[string]struct {
		mod  func(*DeploymentPlan)
		want string
	}{
		"raft_multiplier": {func(p *DeploymentPlan) { p.Inventory.Masters[0].ServerSettings = &ServerSettings{RaftMultiplier: 100} }, "raft_multiplier"},
		"log_level":       {func(p *DeploymentPlan) { p.Inventory.Masters[0].ServerSettings = &ServerSettings{LogLevel: "verbose"} }, "log_level"},
		"worker_shutdown_timeout not a duration": {func(p *DeploymentPlan) {
			p.Inventory.Masters[0].ServerSettings = &ServerSettings{WorkerShutdownTimeout: "30"}
		}, "worker_shutdown_timeout"},
		"worker_shutdown_timeout negative": {func(p *DeploymentPlan) {
			p.Inventory.Masters[0].ServerSettings = &ServerSettings{WorkerShutdownTimeout: "-5s"}
		}, "worker_shutdown_timeout"},
		"backup schedule": {func(p *DeploymentPlan) { p.Backup = backup(); p.Backup.Schedule = "every day" }, "backup.schedule"},
		"backup s3 path": {func(p *DeploymentPlan) {
			p.Backup = backup()
			p.Backup.Destination.Path = "/srv/backups"
		}, "backup.destination.path"},
	} {
		p := validPlan()
		tc.mod(p)
		p.SetDefaults()
		if err := p.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
	}

	// What the agent takes stays: a log level in any case, a cron schedule,
	// a worker wait of 0 (no wait).
	p := validPlan()
	p.Inventory.Masters[0].ServerSettings = &ServerSettings{LogLevel: "debug", RaftMultiplier: 5, WorkerShutdownTimeout: "0"}
	p.Backup = backup()
	p.Backup.Schedule = "0 3 * * *"
	p.SetDefaults()
	if err := p.Validate(); err != nil {
		t.Fatalf("refused: %v", err)
	}
}

// Two nodes are told apart however their addresses are written: the same
// cluster_address, another spelling of one IPv6 address, a hostname in
// another case (doc/errors.md 3.9).
func TestValidateDuplicateNodesInAnyWriting(t *testing.T) {
	for name, nodes := range map[string][]NodeConfig{
		"cluster_address": {{Host: "h1.example", Hostname: "s1", ClusterAddress: "10.0.0.5"}, {Host: "h2.example", Hostname: "s2", ClusterAddress: "10.0.0.5"}},
		"IPv6 spellings":  {{Host: "fd00::1", Hostname: "s1"}, {Host: "fd00:0:0::1", Hostname: "s2"}},
		"hostname case":   {{Host: "10.0.0.1", Hostname: "Node1"}, {Host: "10.0.0.2", Hostname: "node1"}},
	} {
		p := validPlan()
		p.Inventory.Masters = nodes
		p.SetDefaults()
		if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "is also used by") {
			t.Errorf("%s: got %v, want the duplicate", name, err)
		}
	}
	// A node whose cluster address is its host is no duplicate of itself.
	p := validPlan()
	p.Inventory.Masters = []NodeConfig{{Host: "10.0.0.1", Hostname: "s1", ClusterAddress: "10.0.0.1"}}
	p.SetDefaults()
	if err := p.Validate(); err != nil {
		t.Fatalf("refused: %v", err)
	}
}

// A gossip key that starts like an encrypted value but is not one in the
// form the deployer decrypts is refused: it went into the agent
// configuration as written (doc/errors.md 3.9).
func TestValidateGossipKeyOfAnotherEncryptedForm(t *testing.T) {
	p := validPlan()
	p.Security.GossipEncryptionKey = "!enc:v1:AAAA"
	if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "gossip_encryption_key") {
		t.Fatalf("err = %v", err)
	}
	p.Security.GossipEncryptionKey = "!enc:v1:aes-gcm:AAAA"
	if err := p.Validate(); err != nil {
		t.Fatalf("refused: %v", err)
	}
}

// security.region_links takes AUTO_GENERATE with a ca_dir, or the files of
// a link root; and a region with links needs a name that is one DNS label,
// which a name with "." or "_" is not (the link trust domain).
func TestPlanValidate_RegionLinks(t *testing.T) {
	tests := []struct {
		name   string
		region string
		links  *RegionLinksConfig
		err    string // "" is valid
	}{
		{"auto generate", "eu", &RegionLinksConfig{CA: LinkCAAutoGenerate, CADir: "../link-ca"}, ""},
		{"the files of a root", "us-east", &RegionLinksConfig{CA: "root.pem,root.key"}, ""},
		{"the files of a root with spaces", "eu", &RegionLinksConfig{CA: " root.pem , keys/root.key "}, ""},
		{"no links: a dot in the region", "eu.west", nil, ""},
		{"no links: an underscore in the region", "us_east", nil, ""},
		{"no ca", "eu", &RegionLinksConfig{CADir: "../link-ca"}, "security.region_links.ca"},
		{"an unknown ca value", "eu", &RegionLinksConfig{CA: "GENERATE", CADir: "../link-ca"}, "security.region_links.ca"},
		{"a lower case auto generate", "eu", &RegionLinksConfig{CA: "auto_generate", CADir: "../link-ca"}, "security.region_links.ca"},
		{"one path", "eu", &RegionLinksConfig{CA: "root.pem"}, "security.region_links.ca"},
		{"three paths", "eu", &RegionLinksConfig{CA: "a.pem,b.key,c"}, "security.region_links.ca"},
		{"an empty key path", "eu", &RegionLinksConfig{CA: "root.pem,"}, "security.region_links.ca"},
		{"auto generate without ca_dir", "eu", &RegionLinksConfig{CA: LinkCAAutoGenerate}, "security.region_links.ca_dir"},
		{"the files of a root and a ca_dir", "eu", &RegionLinksConfig{CA: "root.pem,root.key", CADir: "../link-ca"}, "security.region_links.ca_dir"},
		{"a dot in the region", "eu.west", &RegionLinksConfig{CA: LinkCAAutoGenerate, CADir: "../link-ca"}, "metadata.region"},
		{"an underscore in the region", "us_east", &RegionLinksConfig{CA: LinkCAAutoGenerate, CADir: "../link-ca"}, "metadata.region"},
		{"a region ending with a dash", "eu-", &RegionLinksConfig{CA: LinkCAAutoGenerate, CADir: "../link-ca"}, "metadata.region"},
		{"rotation settings", "eu", &RegionLinksConfig{CA: LinkCAAutoGenerate, CADir: "../link-ca",
			RotateRootPercentLeft: 25, ActivationDelay: "48h", PreviousRootGrace: "0s"}, ""},
		{"a percent of 100", "eu", &RegionLinksConfig{CA: LinkCAAutoGenerate, CADir: "../link-ca", RotateRootPercentLeft: 100},
			"security.region_links.rotate_root_percent_left"},
		{"a negative percent", "eu", &RegionLinksConfig{CA: LinkCAAutoGenerate, CADir: "../link-ca", RotateRootPercentLeft: -1},
			"security.region_links.rotate_root_percent_left"},
		{"a delay that is no duration", "eu", &RegionLinksConfig{CA: LinkCAAutoGenerate, CADir: "../link-ca", ActivationDelay: "30d"},
			"security.region_links.activation_delay"},
		{"a negative grace", "eu", &RegionLinksConfig{CA: LinkCAAutoGenerate, CADir: "../link-ca", PreviousRootGrace: "-1h"},
			"security.region_links.previous_root_grace"},
		{"rotation of the files of a root", "eu", &RegionLinksConfig{CA: "root.pem,root.key", ActivationDelay: "1h"},
			"security.region_links.activation_delay is only for ca AUTO_GENERATE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := validPlan()
			p.Metadata.Region = tt.region
			p.Security.RegionLinks = tt.links
			err := p.Validate()
			switch {
			case tt.err == "" && err != nil:
				t.Fatalf("valid plan rejected: %v", err)
			case tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)):
				t.Fatalf("got %v, want an error with %q", err, tt.err)
			}
		})
	}
}

// The rotation settings have the defaults of the workload CA of the servers
// (a third of the lifetime left) and of the design (30 days of activation
// delay, one hour of grace).
func TestRegionLinksRotationDefaults(t *testing.T) {
	rl := &RegionLinksConfig{}
	if got := rl.RotateRootWhenLeft(300 * time.Hour); got != 100*time.Hour {
		t.Fatalf("a third of 300h: %s", got)
	}
	if rl.LinkActivationDelay() != 720*time.Hour || rl.LinkPreviousRootGrace() != time.Hour {
		t.Fatalf("defaults %s %s", rl.LinkActivationDelay(), rl.LinkPreviousRootGrace())
	}
	rl = &RegionLinksConfig{RotateRootPercentLeft: 20, ActivationDelay: "2h", PreviousRootGrace: "5m"}
	if got := rl.RotateRootWhenLeft(300 * time.Hour); got != 60*time.Hour {
		t.Fatalf("20 percent of 300h: %s", got)
	}
	if rl.LinkActivationDelay() != 2*time.Hour || rl.LinkPreviousRootGrace() != 5*time.Minute {
		t.Fatalf("set %s %s", rl.LinkActivationDelay(), rl.LinkPreviousRootGrace())
	}
}

// The link root is <ca_dir>/link-root.pem and .key next to the plan with
// AUTO_GENERATE, else the files ca names, also relative to the plan.
func TestLinkRootPaths(t *testing.T) {
	base := t.TempDir()
	p := &DeploymentPlan{baseDir: base}
	p.Security.RegionLinks = &RegionLinksConfig{CA: LinkCAAutoGenerate, CADir: "../link-ca"}
	cert, key, auto := p.LinkRootPaths()
	dir := filepath.Join(base, "../link-ca")
	if cert != filepath.Join(dir, LinkRootCertFile) || key != filepath.Join(dir, LinkRootKeyFile) || !auto {
		t.Fatalf("got %q %q %v", cert, key, auto)
	}

	p.Security.RegionLinks = &RegionLinksConfig{CA: " root.pem , keys/root.key "}
	cert, key, auto = p.LinkRootPaths()
	if cert != filepath.Join(base, "root.pem") || key != filepath.Join(base, "keys/root.key") || auto {
		t.Fatalf("got %q %q %v", cert, key, auto)
	}
}
