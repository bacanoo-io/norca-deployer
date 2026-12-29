// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// planSecretMark is in each secret of TestPlanOutput_NoSecret.
const planSecretMark = "Zq7Mark"

// secretPlan has a secret in every place that a plan can have one, and that
// reaches a node.
func secretPlan() string {
	text := strings.NewReplacer(
		"        pin_priority: 600", "        pin_priority: 600\n        auth: {username: u, password: "+planSecretMark+"-apt}",
		"  masters:\n    - host: 10.0.0.1\n      hostname: s1\n", `  masters:
    - host: 10.0.0.1
      hostname: s1
      connection: {ssh_password: `+planSecretMark+`-ssh, become_password: `+planSecretMark+`-become}
      server_settings:
        extra: |
          license = "`+planSecretMark+`-server-extra"
`,
		"      client_settings:\n", `      client_settings:
        meta: {rack: r1, db_password: `+planSecretMark+`-meta}
        extra: |
          vault { token = "`+planSecretMark+`-client-extra" }
        drivers: [docker]
        driver_options: {docker: {auth: {config_file: docker.json}}}
`,
		"name: early, phase: pre_install, interpreter: sh, inline: 'true'", "name: early, phase: pre_install, interpreter: sh, inline: 'echo "+planSecretMark+"-script', env: {API_KEY: "+planSecretMark+"-env}",
	).Replace(agreePlan(machinePlan(officialRelease, joinMachine)))
	return text + `consul: {token_file: consul.token}
admission:
  webhooks:
    - {name: policy, url: "https://policy.internal/review?code=` + planSecretMark + `-webhook"}
autoscaler:
  enabled: true
  apms:
    - {name: prom, driver: prometheus, args: ["-key=` + planSecretMark + `-arg"], config: {address: "http://prom:9090", basic.password: ` + planSecretMark + `-apm}}
`
}

// nodeSecrets are forms in which a file of a node has a secret that the plan does
// not know.
func nodeSecrets() []string {
	old := planSecretMark + "-old\"'$x"
	quoted, _ := json.Marshal(old)
	return []string{
		old, string(quoted), "password: " + old, "export TOKEN=" + connector.ShellQuote(old),
		base64.StdEncoding.EncodeToString([]byte(old)), "-----BEGIN PRIVATE KEY-----\n" + planSecretMark + "/line\n-----END PRIVATE KEY-----",
		"\x1b[31m" + planSecretMark, "# " + planSecretMark,
	}
}

// noPlanSecret looks for the mark in what a plan says, in each encoding.
func noPlanSecret(t *testing.T, what string, res ...any) {
	t.Helper()
	data, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data) + fmt.Sprintf("%+v", res)
	forms := slices.Concat(quoted(planSecretMark), base64Forms(planSecretMark))
	forms = append(forms, planSecretMark, strings.ToLower(planSecretMark), firstApply, issuedByApply)
	for _, s := range forms {
		if i := strings.Index(text, s); i >= 0 {
			t.Errorf("%s: %q is in the result: ...%s...", what, s, text[max(0, i-200):min(len(text), i+60)])
		}
	}
	if i := strings.IndexAny(fmt.Sprintf("%+v", res), "\x1b\r\x00"); i >= 0 {
		t.Errorf("%s: a control character is in the result", what)
	}
}

// No secret of the plan and none of a node reaches what a plan says: not in a
// difference, an error, a warning or a name.
func TestPlanOutput_NoSecret(t *testing.T) {
	c := newReadCluster(t, secretPlan())
	for name, content := range map[string]string{
		"consul.token": planSecretMark + "-consul\n",
		"docker.json":  dockerConfig(planSecretMark + "-docker"),
	} {
		if err := os.WriteFile(filepath.Join(c.plan.BaseDir(), name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, h := range c.hosts {
		agreeHost(h)
	}
	run := func(what string) []NodePlan {
		t.Helper()
		var nodes []NodePlan
		for _, full := range []bool{false, true} {
			r := c.runner()
			r.FullDiff = full
			var err error
			nodes, err = c.previewWith(t, r)
			noPlanSecret(t, what, nodes, r.Notes(), fmt.Sprint(err))
		}
		return nodes
	}
	run("a new cluster")
	c.apply(t)
	for _, n := range run("after the apply") {
		if got := counted(n); len(got) > 0 || n.Error != "" {
			t.Errorf("after the apply: %s: %q, error %q", n.Host, got, n.Error)
		}
	}

	was := map[string]map[string][]byte{}
	for host, h := range c.hosts {
		was[host] = map[string][]byte{}
		for p, data := range h.files {
			was[host][p] = slices.Clone(data)
		}
	}
	set := func(f func(p, text string) string) {
		for host, h := range c.hosts {
			for p, data := range was[host] {
				h.files[p] = data
				if compared(p) {
					h.files[p] = []byte(f(p, string(data)))
				}
			}
		}
	}
	for i, s := range nodeSecrets() {
		set(func(_, text string) string { return s + "\n" + text })
		run(fmt.Sprintf("secret %d before each file", i))
		set(func(_, text string) string { return strings.ReplaceAll(text, "\n", " "+s+"\n") })
		run(fmt.Sprintf("secret %d after each line", i))
	}

	// norca.hcl stays HCL, so it is shown, with the values of an earlier plan.
	diffs := 0
	set(func(p, text string) string {
		if path.Base(p) != "norca.hcl" {
			return text
		}
		text = strings.ReplaceAll(text, planSecretMark, planSecretMark+"-earlier")
		text = strings.Replace(text, `datacenter = "`, `datacenter = "old-`, 1)
		return text + "\n# " + planSecretMark + "\ntelemetry { key = \"" + planSecretMark + "\" }\n" + planSecretMark + " = 1\nname = <<E\n" + planSecretMark + "\nE\n"
	})
	for _, n := range run("another norca.hcl") {
		for _, ch := range n.Changes {
			if path.Base(ch.What) != "norca.hcl" {
				continue
			}
			diffs++
			text := strings.Join(diffText(ch.Diff), "\n")
			if !strings.Contains(text, `"old-`) || !strings.Contains(text, notShown) || !ch.Secret || len(ch.Hidden) == 0 {
				t.Errorf("%s: %+v", n.Host, ch)
			}
		}
	}
	if diffs != 2 {
		t.Errorf("%d differences of norca.hcl, want 2", diffs)
	}

	// Errors with a secret in them, of each host and at each command.
	set(func(_, text string) string { return text })
	for _, h := range c.hosts {
		answerFirst(h, func(cmd string) (string, error, bool) {
			if strings.HasPrefix(cmd, "sha256sum ") || strings.HasPrefix(cmd, "# preview: ") {
				return "", errors.New("sh: PASSWORD=" + planSecretMark + "-old: " + planSecretMark + "-become\x1b[2J https://u:" + planSecretMark + "@h/: failed"), true
			}
			return "", nil, false
		})
	}
	failed := 0
	for _, n := range run("a node that fails") {
		if n.Error != "" {
			failed++
		}
	}
	if failed == 0 {
		t.Error("no node has the error of its commands")
	}
}

// A mirror whose URL has a login, and that does not answer as it should: the URL is
// in the refusal and in the error of each node, without the password.
func TestPreviewNodes_DownloadLogin(t *testing.T) {
	c := newReadCluster(t, twoClientsPlan)
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	c.plan.Release = config.ReleaseConfig{Version: "v0.2.0", Source: config.ReleaseCustomURL, DownloadBaseURL: "http://ci:" + planSecretMark + "-url@" + host}
	r := c.runner()
	nodes, err := c.previewWith(t, r)
	if err != nil {
		t.Fatal(err)
	}
	notes := r.Notes()
	noPlanSecret(t, "a download that fails", nodes, notes)
	const at = notShown + "@"
	if len(notes.Refusals) != 1 || !strings.Contains(notes.Refusals[0].Reason, at+host) {
		t.Errorf("refusals %q", notes.Refusals)
	}
	for _, n := range nodes {
		if !strings.Contains(n.Error, at+host) {
			t.Errorf("%s: error %q", n.Host, n.Error)
		}
	}
}

// What the user sees of an update: the lines that change, how many more, and that
// something differs which is not shown.
func TestPreviewNodes_Diff(t *testing.T) {
	const conf, sysctl = "/etc/norca/norca.hcl", "/etc/sysctl.d/99-norca-production.conf"
	c := newReadCluster(t, agreePlan(machinePlan(officialRelease, joinMachine)))
	for _, h := range c.hosts {
		agreeHost(h)
	}
	c.apply(t)
	h := c.hosts["10.0.0.1"]
	edit := func(p, from, to string) {
		t.Helper()
		if !strings.Contains(string(h.files[p]), from) {
			t.Fatalf("%s has no %q:\n%s", p, from, h.files[p])
		}
		h.files[p] = []byte(strings.Replace(string(h.files[p]), from, to, 1))
	}
	change := func(r *Runner, what string) PlanChange {
		t.Helper()
		nodes, err := c.previewWith(t, r)
		if err != nil {
			t.Fatal(err)
		}
		n := nodeOf(t, nodes, "10.0.0.1")
		i := slices.IndexFunc(n.Changes, func(ch PlanChange) bool { return ch.What == what })
		if i < 0 {
			t.Fatalf("no change of %s in %+v", what, n)
		}
		return n.Changes[i]
	}

	edit(sysctl, "vm.swappiness = 1\n", "vm.swappiness = 60\n")
	got := change(c.runner(), sysctl)
	if text := diffText(got.Diff); !slices.Equal(text, []string{"-vm.swappiness = 60", "+vm.swappiness = 1"}) || got.Secret || got.DiffCut {
		t.Errorf("a setting: %+v", got)
	}

	edit(conf, "encrypt", "encrypt = \"old\" #")
	got = change(c.runner(), conf)
	if !got.Secret || !slices.Contains(got.Hidden, "server.encrypt") {
		t.Errorf("another gossip key: %+v", got)
	}

	h.files[sysctl] = []byte(strings.Repeat("vm.swappiness = 7\n", 100))
	if got = change(c.runner(), sysctl); len(got.Diff) != maxDiffLines || !got.DiffCut {
		t.Errorf("many lines: %d, more %t", len(got.Diff), got.DiffCut)
	}
	r := c.runner()
	r.FullDiff = true
	if got = change(r, sysctl); len(got.Diff) <= 100 || got.DiffCut {
		t.Errorf("all lines: %d, more %t", len(got.Diff), got.DiffCut)
	}

	h.files[sysctl] = []byte("vm\x00")
	if got = change(c.runner(), sysctl); got.Diff != nil || got.Secret {
		t.Errorf("no text: %+v", got)
	}
}
