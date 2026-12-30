// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"crypto/x509"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-pki"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform"
	"github.com/bacanoo-io/norca-deployer/internal/platform/libvirt"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const (
	leavingCA      = "/etc/norca.d/tls/ca.pem"
	leavingProgram = "/usr/local/bin/norca"
	notSure        = "[WARN] 10.9.0.2: the deployer could not fully check that the machine is still the node w2 of the region global: "
	otherDirs      = "\n  If the node has other directories, set path_overrides on its inventory.decommission entry. If the old node is gone for good, " +
		"set unreachable: true on it, which only takes it out of this cluster"
	onlyIfGone = "\n  If the old node is gone for good, set unreachable: true on its inventory.decommission entry, which only takes it out of this cluster"
)

// unitOf is a unit of systemd whose agent gets these arguments.
func unitOf(args string) string {
	return "# norca agent -config=/etc/norca.d\n[Service]\nExecStart=/usr/local/bin/norca agent " + args + "\n"
}

func agentHCL(region, name string) string {
	return "region     = \"" + region + "\"\nname       = \"" + name + "\"\nserver {\n  name = \"other\"\n}\n"
}

// machineConn is a machine that does not give one of its files, and notes that it was left.
type machineConn struct {
	unreadableFile

	closed *bool
}

func (c machineConn) Close() error { *c.closed = true; return c.unreadableFile.Close() }

// machineRunner is decomRunner with the CA of the plan, nil for a plan without TLS, and with more
// files on the machine of the node. An empty content removes the file, and noRead cannot be read.
// Each connection has to be closed at the end.
func machineRunner(t *testing.T, plan *config.DeploymentPlan, role string, api *fakeAPI, ca *pki.CertificateAuthority, files map[string]string, noRead string) (*Runner, *target, map[string]*connector.FakeConnector) {
	t.Helper()
	name := plan.Inventory.Decommission[0].Hostname
	r, first, nodes := decomRunner(t, plan, installedWith(map[string]string{"s1": "master", name: role}), api)
	r.ca = ca
	next := r.connect
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
		conn, err := next(n)
		if err != nil {
			return nil, err
		}
		for path, text := range files {
			nodes[n.Hostname].Files[path] = []byte(text)
			if text == "" {
				delete(nodes[n.Hostname].Files, path)
			}
		}
		closed := false
		t.Cleanup(func() {
			if !closed {
				t.Error("the connection to the machine stays open")
			}
		})
		return machineConn{unreadableFile{conn, noRead}, &closed}, nil
	}
	return r, first, nodes
}

func namedCA(t *testing.T, name string) *pki.CertificateAuthority {
	t.Helper()
	ca, err := pki.NewCA(name, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

// The machine of an entry that stayed in the plan can be a node of another cluster, or another
// node of this one. Then nothing on it changes, and nothing in the cluster.
func TestDecommission_MachineWithAnotherOwner(t *testing.T) {
	ours, other := namedCA(t, "ours"), namedCA(t, "other")
	const (
		isAnother = "the machine 10.9.0.2 is not the node w2 of the region global: " + fakeHCL + " has "
		notHere   = "the machine 10.9.0.2 has Norca, but not in the directories of the node w2: there is "
		noCA      = "there is no CA in " + leavingCA
		planNoCA  = "the plan has no CA to compare with that of the machine (" + leavingCA + ")"
		looked    = ", and " + fakeHCL + " does not exist (the program was looked for in /usr/local/bin)"
		runsWith  = "the machine 10.9.0.2 has Norca, but not in the directories of the node w2: the service norca runs with "
		instead   = ", and not with " + fakeHCL
		noPath    = "the service norca does not say where its configuration is"
		alsoRuns  = "the machine 10.9.0.2 has Norca, but not in the directories of the node w2: an agent runs with /srv/norca/etc" + instead
		ourAgent  = "/usr/local/bin/norca agent -config=/etc/norca.d/norca.hcl \n"
		agent     = "/srv/norca/bin/norca agent -config=/srv/norca/etc -encrypt=c2VjcmV0 \n"
	)
	for _, tt := range []struct {
		name   string
		noTLS  bool
		files  map[string]string
		noRead string
		runs   string // the norca processes
		stops  string // the reason, "" when the node is decommissioned
		unsure string // the reason of the warning, "" for none
	}{
		{name: "our CA", files: map[string]string{leavingCA: string(ours.CertPEM), fakeHCL: agentHCL("global", "w2")}},
		{name: "another CA", files: map[string]string{leavingCA: string(other.CertPEM), fakeHCL: agentHCL("global", "w2")},
			stops: "the machine 10.9.0.2 belongs to another cluster: " + leavingCA + " holds " + describeCA(other.Certificate) + ", and the CA of this plan is " + describeCA(ours.Certificate)},
		{name: "two CAs, one of them ours", files: map[string]string{leavingCA: string(other.CertPEM) + string(ours.CertPEM), fakeHCL: agentHCL("global", "w2")}},
		{name: "our CA and another region", files: map[string]string{leavingCA: string(ours.CertPEM), fakeHCL: agentHCL("us", "w2")},
			stops: isAnother + `the name "w2" and the region "us"`},
		{name: "our CA and another name", files: map[string]string{leavingCA: string(ours.CertPEM), fakeHCL: agentHCL("global", "w5")},
			stops: isAnother + `the name "w5" and the region "global"`},
		{name: "our CA and no configuration", files: map[string]string{leavingCA: string(ours.CertPEM), fakeHCL: ""}, unsure: fakeHCL + " does not exist"},
		{name: "our CA, a configuration that cannot be read", files: map[string]string{leavingCA: string(ours.CertPEM)}, noRead: fakeHCL,
			unsure: fakeHCL + " cannot be read: permission denied"},
		{name: "our CA, no name", files: map[string]string{leavingCA: string(ours.CertPEM), fakeHCL: "region = \"global\"\n"},
			unsure: fakeHCL + " does not have both its region and its name"},
		{name: "a CA that cannot be read", files: map[string]string{leavingCA: string(ours.CertPEM)}, noRead: leavingCA,
			stops: "cannot tell to which cluster the machine 10.9.0.2 belongs (nothing was changed for it): " + leavingCA + ": permission denied"},
		{name: "no CA, our node", files: map[string]string{fakeHCL: agentHCL("global", "w2")}, unsure: noCA},
		{name: "a plan without TLS, no CA, our node", noTLS: true, files: map[string]string{fakeHCL: agentHCL("global", "w2")}},
		{name: "no CA, another region", files: map[string]string{fakeHCL: agentHCL("us", "w2")}, stops: isAnother + `the name "w2" and the region "us"`},
		{name: "no CA, another name", files: map[string]string{fakeHCL: agentHCL("global", "w5")}, stops: isAnother + `the name "w5" and the region "global"`},
		{name: "no CA, only another region", files: map[string]string{fakeHCL: "region = \"us\"\n"}, stops: isAnother + `the name "" and the region "us"`},
		{name: "no CA, no name", files: map[string]string{fakeHCL: "region = \"global\"\n"}, unsure: noCA + ", and " + fakeHCL + " does not have both its region and its name"},
		{name: "no CA, only the names of blocks", files: map[string]string{fakeHCL: "meta {\n  region = \"us\"\n  name = \"w5\"\n}\n"}, unsure: noCA + ", and " + fakeHCL + " does not have both its region and its name"},
		{name: "no CA, a configuration that cannot be read", noRead: fakeHCL, unsure: noCA + ", and " + fakeHCL + " cannot be read: permission denied"},
		{name: "only the program", files: map[string]string{fakeHCL: ""}, unsure: noCA + ", and " + fakeHCL + " does not exist"},
		{name: "only processes of tasks", files: map[string]string{fakeHCL: ""}, runs: "/usr/local/bin/norca executor {\"LogFile\":\"a\"} \n\n", unsure: noCA + ", and " + fakeHCL + " does not exist"},
		{name: "only the service", files: map[string]string{fakeHCL: "", leavingProgram: "", service.UnitPath: "x"}, stops: notHere + "the service norca" + looked},
		{name: "a service and our CA", files: map[string]string{leavingCA: string(ours.CertPEM), fakeHCL: "", service.UnitPath: "x"}, stops: notHere + "the service norca" + looked},
		{name: "only an agent", files: map[string]string{fakeHCL: "", leavingProgram: ""}, runs: agent, stops: notHere + "a running agent with the configuration /srv/norca/etc" + looked},
		{name: "a service and an agent", files: map[string]string{fakeHCL: "", service.UnitPath: "x"}, runs: agent,
			stops: notHere + "the service norca and a running agent with the configuration /srv/norca/etc" + looked},
		{name: "our node with a service", files: map[string]string{leavingCA: string(ours.CertPEM), fakeHCL: agentHCL("global", "w2"), service.UnitPath: unitOf("-config=" + fakeHCL)}, runs: ourAgent},
		{name: "our node with a service, and another agent", files: map[string]string{leavingCA: string(ours.CertPEM), fakeHCL: agentHCL("global", "w2"), service.UnitPath: unitOf("-config=" + fakeHCL)},
			runs: ourAgent + agent, stops: alsoRuns},
		{name: "our node without a service, and another agent", files: map[string]string{leavingCA: string(ours.CertPEM), fakeHCL: agentHCL("global", "w2")}, runs: agent, stops: alsoRuns},
		{name: "a configuration that cannot be read, and another agent", files: map[string]string{leavingCA: string(ours.CertPEM)}, noRead: fakeHCL, runs: agent, stops: alsoRuns},
		{name: "our node without a service, and our agent", files: map[string]string{leavingCA: string(ours.CertPEM), fakeHCL: agentHCL("global", "w2")}, runs: "/usr/local/bin/norca agent -config /etc//norca.d/ \n"},
		{name: "our node, and an agent without a configuration", files: map[string]string{leavingCA: string(ours.CertPEM), fakeHCL: agentHCL("global", "w2")}, runs: "/usr/local/bin/norca agent -dev \n",
			unsure: "a running agent does not say where its configuration is"},
		{name: "our node, no answer about the agents", files: map[string]string{leavingCA: string(ours.CertPEM), fakeHCL: agentHCL("global", "w2")}, runs: "no answer",
			unsure: "the processes of norca: the answer has no end"},
		{name: "a service with our directory", files: map[string]string{leavingCA: string(ours.CertPEM), fakeHCL: agentHCL("global", "w2"), service.UnitPath: unitOf("-config /etc//norca.d/")}},
		{name: "a service with our configuration and one more", files: map[string]string{leavingCA: string(ours.CertPEM), fakeHCL: agentHCL("global", "w2"),
			service.UnitPath: unitOf("-config=/srv/more.hcl -config=" + fakeHCL)}},
		{name: "a service with other directories", files: map[string]string{leavingCA: string(ours.CertPEM), fakeHCL: agentHCL("global", "w2"),
			service.UnitPath: unitOf("-config=/srv/norca/etc/norca.hcl -config=/srv/more.hcl -encrypt=c2VjcmV0")}, stops: runsWith + "/srv/norca/etc/norca.hcl, /srv/more.hcl" + instead},
		{name: "a service with a directory of nearly our name", files: map[string]string{leavingCA: string(ours.CertPEM), fakeHCL: agentHCL("global", "w2"),
			service.UnitPath: unitOf("-config=/etc/norca.d2/norca.hcl")}, stops: runsWith + "/etc/norca.d2/norca.hcl" + instead},
		{name: "a service with other directories, a configuration that cannot be read", files: map[string]string{leavingCA: string(ours.CertPEM), service.UnitPath: unitOf("-config=/srv/norca/etc")},
			noRead: fakeHCL, stops: runsWith + "/srv/norca/etc" + instead},
		{name: "a service that cannot be read", files: map[string]string{leavingCA: string(ours.CertPEM), fakeHCL: agentHCL("global", "w2"), service.UnitPath: "x"}, noRead: service.UnitPath,
			unsure: service.UnitPath + " cannot be read: permission denied"},
		{name: "a service without a configuration", files: map[string]string{leavingCA: string(ours.CertPEM), fakeHCL: agentHCL("global", "w2"), service.UnitPath: unitOf("-dev")}, unsure: noPath},
		{name: "a service with a variable", files: map[string]string{leavingCA: string(ours.CertPEM), fakeHCL: agentHCL("global", "w2"), service.UnitPath: unitOf("-config=${NORCA_CONFIG}")}, unsure: noPath},
		{name: "a service with a variable in the path", files: map[string]string{leavingCA: string(ours.CertPEM), fakeHCL: agentHCL("global", "w2"), service.UnitPath: unitOf("-config=/srv/%i/norca.hcl")}, unsure: noPath},
		{name: "a service with a directory in capital letters", files: map[string]string{leavingCA: string(ours.CertPEM), fakeHCL: agentHCL("global", "w2"),
			service.UnitPath: unitOf("-config=/etc/Norca.d/norca.hcl")}, stops: runsWith + "/etc/Norca.d/norca.hcl" + instead},
		{name: "a service with a path that is not full", files: map[string]string{leavingCA: string(ours.CertPEM), fakeHCL: agentHCL("global", "w2"), service.UnitPath: unitOf("-config=norca.hcl")}, unsure: noPath},
		{name: "a plan without TLS, our node", noTLS: true, files: map[string]string{leavingCA: string(other.CertPEM), fakeHCL: agentHCL("global", "w2")}, unsure: planNoCA},
		{name: "a plan without TLS, another node", noTLS: true, files: map[string]string{leavingCA: string(other.CertPEM), fakeHCL: agentHCL("us", "w2")},
			stops: isAnother + `the name "w2" and the region "us"`},
		{name: "a plan without TLS, only a CA", noTLS: true, files: map[string]string{leavingCA: string(other.CertPEM), fakeHCL: "", leavingProgram: ""}, unsure: planNoCA + ", and " + fakeHCL + " does not exist"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ca := ours
			if tt.noTLS {
				ca = nil
			}
			plan := planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "w2", PurgeData: true})
			api := &fakeAPI{servers: []string{"s1"}, processes: map[string]string{"w2": tt.runs}}
			r, first, nodes := machineRunner(t, plan, config.RoleClient, api, ca, tt.files, tt.noRead)
			var err error
			out := captureStdout(t, func() { err = r.decommission(first, "") })
			if got := strings.Contains(out, notSure+tt.unsure+". Norca is uninstalled from it all the same\n"); got != (tt.unsure != "") || strings.Contains(out, notSure) != got {
				t.Errorf("printed\n%s", out)
			}
			if tt.stops == "" {
				if err != nil || !slices.Contains(api.events, "uninstall w2") || !slices.Contains(api.events, "purge") {
					t.Errorf("err %v, events %q", err, api.events)
				}
				return
			}
			want := "decommission w2 (10.9.0.2): " + tt.stops
			switch {
			case strings.HasPrefix(tt.stops, notHere), strings.HasPrefix(tt.stops, runsWith), tt.stops == alsoRuns:
				want += " (nothing was changed for it)" + otherDirs
			case tt.noRead == "":
				want += " (nothing was changed for it)" + onlyIfGone
			}
			if err == nil || err.Error() != want {
				t.Errorf("err  %v\nwant %s", err, want)
			}
			if !slices.Equal(api.events, []string{"connect w2"}) {
				t.Errorf("events %q", api.events)
			}
			onlyAsked(t, nodes["w2"].Commands)
			if r.installed.Nodes["w2"] == nil || len(r.installed.Removed) > 0 {
				t.Errorf("the list has %+v", r.installed)
			}
		})
	}
}

// onlyAsked: a machine got the probe, and at most the question for its processes.
func onlyAsked(t *testing.T, cmds []string) {
	t.Helper()
	if len(cmds) == 0 || len(cmds) > 2 || len(cmds) == 2 && !strings.HasPrefix(cmds[1], "for norca_proc in /proc/") {
		t.Errorf("the machine got %q", cmds)
	}
}

// A server is not restarted and does not leave Raft either.
func TestDecommission_ServerWithAnotherOwner(t *testing.T) {
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "s3"})
	api := &fakeAPI{servers: []string{"s1", "s3"}, clientNode: "s3"}
	r, first, _ := machineRunner(t, plan, config.RoleMaster, api, namedCA(t, "ours"), map[string]string{leavingCA: string(namedCA(t, "other").CertPEM)}, "")
	r.decom[0].ClientSettings = &config.ClientSettings{}
	if err := r.decommission(first, ""); err == nil || !strings.Contains(err.Error(), "belongs to another cluster") {
		t.Errorf("err %v", err)
	}
	if !slices.Equal(api.events, []string{"connect s3"}) || !slices.Equal(api.servers, []string{"s1", "s3"}) {
		t.Errorf("events %q, servers %q", api.events, api.servers)
	}
}

// A machine that was set up anew has nothing to uninstall. The node leaves the cluster, and what
// is on the machine stays, as it can belong to somebody else.
func TestDecommission_MachineWithoutNorca(t *testing.T) {
	const (
		nothing = "    10.9.0.%s: there is no Norca on the machine (no norca.hcl in /etc/norca.d, no program in /usr/local/bin, no service), so nothing is uninstalled from it\n"
		warning = "    [WARN] 10.9.0.%s: purge_data deletes nothing from a machine without Norca. These directories stay: /var/lib/norca\n"
		stays   = "    [WARN] 10.9.0.%s: this stays, because nothing says whose machine it is: "
	)
	for _, tt := range []struct {
		name, node, role string
		purge            bool
		has              map[string]string
		stays            string
		events           string
	}{
		{"a client", "w2", config.RoleClient, false, nil, "", "connect w2, purge"},
		{"a client with purge_data", "w2", config.RoleClient, true, map[string]string{cliStateDir: "x"},
			"the directory of the deployer (/var/lib/norca-deployer)", "connect w2, purge"},
		{"a server", "s3", config.RoleMaster, true, map[string]string{cliStateDir: "x", libvirt.RecordPath: "{}"},
			"the directory of the deployer (/var/lib/norca-deployer) and the libvirt setup that /var/lib/norca-deployer/libvirt lists", "connect s3, remove-peer s3, force-leave"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plan := planWith([]string{"s1", "s2"}, nil, config.DecommissionNode{Hostname: tt.node, PurgeData: tt.purge})
			api := &fakeAPI{servers: []string{"s1", "s2", "s3"}, noNorca: map[string]bool{tt.node: true}, n2Down: true}
			r, first, nodes := machineRunner(t, plan, tt.role, api, namedCA(t, "ours"), tt.has, "")
			var err error
			out := captureStdout(t, func() { err = r.decommission(first, "") })
			if got := strings.Join(api.events, ", "); err != nil || got != tt.events {
				t.Errorf("err %v, events %q", err, got)
			}
			last := tt.node[1:]
			if !strings.Contains(out, strings.ReplaceAll(nothing, "%s", last)) || strings.Contains(out, strings.ReplaceAll(warning, "%s", last)) != tt.purge ||
				strings.Contains(out, "Norca stopped") {
				t.Errorf("printed\n%s", out)
			}
			if named := strings.ReplaceAll(stays, "%s", last); tt.stays == "" && strings.Contains(out, named) || tt.stays != "" && !strings.Contains(out, named+tt.stays+"\n") {
				t.Errorf("printed\n%s", out)
			}
			onlyAsked(t, nodes[tt.node].Commands)
			n := r.installed.RemovedAs(&config.NodeConfig{Hostname: tt.node})
			if r.installed.Nodes[tt.node] != nil || n == nil || !slices.Equal(n.DataLeft, []string{"/var/lib/norca"}) {
				t.Errorf("the list has %+v", r.installed)
			}
		})
	}
}

// An apply that broke off early has written the programs or the libvirt setup, and nothing of Norca.
// The list says that the node was never installed, so the machine is still that of the node.
func TestDecommission_InstallationThatBrokeOff(t *testing.T) {
	const begun = "    10.9.0.2: there is no Norca on the machine yet (no norca.hcl in /etc/norca.d, no program in /usr/local/bin, no service). " +
		"An apply began to install the node, and what it left is removed\n"
	for _, tt := range []struct {
		name, role string
		purge      bool
		events     string
	}{
		{"w2", config.RoleClient, false, "connect w2, stop w2, uninstall w2"},
		{"w2", config.RoleClient, true, "connect w2, stop w2, uninstall w2"},
		{"s3", config.RoleMaster, false, "connect s3, stop s3, uninstall s3"},
	} {
		plan := planWith([]string{"s1", "s2"}, nil, config.DecommissionNode{Hostname: tt.name, PurgeData: tt.purge})
		api := &fakeAPI{servers: []string{"s1", "s2"}, gone: true, noNorca: map[string]bool{tt.name: true}}
		r, first, nodes := machineRunner(t, plan, tt.role, api, namedCA(t, "ours"), map[string]string{cliStateDir: "x"}, "")
		r.installed.Nodes[tt.name].State = state.StateInstalling
		var err error
		out := captureStdout(t, func() { err = r.decommission(first, "") })
		if got := strings.Join(api.events, ", "); err != nil || got != tt.events {
			t.Errorf("%s: err %v, events %q", tt.name, err, got)
		}
		if !strings.Contains(out, strings.Replace(begun, "0.2", "0."+tt.name[1:], 1)) || strings.Contains(out, "[WARN]") {
			t.Errorf("%s printed\n%s", tt.name, out)
		}
		if script := strings.Join(nodes[tt.name].Commands, "\n"); !strings.Contains(script, deployerDirCleanup(nil)) || strings.Contains(script, "delete_dir '' '/var/lib/norca' ''") != tt.purge {
			t.Errorf("%s got\n%s", tt.name, script)
		}
		n, left := r.installed.RemovedAs(&config.NodeConfig{Hostname: tt.name}), 0
		if !tt.purge {
			left = 3
		}
		if r.installed.Nodes[tt.name] != nil || n == nil || len(n.DataLeft) != left {
			t.Errorf("%s: the list has %+v, removed %+v", tt.name, r.installed, n)
		}
	}
}

func TestCheckMachine_Windows(t *testing.T) {
	d := &config.DecommissionNode{Hostname: "w2", Host: "10.9.0.2", PurgeData: true}
	d.Platform = "windows"
	plan := loadPlan(t, restartPendingPlan)
	const agent = `"D:\second place\norca.exe" agent -config="D:\second place\norca.hcl"` + "\r\n"
	for _, tt := range []struct {
		name, program, service, processes string
		noNorca                           bool
		err                               string
	}{
		{"nothing", "", "absent", "norca-end\r\n", true, ""},
		{"the program", "norca.exe", "absent", "norca-end\r\n", false, ""},
		{"the service", "", "present", "norca-end\r\n", false, "there is the service norca, and "},
		{"an agent", "", "absent", agent + "norca-end\r\n", false, `there is a running agent with the configuration D:\second place\norca.hcl, and `},
		{"no answer about the service", "", "", "norca-end\r\n", false, "unexpected output"},
		{"no answer about the processes", "", "absent", "", false, "the answer has no end"},
	} {
		conn := connector.NewFakeConnector()
		conn.Responses["if (Get-Service -Name norca"] = tt.service
		conn.Responses["Get-CimInstance Win32_Process"] = tt.processes
		conn.Dirs = map[string]os.FileMode{`C:\ProgramData\norca\data`: 0o755, `C:\ProgramData\norca-deployer`: 0o755, libvirt.RecordPath: 0o755}
		n := &decomNode{conn: conn, drivers: &platform.Drivers{Service: service.Windows{}}, paths: storage.ResolveNodePaths(&d.NodeConfig, plan)}
		if tt.program != "" {
			conn.Files[n.paths.BinDir+`\`+tt.program] = nil
		}
		var err error
		r := NewRunner(plan, nil)
		r.installed = &state.Installed{}
		out := captureStdout(t, func() { err = r.checkMachine(n, d) })
		if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) ||
			n.noNorca != tt.noNorca || strings.Contains(out, "there is no Norca") != tt.noNorca ||
			strings.Contains(out, `whose machine it is: the directory of the deployer (C:\ProgramData\norca-deployer)`+"\n") != tt.noNorca || slices.Equal(n.dataThere, []string{n.paths.DataDir}) != tt.noNorca {
			t.Errorf("%s: %v, %+v, printed\n%s", tt.name, err, n, out)
		}
	}
}

// The service of Windows has its command line in the registry, and a path has no case there.
func TestCheckMachine_WindowsService(t *testing.T) {
	d := &config.DecommissionNode{Hostname: "w2", Host: "10.9.0.2"}
	d.Platform = "windows"
	plan := loadPlan(t, restartPendingPlan)
	paths := storage.ResolveNodePaths(&d.NodeConfig, plan)
	hcl := paths.ConfigDir + `\norca.hcl`
	for _, tt := range []struct {
		name, line string
		answer     error
		err, warns string
	}{
		{"ours", service.WindowsImagePath(paths), nil, "", ""},
		{"ours, in another spelling", `norca.exe agent -config="` + strings.ToUpper(strings.ReplaceAll(paths.ConfigDir, `\`, "/")) + `/"`, nil, "", ""},
		{"other directories", `"D:\second place\norca.exe" agent -config="D:\second place\norca.hcl" -encrypt=c2VjcmV0`, nil,
			`the service norca runs with D:\second place\norca.hcl, and not with ` + hcl + " (nothing was changed for it)", ""},
		{"no configuration", `"D:\norca.exe" agent -dev`, nil, "", "the service norca does not say where its configuration is"},
		{"no answer", "", os.ErrPermission, "", "the command line of the service norca cannot be read: permission denied"},
	} {
		conn := connector.NewFakeConnector()
		conn.Responses["if (Get-Service -Name norca"] = "present"
		conn.Handler = func(cmd string) (string, error, bool) {
			return tt.line + "\r\n", tt.answer, strings.Contains(cmd, "ImagePath")
		}
		conn.Files[hcl] = []byte(agentHCL("eu", "w2"))
		n := &decomNode{conn: conn, drivers: &platform.Drivers{Service: service.Windows{}}, paths: paths}
		r := NewRunner(plan, nil)
		r.installed = &state.Installed{}
		err := r.checkMachine(n, d)
		if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
			t.Errorf("%s: err %v, want %q", tt.name, err, tt.err)
		}
		if got := strings.Join(n.unsure, "\n"); tt.warns == "" && strings.Contains(got, "service norca") || !strings.Contains(got, tt.warns) {
			t.Errorf("%s: unsure %q", tt.name, got)
		}
	}
}

// The next apply takes a service without a configuration for that of another node. So the service
// goes first, and no file goes while the service is there. The CA and the configuration go last: they
// say that the machine is the one of the node, also when its data with the ID is gone.
func TestUninstall_ServiceFirstAndConfigurationLast(t *testing.T) {
	plan := loadPlan(t, restartPendingPlan)
	for _, tt := range []struct {
		platform, unit string
		driver         service.Manager
		// The commands that delete each, in this order.
		service, files, own, config string
	}{
		{"linux", service.UnitPath, service.Systemd{}, "rm -f " + service.UnitPath, "rm -f '/usr/local/bin/norca'", "\ndelete_dir '' '/var/lib/norca-deployer' ", "rm -f '/etc/norca.d/tls/ca.pem' '/etc/norca.d/norca.hcl'"},
		{"linux", service.InitScriptPath, service.OpenRC{}, service.InitScriptPath, "rm -f '/usr/local/bin/norca'", "\ndelete_dir '' '/var/lib/norca-deployer' ", "rm -f '/etc/norca.d/tls/ca.pem' '/etc/norca.d/norca.hcl'"},
		{"windows", "", service.Windows{}, "sc.exe delete norca", `Remove-All (@('C:\Program Files\norca\bin\norca.exe'`, `'C:\ProgramData\norca-deployer'`, `Remove-All @('C:\ProgramData\norca\config\tls\ca.pem', 'C:\ProgramData\norca\config\norca.hcl')`},
	} {
		for _, stays := range []bool{false, true} {
			d := &config.DecommissionNode{Hostname: "w2", Host: "10.9.0.2", PurgeData: true}
			d.Platform = tt.platform
			conn := connector.NewFakeConnector()
			conn.Responses["if (Get-Service -Name norca"] = map[bool]string{false: "absent", true: "present"}[stays]
			if stays {
				conn.Files[tt.unit] = nil
			}
			n := &decomNode{conn: conn, drivers: &platform.Drivers{Service: tt.driver}, paths: storage.ResolveNodePaths(&d.NodeConfig, plan)}
			err := NewRunner(plan, nil).removeNorca(n, d)
			all := strings.Join(conn.Commands, "\n")
			gone, files := strings.Index(all, tt.service), strings.Index(all, tt.files)
			if stays {
				if err == nil || err.Error() != "the service norca is still there" || gone < 0 || files >= 0 || strings.Contains(all, tt.config) {
					t.Errorf("%T: err %v, the machine got\n%s", tt.driver, err, all)
				}
				continue
			}
			own, last := strings.LastIndex(all, tt.own), strings.Index(all, tt.config)
			if ca := strings.Index(strings.ReplaceAll(all, `\`, "/"), "/ca.pem'"); ca < own || ca < strings.LastIndex(all, n.paths.AppsDir) {
				t.Errorf("%T: the CA goes at %d of\n%s", tt.driver, ca, all)
			}
			if err != nil || gone < 0 || files < gone || own < files || last < own || last < strings.LastIndex(all, n.paths.AppsDir) {
				t.Errorf("%T: err %v, the service at %d, the files at %d, the directory of the deployer at %d, the configuration at %d of\n%s", tt.driver, err, gone, files, own, last, all)
			}
		}
	}
}

// Windows does not remove a file that is in use, so the error says what can hold it.
func TestUninstall_FileInUse(t *testing.T) {
	const hint = "\n  On Windows, a task or a program that still runs can hold a file. The next apply tries again"
	for _, tt := range []struct {
		platform, out string
		want          bool
	}{
		{"windows", `still there: C:\ProgramData\norca\data`, true},
		{"windows", "Access is denied.", false},
		{"linux", "still there: /var/lib/norca", false},
	} {
		d := &config.DecommissionNode{Hostname: "w2", Host: "10.9.0.2", PurgeData: true}
		d.Platform = tt.platform
		plan := loadPlan(t, restartPendingPlan)
		conn := connector.NewFakeConnector()
		conn.Responses["if (Get-Service -Name norca"] = "absent"
		conn.Handler = func(cmd string) (string, error, bool) {
			files := strings.Contains(cmd, "function Remove-All") || strings.Contains(cmd, "rm -f '/usr/local/bin/norca'")
			return tt.out + "\n", errors.New("exit status 1"), files
		}
		n := &decomNode{conn: conn, drivers: &platform.Drivers{Service: service.For(tt.platform == "windows")}, paths: storage.ResolveNodePaths(&d.NodeConfig, plan)}
		err := NewRunner(plan, nil).uninstall(n, d)
		if err == nil || !strings.Contains(err.Error(), tt.out) || strings.HasSuffix(err.Error(), hint) != tt.want {
			t.Errorf("%s, %s: err %v", tt.platform, tt.out, err)
		}
	}
}

// The way on that the error names: the entry has the directories, and the machine is compared
// there.
func TestDecommission_OtherDirectories(t *testing.T) {
	ours, other := namedCA(t, "ours"), namedCA(t, "other")
	for name, ca := range map[string]*pki.CertificateAuthority{"": ours, "belongs to another cluster": other} {
		d := config.DecommissionNode{Hostname: "w2", PurgeData: true,
			PathOverrides: &config.PathConfig{ConfigDir: "/srv/norca/etc", TLSDir: "/srv/norca/etc/tls", DataDir: "/srv/norca/data"}}
		api := &fakeAPI{servers: []string{"s1"}}
		r, first, nodes := machineRunner(t, planWith([]string{"s1"}, nil, d), config.RoleClient, api, ours, map[string]string{
			fakeHCL: "", service.UnitPath: unitOf("-config=/srv/norca/etc/norca.hcl"), "/srv/norca/etc/norca.hcl": agentHCL("global", "w2"), "/srv/norca/etc/tls/ca.pem": string(ca.CertPEM)}, "")
		err := r.decommission(first, "")
		if name != "" {
			if err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("err %v, want %q", err, name)
			}
			continue
		}
		if all := strings.Join(nodes["w2"].Commands, "\n"); err != nil || !strings.Contains(all, "delete_dir '' '/srv/norca/data' ''") || !strings.Contains(all, "'/srv/norca/etc/norca.hcl'") {
			t.Errorf("err %v, the machine got\n%s", err, all)
		}
	}
}

// An uninstall that broke off is no machine without Norca: the next apply goes on with it.
func TestDecommission_UninstallThatBrokeOff(t *testing.T) {
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "w2", PurgeData: true})
	api := &fakeAPI{servers: []string{"s1"}}
	// What the script leaves until its last line.
	files := map[string]string{leavingProgram: "", fakeHCL: agentHCL("global", "w2")}
	r, first, nodes := machineRunner(t, plan, config.RoleClient, api, namedCA(t, "ours"), files, "")
	if err := r.decommission(first, ""); err != nil {
		t.Fatal(err)
	}
	if script := strings.Join(nodes["w2"].Commands, "\n"); !strings.Contains(script, "delete_dir '' '/var/lib/norca' ''") {
		t.Errorf("the data stays:\n%s", script)
	}
}

// A plan names what an installation that broke off left, as for any other node.
func TestPreview_InstallationThatBrokeOff(t *testing.T) {
	c, _ := leavingCluster(t, leavingC2, "{hostname: c2}")
	c.changeList(t, func(nodes map[string]*state.InstalledNode) { nodes["c2"].State = state.StateInstalling })
	h := c.hosts["10.0.0.5"]
	for _, path := range []string{fakeHCL, leavingProgram, service.UnitPath} {
		h.remove(path)
	}
	_, left := leavingLines(t, c, c.runner())
	if n := left["c2"]; n.Error != "" || !slices.ContainsFunc(n.Changes, func(ch PlanChange) bool { return ch.What == "/var/lib/norca-deployer" }) {
		t.Errorf("the node: %+v", n)
	}
}

// A plan shows that an apply stops at such a machine, and what it finds on one without Norca.
func TestPreview_MachineOfAnotherOwner(t *testing.T) {
	other := namedCA(t, "other")
	const (
		hcl = "/etc/norca.d/norca.hcl"
		end = " (nothing was changed for it). If the old node is gone for good, set unreachable: true on its inventory.decommission entry, " +
			"which only takes it out of this cluster; the nodes of the plan are done by then"
		stops = "refused node c2: an apply stops here: "
	)
	for _, tt := range []struct {
		name    string
		entry   string
		change  func(c *readCluster, h *previewHost)
		want    string
		warning string
	}{
		{name: "another region", change: func(_ *readCluster, h *previewHost) {
			h.files[hcl] = []byte(strings.Replace(string(h.files[hcl]), `= "eu"`, `= "us"`, 1))
		}, want: stops + `the machine 10.0.0.5 is not the node c2 of the region eu: ` + hcl + ` has the name "c2" and the region "us"` + end},
		{name: "another CA", change: func(c *readCluster, h *previewHost) {
			c.plan.Security.TLSEnabled = true
			h.files[leavingCA] = other.CertPEM
		}, want: stops + "the machine 10.0.0.5 belongs to another cluster: " + leavingCA + " holds " + describeCA(other.Certificate) + ", and the CA of this plan does not exist yet" + end},
		{name: "Norca in other directories", change: func(_ *readCluster, h *previewHost) {
			h.remove(hcl)
			answerFirst(h, func(cmd string) (string, error, bool) {
				return "norca-end\n", nil, strings.HasPrefix(cmd, "for norca_proc in /proc/")
			})
		}, want: stops + "the machine 10.0.0.5 has Norca, but not in the directories of the node c2: there is the service norca, and " + hcl +
			" does not exist (the program was looked for in /usr/local/bin) (nothing was changed for it). If the node has other directories, set path_overrides on its " +
			"inventory.decommission entry. If the old node is gone for good, set unreachable: true on it, which only takes it out of this cluster; the nodes of the plan are done by then"},
		{name: "a service with other directories", change: func(_ *readCluster, h *previewHost) {
			h.files[service.UnitPath] = []byte(unitOf("-config=/srv/norca/etc/norca.hcl"))
		}, want: stops + "the machine 10.0.0.5 has Norca, but not in the directories of the node c2: the service norca runs with /srv/norca/etc/norca.hcl, and not with " + hcl +
			" (nothing was changed for it). If the node has other directories, set path_overrides on its " +
			"inventory.decommission entry. If the old node is gone for good, set unreachable: true on it, which only takes it out of this cluster; the nodes of the plan are done by then"},
		{name: "no Norca", entry: "{hostname: c2, purge_data: true}", change: func(_ *readCluster, h *previewHost) {
			for _, path := range []string{hcl, "/usr/local/bin/norca", service.UnitPath} {
				if h.files[path] == nil {
					panic("no " + path)
				}
				h.remove(path)
			}
			answerFirst(h, func(cmd string) (string, error, bool) {
				return "norca-end\n", nil, strings.HasPrefix(cmd, "for norca_proc in /proc/")
			})
		}, want: "delete node c2: the apply decommissions it; the machine has no file of Norca",
			warning: "10.0.0.5: purge_data deletes nothing from a machine without Norca. These directories stay: /var/lib/norca, /var/log/norca"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := leavingCluster(t, leavingC2, cmp.Or(tt.entry, "{hostname: c2}"))
			tt.change(c, c.hosts["10.0.0.5"])
			r := c.runner()
			lines, left := leavingLines(t, c, r)
			if !slices.Contains(lines, tt.want) {
				t.Errorf("got %q\nwant %q", lines, tt.want)
			}
			if n := left["c2"]; len(n.Changes) > 0 || n.NotReached || strings.HasPrefix(tt.want, "refused") != strings.HasPrefix(n.Error, "not compared: the machine 10.0.0.5 ") || strings.Contains(n.Error, "\n") {
				t.Errorf("the node: %+v", n)
			}
			if got := r.Notes().Warnings; tt.warning != "" && !slices.Contains(got, tt.warning) {
				t.Errorf("warnings %q", got)
			}
		})
	}
}

// A node that was away has the CAs of an earlier step of a rotation, and it is still one of this
// cluster. The CA of another cluster does not become ours by a rotation.
func TestSharesCA_Rotation(t *testing.T) {
	for _, step := range []caStep{caTrust, caIssue, caDrop, caCancel} {
		c := newRotationCase(t, nil, false).at(t, step)
		r := c.loaded(t)
		for _, ca := range []*pki.CertificateAuthority{c.old, c.next} {
			if !r.sharesCA([]*x509.Certificate{ca.Certificate}) {
				t.Errorf("%s: a machine with %s is none of this cluster", step, describeCA(ca.Certificate))
			}
		}
		if r.sharesCA([]*x509.Certificate{namedCA(t, "other").Certificate}) {
			t.Errorf("%s: the machine of another cluster is one of this cluster", step)
		}
	}
}
