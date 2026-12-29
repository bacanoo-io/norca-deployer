// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/platform/tuning"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// lineDiff is the difference of two texts without a secret.
func lineDiff(before, after string, context, limit int) ([]DiffLine, bool) {
	d := shownDiff(diffLines(before, after, context), newRedactor(nil), limit)
	return d.lines, d.cut
}

const norcaHCL = "/etc/norca/norca.hcl"

// changeOf is what a plan shows of the file at path, which the node has as before
// and the plan as after.
func changeOf(t *testing.T, path, before, after string, set ...func(*connector.NodeChange)) PlanChange {
	t.Helper()
	r, tg := planTarget(t)
	c := connector.NodeChange{Kind: connector.ChangeUpdate, What: path, Before: []byte(before), After: []byte(after), BeforeMode: 0o644, AfterMode: 0o644}
	for _, f := range set {
		f(&c)
	}
	return r.planChange(tg, c, r.redactor())
}

func planTarget(t *testing.T) (*Runner, *target) {
	t.Helper()
	r := NewRunner(loadPlan(t, agreePlan(machinePlan(officialRelease, joinMachine))), nil)
	node := &r.plan.Inventory.Masters[0]
	return r, &target{node: node, paths: storage.ResolveNodePaths(node, r.plan)}
}

// What changes and is not shown has its name, also beside something that is shown.
func TestPlanChange_HiddenIsNamed(t *testing.T) {
	const conf = "server {\n  backup {\n    destination {\n      endpoint = \"https://s3.example/x?sig=%s\"\n    }\n  }\n}\nname = \"%s\"\n"
	text := func(sig, name string) string {
		return strings.Replace(strings.Replace(conf, "%s", sig, 1), "%s", name, 1)
	}
	const setting = "server.backup.destination.endpoint"
	for _, tt := range []struct {
		name          string
		path          string
		before, after string
		diff, hidden  []string
	}{
		{"alone", norcaHCL, text("old1", "a"), text("new1", "a"), nil, []string{setting}},
		{"beside a name", norcaHCL, text("old1", "a"), text("new1", "b"), []string{`-name = "a"`, `+name = "b"`}, []string{setting}},
		{"with another host", norcaHCL, text("old1", "a"), strings.Replace(text("new1", "a"), "s3.", "s4.", 1),
			[]string{`-      endpoint = "https://s3.example/x?<not shown>"`, `+      endpoint = "https://s4.example/x?<not shown>"`}, nil},
		{"in a unit", "/etc/systemd/system/norca.service", "A=1\nURL=https://a.example/?sig=b\n", "A=2\nURL=https://a.example/?sig=new1x\nX=b\n",
			[]string{"-A=1", "+A=2", "+X=b"}, []string{"URL"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := changeOf(t, tt.path, tt.before, tt.after)
			if !got.Secret || !slices.Equal(diffText(got.Diff), tt.diff) || !slices.Equal(got.Hidden, tt.hidden) {
				t.Errorf("got %+v", got)
			}
		})
	}
	if got := changeOf(t, norcaHCL, text("s", "a"), text("s", "b")); got.Secret || got.Hidden != nil || len(got.Diff) != 2 {
		t.Errorf("only the name: %+v", got)
	}
}

// A file that differs never looks as if it did not, also when nobody knows where.
func TestPlanChange_Differs(t *testing.T) {
	r, _ := planTarget(t)
	if got := r.cleanChange(changeDraft{compared: true}, r.redactor()); !got.Secret {
		t.Errorf("got %+v", got)
	}
}

// Another mode is told also when the content changes.
func TestPlanChange_ModeOfAnUpdate(t *testing.T) {
	modes := func(before, after os.FileMode) func(*connector.NodeChange) {
		return func(c *connector.NodeChange) { c.BeforeMode, c.AfterMode = before, after }
	}
	const path = tuning.SysctlConfigPath
	for _, tt := range []struct {
		set  func(*connector.NodeChange)
		want string
	}{
		{modes(0o666, 0o600), "mode 0666 becomes 0600"},
		{modes(0o644, 0o644), ""},
		{modes(0, 0o644), ""}, // Windows has none
		{func(c *connector.NodeChange) { modes(0o666, 0o600)(c); c.Detail = "issued" }, "issued, mode 0666 becomes 0600"},
		{func(c *connector.NodeChange) { modes(0o666, 0o600)(c); c.Kind = connector.ChangeMode }, "mode 0666 becomes 0600"},
	} {
		if got := changeOf(t, path, "a\n", "b\n", tt.set); got.Detail != tt.want {
			t.Errorf("got %q, want %q", got.Detail, tt.want)
		}
	}
}

// Of a long line the part is shown that differs.
func TestPlanChange_LongLine(t *testing.T) {
	long := "x = " + strings.Repeat("ab ", 200)
	got := changeOf(t, tuning.SysctlConfigPath, long+"1 "+long, long+"2 "+long)
	if len(got.Diff) != 2 {
		t.Fatalf("got %+v", got)
	}
	for i, want := range []string{"1", "2"} {
		text := got.Diff[i].Text
		if !strings.HasPrefix(text, "<cut> ") || !strings.HasSuffix(text, " <cut>") || !strings.Contains(text, "ab "+want+" x") || len(text) > maxDiffText+20 {
			t.Errorf("%q", text)
		}
	}
	got = changeOf(t, tuning.SysctlConfigPath, "x 1 "+long, "x 2 "+long)
	if len(got.Diff) != 2 || !strings.HasPrefix(got.Diff[0].Text, "x 1 ") || !strings.HasPrefix(got.Diff[1].Text, "x 2 ") {
		t.Errorf("a difference at the beginning: %+v", got)
	}
}

// Without a difference to show there is a reason.
func TestPlanChange_NoDiff(t *testing.T) {
	const sysctl = tuning.SysctlConfigPath
	large := func(c *connector.NodeChange) { c.Before = nil }
	for _, tt := range []struct {
		name, path, before, after string
		set                       func(*connector.NodeChange)
		detail                    string
		secret                    bool
	}{
		{"no text", sysctl, "a\x00", "b", nil, "it is no text", false},
		{"no text in the plan", sysctl, "a", "b\xff", nil, "it is no text", false},
		{"large", sysctl, "", "b", large, "it is larger than 1 MiB", false},
		{"a key", "/etc/norca/tls/server-key.pem", "a", "b", nil, "", true},
		{"no HCL", norcaHCL, "a {", "name = \"n\"\n", nil, "the file of the node is no HCL that can be shown", true},
		{"a large norca.hcl", norcaHCL, strings.Repeat("# a\n", 70000), "name = \"n\"\n", nil, "the file of the node is larger than 256 KiB", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			set := tt.set
			if set == nil {
				set = func(*connector.NodeChange) {}
			}
			got := changeOf(t, tt.path, tt.before, tt.after, set)
			if got.Diff != nil || got.Detail != tt.detail || got.Secret != tt.secret {
				t.Errorf("got %+v", got)
			}
		})
	}
}

// A norca.hcl that somebody made to stop the plan costs little and shows nothing.
func TestPlanChange_HostileHCL(t *testing.T) {
	const plan = "name = \"n\"\n"
	for name, text := range map[string]string{
		"nested blocks":          strings.Repeat("a{", 100<<10),
		"and closed":             strings.Repeat("a{", 60<<10) + strings.Repeat("}", 60<<10),
		"closed in a comment":    strings.Repeat("a{#}\n", 40<<10) + strings.Repeat("}", 40<<10),
		"closed in a text":       strings.Repeat("a \"}\" {\n", 20<<10) + strings.Repeat("}", 20<<10),
		"a few closed":           strings.Repeat("a{#}\n", maxHCLDepth+1) + strings.Repeat("}", maxHCLDepth+1),
		"nested lists":           "a=" + strings.Repeat("[", 100<<10),
		"objects in lists":       "a=" + strings.Repeat("[{a=", 50<<10),
		"too many settings":      strings.Repeat("a=1\n", 60<<10),
		"over the size":          strings.Repeat("a=1\n", 1<<18),
		"many settings":          strings.Repeat("a=1\n", maxHCLSettings-1),
		"many long values":       strings.Repeat("a=\""+strings.Repeat("x", 44)+"\"\n", maxHCLSettings-1),
		"many comments":          strings.Repeat("#\n", 100<<10),
		"many names in a client": "client {\n" + strings.Repeat("name = 1\n", maxHCLSettings-2) + "}\n",
	} {
		t.Run(name, func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			start := time.Now()
			got := changeOf(t, norcaHCL, text, plan)
			d := time.Since(start)
			runtime.ReadMemStats(&after)
			if shown := strings.HasPrefix(name, "many "); !got.Secret || (got.Detail == "") != shown {
				t.Errorf("got %+v", got)
			}
			// The sum of all that was allocated. A file at a limit takes some 130 MB. One
			// more regular expression for each line shows only with -race, where they
			// keep nothing for the next line: that was 1036 MB.
			mb := (after.TotalAlloc - before.TotalAlloc) >> 20
			t.Logf("%d MB in %s", mb, d)
			if mb > 400 || d > 10*time.Second {
				t.Error("it costs too much")
			}
		})
	}
}

// A node whose comparison panics is not compared, and the others are.
func TestPreviewNodes_Panic(t *testing.T) {
	c := newReadCluster(t, agreePlan(machinePlan(officialRelease, joinMachine)))
	for _, h := range c.hosts {
		agreeHost(h)
	}
	c.apply(t)
	const bad = "10.0.0.1"
	answerFirst(c.hosts[bad], func(cmd string) (string, error, bool) {
		if strings.HasPrefix(cmd, "# preview: ") {
			panic("PASSWORD=" + planSecretMark)
		}
		return "", nil, false
	})
	nodes, err := c.previewWith(t, c.runner())
	if err != nil {
		t.Fatal(err)
	}
	noPlanSecret(t, "a panic", nodes)
	for _, n := range nodes {
		if want := "not compared: "; n.Host == bad && (!strings.HasPrefix(n.Error, want) || !strings.Contains(n.Error, "a fault of norca-deployer: PASSWORD=")) || n.Host != bad && n.Error != "" {
			t.Errorf("%s: error %q", n.Host, n.Error)
		}
	}

	r, tg := planTarget(t)
	other := &target{node: &r.plan.Inventory.Clients[0], compared: true, wasRunning: true}
	r.reading = &reading{ctx: t.Context(), reached: map[*config.NodeConfig]bool{tg.node: true, other.node: true}}
	r.eachNode([]*target{tg, other}, func(t *target) {
		if t == tg {
			panic("a")
		}
	})
	// The fault is one of this run: it does not say that an apply stops.
	if r.refuseServers([]*target{tg}); r.reading.refused() {
		t.Errorf("refusals %q", r.reading.notes.Refusals)
	}
	if tg.err == nil || other.err != nil {
		t.Errorf("errors %v and %v", tg.err, other.err)
	}
	tg.err = panicError{}
	got := r.nodePlans([]*target{tg, other})
	if len(got) != 2 || got[0].Error != "not compared: a fault of norca-deployer: b" || got[0].Host != tg.node.Host || got[1].Error != "" {
		t.Errorf("got %+v", got)
	}
}

type panicError struct{}

func (panicError) Error() string { panic("b") }

// After the end of the run no more texts are compared, and what is known stays.
func TestPlanChange_AfterTheEnd(t *testing.T) {
	r, tg := planTarget(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r.reading = &reading{ctx: ctx}
	got := r.planChange(tg, connector.NodeChange{Kind: connector.ChangeUpdate, What: tuning.SysctlConfigPath, Before: []byte("a"), After: []byte("b")}, r.redactor())
	if got.What != tuning.SysctlConfigPath || got.Diff != nil || got.Detail != "interrupted before the lines were compared" {
		t.Errorf("got %+v", got)
	}
}

// A secret that only the part of the cluster reads is taken out of the nodes too.
func TestPreview_SecretsOfTheCluster(t *testing.T) {
	c, _ := appliedClusterRead(t, clusterPlan)
	answerFirst(c.hosts["10.0.0.4"], func(cmd string) (string, error, bool) {
		if strings.HasPrefix(cmd, "# preview: ") || strings.HasPrefix(cmd, "sha256sum ") {
			return "", &os.PathError{Op: "open", Path: "x " + planSecretMark + "-management", Err: os.ErrPermission}, true
		}
		return "", nil, false
	})
	res, err := c.runner().Preview(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	noPlanSecret(t, "the nodes", res)
	if n := nodeOf(t, res.Nodes, "10.0.0.4"); !strings.Contains(n.Error, "open x "+notShown) {
		t.Errorf("error %q", n.Error)
	}
}
