// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/artifacts"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/programs"
	"github.com/bacanoo-io/norca-deployer/internal/platform/programs/programstest"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const programsPlan = `
metadata: {name: prod, region: eu}
` + officialRelease + `
programs:
  - {name: tool, file: TOOL}
  - {name: other, file: TOOL, hosts: [s9]}
scripts:
  - {name: stop, phase: pre_install, interpreter: sh, inline: "echo stop", programs: [tool]}
  - {name: start, phase: post_packages, interpreter: sh, inline: "echo start", programs: [tool]}
  - {name: alone, phase: post_packages, interpreter: sh, inline: "echo alone"}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1}
    - {host: 10.0.0.9, hostname: s9}
    - {host: 10.0.0.8, hostname: s8}
`

// programsRunner is a runner for programsPlan with a fake Debian node; tool
// is the file of the program on this machine.
func programsRunner(t *testing.T) (r *Runner, h *equivHost, tool string) {
	t.Helper()
	tool = filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(tool, []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	plan := loadPlan(t, strings.ReplaceAll(programsPlan, "TOOL", filepath.ToSlash(tool)))
	equivArtifacts(t, plan)
	r = NewRunner(plan, nil)
	h = &equivHost{files: map[string][]byte{}, modes: map[string]os.FileMode{}, probe: debianProbe}
	h.programs = programstest.New(false, h.files)
	r.connect = func(*config.NodeConfig) (connector.Connector, error) { return h, nil }
	return r, h, tool
}

// events are the script runs and the changes of programs on the node, in
// their order, since the last call.
func programEvents(h *equivHost) []string {
	var res []string
	for _, c := range h.cmds {
		for _, name := range []string{"stop", "start", "alone"} {
			if strings.Contains(c, "timeout -k 10") && strings.Contains(c, "/"+name+".sh") {
				res = append(res, name)
			}
		}
		for line := range strings.SplitSeq(c, "\n") {
			if verb, _, _ := strings.Cut(line, " '"); verb == "place" || verb == "remove" {
				res = append(res, verb)
			}
		}
	}
	h.cmds = nil
	return res
}

// A script that names a program runs again when the program changes, in every
// phase, and a script that names none does not.
func TestPrepareNodePrograms(t *testing.T) {
	r, h, tool := programsRunner(t)
	const file = "/opt/norca/programs/tool"
	prepare := func(want ...string) {
		t.Helper()
		// Each apply has a resolver of its own.
		r.artifacts = artifacts.NewResolver(r.plan, t.TempDir())
		if err := r.prepareNode(r.targets(r.plan.Inventory.Masters, true)[0]); err != nil {
			t.Fatal(err)
		}
		if got := programEvents(h); !slices.Equal(got, want) {
			t.Fatalf("events %v, want %v", got, want)
		}
	}
	prepare("stop", "place", "start", "alone")
	if string(h.files[file]) != "v1" || h.files["/opt/norca/programs/other"] != nil {
		t.Fatalf("the files are %v", h.files)
	}
	prepare()
	if err := os.WriteFile(tool, []byte("v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	prepare("stop", "place", "start")
	if string(h.files[file]) != "v2" {
		t.Fatalf("the program is %q", h.files[file])
	}
	// The program goes from the node, but the scripts stay in the plan.
	r.plan.Programs[0].Hosts = []string{"s9"}
	prepare("stop", "remove", "start")
	if h.files[file] != nil || h.files[programs.RecordPath] != nil {
		t.Fatalf("the files are %v", h.files)
	}
}

// A first apply that fails after the programs leaves the node in the list of
// installed nodes, so that a decommission can delete them.
func TestProgramsRecordTheNode(t *testing.T) {
	r, h, _ := programsRunner(t)
	r.artifacts = artifacts.NewResolver(r.plan, t.TempDir())
	r.store = &state.Store{Dir: t.TempDir()}
	var err error
	if r.installed, err = r.store.LoadInstalled(r.plan.Metadata.Region); err != nil {
		t.Fatal(err)
	}
	h.fail = "/start.sh"
	if err := r.prepareNode(r.targets(r.plan.Inventory.Masters, true)[0]); err == nil {
		t.Fatal("expected the script to fail")
	}
	if h.files["/opt/norca/programs/tool"] == nil {
		t.Fatal("the program was not placed before the script")
	}
	if _, e := r.installed.Lookup("s1"); e == nil || e.Installed() {
		t.Errorf("the node is not in the list as installing: %+v", e)
	}
	if h.files[cliStateDir+"/restart-pending"] != nil {
		t.Error("the programs left a restart marker")
	}

	// A node without programs is not listed by them.
	r.plan.Programs = nil
	h.files, h.programs = map[string][]byte{}, programstest.New(false, map[string][]byte{})
	if err := r.prepareNode(r.targets(r.plan.Inventory.Masters, true)[2]); err == nil {
		t.Fatal("expected the script to fail")
	}
	if _, e := r.installed.Lookup("s8"); e != nil {
		t.Errorf("a node without programs is in the list: %+v", e)
	}
}

// What a node needs is known before any node is changed: here the file for
// Alpine, which validate cannot ask for.
func TestProgramsResolvedBeforeAnyChange(t *testing.T) {
	r, h, tool := programsRunner(t)
	r.artifacts = artifacts.NewResolver(r.plan, t.TempDir())
	r.plan.Programs[0].File = filepath.ToSlash(tool) + "{musl}"
	h.probe = alpineProbe
	ts := r.targets(r.plan.Inventory.Masters, true)[:1]
	if err := r.openTarget(ts[0]); err != nil {
		t.Fatal(err)
	}
	r.plan.Release.Source = config.ReleaseHostPackage
	if err := r.resolveArtifacts(ts); err == nil || !strings.Contains(err.Error(), "programs[tool] for linux_amd64_musl") || !strings.Contains(err.Error(), "10.0.0.1") {
		t.Fatalf("got %v", err)
	}
}

// The password of the url is decrypted for the download, and the plan keeps
// it as it is.
func TestProgramPasswordStaysEncrypted(t *testing.T) {
	r, _, _ := programsRunner(t)
	r.plan.Programs[0].File, r.plan.Programs[0].URL = "", "https://127.0.0.1:1/tool"
	r.plan.Programs[0].ChecksumSHA256 = strings.Repeat("a", 64)
	r.plan.Programs[0].Auth = &config.RepositoryAuth{Username: "me", Password: "!enc:v1:aes-gcm:abc"}
	r.artifacts = artifacts.NewResolver(r.plan, t.TempDir())
	err := r.resolvePrograms(r.targets(r.plan.Inventory.Masters, true)[0])
	if err == nil || !strings.Contains(err.Error(), "no master key") {
		t.Fatalf("got %v", err)
	}
	if got := r.plan.Programs[0].Auth.Password; got != "!enc:v1:aes-gcm:abc" {
		t.Errorf("the plan has the password %q", got)
	}
}

// A decommission deletes the programs, also when the data stay. When it
// cannot, nothing else is uninstalled, and the node stays in the list.
func TestDecommissionRemovesPrograms(t *testing.T) {
	const tool, mine = "/opt/norca/programs/tool", "/opt/norca/programs/mine"
	for _, unsafe := range []string{"", "has the mode 777"} {
		inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
		plan := planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "w2"})
		api := &fakeAPI{}
		r, first, nodes := decomRunner(t, plan, inst, api)
		connect := r.connect
		r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
			conn, err := connect(n)
			if err != nil {
				return nil, err
			}
			c := nodes["w2"]
			c.Files[programs.RecordPath] = []byte(`{"programs": [{"name": "tool", "dir": "/opt/norca/programs"}]}`)
			c.Files[tool], c.Files[mine] = []byte("v1"), []byte("mine")
			node := programstest.New(false, c.Files)
			if unsafe != "" {
				node.Unsafe["/opt/norca"] = unsafe
			}
			other := c.Handler
			c.Handler = func(cmd string) (string, error, bool) {
				if out, err, ok := node.Execute(cmd); ok {
					return out, err, ok
				}
				return other(cmd)
			}
			return conn, nil
		}
		err := r.decommission(first, "")
		files := nodes["w2"].Files
		if unsafe != "" {
			if err == nil || !strings.Contains(err.Error(), unsafe) || !strings.Contains(err.Error(), "stays in the installed list") {
				t.Errorf("got %v", err)
			}
			if files[tool] == nil || slices.Contains(api.events, "uninstall w2") || inst.Nodes["w2"] == nil {
				t.Errorf("events %v, files %v", api.events, files)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if files[tool] != nil || files[programs.RecordPath] != nil || files[mine] == nil || !slices.Contains(api.events, "uninstall w2") {
			t.Errorf("events %v, files %v", api.events, files)
		}
	}
}
