// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"cmp"
	"fmt"
	"net"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// Rest is a setting of a node that the plan does not have, or not in a key of its own.
type Rest struct {
	Node string
	// Key is the path of a key of the agent, with the labels of the blocks, or words
	// for something else of the node.
	Key string
	// Value is the value on the node. It can be a secret.
	Value string
	// File and Line say where it is, "" and 0 for what is in no file.
	File string
	Line int
	// Secret says that nobody may show Value.
	Secret bool
	// Place is the key of the plan where the operator can write a secret, "" without one.
	Place string
	// To is the directory of the plan that the node gets in place of Value, and Why the reason. It
	// is Value itself for one that stays, but that the operator has to know of.
	To, Why string
	// Kept is "extra" when the plan has it in an extra, and "" when an apply of the
	// plan removes it or puts another value in its place.
	Kept string
	// Added says that the node does not have the key and does something else without it,
	// and that an apply of the plan gives it Value: most other nodes have it, or the
	// deployer always writes it.
	Added bool
}

// String shows it without a secret.
func (r Rest) String() string {
	value := strconv.Quote(r.Value)
	if r.Secret {
		value = "a value that is not shown"
	}
	text := fmt.Sprintf("%s: %s = %s", r.Node, r.Key, value)
	switch {
	case r.Added:
		text += ", which the node does not have"
	case r.File != "":
		text += fmt.Sprintf(" in %s, line %d", r.File, r.Line)
	case r.To != "" && r.To != r.Value:
		text += ", which becomes " + r.To
	}
	if r.Kept != "" {
		text += ", kept in " + r.Kept
	}
	return text
}

const keptInExtra = "extra"

// leaf is a value of a configuration.
type leaf struct {
	// path is the path with the labels of the blocks, and agent the one without them.
	path, agent string
	// unit is the block of the server or the client that it is in: what an extra has
	// to have whole. It is "" outside of the two.
	unit string
	// key is what is known of it, nil for a key of a plugin or one that is new.
	key  *agentKey
	node *yaml.Node
}

// severalOf are the blocks that a file can have for each label alone.
var severalOf = []string{"client.host_volume", "client.host_network"}

// leavesOf are the values of a tree in their order.
func leavesOf(tree *yaml.Node) []leaf {
	var res []leaf
	var walk func(l leaf)
	walk = func(l leaf) {
		if l.key == nil {
			l.node = unlisted(l.node)
		}
		if l.node.Kind != yaml.MappingNode || len(l.node.Content) == 0 && l.path != "" {
			res = append(res, l)
			return
		}
		for i := 0; i < len(l.node.Content); i += 2 {
			name := l.node.Content[i].Value
			c := leaf{path: strings.TrimPrefix(l.path+"."+name, "."), agent: strings.TrimPrefix(l.agent+"."+name, "."), unit: l.unit, node: l.node.Content[i+1]}
			if l.key != nil {
				c.key = l.key.keys[strings.ToLower(name)]
			}
			if l.unit == "" && (l.agent == "server" || l.agent == "client") {
				c.unit = c.agent
			}
			if c.key == nil || c.key.kind != "labeled" {
				walk(c)
				continue
			}
			for j := 0; j < len(c.node.Content); j += 2 {
				one := c
				one.path, one.node = c.path+"."+c.node.Content[j].Value, c.node.Content[j+1]
				if slices.Contains(severalOf, c.agent) {
					one.unit = one.path
				}
				walk(one)
			}
		}
	}
	walk(leaf{key: agentKeys(), node: tree})
	return res
}

func agentKeyAt(path string) *agentKey {
	k := agentKeys()
	for name := range strings.SplitSeq(path, ".") {
		if k = k.keys[name]; k == nil {
			return nil
		}
	}
	return k
}

// secretKeys are the keys of the agent whose values nobody may see.
var secretKeys = []string{
	"server.encrypt", "server.backup.destination.access_key", "server.backup.destination.secret_key", "server.backup.destination.session_token",
	"client.dns.token", "client.consul_compat.anonymous_token", "client.consul_compat.kv.nats.password", "client.consul_compat.kv.nats.token",
	"consul.token", "consul.auth", "vault.token",
}

var (
	// secretNameRe finds the secrets among the keys that nobody here knows: those of a
	// plugin, of a map, or of a newer agent. In doubt a value is one: the operator has its
	// file and its line.
	secretNameRe = regexp.MustCompile(`(?i)token|secret|pass|pwd|credential|encrypt|key|auth|cookie|private|sign|cert|dsn|connection`)
	// secretValueRe finds them in a value: a password in an address or beside its name, and
	// a private key.
	secretValueRe = regexp.MustCompile(`(?i)\S:\S+@|(token|secret|passw(or)?d|pwd|key|signature|sig)=|PRIVATE KEY-----`)
)

func (l leaf) secret() bool { return secretAt(l.agent, l.node) }

// secretAt says that a value is a secret or has one. path is that of the key without the
// labels of the blocks.
func secretAt(path string, v *yaml.Node) bool {
	known, unknown := agentKeys(), path
	for unknown != "" {
		name, others, _ := strings.Cut(unknown, ".")
		k := known.keys[name]
		if k == nil {
			break
		}
		known, unknown = k, others
	}
	switch {
	case unknown == "" && slices.Contains(secretKeys, path):
		return true
	case strings.HasPrefix(path, "client.chroot_env."): // paths
		return false
	case unknown != "" && !isBool(v) && !optionOfPlan(path) && secretNameRe.MatchString(unknown):
		return true
	}
	return v.Kind != yaml.MappingNode && hasSecret(v)
}

// optionOfPlan says that a key of the config of a plugin is one that the plan has too, and
// not a secret by its name alone.
func optionOfPlan(path string) bool {
	path, ok := strings.CutPrefix(path, "plugin.config.")
	all := reflect.ValueOf(&config.DriverOptions{}).Elem()
	return ok && slices.ContainsFunc([]string{"docker", "exec", "qemu"}, func(driver string) bool {
		return fieldAt(all, driver+"."+path).IsValid()
	})
}

// withoutSecrets is a configuration without the values that nobody may see, but with the
// gossip key.
func withoutSecrets(tree *yaml.Node) *yaml.Node {
	var copied func(path string, k *agentKey, v *yaml.Node) *yaml.Node
	copied = func(path string, k *agentKey, v *yaml.Node) *yaml.Node {
		if k == nil {
			v = unlisted(v)
		}
		if v.Kind != yaml.MappingNode {
			if path != "server.encrypt" && secretAt(path, v) {
				return nil
			}
			return v
		}
		res := *v
		res.Content = nil
		for i := 0; i < len(v.Content); i += 2 {
			name := strings.TrimPrefix(path+"."+v.Content[i].Value, ".")
			var known *agentKey
			if k != nil {
				known = k.keys[strings.ToLower(v.Content[i].Value)]
			}
			c := v.Content[i+1]
			if known == nil || known.kind != "labeled" {
				c = copied(name, known, c)
			} else {
				labels := *c
				labels.Content = slices.Clone(c.Content)
				for j := 1; j < len(labels.Content); j += 2 {
					labels.Content[j] = copied(name, known, labels.Content[j])
				}
				c = &labels
			}
			if c != nil {
				res.Content = append(res.Content, v.Content[i], c)
			}
		}
		return &res
	}
	return copied("", agentKeys(), tree)
}

func isBool(v *yaml.Node) bool { return v.Kind == yaml.ScalarNode && v.Tag == "!!bool" }

// hasSecret looks into the lists and the blocks of a value.
func hasSecret(v *yaml.Node) bool {
	switch v.Kind {
	case yaml.ScalarNode:
		return secretValueRe.MatchString(v.Value)
	case yaml.MappingNode:
		for i := 0; i < len(v.Content); i += 2 {
			if one := v.Content[i+1]; !isBool(one) && secretNameRe.MatchString(v.Content[i].Value) || hasSecret(one) {
				return true
			}
		}
		return false
	}
	return slices.ContainsFunc(v.Content, hasSecret)
}

// ofOperator are the keys that the plan has as files on the machine of the deployer.
// Their section stays in the plan, and the operator has to bring the file.
var ofOperator = []string{
	"server.admission.webhook.ca_file", "server.admission.webhook.cert_file", "server.admission.webhook.key_file",
	"server.backup.destination.ca_file", "server.backup.signing.key_file", "server.backup.signing.trusted_keys",
}

// notInExtra are blocks that the deployer refuses in an extra, or that the agent refuses
// beside the server_join of the deployer.
var notInExtra = []string{"client.options", "server.start_join", "server.retry_join", "server.retry_max", "server.retry_interval"}

func (l leaf) canBeExtra() bool {
	return l.unit != "" && !l.secret() && !slices.Contains(ofOperator, l.agent) && !slices.Contains(notInExtra, l.unit)
}

// saysLogin says that a key is one of loginKeys.
func (l leaf) saysLogin() bool {
	key, ok := strings.CutPrefix(l.agent, destinationKey+".")
	return ok && slices.Contains(loginKeys, key)
}

// sameAs are values that the agent has also without them, but only decides where it uses
// them. The others are in agentdefaults.txt.
var sameAs = map[string]string{
	"server.raft_multiplier": "1", "server.role": config.ServerRoleVoter, destinationKey + ".force_path_style": "false",
	"server.backup.require_approval": "true", // the agent refuses false
	"client.drain_on_shutdown.force": "false", "client.drain_on_shutdown.ignore_system_jobs": "false",
	"client.alloc_migrate.port": strconv.Itoa(config.DefaultAllocMigratePort), "plugin.raw_exec.config.enabled": "false",
}

// place is where a value is. Two blocks can have one label.
type place struct {
	path string
	nth  int
}

// eachPlace goes over values with their places.
func eachPlace(leaves []leaf, use func(p place, l leaf)) {
	seen := map[string]int{}
	for _, l := range leaves {
		use(place{l.path, seen[l.path]}, l)
		seen[l.path]++
	}
}

func byPlace(leaves []leaf) map[place]*yaml.Node {
	res := map[place]*yaml.Node{}
	eachPlace(leaves, func(p place, l leaf) { res[p] = l.node })
	return res
}

// missing are the values of a node that a new configuration does not have.
func (n *nodePlan) missing(made []leaf) []leaf {
	there := byPlace(made)
	now := func(path string) *yaml.Node {
		if v := there[place{path, 0}]; v != nil {
			return v
		}
		return &yaml.Node{}
	}
	var res []leaf
	eachPlace(n.leaves, func(p place, l leaf) {
		if v := there[p]; v == nil || textOf(v) != textOf(l.node) {
			if !n.sameEffect(l, v, now) {
				res = append(res, l)
			}
		}
	})
	return res
}

// added are the values of a new configuration that change the node, though it does not
// have them. In doubt a value is one of them.
func (n *nodePlan) added(made []leaf) []leaf {
	had := byPlace(n.leaves)
	var res []leaf
	eachPlace(made, func(p place, l leaf) {
		if had[p] == nil && !l.isDefault() && !n.hasAnyway(l) {
			res = append(res, l)
		}
	})
	return res
}

// hasAnyway says that a node has the effect of a new value by another key, or by what it
// is.
func (n *nodePlan) hasAnyway(l leaf) bool {
	if l.saysLogin() {
		return n.keepsStore(l, func(string) string { return l.node.Value })
	}
	switch l.agent {
	case "name":
		return true // the one of the machine
	case "addresses.rpc", "addresses.serf":
		return l.node.Value == n.value("bind_addr")
	case "advertise.http", "advertise.rpc", "advertise.serf":
		_, name, _ := strings.Cut(l.agent, ".")
		return l.node.Value == net.JoinHostPort(n.ClusterAddress, cmp.Or(n.value("ports", name), agentKeyAt("ports."+name).value.Value))
	case "server.encrypt":
		return l.node.Value == n.GossipKey
	case "client.options.driver.allowlist":
		return n.driversKnown && sameDrivers(n.drivers, strings.Split(l.node.Value, ","))
	case "server.server_join.retry_join", "client.server_join.retry_join":
		// A server is there for itself.
		return joins(l.node, n.joined(strings.Cut(l.agent, ".")), n.ClusterAddress)
	}
	return false
}

// joined are the servers that a node looks for.
func (n *nodePlan) joined(role, _ string, _ bool) *yaml.Node {
	res := &yaml.Node{Kind: yaml.SequenceNode}
	b := child(n.tree, role)
	for _, at := range []*yaml.Node{b, child(b, "server_join")} {
		for _, name := range []string{"servers", "retry_join", "start_join"} {
			if list := child(at, name); list != nil {
				res.Content = append(res.Content, list.Content...)
			}
		}
	}
	return res
}

// isDefault says that the agent has the value also without it.
func (l leaf) isDefault() bool {
	if v := sameAs[l.agent]; v != "" {
		return v == l.node.Value
	}
	if l.key != nil && l.key.value != nil {
		return sameValue(l.key.value, l.node)
	}
	return l.key != nil && l.key.rule != "zero" && isZero(l.node)
}

// sameValue compares two values. One time can have two texts.
func sameValue(a, b *yaml.Node) bool {
	if textOf(a) == textOf(b) {
		return true
	}
	if a.Kind != yaml.ScalarNode || b.Kind != yaml.ScalarNode {
		return false
	}
	d, err := time.ParseDuration(a.Value)
	e, err2 := time.ParseDuration(b.Value)
	return err == nil && err2 == nil && d == e
}

// sameEffect says that a value and the one of the new configuration do the same, though
// they are not the same text. now gives the new values.
func (n *nodePlan) sameEffect(l leaf, v *yaml.Node, now func(path string) *yaml.Node) bool {
	old := l.node
	if l.saysLogin() || l.agent == destinationKey+".ca_file" {
		return n.keepsStore(l, func(path string) string { return now(path).Value })
	}
	switch l.agent {
	case "bind_addr":
		return v == nil && old.Value == n.ClusterAddress // which is in addresses then
	case "data_dir", "log_file", "tls.ca_file", "tls.cert_file", "tls.key_file":
		return v != nil && (v.Value == n.full(old.Value) || n.moved(old.Value, v.Value))
	case "client.cni_path", "client.cni_config_dir":
		return v != nil && n.moved(old.Value, v.Value)
	case "server.encrypt":
		return v != nil && v.Value == n.GossipKey // the agent does not look at the other one
	case "log_level":
		return v != nil && strings.EqualFold(v.Value, old.Value)
	case "advertise.http", "advertise.rpc", "advertise.serf":
		_, name, _ := strings.Cut(l.agent, ".")
		return v != nil && v.Value == net.JoinHostPort(strings.Trim(old.Value, "[]"), now("ports."+name).Value)
	case "client.options.driver.allowlist", "client.options.driver.whitelist", "client.options.driver.denylist", "client.options.driver.blacklist":
		return sameDrivers(n.drivers, strings.Split(now("client.options.driver.allowlist").Value, ","))
	case "client.drain_on_shutdown":
		// The block does something without a key too. The deployer writes it with keys.
		return now("client.drain_on_shutdown.deadline").Value != ""
	case "client.servers", "client.server_join.retry_join", "client.server_join.start_join":
		return joins(old, now("client.server_join.retry_join"), "")
	case "server.retry_join", "server.start_join", "server.server_join.retry_join", "server.server_join.start_join":
		return joins(old, now("server.server_join.retry_join"), "")
	}
	return v == nil && l.isDefault()
}

// sameDrivers compares two lists of drivers. raw_exec has a switch of its own.
func sameDrivers(old, now []string) bool {
	others := func(list []string) []string {
		return slices.DeleteFunc(slices.Clone(list), func(d string) bool { return d == "raw_exec" })
	}
	return slices.Equal(others(old), others(now))
}

// joins says that a list of servers has all addresses of another one, but for that of
// the node itself. Without a port in one of two addresses it is that of the agent.
func joins(those, in *yaml.Node, itself string) bool {
	host := func(s string) (host string, port bool) {
		if h, _, err := net.SplitHostPort(s); err == nil {
			return h, true
		}
		return strings.Trim(s, "[]"), false
	}
	return !slices.ContainsFunc(those.Content, func(e *yaml.Node) bool {
		a, port := host(e.Value)
		return a != itself && !slices.ContainsFunc(in.Content, func(s *yaml.Node) bool {
			b, other := host(s.Value)
			return a == b && (e.Value == s.Value || !port || !other)
		})
	})
}

// settle says which blocks go into extra. made is the new configuration without them. A
// block that it has all the same stays out of extra: another node has given the plan
// one, or the deployer always writes it.
func (n *nodePlan) settle(made []leaf) {
	n.settled = true
	for unit := range n.inExtra {
		if slices.ContainsFunc(made, func(l leaf) bool { return l.unit == unit }) {
			delete(n.inExtra, unit)
		}
	}
}

// extraOf is the extra of the server or the client.
func (n *nodePlan) extraOf(role string) string {
	b := child(n.tree, role)
	if b == nil || !n.settled {
		return ""
	}
	var text strings.Builder
	for i := 0; i < len(b.Content); i += 2 {
		unit := role + "." + b.Content[i].Value
		k := agentKeyAt(unit)
		if !slices.Contains(severalOf, unit) {
			if n.inExtra[unit] {
				writeHCL(&text, unit, b.Content[i].Value, b.Content[i+1], k, "")
			}
			continue
		}
		labels := b.Content[i+1]
		for j := 0; j < len(labels.Content); j += 2 {
			if n.inExtra[unit+"."+labels.Content[j].Value] {
				one := &yaml.Node{Kind: yaml.MappingNode, Content: labels.Content[j : j+2]}
				writeHCL(&text, unit, b.Content[i].Value, one, k, "")
			}
		}
	}
	return strings.TrimSpace(text.String())
}

// writeHCL writes a key as a file of the agent has it, without the secrets.
func writeHCL(b *strings.Builder, path, name string, v *yaml.Node, k *agentKey, indent string) {
	if secretAt(path, v) {
		return
	}
	block := func(head string, v *yaml.Node, k *agentKey) {
		b.WriteString(indent + head + " {\n")
		for i := 0; i < len(v.Content); i += 2 {
			key := v.Content[i].Value
			var known *agentKey
			if k != nil {
				known = k.keys[key]
			}
			shown := key
			if known == nil {
				shown = strconv.Quote(key) // a key of a map can have any letter
			}
			writeHCL(b, path+"."+key, shown, v.Content[i+1], known, indent+"  ")
		}
		b.WriteString(indent + "}\n")
	}
	switch {
	case v.Kind != yaml.MappingNode:
		b.WriteString(indent + name + " = " + textOfHCL(v) + "\n")
	case k != nil && k.kind == "labeled":
		for i := 0; i < len(v.Content); i += 2 {
			block(name+" "+strconv.Quote(v.Content[i].Value), v.Content[i+1], k)
		}
	default:
		block(name, v, k)
	}
}

// textOfHCL is a value as it stands in a file.
func textOfHCL(v *yaml.Node) string {
	if v.Kind == yaml.ScalarNode && v.Tag == "!!str" {
		return strconv.Quote(v.Value)
	}
	return textOf(v)
}

// textOf is a value as a text for people.
func textOf(v *yaml.Node) string {
	var parts []string
	switch v.Kind {
	case yaml.SequenceNode:
		for _, c := range v.Content {
			parts = append(parts, textOfHCL(c))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case yaml.MappingNode:
		for i := 0; i < len(v.Content); i += 2 {
			parts = append(parts, strconv.Quote(v.Content[i].Value)+" = "+textOfHCL(v.Content[i+1]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return v.Value
}

// placeOfSecret is the key of the plan for a secret. An extra can have it only if the plan writes
// nothing else of its block, because the agent does not take a block twice.
func (n *nodePlan) placeOfSecret(l leaf, made []leaf) string {
	switch l.agent {
	case "consul.token":
		return "consul.token_file"
	case "server.encrypt":
		return "" // the plan has that of the servers
	}
	if l.saysLogin() && !n.inExtra[l.unit] {
		_, key := ofDestination(l.path)
		return authPlace + key
	}
	key := mapping{}
	for _, e := range mappings {
		if strings.HasPrefix(l.agent, e.Agent+".") && len(e.Agent) > len(key.Agent) {
			key = e
		}
	}
	root := reflect.TypeFor[config.DeploymentPlan]()
	if key.Scope == ofNode {
		root = reflect.TypeFor[config.NodeConfig]()
	}
	if key.Agent != "" {
		if place := textAt(root, key.Plan+strings.TrimPrefix(l.agent, key.Agent)); place != "" {
			return place
		}
	}
	written := func(m leaf) bool { return m.unit == l.unit }
	if l.unit == "" || slices.Contains(notInExtra, l.unit) || !n.inExtra[l.unit] && slices.ContainsFunc(made, written) {
		return ""
	}
	block, _, _ := strings.Cut(l.unit, ".")
	return block + "_settings.extra"
}

// textAt is the path of a key of the plan that can have any text, with [] after each list, and ""
// if there is none.
func textAt(t reflect.Type, path string) string {
	var res []string
	for name := range strings.SplitSeq(path, ".") {
		switch t.Kind() {
		case reflect.Map:
			t = t.Elem()
		case reflect.Struct:
			f := fieldNamed(reflect.New(t).Elem(), name)
			if !f.IsValid() {
				return ""
			}
			t = f.Type()
		default:
			return ""
		}
		if t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		if t.Kind() == reflect.Slice {
			name, t = name+"[]", t.Elem()
		}
		res = append(res, name)
	}
	if t.Kind() != reflect.String && t.Kind() != reflect.Interface {
		return ""
	}
	return strings.Join(res, ".")
}

// rest is what a node has and the plan does not, or only in an extra, and what it gets.
// made is the new configuration of the node.
func (n *nodePlan) rest(p *config.DeploymentPlan, made []leaf) []Rest {
	var res []Rest
	gone := map[*yaml.Node]bool{}
	for _, l := range n.missing(made) {
		gone[l.node] = true
	}
	for _, l := range n.leaves {
		r := Rest{Node: n.Name, Key: l.path, Value: textOf(l.node), Secret: l.secret()}
		r.File, r.Line = placeOf(l.node)
		switch {
		case gone[l.node]:
			if r.Secret {
				r.Place = n.placeOfSecret(l, made)
			}
			res = append(res, r)
		case n.homeless[l.node] && n.inExtra[l.unit]:
			r.Kept = keptInExtra
			res = append(res, r)
		}
	}
	for _, l := range n.added(made) {
		res = append(res, Rest{Node: n.Name, Key: l.path, Value: textOf(l.node), Secret: l.secret(), Added: true})
	}
	add := func(key, value string, differs bool) {
		if differs {
			res = append(res, Rest{Node: n.Name, Key: key, Value: value})
		}
	}
	paths := p.PathsOf(n.entry)
	stays := func(key, dir string) {
		if dir == "" {
			return
		}
		why := n.dirs.notOwn(dir)
		if why == "" && n.dirs.isLink(dir) {
			why = dir + " leads to " + n.dirs.realOf(dir) + " by a link"
		}
		if why != "" {
			res = append(res, Rest{Node: n.Name, Key: key, Value: dir, To: dir, Why: why})
		}
	}
	stays("data_dir", n.paths.DataDir)
	for _, rule := range dirRules {
		old, now := n.shared[rule.key], *rule.of(&paths)
		if old != "" {
			res = append(res, Rest{Node: n.Name, Key: rule.key, Value: old, To: now, Why: n.refused(rule, old)})
		}
		if old != now && rule.usual == nil {
			stays(rule.key, now) // the default can have files of others too
		}
	}
	stays("apps_dir", n.paths.AppsDir)
	s := n.Service
	version, limit := n.own.Release.Version, strconv.Itoa(s.FileLimit)
	if s.FileLimit == 0 {
		limit = "not known"
	} else if s.FileLimit == noFileLimit {
		limit = "unlimited"
	}
	add("the version of the program", n.Version, version != "" && version != p.Release.Version)
	add("the limit of open files", limit, n.Platform != "windows" && s.FileLimit != p.Tuning.FileDescriptorLimit)
	add("the user of the service", s.User, s.User != "" && s.User != "root" && !strings.EqualFold(s.User, "LocalSystem"))
	add("the program", s.Program, !slices.Contains([]string{"norca", "norca.exe"}, path.Base(strings.ReplaceAll(s.Program, `\`, "/"))))
	for _, name := range s.Env {
		add("the variable "+name+" of the service", "", true)
	}
	return res
}
