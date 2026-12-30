// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"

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
	// Kept is "extra" when the plan has it in an extra, and "" when an apply of the
	// plan removes it or puts another value in its place.
	Kept string
	// Added says that the node does not have the key, and that an apply of the plan
	// gives it Value: most other nodes have it, or the deployer always writes it.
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

// secretRe finds the keys whose values nobody may see, also among those that are new.
var secretRe = regexp.MustCompile(`(?i)(token|secret|passw(or)?d|passphrase|credentials?|encrypt|[^a-z]key|^key|apikey)s?$`)

// secret says that the value of a key is one, by the name of the key.
func (l leaf) secret() bool {
	name := l.agent[strings.LastIndex(l.agent, ".")+1:]
	if name == "kms_key" || name == "trusted_keys" { // the name of a key, and public ones
		return false
	}
	switch l.node.Kind {
	case yaml.ScalarNode:
		return l.node.Tag != "!!bool" && secretRe.MatchString(name)
	default:
		return secretRe.MatchString(name)
	}
}

// ofOperator are the keys that the plan has as files on the machine of the deployer.
// Their section stays in the plan, and the operator has to bring the file.
var ofOperator = []string{
	"server.admission.webhook.ca_file", "server.admission.webhook.cert_file", "server.admission.webhook.key_file",
	"server.backup.signing.key_file", "server.backup.signing.trusted_keys",
}

// notInExtra are blocks that the deployer refuses in an extra, or that the agent refuses
// beside the server_join of the deployer.
var notInExtra = []string{"client.options", "server.start_join", "server.retry_join", "server.retry_max", "server.retry_interval"}

func (l leaf) canBeExtra() bool {
	return l.unit != "" && !l.secret() && !slices.Contains(ofOperator, l.agent) && !slices.Contains(notInExtra, l.unit)
}

// sameAs are values that the agent has also without them.
var sameAs = map[string]string{
	"server.raft_multiplier": "1", "server.role": config.ServerRoleVoter, "log_level": "INFO",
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

// otherwise are values that the deployer writes for each node, and that do something
// else than the agent does without them.
var otherwise = map[string]string{"tls.http": "true", "tls.rpc": "true", "leave_on_interrupt": "true", "consul.auto_advertise": "false"}

// added are the values of a new configuration that change the node, though it does not
// have them. alone is the configuration that the node would get if the plan had the
// values of this node only: what the deployer writes anyway is in both.
func (n *nodePlan) added(made, alone []leaf) []leaf {
	had, own := byPlace(n.leaves), byPlace(alone)
	var res []leaf
	eachPlace(made, func(p place, l leaf) {
		anyway := own[p] != nil && textOf(own[p]) == textOf(l.node)
		value, ok := otherwise[l.path]
		if had[p] == nil && (!anyway || ok && value == l.node.Value) {
			res = append(res, l)
		}
	})
	return res
}

// sameEffect says that a value and the one of the new configuration do the same, though
// they are not the same text. now gives the new values.
func (n *nodePlan) sameEffect(l leaf, v *yaml.Node, now func(path string) *yaml.Node) bool {
	old := l.node
	switch l.agent {
	case "bind_addr":
		return v == nil && old.Value == n.ClusterAddress // which is in addresses then
	case "data_dir", "log_file", "tls.ca_file", "tls.cert_file", "tls.key_file":
		return v != nil && v.Value == n.full(old.Value)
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
	case "client.servers", "client.server_join.retry_join":
		return joins(old, now("client.server_join.retry_join"))
	case "server.retry_join", "server.start_join", "server.server_join.retry_join", "server.server_join.start_join":
		return joins(old, now("server.server_join.retry_join"))
	}
	if v != nil {
		return false
	}
	return l.key != nil && l.key.rule != "zero" && isZero(old) || sameAs[l.agent] != "" && sameAs[l.agent] == old.Value
}

// sameDrivers compares two lists of drivers. raw_exec has a switch of its own.
func sameDrivers(old, now []string) bool {
	others := func(list []string) []string {
		return slices.DeleteFunc(slices.Clone(list), func(d string) bool { return d == "raw_exec" })
	}
	return slices.Equal(others(old), others(now))
}

// joins says that all addresses of a list are servers of the new one. An address without
// a port has that of the agent.
func joins(old, now *yaml.Node) bool {
	return !slices.ContainsFunc(old.Content, func(e *yaml.Node) bool {
		return !slices.ContainsFunc(now.Content, func(s *yaml.Node) bool {
			host, _, err := net.SplitHostPort(s.Value)
			return s.Value == e.Value || err == nil && host == strings.Trim(e.Value, "[]")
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
	if (leaf{agent: path, node: v}).secret() {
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

// rest is what a node has and the plan does not, or only in an extra, and what it gets.
// made is the new configuration of the node, for alone see added.
func (n *nodePlan) rest(p *config.DeploymentPlan, made, alone []leaf) []Rest {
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
			res = append(res, r)
		case n.homeless[l.node] && n.inExtra[l.unit]:
			r.Kept = keptInExtra
			res = append(res, r)
		}
	}
	for _, l := range n.added(made, alone) {
		res = append(res, Rest{Node: n.Name, Key: l.path, Value: textOf(l.node), Secret: l.secret(), Added: true})
	}
	add := func(key, value string, differs bool) {
		if differs {
			res = append(res, Rest{Node: n.Name, Key: key, Value: value})
		}
	}
	s := n.Service
	version, limit := n.own.Release.Version, n.own.Tuning.FileDescriptorLimit
	add("the version of the program", n.Version, version != "" && version != p.Release.Version)
	add("the limit of open files", strconv.Itoa(limit), limit != 0 && limit != p.Tuning.FileDescriptorLimit)
	add("the user of the service", s.User, s.User != "" && s.User != "root" && !strings.EqualFold(s.User, "LocalSystem"))
	add("the program", s.Program, s.Program != joinDir(n.paths.BinDir, "norca") && s.Program != joinDir(n.paths.BinDir, "norca.exe"))
	for _, name := range s.Env {
		add("the variable "+name+" of the service", "", true)
	}
	return res
}
