// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package scripts

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// previewRun runs the scripts over a preview and returns the changes, each as
// "kind: what", with "(every time)" for one that runs at each apply.
func previewRun(t *testing.T, n *connector.FakeConnector, plan *config.DeploymentPlan, platform string) []string {
	t.Helper()
	files, commands := fmt.Sprint(n.Files, n.Modes, n.Dirs), len(n.Commands)
	p := connector.Preview(n)
	node := &config.NodeConfig{Host: "10.0.0.1", Platform: platform}
	resolve := func(v string) (string, error) { return strings.Replace(v, "!enc:x", "s3cret", 1), nil }
	if err := Run(p, plan, config.PhasePreInstall, Target{Node: node, Family: "debian"}, resolve); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(n.Files, n.Modes, n.Dirs); got != files {
		t.Errorf("the preview changed the node: %s, was %s", got, files)
	}
	for _, cmd := range n.Commands[commands:] {
		if strings.HasPrefix(cmd, "set -a") || strings.HasPrefix(cmd, "rm ") {
			t.Errorf("the preview ran %q", cmd)
		}
	}
	var res []string
	for _, c := range p.Changes() {
		if text := fmt.Sprintf("%s %+v", c.What, c); strings.Contains(text, "s3cret") || strings.Contains(string(c.After), "s3cret") {
			t.Errorf("a secret of the environment is in the change %q", c.What)
		}
		s := string(c.Kind) + ": " + c.What
		if c.EveryTime {
			s += " (every time)"
		}
		res = append(res, s)
	}
	return res
}

// A script that is new or changed runs; one that ran does not. The environment
// and the marker are never in a preview.
func TestRun_Preview(t *testing.T) {
	plan := &config.DeploymentPlan{Scripts: []config.ScriptConfig{
		{Name: "disk", Phase: config.PhasePreInstall, Inline: "echo disk\n", Env: map[string]string{"TOKEN": "!enc:x"}},
		{Name: "tune", Phase: config.PhasePreInstall, Inline: "echo tune\n", Always: true},
	}}
	n := connector.NewFakeConnector()
	want := func(when string, want ...string) {
		t.Helper()
		if got := previewRun(t, n, plan, "linux"); !slices.Equal(got, want) {
			t.Errorf("%s:\n got %q\nwant %q", when, got, want)
		}
	}
	const always = "run: script tune runs (every time)"
	want("a new node", "create: "+ScriptPath("disk"), "run: script disk runs", "create: "+ScriptPath("tune"), always)

	node := &config.NodeConfig{Host: "10.0.0.1", Platform: "linux"}
	if err := Run(n, plan, config.PhasePreInstall, Target{Node: node, Family: "debian"}, nil); err != nil {
		t.Fatal(err)
	}
	// The apply above has another value of the secret.
	want("another environment", "run: script disk runs", always)
	n.Files[MarkerPath("disk")] = []byte(digestOf(t, plan))
	want("after the apply", always)
	plan.Scripts[0].Inline = "echo disk 2\n"
	want("another text", "update: "+ScriptPath("disk"), "run: script disk runs", always)
}

func digestOf(t *testing.T, plan *config.DeploymentPlan) string {
	t.Helper()
	p, err := Prepare(plan, &plan.Scripts[0], func(v string) (string, error) { return strings.Replace(v, "!enc:x", "s3cret", 1), nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	return p.Digest + "\n"
}

// On Windows no file changes its owner in a preview. The directories are the
// deployer's own, but a right that somebody gave there by hand is named.
func TestRun_PreviewWindows(t *testing.T) {
	plan := &config.DeploymentPlan{Scripts: []config.ScriptConfig{{Name: "prep", Phase: config.PhasePreInstall, Inline: "Write-Output 1\n"}}}
	n := connector.NewFakeConnector()
	n.Handler = func(cmd string) (string, error, bool) {
		if !strings.Contains(cmd, "\nsecure_dir ") {
			return "", nil, false
		}
		return "changed " + WindowsStateDir + "\r\n", nil, true
	}
	want := []string{"create: " + WindowsStateDir + `\prep.ps1`, "run: script prep runs"}
	if got := previewRun(t, n, plan, "windows"); !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	n.Dirs[WindowsStateDir] = 0
	if got, want := previewRun(t, n, plan, "windows"), append([]string{"update: rights: " + WindowsStateDir}, want...); !slices.Equal(got, want) {
		t.Errorf("a right by hand: got %q, want %q", got, want)
	}
	for _, cmd := range n.Commands {
		if strings.Contains(cmd, "own_file") {
			t.Errorf("the preview ran %q", cmd)
		}
	}
}
