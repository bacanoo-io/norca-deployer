// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/hcl/ast"
	hclparser "github.com/hashicorp/hcl/hcl/parser"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// fillValue sets everything below v: a text, 7, true, one entry in each list and
// map. So a new field of the plan is set too.
func fillValue(v reflect.Value) {
	switch v.Kind() {
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(7)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(7)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(0.7)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillValue(v.Elem())
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fillValue(v.Index(0))
	case reflect.Map:
		key, val := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fillValue(key)
		fillValue(val)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(key, val)
	case reflect.Struct:
		for _, f := range v.Fields() {
			if f.CanSet() {
				fillValue(f)
			}
		}
	}
}

const (
	testGossipKey   = "the gossip key"
	testConsulToken = "the consul token"
)

// generatedSettings are the settings that GenerateNorcaConfig can write, with
// their values.
func generatedSettings(t *testing.T) map[string]string {
	t.Helper()
	res := map[string]string{}
	for _, role := range []string{config.ServerRoleVoter, "standby"} {
		for _, platform := range []string{"linux", "windows"} {
			for _, bind := range []string{"", "10.0.0.1", "a client"} {
				var plan config.DeploymentPlan
				fillValue(reflect.ValueOf(&plan).Elem())
				plan.Network.BindAddress = bind
				plan.Network.DynamicPorts.Min, plan.Network.DynamicPorts.Max = 21000, 22000
				node := &plan.Inventory.Masters[0]
				node.Platform, node.ServerSettings.Role = platform, role
				node.ServerSettings.Extra, node.ClientSettings.Extra = "", ""
				node.ClientSettings.Drivers = []string{"docker", "exec", "exec2", "java", "qemu", "raw_exec"}
				opts := GenOptions{}
				fillValue(reflect.ValueOf(&opts).Elem())
				opts.GossipKey, opts.ConsulToken = testGossipKey, testConsulToken
				opts.RestoreFirstServer = false // it only leaves settings out
				text := GenerateNorcaConfig(node, &plan, storage.ResolveNodePaths(node, &plan), bind != "a client", opts)
				file, err := hclparser.Parse([]byte(text))
				if err != nil {
					t.Fatalf("%v\n%s", err, text)
				}
				settingsOf(file.Node.(*ast.ObjectList), "", res)
			}
		}
	}
	return res
}

func settingsOf(list *ast.ObjectList, parent string, res map[string]string) {
	for _, item := range list.Items {
		name := strings.TrimPrefix(parent+"."+item.Keys[0].Token.Value().(string), ".")
		switch v := item.Val.(type) {
		case *ast.ObjectType:
			settingsOf(v.List, name, res)
		case *ast.LiteralType:
			res[name] = v.Token.Text
		default:
			res[name] = "[]"
		}
	}
}

// Everything that the generator writes is either shown or named here, so nobody can
// forget a new setting: this test fails until somebody decides about it. Until then
// its value is not shown.
func TestPlainSettings(t *testing.T) {
	// The values that a plan does not show, and why.
	hidden := map[string]string{
		"server.encrypt":                      "the gossip key",
		"consul.token":                        "the token of the agents",
		"server.admission.webhook.url":        "the path of a URL can be a secret",
		"server.autoscaler.apm.args":          "of a program that the user has",
		"server.autoscaler.apm.config.x":      "the credentials of a metrics server",
		"server.autoscaler.strategy.args":     "of a program that the user has",
		"server.autoscaler.strategy.config.x": "of a program that the user has",
		"client.meta.x":                       "a user puts anything there, under any name",
	}
	if len(secretSettings) != len(hidden) {
		t.Errorf("secretSettings has %d names, this test %d", len(secretSettings), len(hidden))
	}
	got := generatedSettings(t)
	var missing []string
	for name, value := range got {
		if !plainSettings[name] && hidden[name] == "" {
			missing = append(missing, name)
		}
		if value == fmt.Sprintf("%q", testGossipKey) || value == fmt.Sprintf("%q", testConsulToken) {
			if plainSettings[name] {
				t.Errorf("%s holds a secret and is shown", name)
			}
		}
	}
	slices.Sort(missing)
	if len(missing) > 0 {
		t.Errorf("the generator writes settings that plainSettings does not have. Add those that are never a secret there, and the others to this test:\n%s", strings.Join(missing, "\n"))
	}
	for _, name := range slices.Sorted(maps.Keys(plainSettings)) {
		if _, ok := got[name]; !ok {
			t.Errorf("%s is in plainSettings, and the generator does not write it", name)
		}
	}
	for name := range hidden {
		if setting := strings.TrimSuffix(name, ".x"); !secretSettings[setting] {
			t.Errorf("%s is not in secretSettings", setting)
		}
		if _, ok := got[name]; !ok || plainSettings[name] {
			t.Errorf("%s: written by the generator %t, shown %t", name, ok, plainSettings[name])
		}
	}
	if got["server.encrypt"] != fmt.Sprintf("%q", testGossipKey) || got["consul.token"] != fmt.Sprintf("%q", testConsulToken) {
		t.Error("the secrets are not where this test looks for them")
	}
}

// A file that nobody named here is a secret as a whole, and so is one that only its
// owner may read.
func TestSecretKind(t *testing.T) {
	plan := loadPlan(t, agreePlan(machinePlan(officialRelease, joinMachine)))
	node := &plan.Inventory.Masters[0]
	tg := &target{node: node, paths: storage.ResolveNodePaths(node, plan)}
	for _, tt := range []struct {
		path          string
		before, after os.FileMode
		want          secretKind
	}{
		{"/etc/norca/norca.hcl", 0o600, 0o600, secretLines},
		{"/etc/norca/other.hcl", 0o644, 0o644, secretWhole},
		{"/etc/norca/tls/server-key.pem", 0o600, 0o600, secretWhole},
		{"/etc/norca/docker-auth.json", 0o600, 0o600, secretWhole},
		{"/etc/libvirt/libvirtd.conf", 0o644, 0o644, secretWhole},
		{"/var/lib/norca-deployer/scripts/early.sh", 0o700, 0o700, secretWhole},
		{"/etc/apt/auth.conf.d/norca-docker.conf", 0o600, 0o600, secretWhole},
		{"/etc/systemd/system/norca.service", 0o644, 0o644, secretWords},
		{"/etc/systemd/system/norca.service", 0o600, 0o644, secretWhole},
		{"/etc/apt/sources.list.d/norca-docker.sources", 0, 0o644, secretWords},
		{"/etc/yum.repos.d/norca-docker.repo", 0o644, 0o644, secretWords},
		{"/etc/yum.repos.d/norca-docker.repo", 0o644, 0o600, secretWhole},
		{"/etc/yum.repos.d/other.repo", 0o644, 0o644, secretWhole},
		{"/etc/sysctl.d/99-norca-production.conf", 0o644, 0o644, secretWords},
		{"/etc/modules-load.d/norca-vm.conf", 0o644, 0o644, secretWords},
	} {
		if got := tg.secretKind(connector.NodeChange{What: tt.path, BeforeMode: tt.before, AfterMode: tt.after}); got != tt.want {
			t.Errorf("%s (%04o to %04o): got %d, want %d", tt.path, tt.before, tt.after, got, tt.want)
		}
	}
}

// Of a norca.hcl on a node only the values of known settings are shown, whatever
// somebody wrote into it.
func TestShownHCL(t *testing.T) {
	const no = notShown
	for _, tt := range []struct{ name, text, want string }{
		{"a known setting", "client {\n  gc_disk_usage_threshold = 80\n}\n", "client {\n  gc_disk_usage_threshold = 80\n}\n"},
		{"a secret", "server {\n  encrypt          = \"k\"\n}\n", "server {\n  encrypt          = " + no + "\n}\n"},
		{"without quotes and spaces", "consul{token=5}", "consul{token=" + no + "}"},
		{"other letters", "Consul {\n Token = \"k\"\n}\n", "Consul {\n Token = " + no + "\n}\n"},
		{"as an object", "consul = {\n \"token\" = \"k\"\n}\n", "consul = {\n \"token\" = " + no + "\n}\n"},
		{"as a list of objects", "consul = [{\n token = \"k\"\n}]\n", "consul = " + no + "\n " + no + "\n" + no + "\n"},
		{"an unknown block", "vault \"k\" {\n  address = \"a\"\n  b = true\n}\n", no + " {\n  address = " + no + "\n  " + no + " = " + no + "\n}\n"},
		{"a known name in another block", "vault {\n  region = \"k\"\n}\n", no + " {\n  region = " + no + "\n}\n"},
		{"a list", "client {\n dns {\n  recursors = [\"1.1.1.1\", \"2\",\n   \"3\"]\n }\n}\n", "client {\n dns {\n  recursors = [\"1.1.1.1\", \"2\",\n   \"3\"]\n }\n}\n"},
		{"an unknown list", "x = [\"k\",\n \"l\"]\n", no + " = " + no + "\n " + no + "\n"},
		{"credentials to find the servers", "client {\n server_join {\n  retry_join = [\"a\", \"provider=aws secret_access_key=k\"]\n }\n}\n",
			"client {\n server_join {\n  retry_join = " + no + "\n }\n}\n"},
		{"several lines", "region = <<EOF\nk\nregion = \"l\"\nEOF\nname = \"n\"\n", "region = " + no + "\n" + no + "\n" + no + "\n" + no + "\nname = \"n\"\n"},
		{"a comment", "# encrypt = \"k\"\nname = \"n\" # k\n/* k\nname = \"k\" */\n// k", no + "\nname = \"n\" " + no + "\n" + no + "\n" + no + "\n" + no},
		{"a comment in a list", "client {\n dns {\n  recursors = [\"1\", # k\n  \"2\"]\n }\n}\n", "client {\n dns {\n  recursors = [\"1\"" + no + "\n  \"2\"]\n }\n}\n"},
		{"a comment of the deployer", "# Norca Agent Configuration - Generated by norca-deployer\n", "# Norca Agent Configuration - Generated by norca-deployer\n"},
		{"meta", "client {\n meta {\n  \"rack\" = \"r1\"\n  \"db_password\" = \"k\"\n  \"k k\" = \"r\"\n  \"kkk\" = \"r\"\n }\n}\n",
			"client {\n meta {\n  \"rack\" = " + no + "\n  \"db_password\" = " + no + "\n  " + no + " = " + no + "\n  " + no + " = " + no + "\n }\n}\n"},
		{"the line breaks of Windows", "name = \"n\"\r\nx = 1\r\n", "name = \"n\"\r\n" + no + " = " + no + "\r\n"},
		{"not only ASCII", "name = \"é\" # é\nx = \"é\"\nname = \"ö\"\n", "name = \"é\" " + no + "\n" + no + " = " + no + "\nname = \"ö\"\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := shownHCL(tt.text, map[string]bool{"rack": true, "db_password": true})
			if !ok || got.text != tt.want {
				t.Errorf("ok %t, got\n%s\nwant\n%s", ok, got.text, tt.want)
			}
		})
	}
	for _, text := range []string{"key", "-----BEGIN PRIVATE KEY-----\nMIIB\n", "c2VjcmV0cw==\n", "server {", "{\"consul\": {\"token\": \"k\"}}", "x = \"\\q\"\n\"\\q\" = 1", "a = \"b", "a = ${", "\"\\q\" { }"} {
		if got, ok := shownHCL(text, nil); ok {
			t.Errorf("%q is no HCL, and shown as %q", text, got.text)
		}
	}
}

// Whatever a node has as its norca.hcl, a value that no setting of the plan has is
// not shown.
func FuzzShownHCL(f *testing.F) {
	const secret = "Zq8vX2"
	for _, s := range []string{"consul {\n token = \"%\"\n}\n", "x = [\"%\", { a = \"%\" }]\n", "a = <<E\n%\nE\n", "# %\n", "a \"%\" { b = 1 }", "a = \"${ \"%\" }\"\n", "client { options { \"a\" = \"%\" } }"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, text string) {
		got, ok := shownHCL(strings.ReplaceAll(text, "%", "\""+secret+"\""), nil)
		if ok && strings.Count(got.text, "\n") != strings.Count(text, "\n") {
			t.Errorf("other lines: %q", got.text)
		}
		got, ok = shownHCL("vault {\n token = \""+secret+"\"\n}\n"+strings.ReplaceAll(text, secret, ""), nil)
		if ok && strings.Contains(got.text, secret) {
			t.Errorf("shown: %q", got.text)
		}
	})
}

func TestShownConfig_Differs(t *testing.T) {
	texts := func(a, b string) []string {
		x, okA := shownHCL(a, nil)
		y, okB := shownHCL(b, nil)
		if !okA || !okB {
			t.Fatal("no HCL")
		}
		return x.differs(y)
	}
	a := "server {\n  encrypt = \"old\"\n}\nconsul {\n  token = \"t\"\n}\n# by hand\n"
	b := "server {\n  encrypt = \"new\"\n}\nconsul {\n  token = \"t\"\n}\nname = \"n\"\n"
	if got, want := texts(a, b), []string{"server.encrypt", "a comment"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := texts(a, a); len(got) != 0 {
		t.Errorf("the same text: %q", got)
	}
}

func TestShownWords(t *testing.T) {
	const no = notShown
	plan := "[Service]\nExecStart=/usr/local/bin/norca agent -config=/etc/norca.d/norca.hcl\nLimitNOFILE=65536\nRestart=on-failure\ntcp dport 4646 accept\nURIs: https://repo.example/deb\n"
	for line, want := range map[string]string{
		"[Service]":         "[Service]",
		"LimitNOFILE=1024":  "LimitNOFILE=1024",
		"Restart=always":    "Restart=" + no,
		"Environment=A=b":   no,
		"# hunter2":         no,
		"":                  "",
		"  ":                "  ",
		"hunter2":           no,
		"Restart=hunter2 4": "Restart=" + no + " " + no,
		"ExecStart=/usr/local/bin/norca agent -config=/etc/norca.d/norca.hcl -x hunter2 -y=\"a b\"": "ExecStart=/usr/local/bin/norca agent -config=/etc/norca.d/norca.hcl " +
			no + " " + no + " " + no + "=\"" + no + " " + no + "\"",
		"tcp dport 22 ip saddr 10.0.0.0/8 accept": "tcp dport 22 " + no + " " + no + " 10.0.0.0/8 accept",
		"tcp fe80::1%hunter2":                     "tcp " + no,
		"URIs: https://u:hunter2@repo.example/":   "URIs: " + no,
		"\tRestart=on-failure\r":                  "\tRestart=on-failure\r",
	} {
		if got := shownWords(line+"\n", plan); got != want+"\n" {
			t.Errorf("%q: got %q, want %q", line, got, want+"\n")
		}
	}
	if got := shownWords("[Service]\nhunter2", plan); got != "[Service]\n"+no {
		t.Errorf("without a line break at the end: %q", got)
	}
}
