// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"
)

// A value in the meta of a client can be anything, whatever its key says: only the
// key is shown, and the change has its name.
func TestShownHCL_MetaValues(t *testing.T) {
	const conf = "client {\n  meta {\n    \"dsn\" = \"app:%@tcp(db)/x\"\n    slack_url = \"https://hooks.example/T0/%\"\n    \"rack\" = \"r1\"\n  }\n}\n"
	text := func(secret string) string { return strings.ReplaceAll(conf, "%", secret) }
	names := hclNames(text("new"))
	node, okNode := shownHCL(text("old"), names)
	plan, okPlan := shownHCL(text("new"), names)
	const want = "client {\n  meta {\n    \"dsn\" = <not shown>\n    slack_url = <not shown>\n    \"rack\" = <not shown>\n  }\n}\n"
	if !okNode || !okPlan || node.text != want || plan.text != want {
		t.Errorf("shown\n%s\n%s", node.text, plan.text)
	}
	if got := node.differs(plan); !slices.Equal(got, []string{"client.meta.dsn", "client.meta.slack_url"}) {
		t.Errorf("hidden changes %q", got)
	}
}

// The whole way: a plan with such meta values, against nodes with other ones and
// against an apply of today.
func TestPreviewNodes_MetaValues(t *testing.T) {
	const mark = "mEtaPw7"
	c := newReadCluster(t, strings.Replace(agreePlan(machinePlan(officialRelease, joinMachine)), "      client_settings:\n",
		"      client_settings:\n        meta: {dsn: \"app:"+mark+"@tcp(db)/x\", slack_url: \"https://hooks.example/services/T0/B0/"+mark+"\", rack: r1}\n", 1))
	for _, h := range c.hosts {
		agreeHost(h)
	}
	c.apply(t)
	edited := 0
	for _, h := range c.hosts {
		for p, data := range h.files {
			if strings.Contains(string(data), mark) {
				h.files[p] = []byte(strings.ReplaceAll(string(data), mark, mark+"-old"))
				edited++
			}
		}
	}
	nodes, err := c.previewWith(t, c.runner())
	if err != nil || edited != 1 {
		t.Fatalf("%d files, error %v", edited, err)
	}
	found := false
	for _, n := range nodes {
		for _, ch := range n.Changes {
			if text := fmt.Sprintf("%+v", ch); strings.Contains(text, mark) {
				t.Errorf("%s: a meta value is shown: %s", n.Host, text)
			}
			if path.Base(ch.What) == "norca.hcl" {
				found = found || ch.Secret && slices.Equal(ch.Hidden, []string{"client.meta.dsn", "client.meta.slack_url"})
			}
		}
	}
	if !found {
		t.Errorf("no change names the values: %+v", nodes)
	}
}
