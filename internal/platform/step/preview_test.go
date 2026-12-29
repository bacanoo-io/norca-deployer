// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package step

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// previewHost is an Executor over a preview of a fake node, which answers a
// command by its header ("# check: "). The test fails when a command that
// changes the node reaches it.
func previewHost(t *testing.T, answers map[string]string) (*Executor, *connector.PreviewConn, *connector.FakeConnector) {
	t.Helper()
	node := connector.NewFakeConnector()
	node.Handler = func(cmd string) (string, error, bool) {
		if strings.HasPrefix(cmd, "# apply:") || strings.HasPrefix(cmd, "# remove:") {
			t.Errorf("a change ran on the node: %s", cmd)
		}
		for prefix, out := range answers {
			if strings.HasPrefix(cmd, prefix) {
				return out, nil, true
			}
		}
		return "", nil, false
	}
	p := connector.Preview(node)
	return &Executor{Conn: p, Host: "10.0.0.1", Out: &bytes.Buffer{}}, p, node
}

// brief is a change as "kind what", with "every time" at the end.
func brief(p *connector.PreviewConn) []string {
	var res []string
	for _, c := range p.Changes() {
		s := string(c.Kind) + " " + c.What
		if c.EveryTime {
			s += " every time"
		}
		if c.DependsOn != "" {
			s += " after " + c.DependsOn
		}
		res = append(res, s)
	}
	return res
}

func wantChanges(t *testing.T, p *connector.PreviewConn, want ...string) {
	t.Helper()
	if got := brief(p); !slices.Equal(got, want) {
		t.Errorf("changes %q, want %q", got, want)
	}
}

func TestExecutor_PreviewWhen(t *testing.T) {
	for answer, want := range map[string][]string{answerYes: {"create /etc/x"}, answerNo: nil} {
		e, p, _ := previewHost(t, map[string]string{"# when: x": answer})
		s := Step{Name: "x", When: "true", Files: []File{{Path: "/etc/x", Mode: 0o644, Content: []byte("x\n")}}}
		if _, err := e.Run(t.Context(), &s); err != nil {
			t.Fatal(err)
		}
		wantChanges(t, p, want...)
	}
}

// Apply of a step with a check is one change with the name of the step, when
// the check fails or a file of the step changes.
func TestExecutor_PreviewCheck(t *testing.T) {
	file := File{Path: "/etc/x", Mode: 0o644, Content: []byte("x\n")}
	for _, tc := range []struct {
		name, answer string
		files        []File
		want         []string
	}{
		{"passes", answerYes, nil, nil},
		{"fails", answerNo, nil, []string{"run the unit"}},
		{"a file changes", answerYes, []File{file}, []string{"create /etc/x", "run the unit"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, p, _ := previewHost(t, map[string]string{"# check: the unit": tc.answer})
			s := Step{Name: "the unit", Files: tc.files, Check: "true", Restart: true, Apply: "systemctl enable x",
				Inputs: []File{{Path: "/var/cache/x.tgz", Local: "/none/x.tgz", SHA256: "abc"}}}
			res, err := e.Run(t.Context(), &s)
			if err != nil {
				t.Fatal(err)
			}
			if changed := len(tc.want) > 0; res.Changed != changed || res.Restart != changed {
				t.Errorf("result %+v, want changed and restart %t", res, changed)
			}
			wantChanges(t, p, tc.want...)
		})
	}
}

// The files of Remove that the node has go, also a link that leads nowhere;
// one that an earlier step wrote goes too, and one it removed is gone.
func TestExecutor_PreviewRemove(t *testing.T) {
	e, p, node := previewHost(t, map[string]string{
		"# find: old files": found + "/etc/old\n" + found + "/etc/link\n" + found + "/etc/gone\n",
		"# check:":          answerYes,
	})
	node.Files["/etc/old"], node.Files["/etc/gone"] = []byte("old\n"), []byte("gone\n")
	if err := p.CopyFile(strings.NewReader("w"), "/etc/written", 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Remove("/etc/gone", true); err != nil {
		t.Fatal(err)
	}
	s := Step{Name: "old files", Remove: []string{"/etc/old", "/etc/never", "/etc/link", "/etc/written", "/etc/gone"}, Check: "true", Apply: "reload"}
	res, err := e.Run(t.Context(), &s)
	if err != nil || !res.Changed {
		t.Fatalf("%+v, %v", res, err)
	}
	wantChanges(t, p, "delete /etc/gone", "delete /etc/old", "delete /etc/link", "run old files")

	res, err = e.Run(t.Context(), &s)
	if err != nil || res.Changed {
		t.Fatalf("second run: %+v, %v", res, err)
	}
}

// The lines of a Preview are changes, and decide about the restart as those of
// Apply do.
func TestExecutor_PreviewScript(t *testing.T) {
	const lines = "log a remark\nchanged /etc/a\nremoved /etc/b\nrestarted dnsmasq\nunchanged /etc/c\n"
	for _, tc := range []struct {
		name            string
		step            Step
		out             string
		want            []string
		changed, onNode bool
	}{
		{"result lines", Step{Lines: true, Restart: true}, lines,
			[]string{"update /etc/a", "delete /etc/b", "run dnsmasq restarts"}, true, false},
		{"what an earlier change decides", Step{}, "log package a is installed\nopen package jq may change\tthe repository is added\nlog package b held\n",
			[]string{"run package a is installed", "run package jq may change after the repository is added", "run package b held"}, false, false},
		{"result lines without a change", Step{Lines: true, Restart: true}, "unchanged /etc/c\nlog a remark\n", nil, false, false},
		// Without Lines the log of Apply is what tells of its changes. Apply is
		// no change of the step then.
		{"log", Step{Restart: true}, "log package jq held at 1.7\n", []string{"run package jq held at 1.7"}, false, false},
		// With a check, Apply is a change when it runs.
		{"with a check", Step{Restart: true, Check: "true"}, "log package jq is installed\n", []string{"run package jq is installed"}, true, false},
		{"with a check that passes", Step{Restart: true, Check: "true"}, "", nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, p, node := previewHost(t, map[string]string{"# preview: the step": tc.out})
			node.Files["/etc/a"], node.Files["/etc/b"] = []byte("a"), []byte("b")
			s := tc.step
			s.Name, s.Apply, s.Preview = "the step", "apply it", "helper"
			s.Functions = "helper() { log x; }\nunused() { :; }\n"
			res, err := e.Run(t.Context(), &s)
			if err != nil {
				t.Fatal(err)
			}
			if res.Changed != tc.changed || res.Restart != tc.changed || res.Output != tc.out {
				t.Errorf("result %+v", res)
			}
			wantChanges(t, p, tc.want...)
			if want := []string{PreviewCommand(&s)}; !slices.Equal(node.Commands, want) {
				t.Errorf("commands %q, want %q", node.Commands, want)
			}
		})
	}
	s := Step{Name: "x", Preview: "helper", Functions: "helper() { log x; }\nunused() { :; }\n"}
	if cmd := PreviewCommand(&s); !strings.HasPrefix(cmd, "# preview: x\nset -eu\nlog() {") || !strings.HasSuffix(cmd, "helper() { log x; }\nhelper") || strings.Contains(cmd, "unused") {
		t.Errorf("command:\n%s", cmd)
	}
}

// A line of a Preview tells of a file that the node has or has not, and may
// take away one that the step wrote.
func TestExecutor_PreviewScriptPaths(t *testing.T) {
	e, p, node := previewHost(t, map[string]string{"# preview: x": "changed /etc/new\nremoved /var/script\nremoved /etc/old\nremoved the key of docker\n"})
	node.Files["/etc/old"] = []byte("old\n")
	s := Step{Name: "x", Lines: true, Apply: "a", Preview: "b", Files: []File{{Path: "/var/script", Mode: 0o700, Content: []byte("x\n")}}}
	if _, err := e.Run(t.Context(), &s); err != nil {
		t.Fatal(err)
	}
	wantChanges(t, p, "create /etc/new", "delete /etc/old", "delete the key of docker")
}

// Apply runs when a file changed, whatever the check says: a Preview that has
// nothing to tell then does not hide it.
func TestExecutor_PreviewScriptAfterAFile(t *testing.T) {
	e, p, _ := previewHost(t, nil)
	s := Step{Name: "packages", Files: []File{{Path: "/a", Content: []byte("a")}}, Check: "true", Apply: "x", Preview: "y"}
	if res, err := e.Run(t.Context(), &s); err != nil || !res.Changed {
		t.Fatalf("%+v, %v", res, err)
	}
	wantChanges(t, p, "create /a", "run packages")
}

func TestExecutor_PreviewErrors(t *testing.T) {
	for _, tc := range []struct {
		step Step
		out  string
		err  error
		want string
	}{
		{Step{Lines: true}, "error has no resolver\n", nil, "x: 10.0.0.1 has no resolver"},
		{Step{}, "error no candidate\n", errors.New("exit status 1"), "x: no candidate"},
		{Step{}, "sh: broken\n", errors.New("exit status 2"), "x failed: exit status 2 (output: sh: broken)"},
	} {
		node := connector.NewFakeConnector()
		node.Handler = func(string) (string, error, bool) { return tc.out, tc.err, true }
		p := connector.Preview(node)
		s := tc.step
		s.Name, s.Apply, s.Preview = "x", "a", "b"
		if _, err := (&Executor{Conn: p, Host: "10.0.0.1", Out: &bytes.Buffer{}}).Run(t.Context(), &s); err == nil || err.Error() != tc.want {
			t.Errorf("err = %v, want %s", err, tc.want)
		}
		wantChanges(t, p)
	}
}

// A step that runs at each apply is named, and is no change.
func TestExecutor_PreviewEveryTime(t *testing.T) {
	e, p, node := previewHost(t, nil)
	s := Step{Name: "SELinux labels", Apply: "restorecon -R /opt/norca", EveryTime: true, Restart: true}
	res, err := e.Run(t.Context(), &s)
	if err != nil || res.Changed || res.Restart || len(node.Commands) != 0 {
		t.Fatalf("%+v, %v, commands %q", res, err, node.Commands)
	}
	wantChanges(t, p, "run SELinux labels every time")
}

func TestExecutor_PreviewPowerShell(t *testing.T) {
	e, p, node := previewHost(t, map[string]string{"Get-Service": "changed norca service\r\n"})
	s := Step{Name: "service", PowerShell: true, Lines: true, Restart: true, Apply: "New-Service", Preview: "Get-Service norca"}
	res, err := e.Run(t.Context(), &s)
	if err != nil || !res.Changed || !res.Restart || !slices.Equal(node.Commands, []string{"Get-Service norca"}) {
		t.Fatalf("%+v, %v, commands %q", res, err, node.Commands)
	}
	wantChanges(t, p, "update service: norca service")
}

// Over a normal connection Preview and EveryTime change nothing, and a removal
// runs only when there is something to remove.
func TestExecutor_NormalConnectionIgnoresThePreview(t *testing.T) {
	for _, there := range []bool{true, false} {
		c := connector.NewFakeConnector()
		if there {
			c.Responses["# find: x"] = found + "/etc/old"
			c.Responses["# remove: x"] = removed + "/etc/old"
		}
		s := Step{Name: "x", Remove: []string{"/etc/old"}, Apply: "true", Preview: "false"}
		res, err := (&Executor{Conn: c, Host: "h", Out: &bytes.Buffer{}}).Run(t.Context(), &s)
		if err != nil || res.Changed != there {
			t.Fatalf("%+v, %v", res, err)
		}
		want := []string{FindCommand(&s)}
		if there {
			want = append(want, RemoveCommand(&s))
		}
		if want = append(want, ApplyCommand(&s)); !slices.Equal(c.Commands, want) {
			t.Errorf("commands %q, want %q", c.Commands, want)
		}
	}
}

// Render puts neither the preview nor its functions into the install script.
func TestRender_IgnoresThePreview(t *testing.T) {
	s := Step{Name: "x", Lines: true, Apply: "do_it", Functions: "do_it() { :; }\nlook() { :; }\n"}
	s.EveryTime = true
	want, err := Render([]Step{s}, RenderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wantFuncs := Functions([]Step{s})
	s.EveryTime, s.Preview = false, "look"
	got, err := Render([]Step{s}, RenderOptions{})
	if err != nil || got != want {
		t.Errorf("err=%v, script:\n%s\nwant:\n%s", err, got, want)
	}
	if funcs := Functions([]Step{s}); funcs != wantFuncs {
		t.Errorf("functions:\n%s\nwant:\n%s", funcs, wantFuncs)
	}
}

// What a preview tells of a step is what the step then does, and after it the
// preview has nothing to tell.
func TestExecutor_PreviewThenApply(t *testing.T) {
	e, dir, _ := localHost(t)
	stale := filepath.Join(dir, "stale")
	if err := os.WriteFile(stale, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := unitStep(dir, "v1\n")
	s.Remove = []string{stale}
	node := e.Conn
	for i, want := range [][]string{{"create " + s.Dirs[0].Path, "create " + s.Files[0].Path, "delete " + stale, "run unit"}, nil} {
		p := connector.Preview(node)
		e.Conn = p
		planned, err := e.Run(t.Context(), &s)
		if err != nil {
			t.Fatal(err)
		}
		wantChanges(t, p, want...)
		e.Conn = node
		done, err := e.Run(t.Context(), &s)
		if err != nil || done.Changed != planned.Changed || done.Restart != planned.Restart {
			t.Fatalf("round %d: planned %+v, done %+v, %v", i+1, planned, done, err)
		}
	}
}

// A step with an Apply says what a plan does with it, and only one thing.
func TestStep_Decides(t *testing.T) {
	for name, tc := range map[string]struct {
		step Step
		err  string
	}{
		"nothing":             {Step{Apply: "x"}, "needs a Check, a Preview or EveryTime"},
		"nothing, PowerShell": {Step{Apply: "x", PowerShell: true}, "needs a Check, a Preview or EveryTime"},
		"no Apply":            {Step{}, ""},
		"check":               {Step{Apply: "x", Check: "x"}, ""},
		"preview":             {Step{Apply: "x", Preview: "x"}, ""},
		"check and preview":   {Step{Apply: "x", Check: "x", Preview: "x"}, ""},
		"every time":          {Step{Apply: "x", EveryTime: true}, ""},
		"every time, check":   {Step{Apply: "x", Check: "x", EveryTime: true}, "nothing to compare"},
		"every time, preview": {Step{Apply: "x", Preview: "x", EveryTime: true}, "nothing to compare"},
		"preview, no Apply":   {Step{Preview: "x"}, "without Apply"},
	} {
		t.Run(name, func(t *testing.T) {
			tc.step.Name = "x"
			err := tc.step.validate()
			if (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
				t.Errorf("err %v, want %q", err, tc.err)
			}
		})
	}
}
