// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"bytes"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// plansOfNames are plans without a mistake. Together they have every place of a
// plan where a value of another key can come by a mistake (nameKind).
var plansOfNames = []string{`
variables: {v: x}
metadata: {name: a, region: r1, datacenter: dc1}
release: {source: custom-url, version: v1.2.3, download_base_url: "https://h/n", checksums_sha256: {linux_amd64: "` + sha + `"}}
cni: {install: true, source: custom-url, version: v1.9.1, download_base_url: "https://h/c", checksums_sha256: {linux_amd64: "` + sha + `"}}
security: {tls_enabled: true, acl: {enabled: true, policies: [{name: p, description: d, rules: "a = 1", job: {namespace: default, job_id: j}}, {name: q, rules_file: names_test.go}]}}
tuning: {firewall: {migrate_cidrs: {dc1: [10.0.0.0/8]}}}
backup: {enabled: true, schedule: "0 1 * * *", destination: {name: s, type: s3, endpoint: "https://h:9000", bucket: bkt}, encryption: {recipients: [age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p]}}
admission: {webhooks: [{name: w, url: "https://h/w", mode: validate}]}
autoscaler: {enabled: true, apms: [{name: prometheus, config: {address: "http://h"}}], strategies: [{name: s, driver: target-value, config: {}}]}
rigger:
  stack_dir: .
  values: [names_test.go]
  vars: {db: x}
  sync_registries: [r]
  gitops:
    enabled: true
    bindings:
      - {name: a, values: {b: c}, forgejo: &repo {url: "https://h/x.git", ref: main, subpath: s, auth_secret: t, ssh_private_key: k, known_hosts: k, ca_cert_pem: c}}
      - {name: b, github: {<<: *repo, api_url: "https://h/api"}}
      - {name: c, gitlab: {<<: *repo, api_url: "https://h/api", project_path: p}}
      - {name: d, github: &branch {url: "https://h/x.git", branch: main}}
      - {name: e, gitlab: *branch}
      - {name: f, gitea: *branch, workbook: {}, policy: {mode: plan-only}}
    notifications: [{name: n, url: "https://h/hook"}]
host_packages:
  apt: {repositories: [{name: r, uri: "https://h/deb", suite: stable, components: [main], key: "` + strings.ReplaceAll(testKey, "\n", `\n`) + `"}]}
scripts:
  - {name: s, phase: post_install, interpreter: bash, families: [debian], inline: b, roles: [client], hosts: [10.0.0.2], programs: [tool], env: {A: b}, timeout: 5}
  - {name: t, phase: post_install, path: names_test.go}
programs: [{name: tool, url: "https://h/t-{arch}.tar.gz", extract: tool, checksums_sha256: {linux_amd64: "` + sha + `"}}]
secrets: {store: builtin, bootstrap: [{type: secret, path: a/b, items: {user: x}}]}
node_pools: [{name: pool, meta: {a: b}}]
namespaces: [{name: ns, meta: {a: b}}]
node_scaling: {enabled: true, client: {meta: {a: b}, extra: "a = 1"}, machine: {install: image, join_download: {source: url, url: "https://h/j", checksum_sha256: "` + sha + `"}}}
client_defaults: &client
  {network_interface: eth0, drivers: [docker], raw_exec_allowed_devices: [/dev/fuse], max_kill_timeout: 30s,
   node_class: c, node_pool: pool, meta: {a: b}, extra: "a = 1"}
inventory:
  bastions: [{name: b, host: 10.0.0.9, ssh_user: u, ssh_key_path: k, ssh_private_key: k, ssh_key_passphrase: p, ssh_password: p, ssh_agent: true, ssh_certificate_path: c, host_key_checking: strict, known_hosts_file: f}]
  masters: [{host: 10.0.0.1}, {host: 10.0.0.3, server_settings: {role: voter, bootstrap_expect: 2, log_level: INFO, worker_shutdown_timeout: 30s, extra: "a = 1"}}]
  clients:
    - host: 10.0.0.2
      client_settings: *client
      connection: {mode: ssh, ssh_user: u, ssh_password: p, ssh_key_path: k, ssh_key_passphrase: p, ssh_private_key: k, ssh_agent: true, ssh_certificate_path: c, become: true, become_method: sudo, become_password: p,
        host_key_checking: strict, known_hosts_file: f, bastion: b}
`, `
rigger: {stack: "a = 1"}
host_packages:
  dnf: {repositories: [{name: r, baseurl: "https://h/rpm", key: "` + strings.ReplaceAll(testKey, "\n", `\n`) + `"}, {name: s, metalink: "https://h/rpm", key: "` + strings.ReplaceAll(testKey, "\n", `\n`) + `"}]}
node_scaling: {enabled: true, machine: {install: image, join_download: {source: official, version: v0.1.0, download_base_url: "https://h/j"}}}
security: {tls_enabled: true}
inventory: {masters: [{host: 10.0.0.1}]}
`, `
host_packages: {apk: {repositories: [{name: r, url: "https://h/apk"}]}}
workbook: {path: w}
inventory: {masters: [{host: 10.0.0.1}]}
`, `
storage: [{name: s, hosts: [10.0.0.1], device: /dev/disk/by-id/a, filesystem: ext4, mount: /srv/s, adopt: true}]
inventory:
  masters: [{host: 10.0.0.1, storage_devices: {s: /dev/disk/by-id/b}}]
  decommission: [{host: 10.0.0.2, storage_devices: {s: /dev/disk/by-id/c}}]
`}

const sha = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// textKeys are the keys with a text of many lines that can have a secret in it,
// beside the content keys. Without the line of the key, YAML reads the text as
// a part of the value before it.
var textKeys = []string{"inline", "ssh_private_key"}

// urlKeyRe is a key with a URL, which can have a password.
var urlKeyRe = regexp.MustCompile(`(^|_)(url|uri|baseurl|metalink|endpoint)$`)

// nameKind says how a value of another key can come into a text of a plan.
type nameKind int

const (
	nameOfKey nameKind = iota // a key: without the sign behind it, the value belongs to the name
	besideText
	ofURL
)

// eachName calls visit for the texts of a node of the type t that have a
// nameKind. place is the type and the key of the text, or the type of the
// mapping whose keys can be wrong.
func eachName(n *yaml.Node, t reflect.Type, place string, beside bool, visit func(place string, kind nameKind, n *yaml.Node)) {
	n = resolveNode(n)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	switch t.Kind() {
	case reflect.Map:
		visit(place, nameOfKey, n)
	case reflect.Slice:
		for _, item := range n.Content {
			eachName(item, t.Elem(), place, beside, visit)
		}
	case reflect.String:
		if beside {
			visit(place, besideText, n)
		}
		if urlKeyRe.MatchString(place[strings.LastIndex(place, ".")+1:]) {
			visit(place, ofURL, n)
		}
	case reflect.Struct:
		// A type that reads its own mapping has its own errors for the keys.
		if reflect.PointerTo(t).Implements(unmarshalerType) {
			visit(t.Name(), nameOfKey, n)
		}
		hasText := slices.ContainsFunc(reflect.VisibleFields(t), isText)
		for _, kv := range mappingPairs(n) {
			f, _ := fieldByTag(t, kv.key.Value)
			eachName(kv.value, f.Type, t.Name()+"."+kv.key.Value, hasText && !isText(f), visit)
		}
	}
}

func isText(f reflect.StructField) bool {
	key, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")

	return isContent(f) || slices.Contains(textKeys, key)
}

// everyKey is a node with every key of the type t.
func everyKey(t reflect.Type) *yaml.Node {
	n := &yaml.Node{Kind: yaml.MappingNode}

	switch t.Kind() {
	case reflect.Pointer:
		return everyKey(t.Elem())
	case reflect.Slice:
		return &yaml.Node{Kind: yaml.SequenceNode, Content: []*yaml.Node{everyKey(t.Elem())}}
	case reflect.Struct:
		for f := range t.Fields() {
			name, opts, _ := strings.Cut(f.Tag.Get("yaml"), ",")
			switch {
			case f.Anonymous && opts == "inline":
				n.Content = append(n.Content, everyKey(f.Type).Content...)
			case name != "" && name != "-":
				n.Content = append(n.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: name}, everyKey(f.Type))
			}
		}
	case reflect.Map:
	default:
		n.Kind = yaml.ScalarNode
	}

	return n
}

// A mistake can put the value of a key into the text of another one: a sign that
// is missing after a key, the line of a key that is missing before its text, a
// password in a URL that nothing can read. The rule that then refuses the text
// does not show it.
//
// A new key of a plan that can have such a text has to come into plansOfNames.
// When its rule shows the text, the test fails: shownName, shownKey and shownURL
// are for its error.
func TestParse_ValueInAnotherTextIsNotShown(t *testing.T) {
	exceptions := []string{
		// The error of the operating system names the file. A plan with this mistake
		// has a second one: the path of a file and its text exclude each other.
		"ScriptConfig.path", "ACLPolicyConfig.rules_file",
		// The deployer does not know them yet and refuses each value.
		"ClientSettings.cni_plugins", "ClientSettings.cni_subnet",
	}

	const noValue = ": NONE" // a key in braces without a colon behind it

	missing := map[string]bool{}
	eachName(everyKey(reflect.TypeFor[DeploymentPlan]()), reflect.TypeFor[DeploymentPlan](), "", false, func(place string, _ nameKind, _ *yaml.Node) {
		missing[place] = !slices.Contains(exceptions, place)
	})

	for _, src := range plansOfNames {
		var doc yaml.Node
		if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
			t.Fatal(err)
		}
		parse := func() error {
			data, err := yaml.Marshal(&doc)
			if err != nil {
				t.Fatal(err)
			}
			_, err = Parse(bytes.ReplaceAll(data, []byte(noValue), nil), FormatYAML, ".")

			return err
		}
		if err := parse(); err != nil {
			t.Fatal(err)
		}

		eachName(&doc, reflect.TypeFor[DeploymentPlan](), "", false, func(place string, kind nameKind, n *yaml.Node) {
			delete(missing, place)
			before := *n
			check := func(text string) {
				if err := parse(); err != nil && strings.Contains(err.Error(), secretMark) && !slices.Contains(exceptions, place) {
					t.Errorf("%s with %q: the error shows the value: %v", place, text, err)
				}
				*n = before
			}

			switch kind {
			case nameOfKey:
				for _, name := range []string{"password Zq7", "password:Zq7", "Zq7!", "Zq7", "Zq7/a"} {
					n.Content = append(slices.Clip(n.Content), &yaml.Node{Kind: yaml.ScalarNode, Value: name}, &yaml.Node{Kind: yaml.ScalarNode, Value: "NONE"})
					check(name)
				}
			case besideText:
				text := n.Value + " Zq7"
				n.SetString(text)
				check(text)
			case ofURL:
				for _, url := range []string{
					"https://ci:Zq7%zz@h/x", "https://ci:Zq7@h/x y", "https:/ci:Zq7@h/x", "https://ci:Zq7", "ftp://ci:Zq7@h/x", "ci:Zq7@h/x", "ci:Zq7",
					"https://ci:{Zq7}@h/x", "http://h/x?token=Zq7", "h/x?token=Zq7",
				} {
					n.SetString(url)
					check(url)
				}
			}
		})
	}

	for place, isMissing := range missing {
		if isMissing {
			t.Errorf("no plan of plansOfNames has %s", place)
		}
	}
}
