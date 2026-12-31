// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/bacanoo-io/norca-deployer/internal/backupstore"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/engine"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform/disks"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// notRead are the keys of a plan that do not come back from a running cluster, each
// with the reason. A name stands for all keys below it. A new key of the plan has to
// come back or to be in this list.
var notRead = map[string]string{
	"variables":            "a loaded plan has none: their values are in place of their references",
	"workbook":             "a tree is in Git, and the cluster does not say where",
	"gitops":               "the bindings are in the plan of their daemon",
	"upgrade":              "how an apply works, and nothing of the cluster",
	"host_packages":        "the packages of a machine are not read",
	"libvirt":              "nothing reads what libvirt has on a machine",
	"vm":                   "it needs the libvirt block, which does not come back. The report names it",
	"hosts":                "nothing reads /etc/hosts",
	"scripts":              "a script leaves nothing that has its name",
	"programs":             "nothing says which programs of a machine are from a plan",
	"node_pools":           "an object of the cluster, for workbook import",
	"namespaces":           "an object of the cluster, for workbook import",
	"node_scaling":         "the values are in a Variable, which Read does not open",
	"metadata.name":        "no node has the name of the plan. It becomes the region",
	"inventory.dir":        "how the files of a plan are cut, and nothing of the cluster",
	"inventory.bastions[]": "from the options, see TestMap_Login",
	"storage[].node_pools": "the record of a node does not say why the entry selected it, so the plan has its name in hosts",
	"storage[].adopt":      "the file system has its record, and is one of the deployer",

	"release.source":            "a node has the program, and not where it is from",
	"release.checksum_sha256":   "a node has the program, and not its archive",
	"release.checksums_sha256":  "a node has the program, and not its archive",
	"release.download_base_url": "a node has the program, and not where it is from",
	"release.local_binary_path": "a node has the program, and not where it is from",
	"release.package":           "a node has the program, and not where it is from",

	"cni.source":             "a node has the plugins, and not where they are from",
	"cni.download_base_url":  "a node has the plugins, and not where they are from",
	"cni.local_archive_path": "a node has the plugins, and not where they are from",
	"cni.checksum_sha256":    "a node has the plugins, and not their archive",
	"cni.checksums_sha256":   "a node has the plugins, and not their archive",
	"cni.install":            "false, so that the first apply does not put other plugins in place of those of the node",

	"paths.linux.programs_dir":   "no setting of the agent has it",
	"paths.windows.programs_dir": "no setting of the agent has it",

	"tuning.apply_sysctl":         "nothing reads the settings of the kernel",
	"tuning.apply_firewall_rules": "nothing reads the rules of the firewall",
	"tuning.open_ephemeral_ports": "nothing reads the rules of the firewall",
	"tuning.cni_mtu_mode":         "no setting of the agent has it",
	"tuning.windows_long_paths":   "nothing reads the registry",
	"tuning.firewall":             "nothing reads the rules of the firewall",

	"network.vpn":              "the node gets cluster_address in place of it",
	"network.interface_prefix": "the node gets cluster_address in place of it",
	"network.interface_suffix": "the node gets cluster_address in place of it",
	"network.cluster_network":  "the node gets cluster_address in place of it",
	"network.advertise_mode":   "the deployer reads it nowhere",

	"security.auto_generate_certificates":  "whether the CA is given is known where the plan is written",
	"security.pki":                         "the CA is from the operator. The names are those of the certificates, see TestMap_CertificateNames",
	"security.pki.ca_copies[]":             "machines outside the plan, which no node knows. IMPORT.md names the key",
	"security.region_links":                "the link root is on no node",
	"security.acl.auto_bootstrap":          "the cluster has its first token",
	"security.acl.management_token_output": "a path on the machine of the deployer",
	"security.acl.policies":                "an object of the cluster, for workbook import",

	"consul.token_file":     "a path on the machine of the deployer. The token is in the rest",
	"consul.dns_forwarding": "nothing reads the resolver of a machine",

	"backup.signing":                     "paths on the machine of the deployer. The keys are in the rest",
	"backup.destination.ca_file":         "the import makes the file and gives it a name, see TestWrite_BackupLogin",
	"backup.destination.auth.file":       "the plan gets the login itself",
	"backup.destination.auth.profile":    "the plan gets the login itself",
	"backup.destinations[].ca_file":      "the import makes the file and gives it a name, see TestWrite_BackupLogin",
	"backup.destinations[].auth.file":    "the plan gets the login itself",
	"backup.destinations[].auth.profile": "the plan gets the login itself",

	"admission.webhooks[].ca_file":   "a path on the machine of the deployer. The one on the node is in the rest",
	"admission.webhooks[].cert_file": "a path on the machine of the deployer. The one on the node is in the rest",
	"admission.webhooks[].key_file":  "a path on the machine of the deployer. The one on the node is in the rest",

	"secrets.store":     "no setting of the agent has it",
	"secrets.bootstrap": "an object of the cluster, for workbook import",

	"rigger.stack_dir":       "the stack is in Git, and the cluster does not say where",
	"rigger.stack":           "the stack is in Git, and the cluster does not say where",
	"rigger.values":          "the stack is in Git, and the cluster does not say where",
	"rigger.vars":            "the stack is in Git, and the cluster does not say where",
	"rigger.prune":           "the stack is in Git, and the cluster does not say where",
	"rigger.pass_nodes":      "the stack is in Git, and the cluster does not say where",
	"rigger.sync_registries": "the stack is in Git, and the cluster does not say where",
	"rigger.gitops":          "the bindings are in the plan of their daemon",

	"inventory.decommission[]":                                    "a node that leaves is one of the cluster until it left",
	"inventory.*[].connection":                                    "from the options, see TestMap_Login",
	"inventory.*[].cluster_interface":                             "the node gets cluster_address in place of it",
	"inventory.*[].cluster_network":                               "the node gets cluster_address in place of it",
	"inventory.*[].host_facts":                                    "what the deployer finds by itself",
	"inventory.*[].libvirt":                                       "nothing reads what libvirt has on a machine",
	"inventory.*[].path_overrides.programs_dir":                   "no setting of the agent has it",
	"inventory.*[].client_settings.cni_subnet":                    "the deployer refuses it",
	"inventory.*[].client_settings.cni_plugins":                   "the deployer refuses it",
	"inventory.clients[].server_settings.role":                    "a client has no server",
	"inventory.clients[].server_settings.extra":                   "a client has no server",
	"inventory.clients[].server_settings.bootstrap_expect":        "a client has no server",
	"inventory.clients[].server_settings.raft_multiplier":         "a client has no server",
	"inventory.clients[].server_settings.worker_shutdown_timeout": "a client has no server",

	"inventory.*[].client_settings.custom_host_volumes[].owner":            "the agent does not have it, and nothing reads the directory",
	"inventory.*[].client_settings.custom_host_volumes[].mode":             "the agent does not have it, and nothing reads the directory",
	"inventory.*[].client_settings.driver_options.docker.auth.config_file": "a path on the machine of the deployer. The one on the node is in the rest",
}

// roundTrips are plans that have all keys together. Some keys exclude each other.
var roundTrips = map[string]func(p *config.DeploymentPlan){
	"linux": func(*config.DeploymentPlan) {},
	"windows": func(p *config.DeploymentPlan) {
		p.Inventory.Masters[0].Platform, p.Inventory.Clients[0].Platform = "windows", "windows"
		p.Storage, p.Inventory.Masters[0].StorageDevices, p.Inventory.Clients[0].StorageDevices = nil, nil, nil
		o := p.Inventory.Clients[0].PathOverrides
		o.BinDir, o.ConfigDir, o.DataDir, o.LogDir = `D:\own\norca\bin`, `D:\own\norca\config`, `D:\own\norca\data`, `D:\own\norca\log`
		o.TLSDir, o.CNIBinDir, o.CNIConfigDir, o.AppsDir = `D:\own\norca\tls`, `D:\own\norca\cni`, `D:\own\norca\cniconf`, `D:\own\norca\apps`
	},
	"no bind address": func(p *config.DeploymentPlan) { p.Network.BindAddress = "" },
	"one destination": func(p *config.DeploymentPlan) {
		p.Backup.Destination, p.Backup.Destinations = p.Backup.Destinations[0], nil
	},
	"standby": func(p *config.DeploymentPlan) { p.Inventory.Masters[0].ServerSettings.Role = config.ServerRoleStandby },
}

// onlyHere are the keys that do not come back in one of these plans, and do in others.
var onlyHere = func() map[string]map[string]string {
	const (
		docker  = "].client_settings.driver_options.docker."
		role    = "inventory.masters[].server_settings.role"
		voter   = "a voter is what a server is without a role"
		windows = "the deployer writes it for Windows alone"
		linux   = "the deployer writes it for Linux alone"
	)
	onLinux := map[string]string{"inventory.masters[" + docker + "allow_credential_specs[]": windows, "inventory.clients[" + docker + "allow_credential_specs[]": windows}
	voters := maps.Clone(onLinux)
	voters[role] = voter
	standby := maps.Clone(onLinux)
	standby["inventory.masters[].server_settings.bootstrap_expect"] = "a standby does not count, and there is no other server"
	return map[string]map[string]string{
		"linux": voters, "no bind address": voters, "one destination": voters, "standby": standby,
		"windows": {
			role: voter,
			"inventory.masters[" + docker + "allow_seccomp_profiles[]": linux, "inventory.clients[" + docker + "allow_seccomp_profiles[]": linux,
			"inventory.masters[" + docker + "allow_devices[]": linux, "inventory.clients[" + docker + "allow_devices[]": linux,
		},
	}
}()

// TestMap_RoundTrip makes a plan with every key, writes the configuration of its nodes
// and makes a plan of that again.
func TestMap_RoundTrip(t *testing.T) {
	used := map[string]bool{}
	for name, change := range roundTrips {
		plan := fullPlan(t)
		change(plan)
		// A system that no node has leaves nothing.
		if name == "windows" {
			plan.Paths.Linux = nil
		} else {
			plan.Paths.Windows = nil
		}
		plan.SetDefaults()
		got, _, err := Map(clusterOf(t, plan))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got.SetDefaults() // the nodes get client_defaults
		want, have := planValues(plan), planValues(got)
		for p, w := range want {
			if have[p] == w {
				continue
			}
			key := anyIndex(p)
			if reason := reasonOf(p); reason != "" {
				used[reason] = true
			} else if _, ok := onlyHere[name][key]; ok {
				used[name+" "+key] = true
			} else {
				t.Errorf("%s: %s is %q, and was %s. Map it, or give the reason in notRead or onlyHere", name, p, have[p], w)
			}
		}
	}
	for name, keys := range onlyHere {
		for key := range keys {
			if !used[name+" "+key] {
				t.Errorf("onlyHere has %s for %s, which comes back or does not exist", key, name)
			}
		}
	}
	for key := range notRead {
		if !used[key] {
			t.Errorf("notRead has %s, which comes back or does not exist", key)
		}
	}
}

var indexRe = regexp.MustCompile(`\[\d+\]`)

func anyIndex(p string) string { return indexRe.ReplaceAllString(p, "[]") }

// reasonOf is the key of notRead that a path is below, the longest of several and "" for none.
func reasonOf(p string) (reason string) {
	p = anyIndex(p)
	for _, q := range []string{p, strings.Replace(strings.Replace(p, "inventory.masters[]", "inventory.*[]", 1), "inventory.clients[]", "inventory.*[]", 1)} {
		for key := range notRead {
			if rest, ok := strings.CutPrefix(q, key); ok && (rest == "" || strings.ContainsAny(rest[:1], ".[{")) && len(key) > len(reason) {
				reason = key
			}
		}
	}
	return reason
}

// fullPlan is a plan with a value in every key, most of them made up. A value that has
// to be of a kind is set afterwards.
func fullPlan(t *testing.T) *config.DeploymentPlan {
	t.Helper()
	p := &config.DeploymentPlan{}
	n := 1000
	fill(t, reflect.ValueOf(p).Elem(), "", &n)
	p.Version, p.Kind = "norca.io/v1alpha1", "DeploymentPlan"
	p.ClientDefaults = nil // the settings are in the nodes, see TestMap_CommonPart
	p.Metadata.Datacenter, p.Inventory.Masters[0].Datacenter = "dc7", ""
	p.Network.BindAddress = "0.0.0.0"
	p.Network.DynamicPorts = &config.PortRange{Min: 21000, Max: 22000}
	b := p.Backup
	b.Destinations[0].Type = "s3"
	b.Destinations[0].Auth.Type = config.BackupAuthKeys
	b.Destinations = append(b.Destinations, config.BackupDestinationConfig{Name: "nas", Type: "directory", Path: "/mnt"})
	b.Destination = config.BackupDestinationConfig{} // see "one destination"
	p.Release.Version = "v1.2.3"
	p.CNI.Version = "v1.6.2"
	both := &p.Storage[0]
	both.Hosts, both.Device, both.Filesystem, both.Mount = []string{p.Inventory.Masters[0].Hostname, p.Inventory.Clients[0].Hostname}, "", "xfs", "/srv/both"
	one := *both
	one.Name, one.Hosts, one.Device, one.Filesystem, one.Mount = "one", both.Hosts[:1], config.ByIDDir+"disk-one", "ext4", "/srv/one"
	p.Storage = append(p.Storage, one)
	linux, windows := p.Paths.Linux, p.Paths.Windows
	linux.BinDir, linux.ConfigDir, linux.DataDir, linux.LogDir, linux.TLSDir = "/a/norca/bin", "/a/norca/config", "/a/norca/data", "/a/norca/log", "/a/norca/tls"
	linux.CNIBinDir, linux.CNIConfigDir, linux.AppsDir = "/a/norca/cni", "/a/norca/cniconf", "/a/norca/apps"
	windows.BinDir, windows.ConfigDir, windows.DataDir, windows.LogDir, windows.TLSDir = `C:\a b\norca\bin`, `C:\a b\norca\config`, `C:\a b\norca\data`, `C:\a b\norca\log`, `C:\a b\norca\tls`
	windows.CNIBinDir, windows.CNIConfigDir, windows.AppsDir = `C:\a b\norca\cni`, `C:\a b\norca\cniconf`, `C:\a b\norca\apps`
	for i, node := range []*config.NodeConfig{&p.Inventory.Masters[0], &p.Inventory.Clients[0]} {
		node.Host, node.ClusterAddress = fmt.Sprintf("192.0.2.%d", i+1), fmt.Sprintf("10.8.0.%d", i+1)
		node.Platform, node.Arch = "linux", "arm64"
		node.ServerSettings.LogLevel = "DEBUG"
		node.ServerSettings.Role = config.ServerRoleVoter
		node.ServerSettings.BootstrapExpect = 1
		node.ServerSettings.Extra = "event_buffer_size = 5"
		cs := node.ClientSettings
		cs.Extra = "state_dir = \"/other\""
		cs.Drivers = []string{"docker", "exec", "java", "qemu", "exec2"}
		cs.GCDiskUsageThreshold = 70 + i
		node.PathOverrides = nil
		// Each node has its own disk for the first file system, and the server one more.
		node.StorageDevices = map[string]string{p.Storage[0].Name: fmt.Sprintf(config.ByIDDir+"disk-%d", i)}
	}
	p.Inventory.Masters[0].ClientSettings.DrainOnShutdown = nil // a master may not have it
	p.Inventory.Clients[0].PathOverrides = &config.PathConfig{BinDir: "/own/norca/bin", ConfigDir: "/own/norca/config", DataDir: "/own/norca/data", LogDir: "/own/norca/log",
		TLSDir: "/own/norca/tls", CNIBinDir: "/own/norca/cni", CNIConfigDir: "/own/norca/cniconf", AppsDir: "/own/norca/apps", ProgramsDir: "/own/norca/programs"}
	return p
}

// fill gives a value of its own to each field that a file of a plan can have.
func fill(t *testing.T, v reflect.Value, at string, n *int) {
	t.Helper()
	*n++
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(t, v.Elem(), at, n)
	case reflect.Struct:
		for i := range v.NumField() {
			if name, ok := planKey(v.Type().Field(i)); ok {
				fill(t, v.Field(i), at+"."+name, n)
			}
		}
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(t, v.Index(0), at, n)
	case reflect.Map:
		one := reflect.New(v.Type().Elem()).Elem()
		fill(t, one, at, n)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(reflect.ValueOf(fmt.Sprintf("k%d", *n)), one)
	case reflect.Interface:
		v.Set(reflect.ValueOf(fmt.Sprintf("v%d", *n)))
	case reflect.String:
		v.SetString(fmt.Sprintf("v%d", *n))
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int:
		v.SetInt(int64(*n))
	case reflect.Float64:
		v.SetFloat(float64(*n) + 0.5)
	default:
		t.Fatalf("%s: a field of the kind %s", at, v.Kind())
	}
}

// planKey is the name of a field in a file, and false for one that no file has. The
// fields of an embedded struct stand with the others.
func planKey(f reflect.StructField) (string, bool) {
	name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
	return name, f.IsExported() && name != "-"
}

// planValues are the values of a plan by their paths, without those that are not set.
func planValues(p *config.DeploymentPlan) map[string]string {
	res := map[string]string{}
	var walk func(v reflect.Value, at string)
	walk = func(v reflect.Value, at string) {
		switch v.Kind() {
		case reflect.Pointer:
			if !v.IsNil() {
				if e := v.Elem(); e.Kind() != reflect.Struct {
					res[at] = fmt.Sprint(e.Interface())
				} else {
					walk(e, at)
				}
			}
		case reflect.Struct:
			for i := range v.NumField() {
				if name, ok := planKey(v.Type().Field(i)); ok {
					walk(v.Field(i), strings.TrimPrefix(at+"."+name, "."))
				}
			}
		case reflect.Slice:
			for i := range v.Len() {
				walk(v.Index(i), fmt.Sprintf("%s[%d]", at, i))
			}
		case reflect.Map:
			for _, k := range v.MapKeys() {
				walk(v.MapIndex(k), at+"{"+k.String()+"}")
			}
		default:
			if !v.IsZero() {
				res[at] = fmt.Sprint(v.Interface())
			}
		}
	}
	walk(reflect.ValueOf(p).Elem(), "")
	return res
}

// clusterOf is a cluster that has the nodes of a plan as an apply leaves them.
func clusterOf(t *testing.T, p *config.DeploymentPlan) *Cluster {
	t.Helper()
	c := &Cluster{Region: p.Metadata.Region}
	add := func(role string, list []config.NodeConfig) {
		for i := range list {
			n := &list[i]
			paths := storage.ResolveNodePaths(n, p)
			text := engine.GenerateNorcaConfig(n, p, paths, role == RoleServer, engine.GenOptions{GossipKey: p.Security.GossipEncryptionKey})
			node := Node{
				Name: n.Hostname, Address: n.Host, ClusterAddress: n.Address(), Role: role, Platform: n.Platform,
				Facts: &host.Facts{Platform: n.Platform, Arch: n.Arch}, Version: strings.TrimPrefix(p.Release.Version, "v"), CNI: p.CNI.Version,
				Service: Service{Name: "norca", User: "root", Program: joinDir(paths.BinDir, "norca"), FileLimit: p.Tuning.FileDescriptorLimit, dir: "/"},
				Config:  []ConfigFile{{Path: joinDir(paths.ConfigDir, "norca.hcl"), Data: []byte(text)}},
				Storage: storageOn(n, p, role),
			}
			if role == RoleServer {
				readStores(t, &node, storeFiles(p, paths.TLSDir))
			}
			c.Nodes = append(c.Nodes, node)
		}
	}
	add(RoleServer, p.Inventory.Masters)
	add(RoleClient, p.Inventory.Clients)
	return asked(t, c)
}

// storageOn are the file systems of a node as its record has them.
func storageOn(n *config.NodeConfig, p *config.DeploymentPlan, role string) []disks.Entry {
	var res []disks.Entry
	for _, c := range p.StorageOf(n, role == RoleServer) {
		res = append(res, disks.Entry{Name: c.Name, Device: c.Device, UUID: "of " + c.Device, Filesystem: c.Filesystem, Mount: c.Mount, Formatted: true, Adopted: c.Adopt})
	}
	return res
}

// storeFiles are the files that an apply writes for the backup stores of a plan with its logins in
// clear.
func storeFiles(p *config.DeploymentPlan, dir string) map[string]string {
	files := map[string]string{}
	var profiles []backupstore.Profile
	for _, d := range p.Backup.AllDestinations() {
		if a := d.Auth; a != nil {
			profiles = append(profiles, backupstore.Profile{Name: d.Name, AccessKey: a.AccessKey, SecretKey: a.SecretKey, SessionToken: a.SessionToken})
		}
		files[joinDir(dir, "backup-"+d.Name+"-ca.pem")] = "the CA of " + d.Name
	}
	files[joinDir(dir, "backup-credentials")] = string(backupstore.CredentialsFile(profiles))
	return files
}

// readStores reads the logins of the backups of a server from files.
func readStores(t *testing.T, n *Node, files map[string]string) {
	t.Helper()
	conn := connector.NewFakeConnector()
	for name, data := range files {
		conn.Files[name] = []byte(data)
	}
	tree, err := ParseAgentConfig(n.Config)
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{Node: *n, conn: conn, tree: tree, windows: n.Platform == "windows"}
	m.backupStores()
	n.BackupStores, n.notes = m.BackupStores, m.notes
}

const planOfTheTest = `
metadata: {name: shop, region: eu, datacenter: dc1}
release: {version: v1.2.3, source: local-path, local_binary_path: ./norca}
cni: {install: false}
network: {ports: {http: 14646, alloc_migrate: 5651}, dynamic_ports: {min: 25000, max: 26000}}
tuning: {setup_logrotate: true, file_descriptor_limit: 100000}
security:
  tls_enabled: true
  gossip_encryption_key: Z29zc2lwLWtleS1vZi10aGUtdGVzdC0zMi1ieXRlcyE=
  acl: {enabled: true}
backup:
  enabled: true
  schedule: "@daily"
  destination: {name: nas, type: directory, path: /mnt/backup}
  encryption: {recipients: [age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p]}
  retention: {keep_daily: 7}
autoscaler:
  enabled: true
  apms: [{name: prom, driver: prometheus, config: {address: "http://10.0.0.9:9090"}}]
  node_scaling: {interval: 30s, pools: [{name: web, max_nodes: 5, balance: false}]}
bus: {leafnodes: true}
client_defaults:
  drivers: [docker, exec, qemu]
  driver_options: {docker: {allow_caps: [], volumes: {enabled: true}}, qemu: {image_paths: [/srv/images]}}
  meta: {rack: r1, owner: "it's \"us\""}
  extra: |
    gc_interval = "2m"
inventory:
  masters:
    - {host: 10.0.0.11, hostname: s1, connection: {mode: ssh}}
    - {host: 10.0.0.12, hostname: s2, connection: {mode: ssh}, server_settings: {raft_multiplier: 3, extra: "event_buffer_size = 5"}}
    - {host: 192.0.2.13, cluster_address: 10.0.0.13, hostname: s3, datacenter: dc2, connection: {mode: ssh}, server_settings: {role: standby}, client_settings: {node_pool: infra}}
  clients:
    - {host: 10.0.0.21, hostname: c1, connection: {mode: ssh}, client_settings: {node_pool: web, enable_raw_exec: true, native_app_volumes: {enable_defaults: true}}}
    - {host: 10.0.0.22, hostname: c2, connection: {mode: ssh}, server_settings: {log_level: DEBUG}, client_settings: {meta: {rack: r2}, drain_on_shutdown: {deadline: 5m}, custom_host_volumes: [{name: data, path: /srv/data}]}}
    - {host: 10.0.0.23, hostname: c3, platform: windows, connection: {mode: ssh}, path_overrides: {data_dir: 'D:\norca\data'}}
`

// The plan of an import gives each node the file that it has, byte for byte.
func TestMap_SameConfiguration(t *testing.T) {
	plan, err := config.Parse([]byte(planOfTheTest), config.FormatYAML, "")
	if err != nil {
		t.Fatal(err)
	}
	c := clusterOf(t, plan)
	got, rest, err := Map(c)
	if err != nil {
		t.Fatal(err)
	}
	sameLines(t, restOf(rest), []string{"s2 server.event_buffer_size = 5 extra", "s3 client.gc_interval = 2m extra",
		"c1 client.gc_interval = 2m extra", "c2 client.gc_interval = 2m extra", "c3 client.gc_interval = 2m extra"})
	// The way over a file is the way of an operator.
	file := filepath.Join(t.TempDir(), "plan.yaml")
	if err := got.SaveToFile(file); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.LoadFromFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for i, n := range clusterOf(t, loaded).Nodes {
		was := c.Nodes[i]
		if string(n.Config[0].Data) != string(was.Config[0].Data) || n.Config[0].Path != was.Config[0].Path {
			t.Errorf("%s has %s\n%s\nand had %s\n%s", n.Name, n.Config[0].Path, n.Config[0].Data, was.Config[0].Path, was.Config[0].Data)
		}
		n.Config, was.Config = nil, nil
		if !reflect.DeepEqual(n, was) {
			t.Errorf("%s is %+v, and was %+v", n.Name, n, was)
		}
	}
}

// aNode is a node with a configuration that somebody wrote. It does not use Consul,
// unless the text says so.
func aNode(name, role, address, text string) Node {
	if !strings.Contains(text, "consul") {
		text = "consul { auto_advertise = false, server_auto_join = false, client_auto_join = false }\n" + text
	}
	var drivers []string
	if strings.Contains(text, "client {") {
		drivers = agentDrivers
	}
	return Node{Name: name, Address: address, ClusterAddress: address, Role: role, Platform: "linux", Facts: &host.Facts{Platform: "linux", Arch: "amd64"},
		Version: "1.2.3", Drivers: drivers, Service: Service{Name: "norca", User: "root", Program: "/usr/local/bin/norca", FileLimit: 65536, dir: "/"},
		Config: []ConfigFile{{Path: "/etc/norca.d/norca.hcl", Data: []byte("name = \"" + name + "\"\nregion = \"eu\"\ndatacenter = \"dc1\"\ndata_dir = \"/var/lib/norca\"\n" + text)}}}
}

const aServer = "server {\n enabled = true\n bootstrap_expect = 1\n}\n"

func mapNodes(t *testing.T, nodes ...Node) (*config.DeploymentPlan, []Rest) {
	t.Helper()
	p, rest, err := Map(asked(t, &Cluster{Region: "eu", Nodes: nodes}))
	if err != nil {
		t.Fatal(err)
	}
	return p, rest
}

// asked gives each node what a machine without files says of its directories.
func asked(t *testing.T, c *Cluster) *Cluster {
	t.Helper()
	for i := range c.Nodes {
		if n := &c.Nodes[i]; n.dirs == nil && n.Error == "" && !n.Scaled {
			n.has(t, &fakeNode{})
		}
	}
	return c
}

// has gives a node what a machine says of its directories, as Read does it.
func (n *Node) has(t *testing.T, h *fakeNode) {
	t.Helper()
	tree, err := ParseAgentConfig(n.Config)
	if err != nil {
		t.Fatal(err)
	}
	n.dirs = dirsOf(n, tree)
	if err := n.dirs.askAll(n.dirsToAsk(tree), func(list, places []string) ([]*dirAnswer, error) {
		var res []*dirAnswer
		for i, p := range slices.Concat(list, places) {
			res = append(res, h.dir(p, i < len(list)))
		}
		return res, nil
	}); err != nil {
		t.Fatal(err)
	}
}

// restOf shows the rest as lines "node key = value", with the word extra for one that
// is kept there and a + for one that the node does not have. It leaves out the list of the
// servers that each node gets, see TestMap_Joins.
func restOf(rest []Rest) []string {
	var res []string
	for _, r := range rest {
		if r.Added && strings.HasSuffix(r.Key, ".server_join.retry_join") {
			continue
		}
		mark := ""
		if r.Added {
			mark = "+"
		}
		if r.To != "" {
			r.Value += " > " + r.To
		}
		res = append(res, strings.TrimSpace(fmt.Sprintf("%s %s%s = %s %s", r.Node, mark, r.Key, r.Value, r.Kept)))
	}
	return res
}

func sameLines(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("got\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// What a small configuration by hand leaves out, the plan has as a value: its own
// defaults are others.
func TestMap_DefaultsAsValues(t *testing.T) {
	c := aNode("c1", RoleClient, "10.0.0.21", "log_level = \"info\"\nclient {\n enabled = true\n servers = [\"10.0.0.11\"]\n}\n")
	c.Service.FileLimit, c.CNI = 1048576, "v1.6.2"
	s := aNode("s1", RoleServer, "10.0.0.11", aServer)
	s.Version = "" // what is not known has no say
	s.Service.FileLimit = 1048576
	p, rest := mapNodes(t, s, c)
	sameLines(t, restOf(rest), nil)
	if p.CNI == nil || p.CNI.Install == nil || *p.CNI.Install || p.CNI.Version != "v1.6.2" {
		t.Errorf("CNI: %+v", p.CNI)
	}
	if n := p.Network; n.BindAddress != "0.0.0.0" || n.Ports.HTTP != 4646 || n.Ports.RPC != 4647 || n.Ports.Serf != 4648 || n.Ports.Bus != 4649 || n.Ports.BusCluster != 4650 {
		t.Errorf("network: %+v", n)
	}
	if want := []string{"docker", "exec", "exec2", "java", "qemu"}; !slices.Equal(p.Inventory.Clients[0].ClientSettings.Drivers, want) {
		t.Errorf("drivers: %v", p.Inventory.Clients[0].ClientSettings.Drivers)
	}
	if p.Tuning.FileDescriptorLimit != 1048576 || p.Release.Version != "v1.2.3" || p.Metadata.Datacenter != "dc1" || p.Metadata.Name != "eu" {
		t.Errorf("%+v %+v %+v", p.Tuning, p.Release, p.Metadata)
	}
	if l := p.Paths.Linux; l == nil || l.DataDir != "/var/lib/norca" || l.ConfigDir != "/etc/norca.d" || l.BinDir != "/usr/local/bin" || l.LogDir == "" || p.Paths.Windows != nil {
		t.Errorf("paths: %+v", p.Paths)
	}
	if s := p.Inventory.Clients[0].ServerSettings; s != nil {
		t.Errorf("the client has the settings of a server: %+v", s)
	}
	if p.Security.TLSEnabled || p.Security.ACL != nil || p.Consul != nil || p.Tuning.SetupLogrotate || p.Backup != nil {
		t.Errorf("a section that the cluster does not have: %+v", p)
	}
}

// A client without a list of drivers has all of the agent and those of its plugins, but
// for the ones that it leaves out.
func TestMap_Drivers(t *testing.T) {
	for text, want := range map[string]string{
		`options { "driver.allowlist" = "docker,java", "driver.denylist" = "java" }`: "docker false",
		``: "docker exec exec2 java qemu false",
		`options { "driver.allowlist" = "docker, raw_exec" }`:                                                          "docker raw_exec false",
		`options { "driver.denylist" = "java,qemu" }`:                                                                  "docker exec exec2 false",
		"}\nplugin \"podman\" {\n config { x = 1 }":                                                                    "docker exec exec2 java qemu false",
		"options { \"driver.allowlist\" = \"raw_exec,docker\" }\n}\nplugin \"raw_exec\" {\n config { enabled = true }": "raw_exec docker true",
		"options { \"driver.allowlist\" = \"docker\" }\n}\nplugin \"raw_exec\" {\n config { enabled = true }":          "docker false",
		"}\nplugin \"raw_exec\" {\n config { enabled = true }":                                                         "docker exec exec2 java qemu true",
	} {
		p, rest := mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", aServer), aNode("c1", RoleClient, "10.0.0.21", "client {\n enabled = true\n "+text+"\n}\n"))
		if slices.ContainsFunc(rest, func(r Rest) bool { return strings.Contains(r.Key, "driver.") }) {
			t.Errorf("%s: a rest %v", text, rest)
		}
		cs := p.Inventory.Clients[0].ClientSettings
		if got := strings.Join(cs.Drivers, " ") + fmt.Sprint(" ", cs.EnableRawExec); got != want {
			t.Errorf("%s: %s, want %s", text, got, want)
		}
	}
}

// The agent runs each plugin that it finds, also one without a block, and the label of a
// block is the name of a file. Only the cluster has the names of the drivers.
func TestMap_DriversOfPlugins(t *testing.T) {
	c := aNode("c1", RoleClient, "10.0.0.21", "plugin \"nomad-driver-podman\" { }\nclient { enabled = true }\n")
	for _, tt := range []struct {
		drivers, want, rest []string
	}{
		{[]string{"docker", "exec", "exec2", "java", "podman", "qemu", "raw_exec"}, []string{"docker", "exec", "exec2", "java", "qemu", "podman"}, nil},
		{nil, []string{"docker", "exec", "exec2", "java", "qemu", "nomad-driver-podman"},
			[]string{"c1 +client.options.driver.allowlist = docker,exec,exec2,java,qemu,nomad-driver-podman"}},
	} {
		c.Drivers = tt.drivers
		p, rest := mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", aServer), c)
		sameLines(t, restOf(rest), tt.rest)
		if got := p.Inventory.Clients[0].ClientSettings.Drivers; !slices.Equal(got, tt.want) {
			t.Errorf("drivers %v, want %v", got, tt.want)
		}
	}
	// A list says it without the cluster.
	c = aNode("c1", RoleClient, "10.0.0.21", "client {\n enabled = true\n options { \"driver.whitelist\" = \"docker\" }\n}\n")
	c.Drivers = nil
	_, rest := mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", aServer), c)
	sameLines(t, restOf(rest), nil)
}

// A zero in a file says something only where the agent does something else without it. Of
// auto_resync nobody knows it here.
func TestMap_Zero(t *testing.T) {
	c := aNode("c1", RoleClient, "10.0.0.21", "disable_update_check = false\nclient { enabled = true, auto_resync = false, disable_remote_exec = false, no_host_uuid = false, gc_interval = \"60s\" }\n")
	c.Config[0].Data = []byte(strings.Replace(string(c.Config[0].Data), "name = \"c1\"\n", "", 1)) // the agent takes that of the machine
	_, rest := mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", aServer), c)
	sameLines(t, restOf(rest), []string{"c1 client.auto_resync = false extra", "c1 client.no_host_uuid = false extra"})
}

// A plugin can have blocks with one name. All of them are in the rest, and in the extra
// of a server.
func TestMap_RepeatedBlocks(t *testing.T) {
	p, rest := mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", "server {\n enabled = true\n bootstrap_expect = 1\n autoscaler { apm \"p\" { config { h { a = 1 } h { a = 2 } } } }\n}\n"),
		aNode("c1", RoleClient, "10.0.0.21", "client { enabled = true }\nplugin \"podman\" { config { socket { name = \"a\" } socket { name = \"b\" } } }\n"))
	sameLines(t, restOf(rest), []string{"s1 server.autoscaler.apm.p.config.h.a = 1 extra", "s1 server.autoscaler.apm.p.config.h.a = 2 extra",
		"c1 plugin.podman.config.socket.name = a", "c1 plugin.podman.config.socket.name = b"})
	made, err := ParseAgentConfig([]ConfigFile{{Path: "a.hcl", Data: []byte("server {\n" + p.Inventory.Masters[0].ServerSettings.Extra + "\n}")}})
	if err != nil {
		t.Fatal(err)
	}
	if h := at(t, made, "server", "autoscaler", "apm", "p", "config").Content; len(h) != 4 {
		t.Errorf("%s", p.Inventory.Masters[0].ServerSettings.Extra)
	}
}

// What an apply gives a node that does nothing of the kind today.
func TestMap_AlwaysWritten(t *testing.T) {
	c := func(i int, text string) Node {
		return aNode(fmt.Sprintf("c%d", i), RoleClient, fmt.Sprintf("10.0.0.2%d", i), "client {\n enabled = true\n"+text+"\n}\n")
	}
	own := "cni_path = \"/a/cni\"\ncni_config_dir = \"/a/cni/conf\""
	p, rest := mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", "log_file = \"/var/log/norca/norca.log\"\n"+aServer), c(1, own), c(2, own), c(3, ""))
	sameLines(t, restOf(rest), []string{"s1 log_file = /var/log/norca/norca.log"})
	if l, o := p.Paths.Linux, p.Inventory.Clients[2].PathOverrides; l.CNIBinDir != "/a/cni" || o == nil || o.CNIBinDir != "/opt/cni/bin" || o.CNIConfigDir != "/opt/cni/config" {
		t.Errorf("%+v %+v", l, o)
	}
	_, rest = mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", "log_file = \"/var/log/norca/norca.log\"\n"+aServer))
	sameLines(t, restOf(rest), []string{"s1 +log_rotate_bytes = 104857600", "s1 +log_rotate_max_files = 10"})
}

// The servers that a node looks for, and those that an apply writes.
func TestMap_Joins(t *testing.T) {
	server := func(i int, in string) Node {
		return aNode(fmt.Sprintf("s%d", i), RoleServer, fmt.Sprintf("10.0.0.1%d", i), "server {\n enabled = true\n bootstrap_expect = 3\n"+in+"\n}\n")
	}
	_, rest := mapNodes(t, server(1, ""), server(2, `start_join = ["10.0.0.11", "10.0.0.13:4648"]`), server(3, `server_join { retry_join = ["10.0.0.11:4648", "10.0.0.12:9"] }`),
		aNode("c1", RoleClient, "10.0.0.21", "client {\n enabled = true\n servers = [\"10.0.0.11\", \"10.0.0.12\"]\n server_join { start_join = [\"10.0.0.13:4647\"] }\n}\n"),
		aNode("c2", RoleClient, "10.0.0.22", "client {\n enabled = true\n servers = [\"10.0.0.11\"]\n}\n"))
	var got []string
	for _, r := range rest {
		got = append(got, fmt.Sprintf("%s %s %v", r.Node, r.Key, r.Added))
	}
	sameLines(t, got, []string{"s1 server.server_join.retry_join true", "s3 server.server_join.retry_join false", "c2 client.server_join.retry_join true"})
}

// The settings of a client that are more than another name.
func TestMap_ClientSettings(t *testing.T) {
	const listed = `options { "driver.allowlist" = "docker" }` + "\n"
	const native = `host_volume "native-apps-bin" { path = "/norca/bin" }
host_volume "native-apps-work" { path = "/norca/work" }
host_volume "native-apps-data" { path = "/norca/data" }
host_volume "native-apps-config" { path = "/norca/config", read_only = true }
`
	for name, tt := range map[string]struct{ text, want string }{
		"the old names":            {`options { "driver.whitelist" = "docker,docker" }`, "drivers: [docker]"},
		"the old name of the rest": {`options { "driver.blacklist" = "docker,raw_exec,java,qemu,exec2" }` + "\n}\nplugin \"raw_exec\" {\n config { enabled = true }", "drivers: [exec]"},
		"raw_exec alone":           {`options { "driver.allowlist" = "raw_exec" }` + "\n}\nplugin \"raw_exec\" {\n config { enabled = true }", "drivers: [raw_exec]\nenable_raw_exec: true"},
		"devices without raw_exec": {listed + "}\nplugin \"raw_exec\" {\n config { allowed_devices = [\"/dev/x\"] }", "drivers: [docker]"},
		"options without a driver": {listed + "}\nplugin \"qemu\" {\n config { image_paths = [\"/x\"] }", "drivers: [docker]"},
		"checked users":            {`options { "driver.allowlist" = "docker", "user.checked_drivers" = "exec,java,qemu" }`, "drivers: [docker]"},
		"an option without a key":  {listed + "}\nplugin \"docker\" {\n config { gc { image = false } }", "drivers: [docker]"},
		"a port":                   {listed + "alloc_migrate { port = 5555 }", "drivers: [docker]"},
		"drains":                   {listed + "drain_on_shutdown { }", "drivers: [docker]\ndrain_on_shutdown: {}"},
		"native apps":              {listed + native, "drivers: [docker]\nnative_app_volumes:\n    enable_defaults: true"},
		"native apps elsewhere": {listed + strings.Replace(native, "/norca/work", "/norca2/work", 1), "drivers: [docker]\ncustom_host_volumes:\n" +
			"    - name: native-apps-bin\n      path: /norca/bin\n    - name: native-apps-work\n      path: /norca2/work\n" +
			"    - name: native-apps-data\n      path: /norca/data\n    - name: native-apps-config\n      path: /norca/config\n      read_only: true"},
		"native apps that write": {listed + strings.Replace(native, ", read_only = true", "", 1), "drivers: [docker]\ncustom_host_volumes:\n" +
			"    - name: native-apps-bin\n      path: /norca/bin\n    - name: native-apps-work\n      path: /norca/work\n" +
			"    - name: native-apps-data\n      path: /norca/data\n    - name: native-apps-config\n      path: /norca/config"},
		"a volume with a new key": {listed + "host_volume \"a\" { path = \"/a\" }\nhost_volume \"b\" {\n path = \"/b\"\n quota = 5\n}",
			"drivers: [docker]\ncustom_host_volumes:\n    - name: a\n      path: /a\nextra: |-\n    host_volume \"b\" {\n      path = \"/b\"\n      \"quota\" = 5\n    }"},
	} {
		p, _ := mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", aServer), aNode("c1", RoleClient, "10.0.0.21", "client {\n enabled = true\n "+tt.text+"\n}\n"))
		data, err := yaml.Marshal(p.Inventory.Clients[0].ClientSettings)
		if err != nil {
			t.Fatal(err)
		}
		got := regexp.MustCompile(`drivers:((?:\n    - \w+)+)`).ReplaceAllStringFunc(string(data), func(s string) string {
			return "drivers: [" + strings.Join(strings.Fields(strings.ReplaceAll(s[len("drivers:"):], "-", "")), ", ") + "]"
		})
		got = strings.TrimSpace(regexp.MustCompile(`\n *(enable_raw_exec|read_only): false`).ReplaceAllString(got, ""))
		if got != tt.want {
			t.Errorf("%s:\n%s\nwant\n%s", name, got, tt.want)
		}
	}
}

// The agent does not read the block of a role that it does not have.
func TestMap_OtherRole(t *testing.T) {
	p, rest := mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", aServer+"client {\n node_pool = \"x\"\n no_host_uuid = false\n}\n"),
		aNode("c1", RoleClient, "10.0.0.21", "client { enabled = true }\nserver {\n heartbeat_grace = \"9s\"\n raft_multiplier = 7\n rebalancer { enabled = true }\n}\n"))
	sameLines(t, restOf(rest), []string{"s1 client.node_pool = x", "s1 client.no_host_uuid = false",
		"c1 server.heartbeat_grace = 9s", "c1 server.raft_multiplier = 7", "c1 server.rebalancer.enabled = true"})
	if p.Inventory.Masters[0].ClientSettings != nil || p.Inventory.Clients[0].ServerSettings != nil || p.Rebalancer != nil {
		t.Errorf("%+v %+v", p.Inventory, p.Rebalancer)
	}
}

// What most clients have is in client_defaults. A client that has no value of its own
// must not get one from there.
func TestMap_CommonPart(t *testing.T) {
	client := func(i int, text string) Node {
		return aNode(fmt.Sprintf("c%d", i), RoleClient, fmt.Sprintf("10.0.0.2%d", i), "client {\n enabled = true\n options { \"driver.allowlist\" = \"docker\" }\n"+text+"\n}\n")
	}
	volumes := "}\nplugin \"docker\" {\n config { volumes { enabled = true } }"
	p, rest := mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", aServer+"autopilot { target_voters = 1 }\n"),
		client(1, `node_pool = "web" node_class = "a" max_kill_timeout = "1s" meta { rack = "r1", zone = "z", id = "1" }`+volumes),
		client(2, `node_pool = "web" node_class = "a" max_kill_timeout = "2s" meta { rack = "r1", zone = "z", id = "2" }`+volumes),
		client(3, `node_pool = "gpu" max_kill_timeout = "3s" meta { rack = "r2", id = "3" }`+strings.Replace(volumes, "volumes { enabled = true }", `allow_caps = ["all"]`, 1)))
	sameLines(t, restOf(rest), nil)
	d := p.ClientDefaults
	if d == nil || d.NodePool != "web" || d.NodeClass != "" || d.MaxKillTimeout != "" || d.DriverOptions != nil || p.Autopilot == nil || !slices.Equal(d.Drivers, []string{"docker"}) || !maps.Equal(d.Meta, map[string]string{"rack": "r1"}) {
		t.Errorf("defaults: %+v", d)
	}
	var own []string
	for _, n := range p.Inventory.Clients {
		cs := n.ClientSettings
		own = append(own, fmt.Sprintf("%s|%s|%v|%v", cs.NodePool, cs.NodeClass, cs.Drivers, cs.Meta))
	}
	sameLines(t, own, []string{"|a|[]|map[id:1 zone:z]", "|a|[]|map[id:2 zone:z]", "gpu||[]|map[id:3 rack:r2]"})
}

// The plan has one value for all nodes where these two have two. What most nodes have
// is in the plan, and the other one is reported.
func TestMap_NodesThatDiffer(t *testing.T) {
	server := func(i int, more, in string) Node {
		return aNode(fmt.Sprintf("s%d", i), RoleServer, fmt.Sprintf("10.0.0.1%d", i), more+"server {\n enabled = true\n bootstrap_expect = 3\n"+in+"\n}\n")
	}
	nodes := []Node{
		server(1, "ports { http = 14646 }\n", "mtls { trust_domain = \"a\" }"),
		server(2, "", "mtls { trust_domain = \"b\" }"),
		server(3, "", "mtls { trust_domain = \"b\" }\n rebalancer { enabled = true }"),
	}
	nodes[0].Config[0].Data = []byte(strings.Replace(string(nodes[0].Config[0].Data), "dc1", "dc9", 1))
	nodes[1].Version, nodes[1].Service.FileLimit = "1.2.4", 5
	nodes[0].Service.FileLimit, nodes[2].Service.FileLimit = 9, 9
	p, rest := mapNodes(t, nodes...)
	sameLines(t, restOf(rest), []string{
		"s1 ports.http = 14646", "s1 server.mtls.trust_domain = a", "s1 +advertise.http = 10.0.0.11:4646", "s1 the version of the program = 1.2.3",
		"s2 the limit of open files = 5",
		"s3 server.rebalancer.enabled = true extra", "s3 the version of the program = 1.2.3",
	})
	if p.Network.Ports.HTTP != 4646 || p.MTLS == nil || p.MTLS.TrustDomain != "b" || p.Rebalancer != nil || p.Release.Version != "v1.2.4" || p.Tuning.FileDescriptorLimit != 9 {
		t.Errorf("%+v %+v %+v", p.Network.Ports, p.MTLS, p.Rebalancer)
	}
	m := p.Inventory.Masters
	if m[0].Datacenter != "dc9" || m[1].Datacenter != "" || p.Metadata.Datacenter != "dc1" {
		t.Errorf("datacenters %q %q %q", m[0].Datacenter, m[1].Datacenter, p.Metadata.Datacenter)
	}
	if got := m[2].ServerSettings.Extra; got != "rebalancer {\n  enabled = true\n}" {
		t.Errorf("extra: %s", got)
	}
	if r := rest[0]; r.File != "/etc/norca.d/norca.hcl" || r.Line != 6 {
		t.Errorf("place: %+v", r)
	}
}

// A node that has less than most others would get the rest of theirs by an apply.
func TestMap_NodesThatGetMore(t *testing.T) {
	more := "ports { http = 14646 }\nacl { enabled = true }\nbind_addr = \"10.0.0.1%d\"\n" +
		"server {\n enabled = true\n bootstrap_expect = 3\n encrypt = \"gossip\"\n rebalancer { enabled = true, interval = \"9m\" }\n metrics_store { retention = \"1h\" }\n}\n"
	less := "server {\n enabled = true\n bootstrap_expect = 3\n rebalancer { enabled = true }\n}\n"
	p, rest := mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", fmt.Sprintf(more, 1)), aNode("s2", RoleServer, "10.0.0.12", fmt.Sprintf(more, 2)),
		aNode("s3", RoleServer, "10.0.0.13", less), aNode("c1", RoleClient, "10.0.0.21", "acl { enabled = true }\nbind_addr = \"10.0.0.21\"\nports { http = 14646 }\nclient { enabled = true }\n"))
	sameLines(t, restOf(rest), []string{
		"s1 +addresses.http = 127.0.0.1 10.0.0.11", "s2 +addresses.http = 127.0.0.1 10.0.0.12",
		"s3 +ports.http = 14646", "s3 +addresses.http = 127.0.0.1 10.0.0.13", "s3 +addresses.rpc = 10.0.0.13", "s3 +addresses.serf = 10.0.0.13",
		"s3 +advertise.http = 10.0.0.13:14646", "s3 +acl.enabled = true",
		"s3 +server.encrypt = gossip", "s3 +server.metrics_store.retention = 1h", "s3 +server.rebalancer.interval = 9m",
		"c1 +addresses.http = 127.0.0.1 10.0.0.21",
	})
	if i := slices.IndexFunc(rest, func(r Rest) bool { return r.Key == "server.encrypt" }); !rest[i].Secret {
		t.Error("the gossip key is no secret")
	}
	if p.Network.Ports.HTTP != 14646 || p.Security.ACL == nil {
		t.Errorf("%+v %+v", p.Network, p.Security)
	}
	if s := (Rest{Node: "s3", Key: "acl.enabled", Value: "true", Added: true}).String(); s != `s3: acl.enabled = "true", which the node does not have` {
		t.Error(s)
	}
}

// Two servers with two gossip keys are in the middle of a change. The plan has one of them.
func TestMap_TwoGossipKeys(t *testing.T) {
	var nodes []Node
	for i, key := range []string{"a", "a", "b"} {
		n := aNode(fmt.Sprintf("s%d", i+1), RoleServer, fmt.Sprintf("10.0.0.1%d", i+1), "server {\n enabled = true\n bootstrap_expect = 3\n encrypt = \"b\"\n}\n")
		n.GossipKey = key
		nodes = append(nodes, n)
	}
	p, rest := mapNodes(t, nodes...)
	sameLines(t, restOf(rest), []string{"s3 server.encrypt = b"})
	if p.Security.GossipEncryptionKey != "a" {
		t.Errorf("the key %q", p.Security.GossipEncryptionKey)
	}
}

// Paths that are relative are of the directory in which the service runs.
func TestMap_RelativePaths(t *testing.T) {
	n := aNode("s1", RoleServer, "10.0.0.11", aServer)
	n.Service.dir = "/srv/norca"
	n.Config[0].Data = []byte(strings.Replace(string(n.Config[0].Data), "/var/lib/norca", "data", 1))
	p, rest := mapNodes(t, n)
	sameLines(t, restOf(rest), nil)
	if l := p.Paths.Linux; l.DataDir != "/srv/norca/data" {
		t.Errorf("%+v", l)
	}
}

// A key without a place goes into extra, with the whole block that it is in: the agent
// refuses a file that has one block twice. Outside of the two blocks there is no extra.
func TestMap_KeyWithoutAPlace(t *testing.T) {
	p, rest := mapNodes(t,
		aNode("s1", RoleServer, "10.0.0.11", `telemetry { publish_node_metrics = true }
limits { http_max_conns_per_client = 7 }
server {
  enabled = true
  bootstrap_expect = 1
  heartbeat_grace = "20s"
  default_scheduler_config { preemption_config { batch_scheduler_enabled = true } }
  metrics_store { retention = "24h", max_series = 9 }
  enabled_schedulers = ["service", "batch"]
}
`),
		aNode("c1", RoleClient, "10.0.0.21", `plugin "docker" { config { gc { image = false } } }
plugin "podman" { config { socket = "unix:///x" } }
client {
  enabled = true
  servers = ["10.0.0.11:4647", "10.0.0.99"]
  reserved { cpu = 500, cores = "0-1" }
  no_host_uuid = false
  options { "driver.allowlist" = "docker,podman", "fingerprint.denylist" = "env_aws" }
  chroot_env { "/bin" = "/b\"in", "/lib" = "/lib" }
  host_volume "data" { path = "/srv/data" }
}
`))
	sameLines(t, restOf(rest), []string{
		"s1 telemetry.publish_node_metrics = true", "s1 limits.http_max_conns_per_client = 7",
		"s1 server.heartbeat_grace = 20s extra", "s1 server.default_scheduler_config.preemption_config.batch_scheduler_enabled = true extra",
		"s1 server.metrics_store.max_series = 9 extra", `s1 server.enabled_schedulers = ["service", "batch"] extra`,
		"c1 plugin.docker.config.gc.image = false", "c1 plugin.podman.config.socket = unix:///x",
		`c1 client.servers = ["10.0.0.11:4647", "10.0.0.99"] extra`, "c1 client.reserved.cores = 0-1 extra", "c1 client.no_host_uuid = false extra",
		"c1 client.options.fingerprint.denylist = env_aws", `c1 client.chroot_env./bin = /b"in extra`, "c1 client.chroot_env./lib = /lib extra",
	})
	if p.MetricsStore != nil {
		t.Errorf("metrics_store is there twice: %+v", p.MetricsStore)
	}
	if got, want := p.Inventory.Masters[0].ServerSettings.Extra, `heartbeat_grace = "20s"
default_scheduler_config {
  preemption_config {
    batch_scheduler_enabled = true
  }
}
metrics_store {
  retention = "24h"
  max_series = 9
}
enabled_schedulers = ["service", "batch"]`; got != want {
		t.Errorf("extra of the server:\n%s", got)
	}
	cs := p.Inventory.Clients[0].ClientSettings
	if cs.Reserved != nil || len(cs.CustomHostVolumes) != 1 {
		t.Errorf("%+v", cs)
	}
	if want := `servers = ["10.0.0.11:4647", "10.0.0.99"]
reserved {
  cpu = 500
  cores = "0-1"
}
no_host_uuid = false
chroot_env {
  "/bin" = "/b\"in"
  "/lib" = "/lib"
}`; cs.Extra != want {
		t.Errorf("extra of the client:\n%s", cs.Extra)
	}
}

// The proof that extra works is that the agent of the test reads the same as before.
func TestMap_ExtraIsRead(t *testing.T) {
	data := caseFiles(t, filepath.Join("testdata", "agent", "mixed1"))
	n := aNode("s1", RoleServer, "10.0.0.11", "")
	n.Config = append(data, ConfigFile{Path: argumentsFile, Data: []byte(`{"tls":{"http":true,"rpc":true}}`)})
	tree, err := ParseAgentConfig(n.Config)
	if err != nil {
		t.Fatal(err)
	}
	if !isTrue(child(child(tree, "server"), "enabled")) {
		n.Config = append(n.Config, ConfigFile{Path: argumentsFile, Data: []byte(`{"server":{"enabled":true}}`)})
	}
	p, rest := mapNodes(t, n)
	kept := map[string]bool{}
	for _, r := range rest {
		if r.Kept == "extra" {
			kept[r.Key] = true
		}
	}
	if len(kept) < 30 {
		t.Fatalf("only %d keys are kept", len(kept))
	}
	p.SetDefaults()
	made, err := ParseAgentConfig(clusterOf(t, p).Nodes[0].Config)
	if err != nil {
		t.Fatal(err)
	}
	want, got := map[string]string{}, map[string]string{}
	for tree, into := range map[*leafList]map[string]string{{leavesOf(tree)}: want, {leavesOf(made)}: got} {
		for _, l := range tree.all {
			into[l.path] = "is " + textOf(l.node)
		}
	}
	for k := range kept {
		if want[k] != got[k] {
			t.Errorf("%s is %q, and was %q", k, got[k], want[k])
		}
	}
}

type leafList struct{ all []leaf }

// A secret has no place in a file that people read: it is in the rest alone.
func TestMap_Secrets(t *testing.T) {
	_, rest := mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", `consul { address = "10.0.0.5:8500", token = "hunter2", server_auto_join = false, client_auto_join = false }
server {
  enabled = true
  bootstrap_expect = 1
  encrypt = "gossip"
  acl_token_gc_threshold = "9h"
  new_api_token = "hunter2"
  rotate_token = true
  backup {
    enabled = true
    schedule = "@daily"
    new_setting = true
    destination "s3" { type = "s3", bucket = "bkt", access_key = "hunter2", secret_key = "hunter2", kms_key = "k" }
    encryption { recipients = ["age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"] }
    signing { trusted_keys = ["public"] }
  }
}
`))
	var secrets, others []string
	for _, r := range rest {
		if r.Secret {
			secrets = append(secrets, r.Key+r.Kept)
			if r.Value != "hunter2" {
				t.Errorf("%s has the value %q", r.Key, r.Value)
			}
			if s := fmt.Sprintf("%v %+v %s", r, r, []Rest{r}); strings.Contains(s, "hunter2") {
				t.Errorf("it is shown: %s", s)
			}
			continue
		}
		others = append(others, r.Key+" "+r.Kept)
	}
	sameLines(t, secrets, []string{"consul.token", "server.new_api_token", "server.backup.destination.s3.access_key", "server.backup.destination.s3.secret_key"})
	sameLines(t, others, []string{"server.acl_token_gc_threshold extra", "server.rotate_token extra", "server.backup.new_setting extra"})
}

// Each key of the agent that has the name of a secret is one, or stands here because it is
// none. A new key of the agent has to go into one of the two lists.
func TestSecretKeys(t *testing.T) {
	harmless := []string{
		"client.consul_compat.kv.nats.credentials_file", "client.consul_compat.kv.nats.nkey_seed_file", "client.consul_compat.kv.nats.cert_file", "client.consul_compat.kv.nats.key_file",
		"client.secrets.route.provider", "client.secrets.vault_kv.path", "client.secrets.vault_compat.token_ttl",
		"server.acl_token_gc_threshold", "server.root_key_gc_interval", "server.root_key_gc_threshold", "server.root_key_rotation_threshold",
		"server.mtls.", "server.backup.destination.credentials_file", "server.backup.destination.kms_key", "server.backup.destination.encryption.",
		"server.backup.encryption.", "server.backup.signing.", "server.secrets.",
		"server.admission.webhook.cert_file", "server.admission.webhook.key_file", "acl.token_", "consul.cert_file", "consul.key_file",
		"vault.task_token_ttl", "vault.cert_file", "vault.key_file", "tls.cert_file", "tls.key_file",
	}
	used := map[string]bool{}
	var walk func(k *agentKey, at string)
	walk = func(k *agentKey, at string) {
		for name, c := range k.keys {
			p := strings.TrimPrefix(at+"."+name, ".")
			walk(c, p)
			if !slices.Contains([]string{"string", "list"}, c.kind) || !secretNameRe.MatchString(p) {
				continue
			}
			i := slices.IndexFunc(harmless, func(h string) bool {
				return p == h || strings.HasSuffix(h, ".") && strings.HasPrefix(p, h) || strings.HasSuffix(h, "_") && strings.HasPrefix(p, h)
			})
			if i >= 0 {
				used[harmless[i]] = true
			}
			if secret := slices.Contains(secretKeys, p); secret == (i >= 0) {
				t.Errorf("%s: a secret %t, harmless %t", p, secret, i >= 0)
			}
		}
	}
	walk(agentKeys(), "")
	for _, h := range harmless {
		if !used[h] {
			t.Errorf("%s is no such key", h)
		}
	}
	for _, s := range secretKeys {
		if agentKeyAt(s) == nil {
			t.Errorf("the agent has no key %s", s)
		}
	}
}

// Where a secret can be. Each value with the word hunter2 is one, and the others are not.
func TestMap_HiddenSecrets(t *testing.T) {
	const text = `consul { address = "10.0.0.5:8500", auth = "admin:hunter2", server_auto_join = false, client_auto_join = false }
http_api_response_headers { "Authorization" = "Basic hunter2", "X-Frame-Options" = "DENY" }
plugin "x" {
  config {
    url = "https://u:hunter2@h/x"
    bare = "https://hunter2@h"
    dsn_of_db = "hunter2"
    source = "u:hunter2@tcp(10.0.0.9:3306)/db"
    line = "host=h password=hunter2"
    env = ["A=1", "TOKEN=hunter2"]
    list = [[{ password = "hunter2" }], ["a"]]
    two = [{ user = "a", password = "hunter2" }, { user = "b", password = "hunter2" }]
    pem = "-----BEGIN PRIVATE KEY-----hunter2"
    auth { value = "hunter2", fetch = true }
    image = "registry.local:5000/a"
    three = [{ user = "a" }, { user = "b", password = false }]
    number = 5
  }
}
client {
  enabled = true
  options { "driver.allowlist" = "docker", "x.secret" = "hunter2", "fingerprint.denylist" = "env_aws" }
  chroot_env { "/etc/passwd" = "/etc/passwd" }
  new { secret_id = "hunter2", privateKey = "hunter2", accountKey = "hunter2", size = 5 }
  consul_compat { kv { nats { urls = ["nats://u:hunter2@h", "nats://h"], user = "u", password = "hunter2", key_file = "/k" } } }
}
`
	p, rest := mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", aServer), aNode("c1", RoleClient, "10.0.0.21", text))
	hidden := 0
	for _, r := range rest {
		if secret := strings.Contains(r.Value, "hunter2"); r.Secret != secret {
			t.Errorf("%s: secret %t", r.Key, r.Secret)
		} else if secret {
			hidden++
		}
		if strings.Contains(r.String(), "hunter2") {
			t.Errorf("shown: %s", r)
		}
	}
	if hidden != 18 {
		t.Errorf("%d secrets: %q", hidden, restOf(rest))
	}
	extra := p.Inventory.Clients[0].ClientSettings.Extra
	if strings.Contains(extra, "hunter2") || !strings.Contains(extra, `"/etc/passwd" = "/etc/passwd"`) || !strings.Contains(extra, `key_file = "/k"`) {
		t.Errorf("extra: %s", extra)
	}
}

func TestMap_SecretIsNotInThePlan(t *testing.T) {
	p, rest := mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", `server {
  enabled = true
  bootstrap_expect = 1
  encrypt = "gossip"
  new_api_token = "hunter2"
  backup {
    enabled = true
    schedule = "@daily"
    destination "s3" { type = "s3", bucket = "bkt", secret_key = "hunter2" }
  }
  admission { webhook "w" { url = "https://u:hunter2@h", timeout = "3s" } }
  autoscaler {
    enabled = true
    apm "prom" { driver = "prometheus", config = { address = "http://h", basic_auth_password = "hunter2" } }
  }
}
consul { address = "u:hunter2@h:8500", auto_advertise = true }
client {
  enabled = true
  meta { rack = "7", api_token = "hunter2" }
}
plugin "docker" { config { allow_credential_specs = ["a"], pull_activity_timeout = "3m" } }
`))
	if p.Backup == nil || p.Inventory.Masters[0].ServerSettings.Extra != "" {
		t.Errorf("a secret alone moves its block: %+v", p.Backup)
	}
	for at, v := range planValues(p) {
		if strings.Contains(v, "hunter2") {
			t.Errorf("%s has it: %s", at, v)
		}
	}
	if p.Security.GossipEncryptionKey != "gossip" {
		t.Errorf("gossip key %q", p.Security.GossipEncryptionKey)
	}
	// Only the secret itself is left out.
	if len(p.Admission.Webhooks) != 1 || p.Admission.Webhooks[0].Timeout != "3s" || p.Autoscaler.APMs[0].Config["address"] != "http://h" || p.Consul.Address != "" || !*p.Consul.AutoAdvertise {
		t.Errorf("%+v %+v %+v", p.Admission, p.Autoscaler, p.Consul)
	}
	cs := p.Inventory.Masters[0].ClientSettings
	if !maps.Equal(cs.Meta, map[string]string{"rack": "7"}) || !slices.Equal(cs.DriverOptions.Docker.AllowCredentialSpecs, []string{"a"}) {
		t.Errorf("%+v %+v", cs.Meta, cs.DriverOptions.Docker)
	}
	secrets := 0
	for _, r := range rest {
		if r.Secret && strings.Contains(r.Value, "hunter2") {
			secrets++
		}
	}
	if secrets != 6 {
		t.Errorf("%d secrets: %q", secrets, restOf(rest))
	}
}

// Files that the plan has as paths on the machine of the deployer. The section stays in
// the plan, and the operator has to bring the file.
func TestMap_FilesOfTheOperator(t *testing.T) {
	p, rest := mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", `server {
  enabled = true
  bootstrap_expect = 1
  admission { webhook "w" { url = "https://x", ca_file = "/etc/w-ca.pem" } }
  backup {
    enabled = true
    schedule = "@daily"
    destination "nas" { type = "directory", path = "/mnt" }
    encryption { recipients = ["age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"] }
    signing { key_file = "/etc/norca.d/tls/backup-signing-key.pem" }
  }
}
`))
	sameLines(t, restOf(rest), []string{"s1 server.admission.webhook.w.ca_file = /etc/w-ca.pem", "s1 server.backup.signing.key_file = /etc/norca.d/tls/backup-signing-key.pem"})
	if p.Admission == nil || p.Admission.Webhooks[0].CAFile != "" || p.Admission.Webhooks[0].URL != "https://x" || p.Backup == nil || p.Inventory.Masters[0].ServerSettings.Extra != "" {
		t.Errorf("%+v %+v", p.Admission, p.Backup)
	}
}

// Another directory is one of the node, or of the plan when most nodes have it.
func TestMap_OtherDirectories(t *testing.T) {
	dir := func(name, address, data, file string) Node {
		n := aNode(name, RoleClient, address, "client { enabled = true }\ntls {\n http = true\n rpc = true\n ca_file = \"/norca/pki/ca.pem\"\n cert_file = \""+file+"\"\n key_file = \"/norca/pki/client-key.pem\"\n}\n")
		n.Config[0].Data = []byte(strings.Replace(string(n.Config[0].Data), "/var/lib/norca", data, 1))
		return n
	}
	s := aNode("s1", RoleServer, "10.0.0.11", aServer+"tls {\n http = true\n rpc = true\n ca_file = \"/norca/pki/ca.pem\"\n cert_file = \"/norca/pki/server.pem\"\n key_file = \"/norca/pki/server-key.pem\"\n verify_server_hostname = true\n}\n")
	odd := dir("c3", "10.0.0.23", "/big", "/norca/pki/mine.pem")
	odd.Service.Program = "/opt/norca/norca"
	p, rest := mapNodes(t, s, dir("c1", "10.0.0.21", "/data", "/norca/pki/client.pem"), dir("c2", "10.0.0.22", "/data", "/norca/pki/client.pem"), odd)
	sameLines(t, restOf(rest), []string{"c1 +tls.verify_server_hostname = true", "c2 +tls.verify_server_hostname = true",
		"c3 tls.cert_file = /norca/pki/mine.pem", "c3 +tls.verify_server_hostname = true"})
	if l := p.Paths.Linux; l.DataDir != "/data" || l.TLSDir != "/norca/pki" || l.BinDir != "/usr/local/bin" {
		t.Errorf("paths: %+v", l)
	}
	if o := p.Inventory.Masters[0].PathOverrides; o == nil || *o != (config.PathConfig{DataDir: "/var/lib/norca"}) {
		t.Errorf("s1: %+v", o)
	}
	if o := p.Inventory.Clients[2].PathOverrides; o == nil || *o != (config.PathConfig{DataDir: "/big", BinDir: "/opt/norca"}) {
		t.Errorf("c3: %+v", o)
	}
	if p.Inventory.Clients[0].PathOverrides != nil {
		t.Errorf("c1: %+v", p.Inventory.Clients[0].PathOverrides)
	}
	if s := p.Security; !s.TLSEnabled || s.VerifyServerHostname == nil || !*s.VerifyServerHostname {
		t.Errorf("security: %+v", s)
	}
}

// A directory that is not known as that of Norca alone does not go into the plan: an apply would
// close it for the others that use it, and purge_data would delete it.
func TestMap_SharedDirectories(t *testing.T) {
	tls := func(dir string) string {
		return "tls {\n http = true\n rpc = true\n ca_file = \"" + dir + "/ca.pem\"\n cert_file = \"" + dir + "/client.pem\"\n key_file = \"" + dir + "/client-key.pem\"\n verify_server_hostname = true\n}\n"
	}
	const rotated = "log_rotate_bytes = 104857600\nlog_rotate_max_files = 10\n"
	server := aNode("s1", RoleServer, "10.0.0.11", aServer+strings.ReplaceAll(tls("/etc/norca.d/tls"), "client", "server"))
	for name, test := range map[string]struct {
		text   string // of the client
		change func(n *Node)
		want   []string
		paths  config.PathConfig // that the node has as its own
		files  []string          // that the machine has beside those of the agent
		links  map[string]string
	}{
		"the configuration": {tls("/etc/norca.d/tls"), func(n *Node) { n.Config[0].Path = "/etc/norca.hcl" }, []string{"c1 config_dir = /etc > /etc/norca.d"}, config.PathConfig{}, nil, nil},
		"another name":      {tls("/etc/norca.d/tls"), func(n *Node) { n.Config[0].Path = "/etc/cluster/a.hcl" }, nil, config.PathConfig{ConfigDir: "/etc/cluster"}, []string{"/etc/cluster/a.hcl"}, nil},
		"a file beside it":  {tls("/etc/norca.d/tls"), func(n *Node) { n.Config[0].Path = "/etc/cluster/a.hcl" }, []string{"c1 config_dir = /etc/cluster > /etc/norca.d"}, config.PathConfig{}, []string{"/etc/cluster/b.hcl"}, nil},
		"the log": {"log_file = \"/var/log/norca.log\"\n" + rotated + tls("/etc/norca.d/tls"), nil,
			[]string{"c1 log_dir = /var/log > /var/log/norca"}, config.PathConfig{}, nil, nil},
		"the certificates": {tls("/etc/ssl/certs"), nil, []string{"c1 tls_dir = /etc/ssl/certs > /etc/norca.d/tls"}, config.PathConfig{}, nil, nil},
		"another file": {strings.Replace(tls("/etc/ssl/certs"), "ca.pem", "our-ca.pem", 1), nil,
			[]string{"c1 tls.ca_file = /etc/ssl/certs/our-ca.pem", "c1 tls_dir = /etc/ssl/certs > /etc/norca.d/tls"}, config.PathConfig{}, nil, nil},
		"in data_dir": {tls("/data/tls"), func(n *Node) { n.setData("/data") }, nil, config.PathConfig{DataDir: "/data", TLSDir: "/data/tls"},
			[]string{"/data/tls/ca.pem", "/data/client/x"}, nil},
		"files that the configuration names": {tls("/srv/a"), nil, nil, config.PathConfig{TLSDir: "/srv/a"}, []string{"/srv/a/ca.pem", "/srv/a/client.pem", "/srv/a/client-key.pem"}, nil},
		"certificates of another program":    {tls("/srv/a"), nil, []string{"c1 tls_dir = /srv/a > /etc/norca.d/tls"}, config.PathConfig{}, []string{"/srv/a/ca.pem", "/srv/a/server.pem", "/srv/a/server-key.pem"}, nil},
		"the certificates of Consul": {tls("/etc/consul.d/tls") + "consul { ca_file = \"/etc/consul.d/tls/ca.pem\" }\n", nil,
			[]string{"c1 consul.ca_file = /etc/consul.d/tls/ca.pem", "c1 +consul.auto_advertise = false", "c1 +consul.server_auto_join = false", "c1 +consul.client_auto_join = false", "c1 tls_dir = /etc/consul.d/tls > /etc/norca.d/tls"}, config.PathConfig{}, []string{"/etc/consul.d/tls/ca.pem"}, nil},
		"others in the default for logs": {tls("/etc/norca.d/tls"), nil, []string{"c1 log_dir = /var/log/norca > /var/log/norca"}, config.PathConfig{}, []string{"/var/log/norca/other-app/x"}, nil},
		"others in the old and the new one": {tls("/srv/a"), nil, []string{"c1 config_dir = /etc/norca.d > /etc/norca.d", "c1 tls_dir = /srv/a > /etc/norca.d/tls", "c1 tls_dir = /etc/norca.d/tls > /etc/norca.d/tls"}, config.PathConfig{},
			[]string{"/srv/a/x", "/etc/norca.d/tls/x"}, nil},
		"files of others":           {tls("/srv/a"), nil, []string{"c1 tls_dir = /srv/a > /etc/norca.d/tls"}, config.PathConfig{}, []string{"/srv/a/ca.pem", "/srv/a/api.key"}, nil},
		"the home of a user":        {tls("/home/norca"), nil, []string{"c1 tls_dir = /home/norca > /etc/norca.d/tls"}, config.PathConfig{}, []string{"/home/norca/.ssh/authorized_keys"}, nil},
		"an empty home":             {tls("/home/norca"), nil, []string{"c1 tls_dir = /home/norca > /etc/norca.d/tls"}, config.PathConfig{}, nil, nil},
		"the name of another thing": {tls("/mnt/norca-nas/shared"), nil, []string{"c1 tls_dir = /mnt/norca-nas/shared > /etc/norca.d/tls"}, config.PathConfig{}, []string{"/mnt/norca-nas/shared/photos/x"}, nil},
		"a file beside the usual ones": {tls("/etc/norca.d/tls"), nil, []string{"c1 config_dir = /etc/norca.d > /etc/norca.d"}, config.PathConfig{},
			[]string{"/etc/norca.d/norca.hcl", "/etc/norca.d/notes.txt", "/etc/norca.d/tls/ca.pem"}, nil},
		"a link to one of its own": {tls("/etc/norca.d/tls"), nil, []string{"c1 config_dir = /etc/norca.d > /etc/norca.d", "c1 tls_dir = /etc/norca.d/tls > /etc/norca.d/tls"}, config.PathConfig{},
			[]string{"/srv/conf/norca.hcl", "/srv/conf/tls/ca.pem"}, map[string]string{"/etc/norca.d": "/srv/conf"}},
		"a link to one of the system": {tls("/srv/pki"), nil, []string{"c1 tls_dir = /srv/pki > /etc/norca.d/tls"}, config.PathConfig{}, nil, map[string]string{"/srv/pki": "/etc/ssl/certs"}},
		"a host volume": {"log_file = \"/srv/l/norca.log\"\n" + rotated + "client {\n enabled = true\n host_volume \"a\" { path = \"/srv/l/a\" }\n}\n" + tls("/etc/norca.d/tls"), nil,
			[]string{"c1 log_dir = /srv/l > /var/log/norca"}, config.PathConfig{}, nil, nil},
		"the program": {tls("/etc/norca.d/tls"), func(n *Node) { n.Service.Program = "/root/norca" },
			[]string{"c1 bin_dir = /root > /usr/local/bin"}, config.PathConfig{}, nil, nil},
		"a usual place of programs":       {tls("/etc/norca.d/tls"), func(n *Node) { n.Service.Program = "/usr/bin/norca" }, nil, config.PathConfig{BinDir: "/usr/bin"}, []string{"/usr/bin/env"}, nil},
		"a link in the place of programs": {tls("/etc/norca.d/tls"), nil, []string{"c1 bin_dir = /usr/local/bin > /usr/local/bin"}, config.PathConfig{}, []string{"/srv/bin/other"}, map[string]string{"/usr/local/bin": "/srv/bin"}},
		"a link between two of them":      {tls("/etc/norca.d/tls"), func(n *Node) { n.Service.Program = "/bin/norca" }, nil, config.PathConfig{BinDir: "/bin"}, []string{"/usr/bin/other"}, map[string]string{"/bin": "/usr/bin"}},
		"the networks": {tls("/etc/norca.d/tls") + "client {\n enabled = true\n cni_path = \"/usr/lib/cni:/x\"\n cni_config_dir = \"/etc/networks\"\n}\n", nil,
			[]string{"c1 client.cni_path = /usr/lib/cni:/x", "c1 cni_config_dir = /etc/networks > /opt/cni/config"}, config.PathConfig{}, []string{"/etc/networks/a.conflist", "/usr/lib/cni/bridge"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			text := test.text
			if !strings.Contains(text, "client {") {
				text += "client { enabled = true }\n"
			}
			n, server := aNode("c1", RoleClient, "10.0.0.21", text), server
			if strings.Contains(text, "log_file") {
				server = aNode("s1", RoleServer, "10.0.0.11", "log_file = \"/var/log/norca/norca.log\"\n"+rotated+aServer+strings.ReplaceAll(tls("/etc/norca.d/tls"), "client", "server"))
			}
			if test.change != nil {
				test.change(&n)
			}
			h := &fakeNode{files: map[string]string{}, links: test.links}
			for _, f := range test.files {
				h.files[f] = ""
			}
			n.has(t, h)
			p, rest := mapNodes(t, server, n)
			sameLines(t, restOf(rest), test.want)
			for _, r := range rest {
				if r.To != "" && (!strings.HasPrefix(r.Why, r.Value+" ") || len(test.links) > 0 && !strings.HasPrefix(r.Why, r.Value+" leads to ")) {
					t.Errorf("the reason for %s is %q", r.Key, r.Why)
				}
			}
			o := cmp.Or(p.Inventory.Clients[0].PathOverrides, &config.PathConfig{})
			if *o != test.paths {
				t.Errorf("the node has %+v", *o)
			}
		})
	}
}

// The letters of a path are no difference on Windows, and nothing in the directory of the system
// is one of Norca.
func TestMap_SharedDirectoriesOfWindows(t *testing.T) {
	n := aNode("w1", RoleClient, "10.0.0.31", "client { enabled = true }\ntls {\n http = true\n rpc = true\n ca_file = \"d:/DATA/tls/ca.pem\"\n"+
		" cert_file = \"d:/DATA/tls/client.pem\"\n key_file = \"d:/DATA/tls/client-key.pem\"\n verify_server_hostname = true\n}\n")
	n.setData(`D:\\data`)
	n.Platform, n.Facts, n.Service.Program, n.Service.User = "windows", host.Windows("amd64"), `D:\tools\norca.exe`, "LocalSystem"
	n.Config[0].Path = `C:\Windows\norca\norca.hcl`
	s := aNode("s1", RoleServer, "10.0.0.11", aServer+"tls {\n http = true\n rpc = true\n ca_file = \"/etc/norca.d/tls/ca.pem\"\n"+
		" cert_file = \"/etc/norca.d/tls/server.pem\"\n key_file = \"/etc/norca.d/tls/server-key.pem\"\n verify_server_hostname = true\n}\n")
	p, rest := mapNodes(t, s, n)
	if want := `w1 config_dir = C:\Windows\norca > C:\ProgramData\norca\config`; !slices.Contains(restOf(rest), want) {
		t.Errorf("got %q", restOf(rest))
	}
	if w := p.Paths.Windows; w.TLSDir != "d:/DATA/tls" || w.DataDir != `D:\data` || w.BinDir != `D:\tools` {
		t.Errorf("%+v", w)
	}
}

func (n *Node) setData(dir string) {
	n.Config[0].Data = []byte(strings.Replace(string(n.Config[0].Data), "/var/lib/norca", dir, 1))
}

// The volumes of the applications have one directory, which the plan can delete with purge_data.
func TestMap_SharedAppsDir(t *testing.T) {
	volumes := func(dir string) string {
		text := "client {\n enabled = true\n"
		for _, name := range []string{"bin", "work", "config", "data"} {
			text += fmt.Sprintf(" host_volume \"native-apps-%s\" {\n path = %q\n read_only = %t\n }\n", name, dir+"/"+name, name == "config")
		}
		return text + "}\n"
	}
	shared := aNode("c2", RoleClient, "10.0.0.22", volumes("/srv/norca/apps"))
	shared.has(t, &fakeNode{files: map[string]string{"/srv/norca/apps/bin/a": "", "/srv/norca/apps/photos/b": ""}})
	p, rest := mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", aServer), aNode("c1", RoleClient, "10.0.0.21", volumes("/srv/a")),
		shared)
	sameLines(t, restOf(rest), nil)
	p.SetDefaults()
	c1, c2 := p.Inventory.Clients[0], p.Inventory.Clients[1]
	if cs := c1.ClientSettings; cs.NativeAppVolumes == nil || len(cs.CustomHostVolumes) > 0 {
		t.Errorf("c1: %+v", cs)
	}
	if cs := c2.ClientSettings; cs.NativeAppVolumes != nil || len(cs.CustomHostVolumes) != 4 {
		t.Errorf("c2: %+v", cs)
	}
}

func TestMap_WindowsPaths(t *testing.T) {
	n := aNode("w1", RoleClient, "10.0.0.31", "log_file = \"D:\\\\norca\\\\log\\\\norca.log\"\nlog_rotate_bytes = 104857600\nlog_rotate_max_files = 10\nclient {\n enabled = true\n cni_path = \"D:\\\\cni\"\n}\n")
	n.setData(`D:\\norca\\data`)
	n.Platform, n.Facts = "windows", host.Windows("amd64")
	n.Service.Program, n.Service.User, n.Service.dir = `D:\norca\norca.exe`, "LocalSystem", `C:\Windows\System32`
	n.Config[0].Path = `D:\norca\conf\norca.hcl`
	s := aNode("s1", RoleServer, "10.0.0.11", "log_file = \"/var/log/norca/norca.log\"\nlog_rotate_bytes = 104857600\nlog_rotate_max_files = 10\n"+aServer)
	p, rest := mapNodes(t, s, n)
	sameLines(t, restOf(rest), []string{`w1 +client.cni_config_dir = C:\ProgramData\norca\cni\config`})
	if w := p.Paths.Windows; w == nil || w.BinDir != `D:\norca` || w.ConfigDir != `D:\norca\conf` || w.LogDir != `D:\norca\log` || w.CNIBinDir != `D:\cni` {
		t.Errorf("paths: %+v", w)
	}
	if !p.Tuning.SetupLogrotate || p.Paths.Linux.LogDir != "/var/log/norca" {
		t.Errorf("log: %+v %+v", p.Tuning, p.Paths.Linux)
	}
}

// An address of a node: what the agent listens on and what it tells the others.
func TestMap_Addresses(t *testing.T) {
	for name, tt := range map[string]struct {
		text, bind string
		rest       []string
	}{
		"nothing":     {"", "0.0.0.0", nil},
		"all":         {`bind_addr = "0.0.0.0"`, "0.0.0.0", nil},
		"its own":     {`bind_addr = "10.0.0.11"`, "", []string{"s1 +addresses.http = 127.0.0.1 10.0.0.11"}},
		"a template":  {`bind_addr = "{{ GetPrivateIP }}"`, "{{ GetPrivateIP }}", []string{"s1 +addresses.http = 127.0.0.1 {{ GetPrivateIP }}"}},
		"the default": {"addresses {\n http = \"127.0.0.1 10.0.0.11\"\n rpc = \"10.0.0.11\"\n serf = \"10.0.0.11\"\n}\nadvertise {\n http = \"10.0.0.11:4646\"\n rpc = \"10.0.0.11\"\n}", "", nil},
		"another one": {"bind_addr = \"0.0.0.0\"\nadvertise {\n rpc = \"198.51.100.1\"\n serf = \"10.0.0.11:9999\"\n}", "0.0.0.0",
			[]string{"s1 advertise.rpc = 198.51.100.1", "s1 advertise.serf = 10.0.0.11:9999"}},
	} {
		p, rest := mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", tt.text+"\n"+aServer))
		if p.Network.BindAddress != tt.bind {
			t.Errorf("%s: bind_address %q, want %q", name, p.Network.BindAddress, tt.bind)
		}
		sameLines(t, restOf(rest), tt.rest)
	}
}

// The old lists of servers, and the addresses of a node that the plan leaves out.
func TestMap_SameEffect(t *testing.T) {
	server := func(i int, more, in string) Node {
		return aNode(fmt.Sprintf("s%d", i), RoleServer, fmt.Sprintf("10.0.0.1%d", i), more+"\nserver {\n enabled = true\n bootstrap_expect = 3\n"+in+"\n}\n")
	}
	six := aNode("s1", RoleServer, "fd00::1", "advertise { rpc = \"[fd00::1]\" }\n"+aServer)
	noDC := server(1, "", "")
	noDC.Config[0].Data = []byte(strings.Replace(string(noDC.Config[0].Data), `datacenter = "dc1"`, "", 1))
	other := server(2, "", "")
	other.Config[0].Data = []byte(strings.Replace(string(other.Config[0].Data), "dc1", "dc9", 1))
	for name, tt := range map[string]struct {
		nodes []Node
		rest  []string
	}{
		"join": {[]Node{server(1, "", `retry_join = ["10.0.0.12:4648", "10.0.0.13"]`), server(2, "", `retry_join = ["10.0.0.12", "10.9.9.9"]`), server(3, "", "")},
			[]string{`s2 server.retry_join = ["10.0.0.12", "10.9.9.9"]`}},
		"bind": {[]Node{server(1, `bind_addr = "10.0.0.11"`, ""), server(2, `bind_addr = "10.0.0.12"`, ""), server(3, `bind_addr = "198.51.100.7"`, "")},
			[]string{"s1 +addresses.http = 127.0.0.1 10.0.0.11", "s2 +addresses.http = 127.0.0.1 10.0.0.12", "s3 bind_addr = 198.51.100.7", "s3 +addresses.http = 127.0.0.1 10.0.0.13", "s3 +addresses.rpc = 10.0.0.13", "s3 +addresses.serf = 10.0.0.13"}},
		"no driver": {[]Node{server(1, "", ""), server(2, "", ""), server(3, "", ""), aNode("c1", RoleClient, "10.0.0.21", "client {\n enabled = true\n options { \"driver.allowlist\" = \"java\", \"driver.denylist\" = \"java\" }\n}\n")},
			[]string{"c1 client.options.driver.allowlist = java", "c1 client.options.driver.denylist = java"}},
		"IPv6":          {[]Node{six}, nil},
		"no datacenter": {[]Node{noDC, other, server(3, "", "")}, nil},
		"a drain without a signal": {[]Node{server(1, "", ""), server(2, "", ""), server(3, "", ""), aNode("c1", RoleClient, "10.0.0.21", "client {\n enabled = true\n drain_on_shutdown { deadline = \"5m\" }\n}\n")},
			[]string{"c1 +leave_on_interrupt = true"}},
		"one network name": {[]Node{server(1, "", ""), server(2, "", ""), server(3, "", ""), aNode("c1", RoleClient, "10.0.0.21", "client {\n enabled = true\n host_network \"a\" { cidr = \"10.0.0.0/8\" }\n host_network \"a\" { cidr = \"fd00::/8\" }\n}\n")}, nil},
		"a server that drains": {[]Node{aNode("s1", RoleServer, "10.0.0.11", aServer+"client {\n enabled = true\n drain_on_shutdown { }\n}\n")},
			[]string{"s1 client.drain_on_shutdown = {} extra"}},
	} {
		p, rest := mapNodes(t, tt.nodes...)
		t.Log(name)
		sameLines(t, restOf(rest), tt.rest)
		for _, m := range p.Inventory.Masters {
			if m.ServerSettings.Extra != "" || m.ClientSettings != nil && m.ClientSettings.DrainOnShutdown != nil {
				t.Errorf("%s: %+v %+v", name, m.ServerSettings, m.ClientSettings)
			}
		}
		if name == "no datacenter" && (p.Metadata.Datacenter != "dc1" || p.Inventory.Masters[0].Datacenter != "" || p.Inventory.Masters[1].Datacenter != "dc9") {
			t.Errorf("%+v", p.Inventory.Masters)
		}
	}
}

// JSON has the blocks of a plugin in lists.
func TestMap_JSON(t *testing.T) {
	n := aNode("c1", RoleClient, "10.0.0.21", "")
	n.Drivers = agentDrivers
	n.Config = []ConfigFile{{Path: "/etc/norca.d/norca.json", Data: []byte(`{"name": "c1", "region": "eu", "data_dir": "/var/lib/norca", "consul": {"auto_advertise": false, "server_auto_join": false, "client_auto_join": false},
		"client": {"enabled": true}, "plugin": [{"docker": [{"config": [{"allow_caps": ["all"], "volumes": [{"enabled": true}]}]}]}]}`)}}
	p, rest := mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", aServer), n)
	sameLines(t, restOf(rest), nil)
	if o := p.Inventory.Clients[0].ClientSettings.DriverOptions; o == nil || o.Docker == nil || o.Docker.Volumes == nil || !*o.Docker.Volumes.Enabled {
		t.Errorf("%+v", o)
	}
}

// Each of these servers has another block. None is that of the plan, and each keeps
// its own.
func TestMap_EachHasAnother(t *testing.T) {
	var nodes []Node
	for i := range 3 {
		nodes = append(nodes, aNode(fmt.Sprintf("s%d", i), RoleServer, fmt.Sprintf("10.0.0.%d", i+1),
			fmt.Sprintf("server {\n enabled = true\n bootstrap_expect = 3\n rebalancer { interval = \"%dm\" }\n}\n", i+1)))
	}
	p, rest := mapNodes(t, nodes...)
	sameLines(t, restOf(rest), []string{"s0 server.rebalancer.interval = 1m extra", "s1 server.rebalancer.interval = 2m extra", "s2 server.rebalancer.interval = 3m extra"})
	for i, m := range p.Inventory.Masters {
		if want := fmt.Sprintf("rebalancer {\n  interval = \"%dm\"\n}", i+1); p.Rebalancer != nil || m.ServerSettings.Extra != want {
			t.Errorf("%+v, and %s has %q", p.Rebalancer, m.Hostname, m.ServerSettings.Extra)
		}
	}
}

// The servers decide what protects the cluster, and which version it has. Of two values it
// is the stricter one or the newer one. Most nodes are clients, which often do not have
// these keys.
func TestMap_ServersDecide(t *testing.T) {
	const checks = "acl { enabled = true }\ntls { http = true, rpc = true, verify_server_hostname = true, verify_https_client = true, ca_file = \"/norca-p/ca.pem\", cert_file = \"/norca-p/server.pem\", key_file = \"/norca-p/server-key.pem\" }\n"
	server := func(i int, text, version string) Node {
		n := aNode(fmt.Sprintf("s%d", i), RoleServer, fmt.Sprintf("10.0.0.%d", i), text+strings.Replace(aServer, "= 1", "= 3", 1))
		n.Version = version
		return n
	}
	weak := strings.NewReplacer("_hostname = true", "_hostname = false", "https_client = true", "https_client = false", "acl { enabled = true }", "", "server.pem", "client.pem", "server-key", "client-key").Replace(checks)
	clients := []Node{}
	for i := range 5 {
		n := aNode(fmt.Sprintf("c%d", i), RoleClient, fmt.Sprintf("10.0.1.%d", i), weak+"client { enabled = true }\n")
		n.Version = "1.4.0"
		clients = append(clients, n)
	}
	half := strings.Replace(strings.Replace(checks, "verify_https_client = true", "verify_https_client = false", 1), "acl { enabled = true }", "acl { enabled = false }", 1)
	p, rest := mapNodes(t, append([]Node{server(1, strings.NewReplacer("acl { enabled = true }\n", "", "verify_server_hostname = true, ", "").Replace(checks), "1.3.0-rc.2"), server(2, checks, "1.3.0-rc.10"), server(3, half, "1.2.9")}, clients...)...)
	if s := p.Security; !s.TLSEnabled || s.ACL == nil || !s.ACL.Enabled || s.VerifyServerHostname == nil || !*s.VerifyServerHostname || !s.VerifyHTTPSClient || p.Release.Version != "v1.3.0-rc.10" {
		t.Errorf("%+v %+v", p.Security, p.Release)
	}
	lines := restOf(rest)
	for _, want := range []string{"s1 +acl.enabled = true", "s1 +tls.verify_server_hostname = true", "s1 the version of the program = 1.3.0-rc.2",
		"s3 acl.enabled = false", "s3 tls.verify_https_client = false", "s3 the version of the program = 1.2.9",
		"c4 +acl.enabled = true", "c4 tls.verify_server_hostname = false", "c4 the version of the program = 1.4.0"} {
		if !slices.Contains(lines, want) {
			t.Errorf("no line %q in\n  %s", want, strings.Join(lines, "\n  "))
		}
	}
	if slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "s2 ") }) {
		t.Errorf("a line for the server that has it all: %q", lines)
	}

	// What only the clients have is no setting of the cluster.
	for i := range clients {
		clients[i].Config[0].Data = []byte("acl { enabled = true }\n" + string(clients[i].Config[0].Data))
	}
	p, rest = mapNodes(t, append(clients, server(1, weak, "1.3.0"))...)
	if p.Security.ACL != nil || p.Release.Version != "v1.3.0" || !slices.Contains(restOf(rest), "c0 acl.enabled = true") {
		t.Errorf("%+v %+v %q", p.Security, p.Release, restOf(rest))
	}
}

// ACLs that are off are the same as none. If one of the servers has them, the plan does.
func TestMap_NoACL(t *testing.T) {
	var nodes []Node
	for i, text := range []string{"acl { enabled = true }", "acl { enabled = true }", "acl { enabled = false }", "", ""} {
		nodes = append(nodes, aNode(fmt.Sprintf("s%d", i), RoleServer, fmt.Sprintf("10.0.0.%d", i+1), text+"\n"+strings.Replace(aServer, "= 1", "= 5", 1)))
	}
	p, rest := mapNodes(t, nodes...)
	sameLines(t, restOf(rest), []string{"s2 acl.enabled = false", "s3 +acl.enabled = true", "s4 +acl.enabled = true"})
	if p.Security.ACL == nil || p.Tuning.FileDescriptorLimit != 65536 {
		t.Errorf("%+v %+v", p.Security.ACL, p.Tuning)
	}
	p, _ = mapNodes(t, nodes[2:]...)
	if p.Security.ACL != nil {
		t.Errorf("%+v", p.Security.ACL)
	}
}

// An agent without a file, and one with a part of the ports and of the plugins.
func TestMap_Parts(t *testing.T) {
	c := aNode("c1", RoleClient, "10.0.0.21", "client {\n enabled = true\n min_dynamic_port = 21000\n cni_path = \"/a/cni:/b/cni\"\n}\n")
	c.Config = []ConfigFile{{Path: argumentsFile, Data: c.Config[0].Data}}
	w := aNode("w1", RoleClient, "10.0.0.22", "client {\n enabled = true\n max_dynamic_port = 31000\n cni_path = \"D:\\\\a;D:\\\\b\"\n}\n")
	w.Platform, w.Config[0].Path = "windows", `C:\norca\norca.hcl`
	for _, tt := range []struct {
		n    Node
		want config.PortRange
		cni  string
	}{{c, config.PortRange{Min: 21000, Max: config.DefaultDynamicPortMax}, "/a/cni"}, {w, config.PortRange{Min: config.DefaultDynamicPortMin, Max: 31000}, `D:\a`}} {
		tt.n.CNI = "unknown"
		p, _ := mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", aServer), tt.n)
		if p.CNI.Version != "" {
			t.Errorf("%s: plugins %q", tt.n.Name, p.CNI.Version)
		}
		if d := p.Network.DynamicPorts; d == nil || *d != tt.want {
			t.Errorf("%s: dynamic ports %+v", tt.n.Name, d)
		}
		paths, dir := p.Paths.Linux, "/etc/norca.d"
		if tt.n.Platform == "windows" {
			paths, dir = p.Paths.Windows, `C:\norca`
		}
		if paths.CNIBinDir != tt.cni || paths.ConfigDir != dir {
			t.Errorf("%s: %+v", tt.n.Name, paths)
		}
	}
}

// Another address in the cluster than the one for SSH.
func TestMap_Login(t *testing.T) {
	bastion := "gate"
	n := aNode("s1", RoleServer, "10.0.0.11", aServer)
	n.Address = "192.0.2.1"
	p, _, err := Map(&Cluster{Region: "eu", Nodes: []Node{n}, Bastions: []config.BastionConfig{{Name: "gate", Host: "192.0.2.9"}},
		Connection: config.ConnectionConfig{Mode: "ssh", SSHUser: "ops", SSHAgent: true, Bastion: &bastion}})
	if err != nil {
		t.Fatal(err)
	}
	m := p.Inventory.Masters[0]
	if m.Host != "192.0.2.1" || m.ClusterAddress != "10.0.0.11" || m.Hostname != "s1" || m.Arch != "amd64" || m.Platform != "linux" {
		t.Errorf("%+v", m)
	}
	if c := m.Connection; c.SSHUser != "ops" || !c.SSHAgent || c.Bastion == nil || *c.Bastion != "gate" || len(p.Inventory.Bastions) != 1 {
		t.Errorf("%+v %+v", c, p.Inventory.Bastions)
	}
}

// Consul is in the plan when the agent uses it.
func TestMap_Consul(t *testing.T) {
	for text, want := range map[string]string{
		``: "none", `consul { auto_advertise = false }`: "none", `consul { address = "10.0.0.5:8500" }`: "10.0.0.5:8500 true",
		`consul { }`: " true", `consul { address = "10.0.0.5:8500", auto_advertise = false }`: "10.0.0.5:8500 false", `consul { auto_advertise = true }`: " true",
	} {
		p, rest := mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", text+"\n# consul\n"+aServer))
		// An agent without the section still registers its services in a local Consul.
		lost := []string{"s1 +consul.server_auto_join = false", "s1 +consul.client_auto_join = false"}
		if text == "" {
			lost = slices.Insert(lost, 0, "s1 +consul.auto_advertise = false")
		}
		sameLines(t, restOf(rest), lost)
		got := "none"
		if c := p.Consul; c != nil {
			got = fmt.Sprint(c.Address, " ", c.AutoAdvertise == nil || *c.AutoAdvertise)
		}
		if got != want {
			t.Errorf("%s: %s, want %s", text, got, want)
		}
	}
}

// What the service of a node has, and the one of an apply would not.
func TestMap_Service(t *testing.T) {
	n := aNode("s1", RoleServer, "10.0.0.11", aServer)
	n.Service.User, n.Service.Program, n.Service.Env = "norca", "/opt/norca-1.2/norca-1.2", []string{"NORCA_LICENSE", "NORCA_TOKEN"}
	n.Config = append(n.Config, ConfigFile{Path: argumentsFile, Data: []byte(`{"the argument -vault-namespace": "x"}`)})
	p, rest := mapNodes(t, n)
	sameLines(t, restOf(rest), []string{"s1 the argument -vault-namespace = x", "s1 the user of the service = norca", "s1 the program = /opt/norca-1.2/norca-1.2",
		"s1 the variable NORCA_LICENSE of the service =", "s1 the variable NORCA_TOKEN of the service ="})
	if r := rest[0]; r.File != argumentsFile {
		t.Errorf("place: %+v", r)
	}
	if p.Paths.Linux.BinDir != "/opt/norca-1.2" {
		t.Errorf("bin_dir %q", p.Paths.Linux.BinDir)
	}
}

// The plan has TLS for all or for none, and an apply cannot turn it on one node after the other.
func TestMap_HalfTLS(t *testing.T) {
	server := func(name, tls string) Node { return aNode(name, RoleServer, "10.0.0.11", tls+aServer) }
	client := aNode("c1", RoleClient, "10.0.0.21", clientTLS)
	for name, test := range map[string]struct {
		nodes []Node
		want  string
	}{
		"only RPC":                {[]Node{server("s1", "tls { rpc = true }\n")}, "only on for RPC (tls.rpc) (s1). "},
		"only HTTP":               {[]Node{server("s1", "tls { http = true, rpc = false }\n")}, "only on for HTTP (tls.http) (s1). "},
		"servers that differ":     {[]Node{server("s1", serverTLS), server("s2", ""), client}, "on (s1, c1), off (s2). "},
		"a client without":        {[]Node{server("s1", serverTLS), aNode("c1", RoleClient, "10.0.0.21", "client { enabled = true }\n")}, "on (s1), off (c1). "},
		"only the clients":        {[]Node{server("s1", ""), client}, "on (c1), off (s1). "},
		"one node with a half":    {[]Node{server("s1", serverTLS), aNode("c1", RoleClient, "10.0.0.21", "client { enabled = true }\ntls { rpc = true }\n")}, "on (s1), only on for RPC (tls.rpc) (c1). "},
		"the same":                {[]Node{server("s1", serverTLS), client}, ""},
		"none, said and not said": {[]Node{server("s1", "tls { rpc = false }\n"), server("s2", "")}, ""},
	} {
		_, _, err := Map(&Cluster{Region: "eu", Nodes: test.nodes})
		_, refused := errors.AsType[*RefusedError](err)
		if (test.want == "") != (err == nil) || err != nil && (!refused || !strings.Contains(err.Error(), "TLS is not the same for all: "+test.want) || !strings.Contains(err.Error(), "tls.rpc_upgrade_mode")) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A machine that was not read, or that node scaling made, has no place in the inventory.
func TestMap_NodesThatAreLeftOut(t *testing.T) {
	silent, scaled := aNode("c1", RoleClient, "10.0.0.21", ""), aNode("c2", RoleClient, "10.0.0.22", "")
	silent.Error, silent.Config, silent.Facts, scaled.Scaled, scaled.Config, scaled.Facts = "no route", nil, nil, true, nil, nil
	p, _ := mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", aServer), silent, scaled)
	if len(p.Inventory.Masters) != 1 || len(p.Inventory.Clients) != 0 {
		t.Errorf("%+v", p.Inventory)
	}
	silent.Role = RoleServer
	if _, _, err := Map(&Cluster{Region: "eu", Nodes: []Node{silent}}); err == nil || !strings.Contains(err.Error(), "no server") {
		t.Errorf("got %v", err)
	}
}

// A value that the deployer cannot write is a matter of its node alone.
func TestMap_ValueThatCannotBeWritten(t *testing.T) {
	odd := func(n Node) Node {
		n.Config = append(n.Config, ConfigFile{Path: "/etc/norca.d/z.json", Data: []byte(`{"client": {"enabled": true, "meta": {"a": "hunter2 ${ y"}}}`)})
		return n
	}
	c := &Cluster{Region: "eu", Nodes: []Node{aNode("s1", RoleServer, "10.0.0.11", aServer), odd(aNode("c1", RoleClient, "10.0.0.21", "")),
		aNode("c2", RoleClient, "10.0.0.22", "client { enabled = true, gc_max_allocs = 7 }\n"), odd(aNode("c3", RoleClient, "10.0.0.23", ""))}}
	p, rest, err := Map(asked(t, c))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Inventory.Clients) != 1 || p.Inventory.Clients[0].Hostname != "c2" {
		t.Errorf("%+v", p.Inventory.Clients)
	}
	sameLines(t, restOf(rest), []string{"c2 client.gc_max_allocs = 7 extra"})
	for i, bad := range []bool{false, true, false, true} {
		if n := c.Nodes[i]; strings.Contains(n.Error, "cannot be written") != bad || strings.Contains(n.Error, "hunter2") {
			t.Errorf("%s: %q", n.Name, n.Error)
		}
	}
	if _, _, err := Map(&Cluster{Region: "eu", Nodes: []Node{odd(aNode("s1", RoleServer, "10.0.0.11", aServer))}}); err == nil || !strings.Contains(err.Error(), "s1: ") {
		t.Errorf("got %v", err)
	}
}

// The service of an apply always has a limit of open files.
func TestMap_FileLimit(t *testing.T) {
	for limit, want := range map[int]string{65536: "", 0: "s1 the limit of open files = not known", noFileLimit: "s1 the limit of open files = unlimited"} {
		n := aNode("s1", RoleServer, "10.0.0.11", aServer)
		n.Service.FileLimit = limit
		p, rest := mapNodes(t, n)
		if got := strings.Join(restOf(rest), "\n"); got != want || p.Tuning.FileDescriptorLimit != 65536 {
			t.Errorf("%d: %q %+v", limit, got, p.Tuning)
		}
	}
	// Windows has no such limit.
	w := aNode("w1", RoleClient, "10.0.0.31", "client {\n enabled = true\n cni_config_dir = \"D:\\\\cni\"\n}\n")
	w.Platform, w.Service.FileLimit = "windows", 0
	_, rest := mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", aServer), w)
	if slices.ContainsFunc(rest, func(r Rest) bool { return strings.Contains(r.Key, "limit") }) {
		t.Errorf("%q", restOf(rest))
	}
}

// Each key of the table is one of the agent and one of the plan.
func TestMappings(t *testing.T) {
	for _, m := range mappings {
		k := agentKeys()
		for name := range strings.SplitSeq(m.Agent, ".") {
			if k = k.keys[name]; k == nil {
				t.Errorf("the agent has no key %s", m.Agent)
				break
			}
		}
		root := reflect.TypeFor[config.DeploymentPlan]()
		if m.Scope == ofNode {
			root = reflect.TypeFor[config.NodeConfig]()
		}
		if !fieldAt(reflect.New(root).Elem(), m.Plan).IsValid() {
			t.Errorf("%s: the plan has no key %s", m.Agent, m.Plan)
		}
	}
	if i := slices.IndexFunc(mappings, func(m mapping) bool { return cmp.Or(m.Agent, m.Plan) == "" }); i >= 0 {
		t.Errorf("an empty line %d", i)
	}
}

// The operator has to know where a secret can be, and that some have no place at all.
func TestMap_PlaceOfASecret(t *testing.T) {
	const s3 = "server {\n enabled = true\n bootstrap_expect = 1\n backup {\n  enabled = true\n  schedule = \"@daily\"\n%s  destination \"far\" {\n   type = \"s3\"\n   bucket = \"bkt\"\n   access_key = \"hunter2\"\n   secret_key = \"hunter2\"\n   session_token = \"hunter2\"\n  }\n  encryption {\n   recipients = [\"age1\"]\n  }\n }\n}\n"
	node := func(role, text string) Node { return aNode("n1", role, "10.0.0.11", text) }
	for name, test := range map[string]struct {
		nodes []Node
		want  []string
	}{
		"backup": {[]Node{node(RoleServer, fmt.Sprintf(s3, ""))}, []string{"server.backup.destination.far.access_key: backup.destination.auth.access_key",
			"server.backup.destination.far.secret_key: backup.destination.auth.secret_key", "server.backup.destination.far.session_token: backup.destination.auth.session_token"}},
		"backup in extra": {[]Node{node(RoleServer, fmt.Sprintf(s3, "  new_setting = true\n"))}, []string{"server.backup.destination.far.access_key: server_settings.extra",
			"server.backup.destination.far.secret_key: server_settings.extra", "server.backup.destination.far.session_token: server_settings.extra"}},
		"others": {[]Node{node(RoleServer, `consul { address = "10.0.0.5:8500", token = "hunter2", auth = "a:b" }
vault { token = "hunter2" }
server {
  enabled = true
  bootstrap_expect = 1
  new_api_token = "hunter2"
  retry_join = ["provider=aws secret_access_key=hunter2"]
  autoscaler {
    enabled = true
    apm "prom" { driver = "prometheus", config = { address = "http://10.0.0.9", token = "hunter2" } }
  }
}
`)}, []string{"consul.token: consul.token_file", "consul.auth: ", "vault.token: ", "server.new_api_token: server_settings.extra", "server.retry_join: ", "server.autoscaler.apm.prom.config.token: autoscaler.apms[].config.token"}},
		"client": {[]Node{node(RoleServer, aServer), aNode("n2", RoleClient, "10.0.0.21", `client {
  enabled = true
  meta { api_key = "hunter2" }
  options { "driver.token" = "hunter2" }
}
plugin "docker" { config { auth { helper = "x" } } }
plugin "other" { config { token = "hunter2" } }
`)}, []string{"client.meta.api_key: client_settings.meta.api_key", "client.options.driver.token: ", "plugin.other.config.token: "}},
		"gossip": {[]Node{node(RoleServer, strings.Replace(aServer, "{", "{\n encrypt = \"a\"", 1)), aNode("n2", RoleServer, "10.0.0.12", strings.Replace(aServer, "{", "{\n encrypt = \"b\"", 1))}, []string{"server.encrypt: "}},
	} {
		t.Run(name, func(t *testing.T) {
			_, rest := mapNodes(t, test.nodes...)
			var got []string
			for _, r := range rest {
				if r.Secret && !r.Added {
					got = append(got, r.Key+": "+r.Place)
				} else if r.Place != "" {
					t.Errorf("a place for %s", r)
				}
			}
			slices.Sort(got)
			slices.Sort(test.want)
			sameLines(t, got, test.want)
		})
	}
}

// What is in a directory decides, and not its name.
func TestNotOwn(t *testing.T) {
	for name, tt := range map[string]struct {
		text, dir, want string // want is "" for a directory of Norca alone
		change          func(n *Node)
		files           []string
		links           map[string]string
	}{
		"the program":                 {dir: "/srv/n", change: func(n *Node) { n.Service.Program = "/srv/n/norca" }, files: []string{"/srv/n/norca"}},
		"relative paths":              {text: "tls { ca_file = \"pki/our.crt\" }\n", dir: "/srv/w/pki", change: func(n *Node) { n.Service.dir = "/srv/w" }, files: []string{"/srv/w/pki/our.crt"}},
		"the default of the deployer": {text: "tls { ca_file = \"/srv/pki/ca.pem\" }\n", dir: "/etc/norca.d/tls", files: []string{"/etc/norca.d/tls/ca.pem", "/etc/norca.d/tls/server-key.pem"}},
		"the backup stores":           {dir: "/etc/norca.d/tls", files: []string{"/etc/norca.d/tls/backup-credentials", "/etc/norca.d/tls/backup-far.b-ca.pem", "/etc/norca.d/tls/ca.pem"}},
		"beside the backup stores": {dir: "/etc/norca.d/tls", want: "/etc/norca.d/tls also has backup-ca.pem, backup-credentials.old, backup-far-ca.pem.1, x-backup-far-ca.pem, which are",
			files: []string{"/etc/norca.d/tls/backup-credentials.old", "/etc/norca.d/tls/backup-ca.pem", "/etc/norca.d/tls/backup-far-ca.pem.1", "/etc/norca.d/tls/x-backup-far-ca.pem"}},
		"the backup stores in another place": {text: "tls { ca_file = \"/srv/pki/ca.pem\" }\nserver {\n backup {\n  destination \"far\" { credentials_file = \"/srv/pki/backup-credentials\" }\n }\n}\n", dir: "/srv/pki",
			want: "/srv/pki also has backup-far-ca.pem, which is", files: []string{"/srv/pki/ca.pem", "/srv/pki/backup-credentials", "/srv/pki/backup-far-ca.pem"}},
		"what pki send-ca left": {text: "tls { ca_file = \"/srv/pki/our.pem\" }\n", dir: "/srv/pki", want: "/srv/pki also has other.pem.before-send-ca, which is",
			files: []string{"/srv/pki/our.pem", "/srv/pki/our.pem.before-send-ca", "/srv/pki/our.pem.send-ca-restart", "/srv/pki/other.pem.before-send-ca"}},
		"what pki send-ca left in the default": {dir: "/etc/norca.d/tls", files: []string{"/etc/norca.d/tls/client-key.pem.before-send-ca"}},
		"another place for the jobs":           {text: "client { alloc_dir = \"/var/lib/norca/jobs\" }\n", dir: "/var/lib/norca", files: []string{"/var/lib/norca/jobs/1/x"}},
		"the log of the secrets": {text: "server {\n secrets { audit_file = \"/srv/a/audit.log\" }\n}\nlog_file = \"/srv/a/norca\"\n", dir: "/srv/a",
			files: []string{"/srv/a/audit.log", "/srv/a/audit.log.20261230T101112.000000001Z", "/srv/a/audit.log-20261230.xz", "/srv/a/norca", "/srv/a/norca-17.log"}},
		"beside the log of the secrets": {text: "server {\n secrets { audit_file = \"/srv/a/audit.log\" }\n}\nlog_file = \"/srv/a/norca.log\"\n", dir: "/srv/a", want: "/srv/a also has audit-17.log, audit.log.20261230T101112.000000001Z.x, audit.log.20261230T1011Z, which are",
			files: []string{"/srv/a/audit.log", "/srv/a/audit-17.log", "/srv/a/audit.log.20261230T1011Z", "/srv/a/audit.log.20261230T101112.000000001Z.x"}},
		"certificates in another place": {text: "tls { ca_file = \"/srv/pki/ca.pem\" }\n", dir: "/srv/pki", want: "/srv/pki also has client-key.pem, client.pem, which are", files: []string{"/srv/pki/ca.pem", "/srv/pki/client.pem", "/srv/pki/client-key.pem"}},
		"another configuration":         {change: func(n *Node) { n.Config[0].Path = "/srv/c/a.hcl" }, dir: "/srv/c", want: "/srv/c also has norca.hcl, which is", files: []string{"/srv/c/a.hcl", "/srv/c/norca.hcl"}},
		"a file of Consul":              {text: "consul { ca_file = \"/srv/c/ca.pem\" }\ntls { ca_file = \"/srv/c/ca.pem\" }\n", dir: "/srv/c", want: "/srv/c has /srv/c/ca.pem, which the consul block names for another program", files: []string{"/srv/c/ca.pem"}},
		"a file of Vault in the data":   {text: "vault { ca_path = \"/var/lib/norca/v\" }\n", dir: "/var/lib/norca", want: "/var/lib/norca has /var/lib/norca/v, which the vault block names for another program"},
		"a file of Consul by a link": {text: "consul { ca_file = \"/c/ca.pem\" }\ntls { ca_file = \"/srv/c/ca.pem\" }\n", dir: "/srv/c", want: "/srv/c has /c/ca.pem, which", files: []string{"/srv/c/ca.pem"},
			links: map[string]string{"/c": "/srv/c"}},
		"a relative file of Vault": {text: "vault { cert_file = \"pki/our.crt\" }\ntls { ca_file = \"pki/our.crt\" }\n", dir: "/srv/w/pki", change: func(n *Node) { n.Service.dir = "/srv/w" }, want: "/srv/w/pki has /srv/w/pki/our.crt, which the vault block",
			files: []string{"/srv/w/pki/our.crt"}},
		"a file of Consul beside it": {text: "consul { ca_file = \"/srv/c2/ca.pem\" }\ntls { ca_file = \"/srv/c/ca.pem\" }\n", dir: "/srv/c", files: []string{"/srv/c/ca.pem"}},
		"the backups of the second destination": {text: "server {\n backup {\n  destination \"far\" { bucket = \"bkt\" }\n  destination \"near\" {\n   type = \"directory\"\n   path = \"/var/lib/norca/backups\"\n  }\n }\n}\n",
			dir: "/var/lib/norca", want: "/var/lib/norca has the backups of the cluster in /var/lib/norca/backups"},
		"the backups": {text: "server {\n backup {\n  destination \"near\" {\n   type = \"directory\"\n   path = \"/var/lib/norca/backups\"\n  }\n }\n}\n", dir: "/var/lib/norca", want: "/var/lib/norca has the backups of the cluster in /var/lib/norca/backups",
			files: []string{"/var/lib/norca/backups/eu/x"}},
		"beside a log": {text: "log_file = \"/srv/a/norca.log\"\n", dir: "/srv/a", want: "/srv/a also has norca-1.log, norca.log.old, which are",
			files: []string{"/srv/a/norca.log", "/srv/a/norca.log.old", "/srv/a/norca-1.log/x"}},
		"the name of a log in another place": {text: "log_file = \"/srv/a/norca.log\"\n", dir: "/var/lib/norca", want: "/var/lib/norca also has norca.log, which is", files: []string{"/var/lib/norca/norca.log"}},
		"a log by another way": {text: "log_file = \"/l/norca.log\"\n", dir: "/var/lib/norca", files: []string{"/var/lib/norca/logs/norca.log", "/var/lib/norca/logs/norca-1.log"},
			links: map[string]string{"/l": "/var/lib/norca/logs"}},
		"nobody asked":             {text: "tls { ca_file = \"/srv/v/ca.pem\" }\n", dir: "/srv/w", want: "nobody asked the machine what is in /srv/w", files: []string{"/srv/w/x"}},
		"beside a file further in": {text: "tls { ca_file = \"/var/lib/norca/v/ca.pem\" }\n", dir: "/var/lib/norca", want: "/var/lib/norca also has v/x, which is", files: []string{"/var/lib/norca/v/x", "/var/lib/norca/v/ca.pem"}},
		"a link of the system":     {text: "log_file = \"/var/log/norca.log\"\n", dir: "/var/log", want: "/var/log leads to /data/log by a link, and /var/log is a directory of the system", links: map[string]string{"/var/log": "/data/log"}},
		"a volume that is a link":  {text: "client {\n enabled = true\n host_volume \"a\" { path = \"/var/lib/norca/v\" }\n}\n", dir: "/var/lib/norca", want: "/var/lib/norca has the host volume /var/lib/norca/v", links: map[string]string{"/var/lib/norca/v": "/mnt/v"}},
		"the data by another way":  {text: "tls {\n ca_file = \"/y/ca.pem\"\n cert_file = \"/var/lib/norca/our.crt\"\n}\n", dir: "/y", files: []string{"/var/lib/norca/our.crt", "/var/lib/norca/server/x", "/var/lib/norca/ca.pem"}, links: map[string]string{"/y": "/var/lib/norca"}},
		"a link in a link": {text: "tls { ca_file = \"/etc/norca.d/pki/ca.pem\" }\n", dir: "/etc/norca.d", files: []string{"/srv/conf/norca.hcl", "/srv/pki/ca.pem"},
			links: map[string]string{"/etc/norca.d": "/srv/conf", "/srv/conf/pki": "/srv/pki"}},
		"Windows": {text: "tls { ca_file = \"d:/DATA/tls/our.crt\" }\n", dir: `D:\data`, change: onWindows, files: []string{"/D:/data/tls/our.crt", "/D:/data/deployer/x", "/D:/data/Server/x"}},
		"Windows with others": {text: "tls { ca_file = \"d:/DATA/tls/our.crt\" }\n", dir: `D:\data`, want: `D:\data also has tls/x, which is`, change: onWindows,
			files: []string{"/D:/data/tls/our.crt", "/D:/data/tls/x"}},
	} {
		t.Run(name, func(t *testing.T) {
			n := aNode("n1", RoleClient, "10.0.0.21", tt.text)
			if tt.change != nil {
				tt.change(&n)
			}
			h := &fakeNode{files: map[string]string{}, links: tt.links}
			for _, f := range tt.files {
				h.files[f] = ""
			}
			n.has(t, h)
			if got := n.dirs.notOwn(tt.dir); tt.want == "" && got != "" || !strings.HasPrefix(got, tt.want) {
				t.Errorf("got %q", got)
			}
		})
	}
}

// onWindows makes a node one with Windows and its data in D:\data.
func onWindows(n *Node) {
	n.setData(`D:\\data`)
	n.Platform, n.Service.dir, n.Service.Program = "windows", `C:\Windows\System32`, `D:\tools\norca.exe`
	n.Config[0].Path = `D:\conf\norca.hcl`
}

// The common directory of the other nodes can be one of theirs alone, and on this node one of others.
func TestMap_CommonDirectoryOfOthers(t *testing.T) {
	uses := func(dir, role string) string {
		return "log_rotate_bytes = 104857600\nlog_rotate_max_files = 10\nlog_file = \"" + dir + "/logs/norca.log\"\n" +
			"tls {\n http = true\n rpc = true\n ca_file = \"" + dir + "/certs/ca.pem\"\n cert_file = \"" + dir + "/certs/" + role + ".pem\"\n key_file = \"" + dir + "/certs/" + role + "-key.pem\"\n verify_server_hostname = true\n}\n"
	}
	client := func(name, address, dir string) Node {
		return aNode(name, RoleClient, address, "client { enabled = true }\n"+uses(dir, "client"))
	}
	s, c1 := aNode("s1", RoleServer, "10.0.0.11", aServer+uses("/data", "server")), client("c1", "10.0.0.21", "/data")
	s.setData("/data")
	c1.setData("/data")
	shared := &fakeNode{files: map[string]string{"/data/certs/company.key": "", "/data/logs/web.log": ""}}
	c2, c3 := client("c2", "10.0.0.22", "/data"), client("c3", "10.0.0.23", "/srv/x") // c3 was not asked what is in /data
	c2.has(t, shared)
	c3.has(t, &fakeNode{files: map[string]string{"/srv/x/certs/company.key": "", "/srv/x/logs/web.log": ""}})
	p, rest := mapNodes(t, s, c1, c2, c3)
	p.SetDefaults()
	for i, want := range [][2]string{{"/data/certs", "/data/logs"}, {"/etc/norca.d/tls", "/var/log/norca"}, {"/etc/norca.d/tls", "/var/log/norca"}} {
		if got := p.PathsOf(&p.Inventory.Clients[i]); got.TLSDir != want[0] || got.LogDir != want[1] {
			t.Errorf("%s: %+v", p.Inventory.Clients[i].Hostname, got)
		}
	}
	sameLines(t, restOf(rest), []string{"c2 tls_dir = /data/certs > /etc/norca.d/tls", "c2 log_dir = /data/logs > /var/log/norca",
		"c3 tls_dir = /srv/x/certs > /etc/norca.d/tls", "c3 log_dir = /srv/x/logs > /var/log/norca"})
}

// A node that needs no directory of a kind gets none of its own, and one whose configuration does not
// name it is not asked about that of the others.
func TestMap_CommonDirectoryWithoutAWish(t *testing.T) {
	const logs = "log_rotate_bytes = 104857600\nlog_rotate_max_files = 10\nlog_file = \"/srv/l/norca.log\"\n"
	const cni = "client {\n enabled = true\n cni_path = \"/srv/cni\"\n}\n"
	p, _ := mapNodes(t, aNode("s1", RoleServer, "10.0.0.11", aServer), aNode("c1", RoleClient, "10.0.0.21", logs+cni), aNode("c2", RoleClient, "10.0.0.22", logs+cni))
	if want := (config.PathConfig{LogDir: "/var/log/norca"}); p.Paths.Linux.LogDir != "/srv/l" || p.Paths.Linux.CNIBinDir != "/srv/cni" || p.Inventory.Masters[0].PathOverrides == nil || *p.Inventory.Masters[0].PathOverrides != want {
		t.Errorf("%+v, %+v", p.Paths.Linux, p.Inventory.Masters[0].PathOverrides)
	}

	// The default is no matter for a node that has the common one.
	n := aNode("c3", RoleClient, "10.0.0.23", logs+clientTLS)
	n.has(t, &fakeNode{links: map[string]string{"/etc/norca.d/tls": "/etc/ssl/certs"}})
	for common, bad := range map[string]bool{"/srv/l": false, "/srv/other": true, "/etc/norca.d/tls": true} {
		if err := (&nodePlan{Node: &n}).fit(dirRules[1], common, "/etc/norca.d/tls"); (err != nil) != bad {
			t.Errorf("%s: %v", common, err)
		}
	}
}

// The default of the deployer can be a link to a directory of others. The plan has no other one then.
func TestMap_DefaultDirectoryIsALink(t *testing.T) {
	c := &Cluster{Region: "eu", Nodes: []Node{aNode("s1", RoleServer, "10.0.0.11", aServer+serverTLS), aNode("c1", RoleClient, "10.0.0.21", clientTLS), aNode("c2", RoleClient, "10.0.0.22", clientTLS)}}
	c.Nodes[1].has(t, &fakeNode{links: map[string]string{"/etc/norca.d/tls": "/etc/ssl/certs"}})
	c.Nodes[2].has(t, &fakeNode{files: map[string]string{"/data/log/norca/norca.log": ""}, links: map[string]string{"/var/log": "/data/log"}})
	p, _, err := Map(asked(t, c))
	if err != nil {
		t.Fatal(err)
	}
	if want := "/etc/norca.d/tls leads to /etc/ssl/certs by a link, and /etc/ssl/certs is a directory of the system"; !strings.Contains(c.Nodes[1].Error, want) || c.Nodes[2].Error != "" {
		t.Errorf("%q, %q", c.Nodes[1].Error, c.Nodes[2].Error)
	}
	if len(p.Inventory.Clients) != 1 || p.Inventory.Clients[0].Hostname != "c2" {
		t.Errorf("%+v", p.Inventory.Clients)
	}
}
