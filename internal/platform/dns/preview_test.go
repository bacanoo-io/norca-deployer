// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package dns

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// writes finds a command or a redirection that writes.
var writes = regexp.MustCompile(`\b(mktemp|mkdir|rm|mv|cp|chmod|restart) -?["$a-z0-9]|\brestart "|>\s*"`)

// The preview has every function of the script and no command that writes. That
// it decides as the script does is tested where the script runs, in every
// apply of consul_dns_script_test.go.
func TestPreviewScript(t *testing.T) {
	if !writes.MatchString(functions) {
		t.Fatal("the script writes nothing: the pattern of this test is wrong")
	}
	script := previewScript()
	for line := range strings.SplitSeq(script, "\n") {
		if t2 := strings.TrimSpace(line); writes.MatchString(line) && !strings.HasPrefix(t2, "ncd_say ") && !strings.HasPrefix(t2, "ncd_error ") {
			t.Errorf("the preview writes: %s", line)
		}
	}
	// dash applies set -e in $(...), also in a condition: the script itself
	// runs without it, and so must the preview.
	for _, enabled := range []bool{true, false} {
		steps, err := Steps(&config.ConsulDNSForwarding{Enabled: enabled}, config.InitSystemd)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(steps[0].Preview, "set +eu\n") {
			t.Errorf("enabled %t: the preview runs with set -eu", enabled)
		}
	}
	name := regexp.MustCompile(`(?m)^[a-z_]+\(\) \{$`)
	if got, want := name.FindAllString(script, -1), name.FindAllString(functions, -1); strings.Join(got, "") != strings.Join(want, "") {
		t.Errorf("functions %q, want %q", got, want)
	}
}

// The script puts long texts into files, as with pipefail a pipe fails when its
// reader ends before the writer. A preview has pipes there, so what reads them
// must read all.
func TestPreviewScript_LongDocker0(t *testing.T) {
	early := regexp.MustCompile(`\|\s*(head|grep( -\w+)* -\w*q|sed [^|]*q[;}]|awk [^|]*\bexit\b)`)
	if m := early.FindString(previewScript()); m != "" {
		t.Errorf("this ends before all of the pipe is read: %s", m)
	}
	bash, ok := shelltest.Shells(t)["bash"]
	if !ok {
		t.Skip("no bash")
	}
	const address = "4: docker0    inet %s scope global docker0"
	bin := shelltest.Commands(t, map[string]string{"ip": "echo '" + fmt.Sprintf(address, "10.230.0.1/24") + "'\n" +
		"i=0; while [ $i -lt 4096 ]; do i=$((i + 1)); echo '" + fmt.Sprintf(address, "10.231.0.1/32") + "'; done"})
	script := strings.TrimSuffix(previewScript(), "norca_consul_dns") +
		"ncd_docker_json() { :; }\nNCD_DOCKER=1 ncd_systemd=252 ncd_online=1\nncd_prepare_resolved && echo \"bridge $ncd_bridge\""
	for _, options := range [][]string{nil, {"-o", "pipefail"}} {
		out, err := shelltest.Run(t, slices.Concat(bash, options), bin, script)
		if err != nil || out != "bridge 10.230.0.1/24\n" {
			t.Errorf("bash %q: %v\n%s", options, err, out)
		}
	}
}

// What the script says after a restart is news of what will happen in a preview.
func TestPreviewScript_NothingHappened(t *testing.T) {
	const done = "docker was restarted"
	if !strings.Contains(functions, done) {
		t.Fatalf("the script does not say %q: the text of this test is wrong", done)
	}
	script := previewScript()
	if strings.Contains(script, done) || !strings.Contains(script, `ncd_say "warn docker restarts to read the dns of $ncd_daemon_json: `) {
		t.Errorf("the preview says that docker was restarted, or nothing about it:\n%s", script)
	}
}

// Over a preview the lines of the script are changes, and nothing is uploaded.
// The script itself is one of them: it stays on the node.
func TestApplyPreview(t *testing.T) {
	for name, tc := range map[string]struct {
		f    *config.ConsulDNSForwarding
		out  string
		want []string
	}{
		"on": {&config.ConsulDNSForwarding{Enabled: true}, "method dnsmasq\nchanged " + DnsmasqConf + "\nrestarted dnsmasq\n",
			[]string{"create /var/lib/norca-deployer", "create " + ScriptPath, "create " + DnsmasqConf, "run dnsmasq restarts"}},
		"off": {nil, "removed " + ResolvedDropIn + "\nrestarted systemd-resolved\nremoved " + ScriptPath + "\n",
			[]string{"create /var/lib/norca-deployer", "delete " + ResolvedDropIn, "run systemd-resolved restarts"}},
	} {
		t.Run(name, func(t *testing.T) {
			node := connector.NewFakeConnector()
			node.Files[ResolvedDropIn] = []byte("old\n")
			node.Responses["# when: "] = "norca-step yes"
			node.Responses["# preview: "+StepName+"\n"] = tc.out
			p := connector.Preview(node)
			res, err := Apply(t.Context(), p, nil, "10.0.0.1", config.InitSystemd, tc.f)
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Restarted) != 1 {
				t.Errorf("result %+v", res)
			}
			var got []string
			for _, c := range p.Changes() {
				got = append(got, string(c.Kind)+" "+c.What)
			}
			if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Errorf("changes %q, want %q", got, tc.want)
			}
			if len(node.Files) != 1 {
				t.Errorf("files %q", node.Files)
			}
		})
	}
}
