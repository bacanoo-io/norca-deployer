// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"net/netip"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/hashicorp/hcl/hcl/ast"
	hclparser "github.com/hashicorp/hcl/hcl/parser"
	"github.com/hashicorp/hcl/hcl/token"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	"github.com/bacanoo-io/norca-deployer/internal/platform/packages"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	"github.com/bacanoo-io/norca-deployer/internal/platform/tuning"
)

// What a plan shows of the files of a node. A file can have a secret that the
// deployer does not know: an older one, or one that somebody wrote there by hand.
// So this file names what may be shown, and everything else counts as a secret.

// notShown stands for what may be a secret.
const notShown = "<not shown>"

// secretKind says which part of a file may be shown.
type secretKind int

const (
	// secretWhole is a file of which nothing is shown: a key, credentials, and
	// each file that is not known here.
	secretWhole secretKind = iota
	// secretLines is norca.hcl: the values of plainSettings are shown.
	secretLines
	// secretWords is a file that the deployer renders without a secret. Of the
	// file on the node those words are shown that the new one has too.
	secretWords
)

// wordFiles are the files of secretWords.
var wordFiles = []string{
	service.UnitPath, service.InitScriptPath,
	firewall.NFTRulesetPath, firewall.NFTUnitPath, firewall.NFTInitScriptPath,
	tuning.SysctlConfigPath, tuning.ModulesConfigPath,
	packages.SourcesDir + "/norca-*.sources", packages.PreferencesDir + "/norca-*.pref",
	packages.RepoDir + "/norca-*.repo", packages.ApkRepositoriesFile,
}

// secretKind is the kind of the file of a change.
func (t *target) secretKind(c connector.NodeChange) secretKind {
	if c.What == t.configFile() {
		return secretLines
	}
	known := slices.ContainsFunc(wordFiles, func(p string) bool { ok, _ := path.Match(p, c.What); return ok })
	if !known || onlyOwner(c.BeforeMode) || onlyOwner(c.AfterMode) {
		return secretWhole // a repository file with a password has the mode 0600
	}
	return secretWords
}

// onlyOwner says whether a mode keeps the others out: such a file has a reason
// for it. 0 is no mode.
func onlyOwner(m os.FileMode) bool { return m != 0 && m&0o077 == 0 }

// shownTexts are the texts of both sides of an updated file without what may be a
// secret. ok is false when nothing of the file can be shown, and why says it when the
// kind of the file does not.
func (t *target) shownTexts(c connector.NodeChange) (texts textPair, why string, ok bool) {
	switch t.secretKind(c) {
	case secretLines:
		texts, err := hclTexts(string(c.Before), string(c.After))
		if err != nil {
			return textPair{}, err.Error(), false
		}
		return texts, "", true
	case secretWords:
		return textPair{before: shownWords(string(c.Before), string(c.After)), after: string(c.After)}, "", true
	}
	return textPair{}, "", false
}

// shownConfig is the text of a norca.hcl without what may be a secret, what is not
// shown, and the values that are.
type shownConfig struct {
	text          string
	hidden, shown []settingValue
}

type settingValue struct{ name, text string }

// differs names what is not shown and is another one in o.
func (s shownConfig) differs(o shownConfig) []string {
	var res []string
	for _, c := range changedValues(s.hidden, o.hidden) {
		res = append(res, c.name)
	}
	return res
}

// hclView goes through a norca.hcl and notes which characters are shown. The rest
// is not, so what this does not understand stays hidden.
type hclView struct {
	src           string
	names         map[string]bool
	show          []bool
	hidden, shown []settingValue
	// depth is how many blocks are around the current one, count how many settings
	// were there.
	depth, count int
	// bad: the parser says something else than the text, so nothing is sure, or the
	// text is over a limit.
	bad bool
}

// shownHCL is a norca.hcl without the values that may be secrets; false for a text
// that is no HCL, of which nobody knows what is what. names are the names of
// settings that are shown beside those of the generator (hclNames): any other can
// be a secret that somebody put into the wrong place.
func shownHCL(text string, names map[string]bool) (res shownConfig, ok bool) {
	defer func() {
		if recover() != nil { // the parser, over a text that nobody checked
			res, ok = shownConfig{}, false
		}
	}()
	if hclLimit(text) != nil {
		return shownConfig{}, false
	}
	// The parser counts a CRLF as one character.
	src := strings.ReplaceAll(text, "\r\n", "\n")
	file, list := parseHCL(src)
	if list == nil {
		return shownConfig{}, false
	}
	v := &hclView{src: src, names: names, show: make([]bool, len(src))}
	v.items(list, "")
	for _, group := range file.Comments {
		for _, c := range group.List {
			if slices.Contains(generatedComments, strings.TrimSpace(c.Text)) {
				v.reveal(c.Start, c.Text)
			} else {
				v.hide("a comment", c.Text)
			}
		}
	}
	if v.bad {
		return shownConfig{}, false
	}
	return shownConfig{v.text(text), v.hidden, v.shown}, true
}

// parseHCLText is the parser; a test has another one.
var parseHCLText = hclparser.Parse

func parseHCL(src string) (*ast.File, *ast.ObjectList) {
	file, err := parseHCLText([]byte(src))
	if err != nil {
		return nil, nil
	}
	list, _ := file.Node.(*ast.ObjectList)
	return file, list
}

// hclNames are the names of the settings of a text from the plan.
func hclNames(text string) map[string]bool {
	res := map[string]bool{}
	defer func() { _ = recover() }() // as in shownHCL, which then shows nothing
	if _, list := parseHCL(text); list != nil {
		ast.Walk(list, func(n ast.Node) (ast.Node, bool) {
			if item, ok := n.(*ast.ObjectItem); ok && len(item.Keys) > 0 {
				if key, ok := item.Keys[0].Token.Value().(string); ok {
					res[key] = true
				}
			}
			return n, true
		})
	}
	return res
}

// generatedComments are the comments that GenerateNorcaConfig writes.
var generatedComments = []string{
	"# Norca Agent Configuration - Generated by norca-deployer",
	"# drain_on_shutdown: a stop with SIGINT (a reboot, systemctl stop) drains",
	"# the node; a restart of norca-deployer sends SIGTERM and does not.",
	"# extra from the plan",
}

func (v *hclView) hide(name, text string) { v.hidden = append(v.hidden, settingValue{name, text}) }

func (v *hclView) reveal(at token.Pos, text string) {
	end := at.Offset + len(text)
	if at.Offset < 0 || end > len(v.src) || v.src[at.Offset:end] != text {
		v.bad = true
		return
	}
	for i := at.Offset; i < end; i++ {
		v.show[i] = true
	}
}

// settingNameRe is what the name of a setting looks like.
var settingNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,63}$`)

// items goes through the settings and the blocks of the block parent.
func (v *hclView) items(list *ast.ObjectList, parent string) {
	v.depth++
	defer func() { v.depth-- }()
	v.count += len(list.Items)
	if v.depth > maxHCLDepth || v.count > maxHCLSettings {
		v.bad = true
	}
	for _, item := range list.Items {
		if v.bad {
			return
		}
		if len(item.Keys) == 0 {
			v.bad = true
			return
		}
		key, isText := item.Keys[0].Token.Value().(string)
		if !isText {
			v.bad = true
			return
		}
		name := strings.TrimPrefix(parent+"."+key, ".")
		known := settingNameRe.MatchString(key) && (v.names[key] || generatedNames[strings.ToLower(key)])
		if known {
			v.reveal(item.Keys[0].Pos(), item.Keys[0].Token.Text)
		} else {
			name = strings.TrimPrefix(parent+".<a name>", ".")
			v.hide(name, key)
		}
		if item.Assign.IsValid() {
			v.reveal(item.Assign, "=")
		}
		plain := plainSettings[name]
		switch val := item.Val.(type) {
		case *ast.ObjectType:
			for _, label := range item.Keys[1:] {
				if plainBlocks[name] {
					v.reveal(label.Pos(), label.Token.Text)
				} else {
					v.hide(name, label.Token.Text)
				}
			}
			v.reveal(val.Lbrace, "{")
			v.reveal(val.Rbrace, "}")
			v.items(val.List, name)
		case *ast.LiteralType:
			if plain && simple(val) {
				v.reveal(val.Pos(), val.Token.Text)
				v.shown = append(v.shown, settingValue{name, val.Token.Text})
			} else {
				v.hide(name, val.Token.Text)
			}
		case *ast.ListType:
			v.list(val, name, plain)
		default:
			v.bad = true
		}
	}
}

// simple says whether the value of a plain setting can be shown: no text over
// several lines, and none that has a setting with a secret in it, as an address to
// find the servers in a cloud can have ("provider=... secret_key=...").
func simple(l *ast.LiteralType) bool {
	text := l.Token.Text
	switch l.Token.Type {
	case token.NUMBER, token.FLOAT, token.BOOL:
		return true
	case token.STRING:
		return !strings.Contains(text, "\n") && (!strings.Contains(text, "=") || !secretNameRe.MatchString(text))
	}
	return false
}

// list shows a list of simple values, or nothing of it.
func (v *hclView) list(l *ast.ListType, name string, plain bool) {
	from, to := l.Lbrack.Offset, l.Rbrack.Offset
	if from < 0 || to < from || to >= len(v.src) {
		v.bad = true
		return
	}
	if !plain || slices.ContainsFunc(l.List, func(n ast.Node) bool { lit, ok := n.(*ast.LiteralType); return !ok || !simple(lit) }) {
		v.hide(name, v.src[from:to+1])
		return
	}
	v.shown = append(v.shown, settingValue{name, v.src[from : to+1]})
	v.reveal(l.Lbrack, "[")
	v.reveal(l.Rbrack, "]")
	rest := []byte(v.src[from+1 : to])
	for _, n := range l.List {
		lit, _ := n.(*ast.LiteralType) // checked above
		v.reveal(lit.Pos(), lit.Token.Text)
		if v.bad {
			return
		}
		for i := range lit.Token.Text {
			rest[lit.Pos().Offset-from-1+i] = ' '
		}
	}
	if strings.Trim(string(rest), ", \t\n") == "" { // no comment is in it
		for i, c := range rest {
			v.show[from+1+i] = v.show[from+1+i] || c == ','
		}
	}
}

// text writes the lines of the original text, where notShown stands for what may
// not be shown.
func (v *hclView) text(original string) string {
	var b strings.Builder
	crlf := strings.SplitAfter(original, "\n")
	at := 0
	for n, line := range strings.SplitAfter(v.src, "\n") {
		content, end := strings.CutSuffix(line, "\n")
		spaces, hidden := 0, false
		for i := range len(content) {
			switch c := content[i]; {
			case c == ' ' || c == '\t':
				spaces++
				continue
			case !v.show[at+i]:
				if !hidden {
					b.WriteString(content[i-spaces:i] + notShown)
				}
				hidden = true
			default:
				b.WriteString(content[i-spaces : i+1])
				hidden = false
			}
			spaces = 0
		}
		b.WriteString(content[len(content)-spaces:])
		if n < len(crlf) && strings.HasSuffix(crlf[n], "\r\n") {
			b.WriteByte('\r')
		}
		if end {
			b.WriteByte('\n')
		}
		at += len(line)
	}
	return b.String()
}

// shownWords is the text that a node has, in the words of the new one: a line that
// both have is shown, and of another line those words that are in the new text, and
// addresses, and short numbers that do not follow a hidden word.
func shownWords(node, plan string) string {
	lines, words := map[string]bool{}, map[string]bool{}
	for line := range strings.Lines(plan) {
		lines[strings.TrimSuffix(line, "\n")] = true
		for w := range strings.FieldsFuncSeq(line, isWordEnd) {
			words[w] = true
		}
	}
	var b strings.Builder
	for line := range strings.Lines(node) {
		text, end := strings.CutSuffix(line, "\n")
		if lines[text] {
			b.WriteString(line)
			continue
		}
		b.WriteString(shownWordsOf(text, words))
		if end {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func isWordEnd(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune(`=,;"'(){}`, r) }

// harmlessWordRe is a number, also one with a unit, and a range of ports. A longer
// one can be a secret.
var harmlessWordRe = regexp.MustCompile(`^[0-9]{1,6}([smhd%]|ms|[KMGT]i?B?|-[0-9]{1,5})?$`)

func shownWordsOf(line string, words map[string]bool) string {
	rest := strings.TrimSpace(line)
	if rest == "" {
		return line
	}
	first := rest
	if i := strings.IndexFunc(rest, isWordEnd); i >= 0 {
		first = rest[:i]
	}
	if !words[first] || strings.HasPrefix(first, "#") {
		return notShown // a comment, or something of which not even the kind is known
	}
	var b strings.Builder
	word := 0
	hidden := false // the word before: what follows it can be its value
	flush := func(to int) {
		w := line[word:to]
		if w == "" {
			return
		}
		if hidden = !words[w] && (!harmlessWord(w) || hidden && harmlessWordRe.MatchString(w)); hidden {
			w = notShown
		}
		b.WriteString(w)
	}
	for i, r := range line {
		if isWordEnd(r) {
			flush(i)
			b.WriteRune(r)
			word = i + len(string(r))
		}
	}
	flush(len(line))
	return b.String()
}

func harmlessWord(w string) bool {
	if harmlessWordRe.MatchString(w) {
		return true
	}
	if strings.Contains(w, "%") { // the zone of an address can be any text
		return false
	}
	_, errAddr := netip.ParseAddr(w)
	_, errPrefix := netip.ParsePrefix(w)
	return errAddr == nil || errPrefix == nil
}

// secretNameRe finds the name of something that is a secret.
var secretNameRe = regexp.MustCompile(`(?i)pass|pwd|secret|token|cred|private|key|encrypt|auth`)

// plainSettings are the settings of norca.hcl whose values are shown: the ones
// that GenerateNorcaConfig writes, without those that hold a secret or can hold
// one. The names of the blocks are in front, without their labels.
// TestPlainSettings names a setting that is missing here.
var plainSettings = settingNames(`
	acl.enabled
	addresses.http addresses.rpc addresses.serf
	advertise.http advertise.rpc advertise.serf
	autopilot.standby_cooldown autopilot.standby_failover_after autopilot.target_voters
	bind_addr
	client.alloc_migrate.mode client.alloc_migrate.port
	client.bus.enabled
	client.cni_config_dir client.cni_path
	client.dns.bind client.dns.consul_compat client.dns.domain client.dns.enabled client.dns.namespaces client.dns.recursors client.dns.ttl
	client.drain_on_shutdown.deadline client.drain_on_shutdown.force client.drain_on_shutdown.ignore_system_jobs
	client.enabled client.gc_disk_usage_threshold
	client.host_network.cidr client.host_network.interface client.host_network.reserved_ports
	client.host_volume.path client.host_volume.read_only
	client.max_dynamic_port client.max_kill_timeout client.min_dynamic_port
	client.native_service_discovery.default_healthy_only
	client.network_interface client.node_class client.node_pool
	client.options.driver.allowlist
	client.options.user.checked_drivers
	client.reserved.cpu client.reserved.disk client.reserved.memory client.reserved.reserved_ports
	client.server_join.retry_join
	client.usage.app_metrics client.usage.app_scrape_timeout client.usage.enabled
	consul.address consul.auto_advertise consul.client_auto_join consul.server_auto_join
	data_dir datacenter leave_on_interrupt log_file log_level log_rotate_bytes log_rotate_max_files name
	plugin.config.allow_caps plugin.config.allow_credential_specs plugin.config.allow_devices plugin.config.allow_host_ipc_mode
	plugin.config.allow_host_pid_mode plugin.config.allow_log_drivers plugin.config.allow_privileged plugin.config.allow_runtimes
	plugin.config.allow_seccomp_profiles plugin.config.allowed_devices plugin.config.args_allowlist
	plugin.config.auth.config plugin.config.auth.helper
	plugin.config.enabled plugin.config.image_paths plugin.config.verify_image_access
	plugin.config.volumes.enabled
	ports.bus ports.bus_cluster ports.bus_leafnode ports.http ports.rpc ports.serf
	region
	server.admission.webhook.ca_file server.admission.webhook.cert_file server.admission.webhook.exclude_namespaces
	server.admission.webhook.failure_policy server.admission.webhook.include_variable_items server.admission.webhook.key_file
	server.admission.webhook.mode server.admission.webhook.namespaces server.admission.webhook.resources server.admission.webhook.timeout
	server.admission.webhook.tls_server_name server.admission.webhook.variable_paths
	server.autoscaler.apm.driver server.autoscaler.apm.namespaces
	server.autoscaler.client_metrics_interval server.autoscaler.default_cooldown server.autoscaler.default_engine
	server.autoscaler.default_evaluation_interval server.autoscaler.enabled server.autoscaler.eval_workers server.autoscaler.hold_warn
	server.autoscaler.metrics_window server.autoscaler.min_cooldown server.autoscaler.min_eval_interval
	server.autoscaler.node_scaling.expander server.autoscaler.node_scaling.interval
	server.autoscaler.node_scaling.pool.balance server.autoscaler.node_scaling.pool.expander server.autoscaler.node_scaling.pool.max_nodes
	server.autoscaler.node_scaling.pool.max_nodes_counts server.autoscaler.node_scaling.pool.max_step
	server.autoscaler.node_scaling.pool.reserve_datacenter_loss
	server.autoscaler.plugin_dir server.autoscaler.rate_limit server.autoscaler.rate_limit_burst server.autoscaler.reported_ttl_max
	server.autoscaler.settle_timeout
	server.autoscaler.strategy.driver server.autoscaler.strategy.namespaces
	server.backup.approval_ttl server.backup.browse_cache_ttl
	server.backup.destination.bucket server.backup.destination.ca_file server.backup.destination.credentials_file
	server.backup.destination.encryption.recipients server.backup.destination.endpoint
	server.backup.destination.force_path_style server.backup.destination.kms_key server.backup.destination.path
	server.backup.destination.prefix server.backup.destination.profile server.backup.destination.prune server.backup.destination.region
	server.backup.destination.sse
	server.backup.destination.type
	server.backup.enabled
	server.backup.encryption.recipients
	server.backup.include_keyring server.backup.interval server.backup.jitter server.backup.part_size
	server.backup.prefer_observer
	server.backup.retention.keep_daily server.backup.retention.keep_failed server.backup.retention.keep_hourly
	server.backup.retention.keep_monthly server.backup.retention.keep_weekly server.backup.retention.min_keep
	server.backup.retry_interval
	server.backup.schedule
	server.backup.signing.key_file server.backup.signing.trusted_keys
	server.backup.timeout server.backup.upload_concurrency server.backup.verify_checksum
	server.bootstrap_expect
	server.bus.consul_kv_max_bytes
	server.bus.leafnodes.enabled
	server.enabled
	server.keyring.seal.shares server.keyring.seal.threshold
	server.metrics_store.host_max_disk_size server.metrics_store.host_retention server.metrics_store.max_disk_size
	server.metrics_store.retention
	server.mtls.ca_activation_delay server.mtls.ca_cert_ttl server.mtls.enabled server.mtls.leaf_cert_ttl server.mtls.trust_domain
	server.native_service_discovery.default_overflow_fraction
	server.raft_multiplier
	server.rebalancer.after_drain server.rebalancer.cancel_on_blocked_evals server.rebalancer.drain_timeout server.rebalancer.dry_run
	server.rebalancer.enabled server.rebalancer.fragmentation_threshold server.rebalancer.interval server.rebalancer.max_candidate_utilization
	server.rebalancer.max_concurrent_drains server.rebalancer.max_score_loss server.rebalancer.max_target_utilization
	server.rebalancer.min_improvement server.rebalancer.min_pool_nodes server.rebalancer.node_cooldown server.rebalancer.node_pools
	server.rebalancer.scope server.rebalancer.trigger
	server.rigger.evaluation_max_memory server.rigger.evaluation_max_steps server.rigger.evaluation_max_time server.rigger.fetch_file_max_bytes
	server.rigger.fetch_mirror_max_bytes server.rigger.fetch_tree_max_bytes server.rigger.fetch_tree_max_files
	server.role
	server.secrets.audit_file server.secrets.audit_rotate_bytes server.secrets.audit_rotate_duration server.secrets.audit_rotate_max_files
	server.secrets.expiry_warning server.secrets.operator_max_concurrent server.secrets.operator_timeout server.secrets.vault_fallback
	server.server_join.retry_join
	server.worker_shutdown_timeout
	tls.ca_file tls.cert_file tls.distrusted_ca_file tls.http tls.key_file tls.rpc tls.verify_https_client tls.verify_server_hostname
`)

// secretSettings are those that it writes too, and that are not shown.
var secretSettings = settingNames(`
	client.meta
	consul.token
	server.admission.webhook.url
	server.autoscaler.apm.args server.autoscaler.apm.config
	server.autoscaler.strategy.args server.autoscaler.strategy.config
	server.encrypt
`)

// generatedNames are the names of all of them and of their blocks.
var generatedNames = func() map[string]bool {
	res := map[string]bool{}
	for _, settings := range []map[string]bool{plainSettings, secretSettings} {
		for name := range settings {
			for part := range strings.SplitSeq(name, ".") {
				res[part] = true
			}
			for ok := true; ok; _, name, ok = strings.Cut(name, ".") {
				res[name] = true // a name can have a dot in it
			}
		}
	}
	return res
}()

// plainBlocks are the blocks of plainSettings, whose labels are shown.
var plainBlocks = func() map[string]bool {
	res := map[string]bool{}
	for name := range plainSettings {
		for i, c := range name {
			if c == '.' {
				res[name[:i]] = true
			}
		}
	}
	return res
}()

func settingNames(list string) map[string]bool {
	res := map[string]bool{}
	for name := range strings.FieldsSeq(list) {
		res[name] = true
	}
	return res
}
