// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build windows && pwshlocal

package windowsdir_test

import (
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/windowsdir"
	"github.com/bacanoo-io/norca-deployer/internal/platform/windowsdir/windowsdirtest"
)

// preview runs the previews, which must leave every right and every file as it
// is.
func (n *node) preview(t *testing.T, previews func(windowsdir.NorcaDirs) ([]string, error)) (string, error) {
	t.Helper()
	cmds, err := previews(n.NorcaDirs)
	if err != nil {
		t.Fatal(err)
	}
	before := tree(t, n.conn.ProgramData)
	out, err := n.run(cmds)
	if after := tree(t, n.conn.ProgramData); !maps.Equal(before, after) {
		t.Fatalf("the preview changed the node from %v to %v", before, after)
	}
	return out, err
}

// changed are the paths of the lines "changed" below root, sorted.
func (n *node) changed(out string) []string {
	var res []string
	for _, line := range strings.Split(out, "\r\n") {
		if p, ok := strings.CutPrefix(line, "changed "); ok {
			res = append(res, strings.TrimPrefix(p, n.root))
		}
	}
	slices.Sort(res)
	return res
}

// A preview names the directories that the apply names, and after the apply
// none.
func TestLocalPreview_AsTheApply(t *testing.T) {
	t.Parallel()
	for name, n := range map[string]*node{"new": newNode(t), "existing": newNode(t).existing(t)} {
		for _, service := range []string{"", other} {
			n.Service = service
			n.Jobs = []string{n.Data + `\volumes\pg`}
			out, err := n.preview(t, windowsdir.NorcaPreviews)
			if err != nil {
				t.Fatalf("%s, service %q: %v", name, service, err)
			}
			got, want := n.changed(out), n.changed(n.apply(t))
			// An apply does not say that it made a directory of a job in a
			// directory that is open still, and locks one directory less twice.
			want = slices.Compact(want)
			for _, p := range want {
				if !slices.Contains(got, p) {
					t.Errorf("%s, service %q: the preview does not name %q: %q", name, service, p, got)
				}
			}
			for _, p := range slices.Compact(got) {
				if !slices.Contains(want, p) && p != `\data\volumes\pg` && p != `\data\alloc` {
					t.Errorf("%s, service %q: only the preview names %q, not %q", name, service, p, want)
				}
			}
			if out, err := n.preview(t, windowsdir.NorcaPreviews); err != nil || out != "" {
				t.Errorf("%s, service %q: after the apply the preview says %q, %v", name, service, out, err)
			}
		}
	}
}

// What somebody changed by hand is in the plan, and goes with the apply.
func TestLocalPreview_HandGrant(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		path  string
		args  []string
		want  []string
		loses bool
	}{
		"a directory":           {`\config`, []string{"/grant", "*" + other + ":(OI)(CI)(RX)"}, []string{`\config`}, true},
		"data":                  {`\data`, []string{"/grant", "*" + other + ":(RX)"}, []string{`\data`}, true},
		"a file":                {`\config\norca.hcl`, []string{"/grant", "*" + other + ":(R)"}, []string{`\config\norca.hcl`}, true},
		"a file of the agent":   {`\data\server\raft\raft.db`, []string{"/grant", "*" + other + ":(R)"}, []string{`\data\server\raft\raft.db`}, true},
		"a closed file":         {`\logs\norca.log`, []string{"/inheritance:d"}, []string{`\logs\norca.log`}, false},
		"a file of a job":       {`\data\alloc\a1\task\local\out.txt`, []string{"/grant", "*" + other + ":(M)"}, nil, false},
		"inheritance of logs":   {`\logs`, []string{"/inheritance:e"}, []string{`\logs`}, false},
		"a right of the system": {`\data\plugins`, []string{"/remove", "*S-1-5-18"}, []string{`\data\plugins`}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := newNode(t).existing(t)
			n.apply(t)
			windowsdirtest.Icacls(t, n.root+tt.path, tt.args...)
			out, err := n.preview(t, windowsdir.NorcaPreviews)
			if err != nil {
				t.Fatal(err)
			}
			if got := n.changed(out); !slices.Equal(got, tt.want) {
				t.Errorf("the preview names %q, want %q", got, tt.want)
			}
			if strings.Contains(out, "loses its access to "+n.root+tt.path) != tt.loses {
				t.Errorf("output %q", out)
			}
			n.apply(t)
			n.check(t, "")
			if out, err := n.preview(t, windowsdir.NorcaPreviews); err != nil || out != "" {
				t.Errorf("after the apply the preview says %q, %v", out, err)
			}
		})
	}
}

// What the apply refuses, the preview refuses with the same words.
func TestLocalPreview_Refuses(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		applied bool
		path    string
		args    []string
	}{
		"a parent":                    {true, "", []string{"/grant", "*" + other + ":(OI)(CI)(M)"}},
		"a file before the first run": {false, `\config\norca.hcl`, []string{"/grant", "*" + other + ":(M)"}},
		"a file after it":             {true, `\config\norca.hcl`, []string{"/grant", "*" + other + ":(M)"}},
		"a file of the agent":         {true, `\data\server\raft\raft.db`, []string{"/grant", "*" + other + ":(M)"}},
		"a directory of the agent":    {true, `\data\server\raft`, []string{"/grant", "*" + users + ":(CI)(WD)"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := newNode(t).existing(t)
			if tt.applied {
				n.apply(t)
			}
			windowsdirtest.Icacls(t, n.root+tt.path, tt.args...)
			refusal := func(out string, err error) string {
				t.Helper()
				if err == nil {
					t.Fatalf("no error: %q", out)
				}
				i := strings.Index(out, "error ")
				if i < 0 {
					t.Fatalf("no reason: %q", out)
				}
				return strings.TrimSpace(out[i:])
			}
			got := refusal(n.preview(t, windowsdir.NorcaPreviews))
			if want := refusal(n.run(n.commands(t))); got != want {
				t.Errorf("the preview says %q, the apply %q", got, want)
			}
		})
	}
}

// data\alloc as a link to a directory with rights of its own.
func TestLocalPreview_AllocLink(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	windowsdirtest.MakeDir(t, n.Data)
	target := n.root + `\big`
	windowsdirtest.MakeDir(t, target)
	if out, err := exec.CommandContext(t.Context(), "cmd.exe", "/c", "mklink", "/J", n.Data+`\alloc`, target).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	n.Service = other
	out, err := n.preview(t, windowsdir.NorcaPreviews)
	if err != nil {
		t.Fatal(err)
	}
	want := slices.Compact(n.changed(n.apply(t)))
	if got := slices.Compact(n.changed(out)); !slices.Equal(got, want) || !slices.Contains(got, `\big`) {
		t.Errorf("the preview names %q, the apply %q", got, want)
	}
	if out, err := n.preview(t, windowsdir.NorcaPreviews); err != nil || out != "" {
		t.Errorf("after the apply the preview says %q, %v", out, err)
	}
}

// An upload of a run that stopped before its owner was set.
func TestLocalPreview_OwnUploads(t *testing.T) {
	t.Parallel()
	n := newNode(t).existing(t)
	n.apply(t)
	if out, err := n.preview(t, windowsdir.OwnUploadsPreviews); err != nil || out != "" {
		t.Errorf("the preview says %q, %v", out, err)
	}
	// The login and the Administrators are one account in this test.
	n.change = swap("own_uploads", " -and $o -ne $me", "")
	out, err := n.preview(t, windowsdir.OwnUploadsPreviews)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := n.changed(out), []string{`\config\norca.hcl`, `\config\tls\server-key.pem`}; !slices.Equal(got, want) {
		t.Errorf("the preview names %q, want %q", got, want)
	}
	if out, err := newNode(t).preview(t, windowsdir.OwnUploadsPreviews); err != nil || out != "" {
		t.Errorf("a node without the directories: %q, %v", out, err)
	}
}

// Secure over a preview: the directories are made, or get other rights.
func TestLocalPreview_Secure(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	base := n.conn.ProgramData + `\norca-deployer`
	dir := base + `\scripts`
	preview := func() []string {
		t.Helper()
		before := tree(t, n.conn.ProgramData)
		p := connector.Preview(n.conn)
		if err := windowsdir.Secure(p, base, dir); err != nil {
			t.Fatal(err)
		}
		if after := tree(t, n.conn.ProgramData); !maps.Equal(before, after) {
			t.Fatalf("the preview changed the node from %v to %v", before, after)
		}
		var res []string
		for _, c := range p.Changes() {
			res = append(res, string(c.Kind)+" "+c.What)
		}
		return res
	}
	apply := func() {
		t.Helper()
		if err := windowsdir.Secure(n.conn, base, dir); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := preview(), []string{"create " + base, "create " + dir}; !slices.Equal(got, want) {
		t.Errorf("a new node: %q, want %q", got, want)
	}
	apply()
	if got := preview(); got != nil {
		t.Errorf("after the apply: %q", got)
	}
	windowsdirtest.WriteFile(t, filepath.Join(dir, "a.ps1"), "x")
	windowsdirtest.Icacls(t, dir, "/grant", "*"+users+":(OI)(CI)(RX)")
	if got, want := preview(), []string{"update rights: " + dir}; !slices.Equal(got, want) {
		t.Errorf("a right by hand: %q, want %q", got, want)
	}
	apply()
	if got := preview(); got != nil {
		t.Errorf("after the second apply: %q", got)
	}
}
