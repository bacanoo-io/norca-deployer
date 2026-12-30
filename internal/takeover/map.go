// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/bacanoo-io/norca-deployer/internal/engine"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The places of a key of the agent in the plan.
type scope int

const (
	// ofCluster is a key of the plan itself: all nodes have the same value.
	ofCluster scope = iota
	// ofNode is a key of an entry of the inventory.
	ofNode
)

// mapping is a key of the agent with its key in the plan. The keys inside of a block
// have the same names in both, unless they are in the table too. A block with a label
// becomes an entry of a list, with the label as its name.
type mapping struct {
	Agent, Plan string
	Scope       scope
}

// mappings is the way back from GenerateNorcaConfig, but for what needs more than
// another name: see nodePlan.
var mappings = []mapping{
	{"region", "metadata.region", ofCluster},
	{"name", "hostname", ofNode},
	{"datacenter", "datacenter", ofNode},
	{"log_level", "server_settings.log_level", ofNode},
	{"ports", "network.ports", ofCluster},
	{"tls.verify_server_hostname", "security.verify_server_hostname", ofCluster},
	{"tls.verify_https_client", "security.verify_https_client", ofCluster},
	{"acl.enabled", "security.acl.enabled", ofCluster},
	{"consul", "consul", ofCluster},
	{"autopilot", "autopilot", ofCluster},

	{"server.role", "server_settings.role", ofNode},
	{"server.raft_multiplier", "server_settings.raft_multiplier", ofNode},
	{"server.worker_shutdown_timeout", "server_settings.worker_shutdown_timeout", ofNode},
	{"server.encrypt", "security.gossip_encryption_key", ofCluster},
	{"server.backup", "backup", ofCluster},
	{"server.backup.destination", "backup.destinations", ofCluster},
	{"server.metrics_store", "metrics_store", ofCluster},
	{"server.bus", "bus", ofCluster},
	{"server.bus.leafnodes.enabled", "bus.leafnodes", ofCluster},
	{"server.mtls", "mtls", ofCluster},
	{"server.keyring.seal", "keyring", ofCluster},
	{"server.admission.webhook", "admission.webhooks", ofCluster},
	{"server.autoscaler", "autoscaler", ofCluster},
	{"server.autoscaler.apm", "autoscaler.apms", ofCluster},
	{"server.autoscaler.strategy", "autoscaler.strategies", ofCluster},
	{"server.autoscaler.node_scaling.pool", "autoscaler.node_scaling.pools", ofCluster},
	{"server.rebalancer", "rebalancer", ofCluster},
	{"server.native_service_discovery", "native_service_discovery", ofCluster},
	{"server.rigger", "rigger.server", ofCluster},
	{"server.secrets", "secrets.server", ofCluster},

	{"client.network_interface", "client_settings.network_interface", ofNode},
	{"client.gc_disk_usage_threshold", "client_settings.gc_disk_usage_threshold", ofNode},
	{"client.max_kill_timeout", "client_settings.max_kill_timeout", ofNode},
	{"client.node_class", "client_settings.node_class", ofNode},
	{"client.node_pool", "client_settings.node_pool", ofNode},
	{"client.meta", "client_settings.meta", ofNode},
	{"client.host_network", "client_settings.host_networks", ofNode},
	{"client.host_volume", "client_settings.custom_host_volumes", ofNode},
	{"client.reserved", "client_settings.reserved", ofNode},
	{"client.drain_on_shutdown", "client_settings.drain_on_shutdown", ofNode},
	{"client.native_service_discovery", "client_settings.native_service_discovery", ofNode},
	{"client.usage", "client_settings.usage", ofNode},
	{"client.bus", "client_settings.bus", ofNode},
	{"client.dns", "client_settings.dns", ofNode},
	{"client.alloc_migrate.mode", "client_settings.alloc_migrate.mode", ofNode},
	{"client.alloc_migrate.port", "network.ports.alloc_migrate", ofCluster},
	{"client.min_dynamic_port", "network.dynamic_ports.min", ofCluster},
	{"client.max_dynamic_port", "network.dynamic_ports.max", ofCluster},
}

// pluginOptions are the keys in the config of a plugin block, whose types only the
// plugin knows.
var pluginOptions = map[string]string{
	"docker": "client_settings.driver_options.docker", "exec": "client_settings.driver_options.exec",
	"java": "client_settings.driver_options.java", "qemu": "client_settings.driver_options.qemu",
}

// agentDrivers are the drivers that an agent has by itself, without raw_exec, which has
// a key of its own in the plan.
var agentDrivers = []string{"docker", "exec", "exec2", "java", "qemu"}

// Map makes a plan of a cluster: what all nodes have together, what most of them have
// as defaults, and the rest at each node. It fills in no default of a plan that would
// change a node, but writes what the node has.
//
// The second result are the keys that an apply of the plan would remove, change or add
// at a node, and those that are only in an extra. They come from a comparison: Map
// writes the configuration of each node from the plan and compares it with that of
// today.
//
// A machine that was not read or that node scaling made is not in the plan. A node with a
// value that the deployer cannot write gets an Error and is not in the plan either.
//
// The gossip key and the logins of the backup stores are the only secrets in the plan. The
// deployer has no way to keep the others there in secret, so they are in the rest alone. Both
// have them in clear. A ca_file of a store is that of the servers, which Write puts there.
func Map(c *Cluster) (*config.DeploymentPlan, []Rest, error) {
	for {
		m := &mapper{cluster: c}
		p, rest, err := m.make()
		if err != nil || !m.failed {
			return p, rest, err
		}
		// Without that node the others can have something else together.
	}
}

// make is Map for the nodes without an Error. failed says that there is one more with an
// Error now, and that there is no plan yet.
func (m *mapper) make() (*config.DeploymentPlan, []Rest, error) {
	c := m.cluster
	stores := c.planStores()
	var errs []string
	for i := range c.Nodes {
		n := &c.Nodes[i]
		if n.Error != "" && n.Role == RoleServer {
			errs = append(errs, n.Name+": "+n.Error)
		}
		if n.Error != "" || n.Scaled {
			continue
		}
		tree, err := ParseAgentConfig(n.Config)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", n.Name, err)
		}
		if n.dirs == nil {
			n.dirs = &ownDirs{windows: n.Platform == "windows"} // nobody asked
		}
		m.nodes = append(m.nodes, &nodePlan{Node: n, tree: withoutSecrets(tree), leaves: leavesOf(tree), planStores: stores, inExtra: map[string]bool{}, homeless: map[*yaml.Node]bool{}})
	}
	if !slices.ContainsFunc(m.nodes, func(n *nodePlan) bool { return n.Role == RoleServer }) {
		return nil, nil, errors.New(strings.Join(append([]string{"no server was read, and a plan needs one"}, errs...), "\n"))
	}

	if err := m.sameTLS(); err != nil {
		return nil, nil, err
	}

	// A key without a place takes its whole block into the extra of the node, because
	// the agent refuses a file that has the block twice. The next plan is without
	// these blocks, and can so be without that of another node too: it is made again
	// until there is no new one. The last one shows whether the block of the other nodes
	// is in the place of one.
	var made [][]leaf
	for again := true; again; {
		again = false
		var err error
		if made, err = m.render(m.plan()); err != nil || m.failed {
			return nil, nil, err
		}
		for i, n := range m.nodes {
			had := maps.Clone(n.inExtra)
			for _, l := range n.missing(made[i]) {
				if l.canBeExtra() && !had[l.unit] {
					n.inExtra[l.unit], n.homeless[l.node], again = true, true, true
				}
			}
		}
	}
	for i, n := range m.nodes {
		n.settle(made[i])
	}

	p := m.plan()
	commonClients(p)
	made, err := m.render(p)
	if err != nil || m.failed {
		return nil, nil, err
	}
	var rest []Rest
	for i, n := range m.nodes {
		rest = append(rest, n.rest(p, made[i])...)
	}
	return p, append(rest, m.certificates(p)...), nil
}

// sameTLS refuses a cluster in which TLS is on for a part. A plan has it for all or for none, and
// an apply restarts one node after the other: a server that wants TLS closes the connections of
// the nodes that do not have it yet.
func (m *mapper) sameTLS() error {
	states := []string{"on", "off", "only on for RPC (tls.rpc)", "only on for HTTP (tls.http)"}
	nodes := map[string][]string{}
	for _, n := range m.nodes {
		state := states[0]
		switch rpc, http := n.value("tls", "rpc") == "true", n.value("tls", "http") == "true"; {
		case !rpc && !http:
			state = states[1]
		case !http:
			state = states[2]
		case !rpc:
			state = states[3]
		}
		nodes[state] = append(nodes[state], n.Name)
	}
	if len(nodes) == 1 && (nodes[states[0]] != nil || nodes[states[1]] != nil) {
		return nil
	}
	var parts []string
	for _, state := range states {
		if names := nodes[state]; len(names) > 0 {
			parts = append(parts, state+" ("+someNodes(names)+")")
		}
	}
	return &RefusedError{[]string{"TLS is not the same for all: " + strings.Join(parts, ", ") + ". A plan has it for all nodes or for none, and an apply cannot turn it on one node after the other. " +
		"Turn on `tls.rpc` and `tls.http` on all nodes by hand first, with `tls.rpc_upgrade_mode` until the last one has them, or turn both off on all"}}
}

type mapper struct {
	cluster *Cluster
	nodes   []*nodePlan
	failed  bool
}

// nodePlan is a node on the way into the plan.
type nodePlan struct {
	*Node

	// tree is the configuration without its secrets, and leaves has them too.
	tree   *yaml.Node
	leaves []leaf
	// inExtra are the blocks (leaf.unit) that go into extra as they are, and homeless
	// the values without a place that are the reason. The text of extra is written when
	// it is settled which blocks these are.
	inExtra  map[string]bool
	homeless map[*yaml.Node]bool
	settled  bool

	// planStores are those of all servers.
	planStores map[string]*planStore

	// own is the plan that the node would have alone, and entry its place in the
	// inventory.
	own   *config.DeploymentPlan
	entry *config.NodeConfig
	paths config.PathConfig
	// shared are the directories of the node that are not in paths, by their key: they are
	// not known as those of Norca alone.
	shared map[string]string
	index  int // of the entry in its list
	// drivers are those that the node runs, but for raw_exec.
	drivers []string
	// driversKnown says that these are all of them. Without a list in its configuration
	// a client runs each one that it finds, and only the cluster knows which these are.
	driversKnown bool
}

// value is the text of a key, "" without it.
func (n *nodePlan) value(path ...string) string { return valueOf(n.tree, path...) }

func valueOf(tree *yaml.Node, path ...string) string {
	for _, p := range path {
		tree = child(tree, p)
	}
	if tree == nil {
		return ""
	}
	return tree.Value
}

func (n *nodePlan) isClient() bool {
	return n.Role == RoleClient || n.value("client", "enabled") == "true"
}

// fill maps the configuration of a node.
func (n *nodePlan) fill(c *Cluster) {
	n.own = &config.DeploymentPlan{}
	n.entry = &config.NodeConfig{Host: n.Address, Platform: n.Platform, Arch: n.Facts.Arch, Connection: c.Connection}
	n.paths, n.shared = config.PathConfig{}, map[string]string{}
	if n.ClusterAddress != n.Address {
		n.entry.ClusterAddress = n.ClusterAddress
	}
	if n.isClient() {
		n.entry.ClientSettings = &config.ClientSettings{}
	}
	if n.Role == RoleServer {
		n.entry.ServerSettings = &config.ServerSettings{LogLevel: "INFO"}
	}
	n.block("", n.tree, reflect.Value{})
	n.stores()
	if b := n.own.Backup; b != nil && len(b.Destinations) == 1 {
		b.Destination, b.Destinations = b.Destinations[0], nil // as most plans have it
	}

	n.entry.Datacenter = cmp.Or(n.entry.Datacenter, "dc1") // the default of the agent
	n.entry.Hostname = n.Name
	if s := n.entry.ServerSettings; s != nil && n.Role != RoleServer && strings.EqualFold(s.LogLevel, "INFO") {
		n.entry.ServerSettings = nil // what a client has anyway
	}
	if s := n.entry.ServerSettings; s != nil && n.Role == RoleServer {
		s.Extra = n.extraOf("server")
	}
	n.network()
	n.security()
	n.directories()
	n.client()

	n.own.Tuning.FileDescriptorLimit = max(0, n.Service.FileLimit)
	if n.Version != "" {
		n.own.Release.Version = "v" + strings.TrimPrefix(n.Version, "v")
	}
	if con := n.own.Consul; con != nil && con.Address == "" && con.AutoAdvertise != nil && !*con.AutoAdvertise {
		n.own.Consul = nil // as the file of a plan without the section
	}
}

// block maps the keys of a block. target is the struct of the plan for it, or none when
// only some of its keys are in the table.
func (n *nodePlan) block(path string, b *yaml.Node, target reflect.Value) {
	if path == "server" && n.Role != RoleServer || path == "client" && !n.isClient() {
		return // the agent does not read it
	}
	for i := 0; i < len(b.Content); i += 2 {
		p := strings.TrimPrefix(path+"."+b.Content[i].Value, ".")
		if n.inExtra[p] || slices.Contains(ofOperator, p) {
			continue
		}
		field := reflect.Value{}
		if at := slices.IndexFunc(mappings, func(m mapping) bool { return m.Agent == p }); at >= 0 {
			field = n.field(mappings[at])
		} else if target.IsValid() {
			field = fieldNamed(target, b.Content[i].Value)
		}
		v := b.Content[i+1]
		if v.Kind == yaml.MappingNode && field.Kind() == reflect.Bool {
			field = reflect.Value{} // a block of the agent with one key, which the plan has alone
		}
		if field.IsValid() {
			n.set(p, field, v)
		} else if v.Kind == yaml.MappingNode {
			n.block(p, v, field)
		}
	}
}

func (n *nodePlan) field(m mapping) reflect.Value {
	if m.Scope == ofNode {
		return fieldAt(reflect.ValueOf(n.entry).Elem(), m.Plan)
	}
	return fieldAt(reflect.ValueOf(n.own).Elem(), m.Plan)
}

// set gives a field of the plan a value of the agent. One that does not fit is left out:
// the comparison at the end finds it.
func (n *nodePlan) set(path string, field reflect.Value, v *yaml.Node) {
	if field.Kind() == reflect.Pointer {
		if field.IsNil() {
			field.Set(reflect.New(field.Type().Elem()))
		}
		n.set(path, field.Elem(), v)
		// A block without a key that the plan has is none, but for the two that do
		// something by themselves.
		if e := field.Elem(); e.Kind() == reflect.Struct && e.IsZero() && path != "client.drain_on_shutdown" && path != "consul" {
			field.SetZero()
		}
		return
	}
	labeled := agentKeyAt(path) != nil && agentKeyAt(path).kind == "labeled"
	switch field.Kind() {
	case reflect.Struct:
		if !labeled {
			v = unlisted(v)
		}
		switch {
		case v.Kind != yaml.MappingNode:
		case labeled && len(v.Content) > 0:
			// The plan has one of them, the agent can have more.
			n.labeled(path, field, v.Content[0].Value, v.Content[1])
		case !labeled:
			n.block(path, v, field)
		}
	case reflect.Slice:
		switch {
		case labeled:
			for i := 0; i < len(v.Content); i += 2 {
				if n.inExtra[path+"."+v.Content[i].Value] {
					continue
				}
				one := reflect.New(field.Type().Elem()).Elem()
				n.labeled(path, one, v.Content[i].Value, v.Content[i+1])
				field.Set(reflect.Append(field, one))
			}
		case v.Kind == yaml.SequenceNode:
			list := reflect.MakeSlice(field.Type(), 0, len(v.Content))
			for _, e := range v.Content {
				if e.Kind == yaml.ScalarNode {
					list = reflect.Append(list, reflect.ValueOf(e.Value))
				}
			}
			field.Set(list)
		}
	case reflect.Map:
		texts := map[string]string{}
		for i := 0; i+1 < len(v.Content) && v.Kind == yaml.MappingNode; i += 2 {
			if v.Content[i+1].Kind == yaml.ScalarNode {
				texts[v.Content[i].Value] = v.Content[i+1].Value
			}
		}
		if len(texts) > 0 {
			field.Set(reflect.ValueOf(texts))
		}
	case reflect.String:
		field.SetString(v.Value)
	case reflect.Bool:
		field.SetBool(v.Value == "true")
	case reflect.Int:
		if i, err := strconv.Atoi(v.Value); err == nil {
			field.SetInt(int64(i))
		}
	case reflect.Float64:
		if f, err := strconv.ParseFloat(v.Value, 64); err == nil {
			field.SetFloat(f)
		}
	}
}

func (n *nodePlan) labeled(path string, one reflect.Value, label string, b *yaml.Node) {
	name := fieldNamed(one, "name")
	if !name.IsValid() {
		name = fieldNamed(one, "seal") // of the keyring
	}
	name.SetString(label)
	n.block(path, b, one)
}

// network is what a node listens on. A plan without bind_address has the node listen on
// its address in the cluster, and an agent without bind_addr on all.
func (n *nodePlan) network() {
	bind := n.value("bind_addr")
	switch {
	case bind == n.ClusterAddress:
		bind = ""
	case bind == "" && n.value("addresses", "rpc") == "" && n.value("addresses", "serf") == "":
		bind = "0.0.0.0"
	}
	n.own.Network.BindAddress = bind
	ports := &n.own.Network.Ports
	for port, value := range map[*int]int{&ports.HTTP: 4646, &ports.RPC: 4647, &ports.Serf: 4648,
		&ports.Bus: config.DefaultBusPort, &ports.BusCluster: config.DefaultBusClusterPort} {
		if *port == 0 {
			*port = value
		}
	}
	if d := n.own.Network.DynamicPorts; d != nil {
		if d.Min == 0 {
			d.Min = config.DefaultDynamicPortMin
		}
		if d.Max == 0 {
			d.Max = config.DefaultDynamicPortMax
		}
	}
}

// security is TLS, which a plan has for all or for none (sameTLS). An agent without the check of
// the names must not get it by the way: its certificates may not have them.
func (n *nodePlan) security() {
	s := &n.own.Security
	s.TLSEnabled = n.value("tls", "rpc") == "true"
	if s.TLSEnabled && s.VerifyServerHostname == nil {
		s.VerifyServerHostname = new(bool)
	}
	s.GossipEncryptionKey = cmp.Or(n.GossipKey, s.GossipEncryptionKey)
	if s.ACL != nil && !s.ACL.Enabled {
		s.ACL = nil
	}
}

// directories finds the directories of a node. One that stays empty is not known, or not known
// as one of Norca alone. That of the applications waits for nativeVolumes.
func (n *nodePlan) directories() {
	p := &n.paths
	*p = agentDirs(n.Node, n.tree)
	p.AppsDir = ""
	n.own.Tuning.SetupLogrotate = p.LogDir != ""
	if !n.own.Security.TLSEnabled {
		p.TLSDir = ""
	}
	if !n.isClient() {
		p.CNIBinDir, p.CNIConfigDir = "", ""
	}
	for _, rule := range dirRules {
		if dir := rule.of(p); *dir != "" && n.refused(rule, *dir) != "" {
			n.shared[rule.key], *dir = *dir, ""
		}
	}
}

// dirRule is a directory of the plan that can be another one than on the node.
type dirRule struct {
	key string
	of  func(p *config.PathConfig) *string
	// usual are the places where many programs have theirs. An apply gives such a directory mode
	// 0755, which it has anyway. Without them it is closed for all others.
	usual []string
}

var dirRules = []dirRule{
	{"config_dir", func(p *config.PathConfig) *string { return &p.ConfigDir }, nil},
	{"tls_dir", func(p *config.PathConfig) *string { return &p.TLSDir }, nil},
	{"log_dir", func(p *config.PathConfig) *string { return &p.LogDir }, nil},
	{"bin_dir", func(p *config.PathConfig) *string { return &p.BinDir }, programDirs},
	{"cni_bin_dir", func(p *config.PathConfig) *string { return &p.CNIBinDir }, cniDirs},
	{"cni_config_dir", func(p *config.PathConfig) *string { return &p.CNIConfigDir }, cniConfigDirs},
}

// refused says why the plan cannot have a directory for the node, "" if it can.
func (n *nodePlan) refused(rule dirRule, dir string) string {
	if rule.usual != nil && (n.Platform == "windows" || slices.Contains(rule.usual, path.Clean(n.dirs.realOf(dir)))) {
		return ""
	}
	return n.dirs.notOwn(dir)
}

// programDirs are the usual directories of programs, which all may read.
var programDirs = []string{"/usr/local/bin", "/usr/local/sbin", "/usr/bin", "/usr/sbin", "/bin", "/sbin", "/opt/bin"}

// cniDirs and cniConfigDirs are those that the programs with CNI share.
var (
	cniDirs       = []string{"/opt/cni/bin", "/usr/lib/cni", "/usr/libexec/cni", "/usr/local/lib/cni"}
	cniConfigDirs = []string{"/opt/cni/config", "/opt/cni/net.d", "/etc/cni", "/etc/cni/net.d"}
)

// isIn says that a path of a node is a directory or in it.
func isIn(p, dir string) bool {
	if isWindowsPath(p) {
		p, dir = strings.ToLower(strings.ReplaceAll(p, `\`, "/")), strings.ToLower(strings.ReplaceAll(dir, `\`, "/"))
	}
	p, dir = path.Clean(p), strings.TrimSuffix(path.Clean(dir), "/")
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// moved says that a file of the agent goes to another directory with its name. The rest names
// the directory.
func (n *nodePlan) moved(old, now string) bool {
	old = n.full(old)
	for _, dir := range n.shared {
		if old == dir || dirOf(old) == dir && old[len(dir):] == now[min(len(now), len(dirOf(now))):] {
			return true
		}
	}
	return false
}

// full is a path of the agent with the directory that its service runs in.
func (n *nodePlan) full(p string) string { return fullPath(n.Service.dir, p) }

// client is the drivers of a client and what the deployer writes for them, and the
// volumes that it has a key for.
func (n *nodePlan) client() {
	cs := n.entry.ClientSettings
	if cs == nil {
		return
	}
	cs.Extra = n.extraOf("client")
	if n.Role == RoleServer {
		cs.DrainOnShutdown = nil // the deployer refuses it, and an extra keeps it
	}
	options := func(names ...string) []string {
		var res []string
		for _, name := range names {
			for d := range strings.SplitSeq(n.value("client", "options", name), ",") {
				if d = strings.TrimSpace(d); d != "" && !slices.Contains(res, d) {
					res = append(res, d)
				}
			}
		}
		return res
	}
	plugins := child(n.tree, "plugin")
	raw := child(child(plugins, "raw_exec"), "config")
	enabled := isTrue(child(raw, "enabled"))
	cs.Drivers = options("driver.allowlist", "driver.whitelist")
	if len(cs.Drivers) > 0 {
		enabled = enabled && slices.Contains(cs.Drivers, "raw_exec")
		if last := len(cs.Drivers) - 1; enabled && last > 0 && cs.Drivers[last] == "raw_exec" {
			cs.Drivers = cs.Drivers[:last] // the deployer adds it there
		}
		n.driversKnown = true
	} else {
		cs.Drivers = slices.Clone(agentDrivers)
		for _, d := range n.Drivers {
			if d != "raw_exec" && !slices.Contains(cs.Drivers, d) {
				cs.Drivers = append(cs.Drivers, d)
			}
		}
		if n.driversKnown = n.Drivers != nil; plugins != nil && !n.driversKnown {
			for i := 0; i < len(plugins.Content); i += 2 {
				if name := plugins.Content[i].Value; name != "raw_exec" && !slices.Contains(cs.Drivers, name) {
					cs.Drivers = append(cs.Drivers, name)
				}
			}
		}
	}
	denied := options("driver.denylist", "driver.blacklist")
	cs.Drivers = slices.DeleteFunc(cs.Drivers, func(d string) bool { return slices.Contains(denied, d) })
	cs.EnableRawExec = enabled && !slices.Contains(denied, "raw_exec")
	n.drivers = cs.Drivers
	if devices := child(raw, "allowed_devices"); cs.EnableRawExec && devices != nil {
		n.set("plugin.raw_exec.config.allowed_devices", reflect.ValueOf(&cs.RawExecAllowedDevices).Elem(), devices)
	}
	for _, driver := range slices.Sorted(maps.Keys(pluginOptions)) {
		if b := child(child(plugins, driver), "config"); b != nil && len(b.Content) > 0 && slices.Contains(cs.Drivers, driver) {
			n.set("plugin."+driver+".config", fieldAt(reflect.ValueOf(n.entry).Elem(), pluginOptions[driver]), b)
		}
	}
	if n.value("client", "options", "user.checked_drivers") == "exec,java,qemu" && slices.Contains(cs.Drivers, "exec2") {
		yes := true
		fieldAt(reflect.ValueOf(n.entry).Elem(), "client_settings.driver_options.exec2.allow_root").Set(reflect.ValueOf(&yes))
	}
	if o := cs.DriverOptions; o != nil && *o == (config.DriverOptions{}) {
		cs.DriverOptions = nil
	}
	n.nativeVolumes(cs)
}

// nativeVolumes finds the volumes of native_app_volumes: four directories of one.
func (n *nodePlan) nativeVolumes(cs *config.ClientSettings) {
	dir, found := nativeApps(cs.CustomHostVolumes)
	if dir == "" || n.dirs.notOwn(dir) != "" {
		return // purge_data deletes the directory of the applications, and no other volume
	}
	cs.NativeAppVolumes = &config.NativeAppVolumes{EnableDefaults: true}
	cs.CustomHostVolumes = slices.DeleteFunc(cs.CustomHostVolumes, func(v config.HostVolumeConfig) bool { return found[v.Name] })
	n.paths.AppsDir = dir
}

// clusterKey is a key that the plan has once, with the nodes that have a value for it.
type clusterKey struct {
	plan string
	of   func(n *nodePlan) bool
}

// byServers are the keys that protect the cluster, and its version. The servers decide
// about them, however many clients say something else. If the servers have two values, it
// is the one that is better than the others.
var byServers = map[string]func(a, b reflect.Value) bool{
	"security.acl.enabled":            stricter,
	"security.verify_server_hostname": stricter, "security.verify_https_client": stricter,
	"release.version": func(a, b reflect.Value) bool { return engine.NewerRelease(a.String(), b.String()) },
}

func stricter(a, b reflect.Value) bool { return isOn(a) && !isOn(b) }

// isOn says that a switch of the plan is there and true.
func isOn(v reflect.Value) bool {
	if v.IsValid() && v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	return v.IsValid() && v.Bool()
}

var clusterKeys = func() []clusterKey {
	all := func(*nodePlan) bool { return true }
	server := func(n *nodePlan) bool { return n.Role == RoleServer }
	// These come from no key of the agent alone.
	res := []clusterKey{
		{"network.bind_address", all}, {"security.tls_enabled", all}, {"tuning.setup_logrotate", all},
		{"tuning.file_descriptor_limit", func(n *nodePlan) bool { return n.Service.FileLimit > 0 }},
		{"release.version", func(n *nodePlan) bool { return n.Version != "" }},
	}
	above := "-"
	for _, e := range mappings {
		if e.Scope == ofNode || strings.HasPrefix(e.Agent, above+".") {
			continue // a key inside of the one before goes with it
		}
		above = e.Agent
		switch {
		case strings.HasPrefix(e.Agent, "server."), e.Agent == "autopilot":
			res = append(res, clusterKey{e.Plan, server})
		case strings.HasPrefix(e.Agent, "client."):
			res = append(res, clusterKey{e.Plan, (*nodePlan).isClient})
		default:
			res = append(res, clusterKey{e.Plan, all})
		}
	}
	return res
}()

// plan puts the nodes together. What the plan has once gets the value that most nodes
// have, of those that can have one.
func (m *mapper) plan() *config.DeploymentPlan {
	p := &config.DeploymentPlan{}
	for _, n := range m.nodes {
		n.fill(m.cluster)
	}
	vote(p, m.nodes)

	defaults := &config.DeploymentPlan{}
	defaults.SetDefaults()
	p.Version, p.Kind = defaults.Version, defaults.Kind
	p.Metadata.Name, p.Metadata.Region = m.cluster.Region, m.cluster.Region
	p.Network.AdvertiseMode = defaults.Network.AdvertiseMode
	if p.Tuning.FileDescriptorLimit == 0 {
		p.Tuning.FileDescriptorLimit = defaults.Tuning.FileDescriptorLimit
	}
	// Other plugins than those of the node would take their place.
	p.CNI = &config.CNIConfig{Install: new(bool), Version: most(m.nodes, func(n *nodePlan) string {
		if n.CNI == "unknown" {
			return ""
		}
		return n.CNI
	})}

	p.Metadata.Datacenter = most(m.nodes, func(n *nodePlan) string { return n.entry.Datacenter })
	m.commonPaths(p, defaults)
	m.storage(p)
	for _, n := range m.nodes {
		if n.entry.Datacenter == p.Metadata.Datacenter {
			n.entry.Datacenter = ""
		}
		list := &p.Inventory.Clients
		if n.Role == RoleServer {
			list = &p.Inventory.Masters
		}
		n.index = len(*list)
		*list = append(*list, *n.entry)
	}
	voters := 0
	for _, s := range p.Inventory.Masters {
		if r := s.ServerSettings.Role; r == "" || r == config.ServerRoleVoter {
			voters++
		}
	}
	for _, s := range p.Inventory.Masters {
		s.ServerSettings.BootstrapExpect = voters
	}
	p.Inventory.Bastions = slices.Clone(m.cluster.Bastions)
	return p
}

// most is the text that most nodes have, "" when none has one. Of two that as many
// have it is the first.
func most(nodes []*nodePlan, text func(n *nodePlan) string) string {
	texts := make([]string, len(nodes))
	for i, n := range nodes {
		texts[i] = text(n)
	}
	if i, _ := mostOf(texts); i >= 0 {
		return texts[i]
	}
	return ""
}

// mostOf is the place of the first of the texts that are there most often, and how often
// that is. An empty text does not count, and without another one the place is -1.
func mostOf(texts []string) (first, times int) {
	count := map[string]int{}
	for _, t := range texts {
		count[t]++
	}
	first = -1
	for i, t := range texts {
		if t != "" && count[t] > times {
			first, times = i, count[t]
		}
	}
	return first, times
}

// vote gives the keys that the plan has once the values that most nodes have, but for
// those of byServers. No value is one too. A key for which no node has a say stays as it
// is.
func vote(p *config.DeploymentPlan, nodes []*nodePlan) {
	for _, key := range clusterKeys {
		var texts []string
		var values []reflect.Value
		var servers []int
		for _, n := range nodes {
			if key.of(n) {
				v := valueAt(reflect.ValueOf(n.own).Elem(), key.plan)
				texts, values = append(texts, shownValue(v)), append(values, v)
				if n.Role == RoleServer {
					servers = append(servers, len(values)-1)
				}
			}
		}
		i, _ := mostOf(texts)
		if i < 0 {
			continue
		}
		if better := byServers[key.plan]; better != nil && len(servers) > 0 {
			i = servers[0]
			for _, j := range servers {
				if better(values[j], values[i]) {
					i = j
				}
			}
		}
		if v := values[i]; v.IsValid() && !v.IsZero() {
			fieldAt(reflect.ValueOf(p).Elem(), key.plan).Set(v)
		} else if v := valueAt(reflect.ValueOf(p).Elem(), key.plan); v.IsValid() {
			v.SetZero()
		}
	}
}

// shownValue is a value as a text that two equal ones have together.
func shownValue(v reflect.Value) string {
	if !v.IsValid() || v.Kind() == reflect.Pointer && v.IsNil() {
		return "{}"
	}
	data, err := yaml.Marshal(v.Interface())
	if err != nil {
		return err.Error()
	}
	return strings.TrimSpace(string(data))
}

// commonPaths gives each system of the cluster the directories that most of its nodes
// have, and the others to the nodes. A node without a directory of its own gets the common one
// only when that is one of Norca there too, and else the default of the deployer.
func (m *mapper) commonPaths(p, defaults *config.DeploymentPlan) {
	for _, windows := range []bool{false, true} {
		var some []*nodePlan
		for _, n := range m.nodes {
			if (n.Platform == "windows") == windows {
				some = append(some, n)
			}
		}
		if len(some) == 0 {
			continue
		}
		usual := *defaults.Paths.Linux
		if windows {
			usual = *defaults.Paths.Windows
		}
		common := usual
		all := reflect.ValueOf(&common).Elem()
		for i := range all.NumField() {
			if dir := most(some, func(n *nodePlan) string { return reflect.ValueOf(n.paths).Field(i).String() }); dir != "" {
				all.Field(i).SetString(dir)
			}
		}
		for _, n := range some {
			for _, rule := range dirRules {
				if err := n.fit(rule, *rule.of(&common), *rule.of(&usual)); err != nil {
					n.Error, m.failed = err.Error(), true
				}
			}
		}
		for i := range all.NumField() {
			for _, n := range some {
				if dir := reflect.ValueOf(n.paths).Field(i).String(); dir != "" && dir != all.Field(i).String() {
					if n.entry.PathOverrides == nil {
						n.entry.PathOverrides = &config.PathConfig{}
					}
					reflect.ValueOf(n.entry.PathOverrides).Elem().Field(i).SetString(dir)
				}
			}
		}
		if windows {
			p.Paths.Windows = &common
		} else {
			p.Paths.Linux = &common
		}
	}
}

// fit gives a node without a directory of its own the default of the deployer, when the common
// one is not one of Norca there.
func (n *nodePlan) fit(rule dirRule, common, usual string) error {
	dir := rule.of(&n.paths)
	if *dir != "" || rule.usual != nil && n.shared[rule.key] == "" {
		return nil
	}
	if common != usual && n.refused(rule, common) != "" {
		*dir = usual
	}
	// The plan has no other directory. Files of others that are in it stay there, and the report
	// names them. But a link can lead anywhere.
	if cmp.Or(*dir, common) == usual && rule.usual == nil && n.dirs.isLink(usual) {
		if why := n.dirs.notOwn(usual); why != "" {
			return fmt.Errorf("the plan needs %s as %s. But %s. An apply would close that directory for all others. "+
				"Make a directory for Norca alone in place of the link, and import the cluster again", usual, rule.key, why)
		}
	}
	return nil
}

// commonClients moves what most clients have into client_defaults. A value goes there
// only when no client is without one: such a client would get it. A true from there
// cannot be made false again, so that all clients must have it.
func commonClients(p *config.DeploymentPlan) {
	var all []*config.ClientSettings
	for _, list := range [][]config.NodeConfig{p.Inventory.Masters, p.Inventory.Clients} {
		for i := range list {
			if cs := list[i].ClientSettings; cs != nil {
				all = append(all, cs)
			}
		}
	}
	if len(all) < 2 {
		return
	}
	d := &config.ClientSettings{}
	into := reflect.ValueOf(d).Elem()
	for i := range into.NumField() {
		field := func(cs *config.ClientSettings) reflect.Value { return reflect.ValueOf(cs).Elem().Field(i) }
		switch name := into.Type().Field(i).Name; name {
		case "Meta":
			d.Meta = commonMeta(all)
			continue
		default:
			if slices.ContainsFunc(all, func(cs *config.ClientSettings) bool { return field(cs).IsZero() }) {
				continue
			}
			texts := make([]string, len(all))
			for j, cs := range all {
				texts[j] = shownValue(field(cs))
			}
			best, times := mostOf(texts)
			// The blocks of the options of the drivers are merged one by one.
			if times*2 <= len(all) || name == "DriverOptions" && times < len(all) {
				continue
			}
			value := texts[best]
			into.Field(i).Set(field(all[best]))
			for j, cs := range all {
				if texts[j] == value {
					field(cs).SetZero()
				}
			}
		}
	}
	if !reflect.ValueOf(d).Elem().IsZero() {
		p.ClientDefaults = d
	}
}

// commonMeta moves the pairs of meta that most clients have, if all have the key.
func commonMeta(all []*config.ClientSettings) map[string]string {
	res := map[string]string{}
	for _, key := range slices.Sorted(maps.Keys(all[0].Meta)) {
		var texts []string
		for _, cs := range all {
			if v, ok := cs.Meta[key]; ok {
				texts = append(texts, v)
			}
		}
		best, times := mostOf(texts)
		if len(texts) < len(all) || times*2 <= len(all) {
			continue
		}
		res[key] = texts[best]
		for i, cs := range all {
			if texts[i] == res[key] {
				delete(cs.Meta, key)
			}
		}
	}
	if len(res) == 0 {
		return nil
	}
	return res
}

// copyOf is a plan of its own with the same values.
func copyOf(p *config.DeploymentPlan) (*config.DeploymentPlan, error) {
	data, err := yaml.Marshal(p)
	if err != nil {
		return nil, err
	}
	res := &config.DeploymentPlan{}
	if err := yaml.Unmarshal(data, res); err != nil {
		return nil, fmt.Errorf("the plan of the cluster cannot be read again: %w", err)
	}
	return res, nil
}

// render gives the configuration that an apply of the plan writes for each node. If it
// cannot be read again, the node has an Error.
func (m *mapper) render(p *config.DeploymentPlan) ([][]leaf, error) {
	// The defaults go into a copy, as they do when the plan is loaded.
	loaded, err := copyOf(p)
	if err != nil {
		return nil, err
	}
	loaded.SetDefaults()
	res := make([][]leaf, len(m.nodes))
	for i, n := range m.nodes {
		if res[i], err = n.render(loaded, n.index); err != nil {
			n.Error, m.failed = err.Error(), true
		}
	}
	return res, nil
}

// render gives the configuration of the entry at a place of the inventory.
func (n *nodePlan) render(p *config.DeploymentPlan, index int) ([]leaf, error) {
	list := p.Inventory.Clients
	if n.Role == RoleServer {
		list = p.Inventory.Masters
	}
	entry := &list[index]
	text := engine.GenerateNorcaConfig(entry, p, storage.ResolveNodePaths(entry, p), n.Role == RoleServer,
		engine.GenOptions{GossipKey: p.Security.GossipEncryptionKey})
	tree, err := ParseAgentConfig([]ConfigFile{{Path: "the new configuration", Data: []byte(text)}})
	if err != nil {
		return nil, fmt.Errorf("a value of its configuration cannot be written by the deployer: %w", err)
	}
	return leavesOf(tree), nil
}

// fieldAt is the field of a struct of the plan by its path in a file. It makes the
// blocks on the way.
func fieldAt(v reflect.Value, path string) reflect.Value {
	for name := range strings.SplitSeq(path, ".") {
		if v.Kind() == reflect.Pointer {
			if v.IsNil() {
				v.Set(reflect.New(v.Type().Elem()))
			}
			v = v.Elem()
		}
		if v = fieldNamed(v, name); !v.IsValid() {
			return v
		}
	}
	return v
}

// valueAt is fieldAt for reading: it is not valid when a block on the way is not there.
func valueAt(v reflect.Value, path string) reflect.Value {
	for name := range strings.SplitSeq(path, ".") {
		if v.Kind() == reflect.Pointer {
			if v.IsNil() {
				return reflect.Value{}
			}
			v = v.Elem()
		}
		if v = fieldNamed(v, name); !v.IsValid() {
			return v
		}
	}
	return v
}

// fieldNamed is the field of a struct with a name in a file of a plan.
func fieldNamed(v reflect.Value, name string) reflect.Value {
	if v.Kind() != reflect.Struct {
		return reflect.Value{}
	}
	for i := range v.NumField() {
		f := v.Type().Field(i)
		if key, _, _ := strings.Cut(f.Tag.Get("yaml"), ","); key == name && f.IsExported() {
			return v.Field(i)
		}
	}
	return reflect.Value{}
}

// dirOf is the directory of a path of a node.
func dirOf(p string) string {
	sep := "/"
	if isWindowsPath(p) {
		sep = `/\`
	}
	i := strings.LastIndexAny(p, sep)
	switch {
	case i < 0:
		return ""
	case i == 0:
		return "/"
	}
	return p[:i]
}

// unlisted is the block that a file in JSON can have in a list.
func unlisted(n *yaml.Node) *yaml.Node {
	for n.Kind == yaml.SequenceNode && len(n.Content) == 1 && n.Content[0].Kind != yaml.ScalarNode {
		n = n.Content[0]
	}
	return n
}
