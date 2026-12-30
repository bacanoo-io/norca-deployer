// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

func (c *fakeCluster) options() Options {
	return Options{Servers: []string{c.nodes[0].Host}, Connection: config.ConnectionConfig{Mode: "ssh", SSHUser: "root"}, Token: c.token}
}

func readCluster(t *testing.T, c *fakeCluster, o Options) *Cluster {
	t.Helper()
	res, err := Read(t.Context(), o, c.connect)
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.opened != c.closed {
		t.Errorf("%d connections were opened and %d closed", c.opened, c.closed)
	}
	for _, h := range c.nodes {
		if left := h.left(); len(left) > 0 {
			t.Errorf("%s has files that a run left behind: %v", h.Host, left)
		}
		for _, w := range h.writes {
			if !strings.HasPrefix(w, "/tmp/norca-deployer.") {
				t.Errorf("%s was changed: %s", h.Host, w)
			}
		}
	}
	return res
}

func nodeNamed(t *testing.T, c *Cluster, name string) *Node {
	t.Helper()
	for i := range c.Nodes {
		if c.Nodes[i].Name == name {
			return &c.Nodes[i]
		}
	}
	t.Fatalf("no node %s", name)
	return nil
}

func TestRead_ServerAndClients(t *testing.T) {
	c := startCluster(t, 1, 2)
	c.token = "the-token"
	c.releases = `[{"Namespace":"default","Name":"web","Spec":{"owner":{"kind":"stack","name":"shop"}}},{"Namespace":"ops","Name":"alone","Spec":{}}]`
	c.vars = `[{"Path":"gitops/prod/status"},{"Path":"gitops/prod/image-updates"},{"Path":"gitops/_workbook/status"},{"Path":"gitops/_rigger/after-restore"}]`
	got := readCluster(t, c, c.options())

	if got.Region != "eu" || len(got.Nodes) != 3 {
		t.Fatalf("region %q with %d nodes", got.Region, len(got.Nodes))
	}
	s := nodeNamed(t, got, "server-1")
	if s.Role != RoleServer || s.Address != "127.0.0.11" || s.ClusterAddress != "127.0.0.11" || s.Datacenter != "dc1" ||
		s.Version != "1.2.3" || s.ServerID != "s-1" || s.Error != "" || s.Drivers != nil {
		t.Errorf("server: %+v", s)
	}
	if d := nodeNamed(t, got, "client-2").Drivers; !slices.Equal(d, []string{"docker", "podman"}) {
		t.Errorf("drivers: %v", d)
	}
	if s.Service.Name != "norca" || s.Service.User != "root" || s.Service.FileLimit != 65536 || s.Service.Program != "/usr/local/bin/norca" ||
		s.Service.Unit != "/etc/systemd/system/norca.service" || !slices.Equal(s.Service.Env, []string{"AWS_REGION", "NORCA_LICENSE"}) {
		t.Errorf("service: %+v", s.Service)
	}
	if s.Facts == nil || s.Facts.OSID != "debian" {
		t.Errorf("facts: %v", s.Facts)
	}
	n := nodeNamed(t, got, "client-2")
	if n.Role != RoleClient || n.NodePool != "default" || n.ClientID != "n-0002" || n.CNI != "v1.6.2" || n.Scaled {
		t.Errorf("client: %+v", n)
	}
	if len(n.Config) != 1 || n.Config[0].Path != "/etc/norca.d/norca.hcl" || !strings.Contains(string(n.Config[0].Data), "client-2") {
		t.Errorf("configuration: %+v", n.Config)
	}
	if want := []Release{{"default", "web", "stack shop"}, {"ops", "alone", ""}}; !slices.Equal(got.Releases, want) {
		t.Errorf("releases: %v", got.Releases)
	}
	if !slices.Equal(got.Bindings, []string{"gitops/prod/status"}) {
		t.Errorf("bindings: %v", got.Bindings)
	}
}

// The token is only in a private file. It is in no command line, which others on
// the machine can see.
func TestRead_TokenIsInNoCommand(t *testing.T) {
	c := startCluster(t, 1, 1)
	c.token = "the-token"
	readCluster(t, c, c.options())
	for _, h := range c.nodes {
		for _, cmd := range h.commands {
			if strings.Contains(cmd, c.token) {
				t.Errorf("a command has the token: %s", cmd)
			}
		}
	}
}

func TestRead_NoToken(t *testing.T) {
	c := startCluster(t, 1, 1)
	got := readCluster(t, c, c.options())
	if len(got.Nodes) != 2 {
		t.Errorf("%d nodes", len(got.Nodes))
	}
	for _, h := range c.nodes {
		if len(h.writes) > 0 {
			t.Errorf("files were written: %v", h.writes)
		}
	}
}

func TestRead_WrongToken(t *testing.T) {
	c := startCluster(t, 1, 0)
	c.token = "right"
	for _, tt := range []struct{ token, want string }{
		{"wrong-one", "the cluster does not accept the token, or the token has no right to read the nodes"},
		{"", "the cluster wants a token"},
	} {
		o := c.options()
		o.Token = tt.token
		_, err := Read(t.Context(), o, c.connect)
		if err == nil || !strings.Contains(err.Error(), tt.want) || tt.token != "" && strings.Contains(err.Error(), tt.token) {
			t.Errorf("token %q: %v", tt.token, err)
		}
		if left := c.nodes[0].left(); len(left) > 0 {
			t.Errorf("files are left: %v", left)
		}
	}
}

// A node that does not answer is in the result with the reason, and the others are
// read.
func TestRead_NodeThatDoesNotAnswer(t *testing.T) {
	c := startCluster(t, 1, 2)
	c.nodes[2].Stop()
	c.more = []map[string]any{{"ID": "n-9999", "Name": "gone", "Address": "127.0.0.99", "Status": "down", "NodePool": "gpu", "Datacenter": "dc2"}}
	got := readCluster(t, c, c.options())
	for _, name := range []string{"client-2", "gone"} {
		if n := nodeNamed(t, got, name); n.Error == "" || n.Address == "" || n.NodePool == "" {
			t.Errorf("%s: %+v", name, n)
		}
	}
	if n := nodeNamed(t, got, "client-1"); n.Error != "" || len(n.Config) != 1 {
		t.Errorf("client-1: %+v", n)
	}
}

// A machine that takes the connection and is then silent holds nobody up for more
// than the limit.
func TestRead_NodeThatStopsToAnswer(t *testing.T) {
	c := startCluster(t, 1, 1)
	thaw := c.nodes[1].Freeze()
	defer thaw()
	o := c.options()
	o.Limit = 300 * time.Millisecond
	got := readCluster(t, c, o)
	if n := nodeNamed(t, got, "client-1"); n.Error == "" {
		t.Error("no error for a machine without an answer")
	}
}

func TestRead_AnotherService(t *testing.T) {
	c := startCluster(t, 1, 2)
	c.nodes[1].cgroup = "0::/system.slice/nomad-ish.service"
	c.nodes[2].cgroup = "0::/user.slice/user-0.slice/session-3.scope"
	_, err := Read(t.Context(), c.options(), c.connect)
	if _, ok := errors.AsType[*RefusedError](err); !ok {
		t.Fatalf("got %v", err)
	}
	for _, want := range []string{"client-1: the service of the agent is nomad-ish and not norca", "client-2: no service runs the agent"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("no %q in: %v", want, err)
		}
	}
}

// A restore leaves Variables with which an apply leaves out a workbook and a Rigger stack.
func TestRead_WhatWaitsSinceARestore(t *testing.T) {
	const (
		workbook = "/v1/var/gitops/_workbook/status"
		mark     = "/v1/var/gitops/_rigger/after-restore"
	)
	item := func(key, value string) string {
		data, err := json.Marshal(map[string]any{"Items": map[string]string{key: value}})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	stack := item("restore", `{"restore":"r-7","backup":"b-1","backup_time":"2026-12-28T08:00:00Z","started_at":"2026-12-28T10:00:00Z"}`)
	paused := item("status", `{"paused":true,"pauseReason":"restored from backup b-1"}`)
	for name, tt := range map[string]struct {
		vars        map[string]string
		waits, note []string
	}{
		"nothing": {nil, nil, nil},
		"both": {map[string]string{workbook: paused, mark: stack}, []string{
			"the workbook: it is paused (restored from backup b-1), and `norca-deployer gitops resume --workbook` ends the pause",
			"the Rigger stack: the restore of 2026-12-28 10:00 UTC brought the releases of the backup b-1 back, taken on 2026-12-28 08:00 UTC, and the stack of the plan can be newer. " +
				"`norca-deployer plan` shows what it changes, and `norca-deployer apply --after-restore` applies it",
		}, nil},
		"the workbook goes on": {map[string]string{workbook: item("status", `{"paused":false}`)}, nil, nil},
		"a lost root key": {map[string]string{workbook: "", mark: ""}, nil, []string{
			"nobody knows if the workbook is paused: reading the status of the binding _workbook: ",
			"the Variable gitops/_rigger/after-restore of the namespace default, with which a restore holds the Rigger stack back, cannot be read: ",
		}},
	} {
		t.Run(name, func(t *testing.T) {
			c := startCluster(t, 1, 0)
			var list []map[string]string
			for p := range tt.vars {
				list = append(list, map[string]string{"Namespace": "default", "Path": strings.TrimPrefix(p, "/v1/var/")})
			}
			vars, err := json.Marshal(list)
			if err != nil {
				t.Fatal(err)
			}
			if c.vars = string(vars); list == nil {
				c.vars = "[]"
			}
			c.items = tt.vars
			got := readCluster(t, c, c.options())
			if !slices.Equal(got.Waits, tt.waits) {
				t.Errorf("got %q", got.Waits)
			}
			if len(got.Bindings) > 0 {
				t.Errorf("bindings: %q", got.Bindings)
			}
			notes := strings.Join(got.Notes, "\n")
			for _, n := range tt.note {
				if !strings.Contains(notes, n) {
					t.Errorf("no %q in %q", n, notes)
				}
			}
			if len(tt.note) == 0 && strings.Contains(notes, "gitops") {
				t.Errorf("notes: %q", notes)
			}
			for _, p := range c.asked {
				if strings.HasPrefix(p, "/v1/var/") && !strings.HasSuffix(p, "?namespace=default&region=eu") {
					t.Errorf("asked for %s", p)
				}
			}
		})
	}
}

func TestRead_TwoRegions(t *testing.T) {
	c := startCluster(t, 1, 0)
	c.regions = []string{"eu", "us"}
	_, err := Read(t.Context(), c.options(), c.connect)
	if _, ok := errors.AsType[*RefusedError](err); !ok || !strings.Contains(err.Error(), "eu, us") {
		t.Fatalf("got %v", err)
	}
}

// While a restore runs, its first server is alone, and has the state of no cluster or an old one.
func TestRead_RestoreThatIsNotOver(t *testing.T) {
	const noteFile = "/var/lib/norca-deployer/closed-port"
	const note = "restore r-7\nregion eu\nsince 2026-12-28T10:00:00Z\nport 4648\nprogram nft\n"
	named := []string{"the restore r-7 of the region eu, which began on 2026-12-28 10:00 UTC", "has to end before an import", "run `norca-deployer restore` there again"}
	for name, tt := range map[string]struct {
		change func(c *fakeCluster)
		want   []string
		// asked: the cluster was asked before. ofNode: want is the error of server-2 alone, with which
		// nobody can write the plan.
		asked, ofNode bool
	}{
		"the given server": {func(c *fakeCluster) {
			c.nodes[0].files[noteFile] = note
			c.token = "another one"
		}, append(named, "the server 127.0.0.11", "systemctl stop norca\n", "mv '/opt/norca' '/opt/norca.restore-r-7'\n", "nft delete table inet norca_restore\n"), false, false},
		"no agent runs": {func(c *fakeCluster) {
			c.nodes[0].files[noteFile] = note
			c.nodes[0].args = nil
		}, append(named, "mv 'DATA_DIR' ", "DATA_DIR is the data directory"), false, false},
		"another server": {func(c *fakeCluster) { c.nodes[1].files[noteFile] = note }, append(named, "the server 127.0.0.12"), true, false},
		"another server that cannot be read": {func(c *fakeCluster) {
			c.nodes[1].files[noteFile] = note
			c.nodes[1].args = nil
		}, append(named, "the server 127.0.0.12"), true, false},
		"a damaged note": {func(c *fakeCluster) {
			c.nodes[0].files[noteFile] = "restore r-7\n"
			c.nodes[0].args = nil
		}, []string{"no agent of Norca runs", noteFile + " is damaged", "To end that restore by hand"}, false, false},
		"a damaged note on another server": {func(c *fakeCluster) { c.nodes[1].files[noteFile] = "restore r-7\n" }, []string{noteFile + " is damaged", "To end that restore by hand"}, true, true},
		"another region behind an address": {func(c *fakeCluster) {
			c.nodes[1].files[noteFile] = strings.Replace(note, "eu", "us", 1)
			c.nodes[1].args = nil
		}, []string{"no agent of Norca runs"}, true, true},
		// The machine was a server once.
		"a client": {func(c *fakeCluster) { c.nodes[2].files[noteFile] = note }, nil, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			c := startCluster(t, 2, 1)
			o := c.options()
			tt.change(c)
			got, err := Read(t.Context(), o, c.connect)
			if len(c.asked) > 0 != tt.asked {
				t.Errorf("the cluster was asked for %q", c.asked)
			}
			if (tt.want == nil || tt.ofNode) != (err == nil) {
				t.Fatalf("got %v", err)
			}
			if tt.ofNode {
				err = errors.New(nodeNamed(t, got, "server-2").Error)
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("no %q in: %v", w, err)
				}
			}
			for _, h := range c.nodes {
				if len(h.writes) > 0 && !tt.asked {
					t.Errorf("%s got %q", h.Host, h.writes)
				}
			}
		})
	}
}

// Two servers that do not know each other are two clusters.
func TestRead_ServersOfTwoClusters(t *testing.T) {
	c := startCluster(t, 1, 0)
	stranger := startNode(t, 60)
	stranger.api = c.answer
	all := &fakeCluster{nodes: []*fakeNode{c.nodes[0], stranger}}
	o := c.options()
	o.Servers = append(o.Servers, stranger.Host)
	// The name alone says nothing: most clusters have a server-1.
	for _, tt := range []struct{ name, id, want string }{
		{"stranger", "s-9", "(stranger) is not in the cluster of the server " + c.nodes[0].Host},
		{"server-1", "s-9", "(server-1) is not in the cluster of the server " + c.nodes[0].Host + ", which has another one with this name"},
		{"server-1", "", "does not say its ID"},
	} {
		stranger.files = map[string]string{"/etc/norca.d/norca.hcl": "name = \"" + tt.name + "\"\n" + serverConfig}
		if tt.id != "" {
			stranger.files["/opt/norca/server/node-id"] = tt.id
		}
		_, err := Read(t.Context(), o, all.connect)
		if _, ok := errors.AsType[*RefusedError](err); !ok || !strings.Contains(err.Error(), stranger.Host) || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s %s: got %v", tt.name, tt.id, err)
		}
	}
}

// A given address that leads to a machine of another cluster, whose agent has the name of
// one here.
func TestRead_ClientOfAnotherCluster(t *testing.T) {
	c := startCluster(t, 1, 1)
	h := c.nodes[1]
	for _, tt := range []struct{ path, text, want string }{
		{"/opt/norca/client/client-id", "n-7777", "has another ID than client-1 has in the cluster"},
		{"/opt/norca/client/client-id", "", "does not say its ID"},
		{"/etc/norca.d/norca.hcl", "name = \"client-1\"\n" + strings.Replace(clientConfig, `"eu"`, `"us"`, 1), "is one of the region us"},
	} {
		was := h.files[tt.path]
		h.files[tt.path] = tt.text
		n := nodeNamed(t, readCluster(t, c, c.options()), "client-1")
		if !strings.Contains(n.Error, tt.want) || len(n.Config) > 0 {
			t.Errorf("%q: %+v", tt.want, n)
		}
		h.files[tt.path] = was
	}
	// The directories of the two can be others.
	s := c.nodes[0]
	delete(s.files, "/opt/norca/server/node-id")
	s.files["/data/node-id"] = "s-1"
	s.files["/etc/norca.d/norca.hcl"] = "name = \"server-1\"\n" + strings.Replace(serverConfig, "server {", "server {\n  data_dir = \"/data\"", 1)
	h.files["/etc/norca.d/norca.hcl"] = "name = \"client-1\"\n" + strings.Replace(clientConfig, "client {", "client {\n  state_dir = \"state\"", 1)
	h.files["/state/client-id"], h.files["/opt/norca/client/client-id"] = "N-0001", "n-7777"
	if n := nodeNamed(t, readCluster(t, c, c.options()), "client-1"); n.Error != "" {
		t.Error(n.Error)
	}
}

// The data directory goes into the plan as it is: with another one, the agent would start without
// its state. So it has to be one of Norca alone.
// The data directory cannot get another place in the plan, so a node whose own has other files too is not taken over.
func TestRead_DataDir(t *testing.T) {
	for name, tt := range map[string]struct {
		dir, more, want string // want is "" for a directory of Norca alone
		files           []string
		links           map[string]string
		closed          []string
	}{
		"of the system":       {dir: "/var/lib", want: "data_dir: /var/lib is a directory of the system"},
		"only the agent":      {dir: "/data", files: []string{"client/state.db", "alloc/1/x", "plugins/p", "lost+found/x"}},
		"another program":     {dir: "/data", want: "/data also has pg, www, which are not known as those of Norca", files: []string{"pg/x", "www/y"}},
		"what the agent uses": {dir: "/data", more: "log_file = \"/data/logs/norca.log\"\n", files: []string{"logs/norca.log", "logs/norca-1735500000000000000.log", "logs/norca.log.2.gz"}},
		"a file of another log": {dir: "/data", more: "log_file = \"/data/logs/norca.log\"\n", want: "/data also has logs/norca-web.log, which is not known as one of Norca",
			files: []string{"logs/norca-web.log"}},
		"beside a file of the agent": {dir: "/data", more: "tls { ca_file = \"/data/company/pki/ca.pem\" }\n", want: "/data also has company/payroll.xls, company/pki/x.key, which",
			files: []string{"company/payroll.xls", "company/pki/ca.pem", "company/pki/x.key"}},
		"a host volume":               {dir: "/data", more: volumeAt("/data/shared/pg"), want: "/data has the host volume /data/shared/pg", files: []string{"shared/pg/base"}},
		"a host volume of the agent":  {dir: "/data", more: volumeAt("/data/alloc"), want: "/data has the host volume /data/alloc"},
		"a host volume behind a link": {dir: "/data", more: volumeAt("/mnt/v"), want: "/data has the host volume /mnt/v", links: map[string]string{"/mnt/v": "/data/client"}},
		"a host volume beside it":     {dir: "/data", more: volumeAt("/data2/pg")},
		"the home of a user":          {dir: "/home/norca", want: "/home/norca is the home of a user", files: []string{".ssh/authorized_keys"}},
		"the name of Norca":           {dir: "/mnt/norca-nas/shared", want: "/mnt/norca-nas/shared also has photos, which", files: []string{"photos/x"}},
		"a name with a line break":    {dir: "/data", want: "/data also has a, b, which", files: []string{"a\nb"}},
		"a name with odd signs":       {dir: "/data", want: `/data also has "\x1b[2J` + "`" + `x", which`, files: []string{"\x1b[2J`x"}},
		"a link":                      {dir: "/var/lib/norca", links: map[string]string{"/var/lib/norca": "/data"}},
		"a link to others": {dir: "/var/lib/norca", want: "data_dir: /var/lib/norca leads to /data by a link, and /data also has thesis.doc, which",
			files: []string{"thesis.doc"}, links: map[string]string{"/var/lib/norca": "/data"}},
		"a link to the system": {dir: "/srv/d", want: "/srv/d leads to /var/lib by a link, and /var/lib is a directory of the system", links: map[string]string{"/srv/d": "/var/lib"}},
		"a link in it":         {dir: "/data", want: "/data also has photos, which", links: map[string]string{"/data/photos": "/srv/photos"}},
		"a file by another way": {dir: "/data", more: "tls { ca_file = \"/etc/x/ca.pem\" }\n", files: []string{"pki/ca.pem"},
			links: map[string]string{"/etc/x": "/data/pki"}},
		"nobody can read it":       {dir: "/data", want: "the machine does not say what is in /data", closed: []string{"/data"}},
		"nobody can read all":      {dir: "/data", more: "log_file = \"/data/logs/norca.log\"\n", want: "the machine does not say what is in /data", files: []string{"logs/norca.log"}, closed: []string{"/data/logs"}},
		"what the agent has alone": {dir: "/data", files: []string{"client/x", "alloc/x"}, closed: []string{"/data/alloc"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := startCluster(t, 1, 1)
			h := c.nodes[1]
			h.links, h.closed = tt.links, tt.closed
			text := strings.Replace(clientConfig, "/opt/norca", tt.dir, 1)
			if strings.HasPrefix(tt.more, " host_volume") {
				text = strings.Replace(text, "client {\n", "client {\n"+tt.more, 1)
			} else {
				text = tt.more + text
			}
			h.files["/etc/norca.d/norca.hcl"] = "name = \"client-1\"\n" + text
			h.files[h.realOf(tt.dir+"/client/client-id")] = "n-0001"
			for _, f := range tt.files {
				h.files[h.realOf(tt.dir+"/"+f)] = "x"
			}
			n := nodeNamed(t, readCluster(t, c, c.options()), "client-1")
			if (n.Error == "") != (tt.want == "") || !strings.Contains(n.Error, tt.want) {
				t.Errorf("got %q", n.Error)
			}
			if tt.want != "" && !strings.HasPrefix(n.Error, "data_dir: ") {
				t.Errorf("got %q", n.Error)
			}
			h.cut = true
			if n := nodeNamed(t, readCluster(t, c, c.options()), "client-1"); !strings.Contains(n.Error, "the answer of the machine has no end") {
				t.Errorf("a cut answer: %q", n.Error)
			}
		})
	}
}

func volumeAt(p string) string { return " host_volume \"pg\" {\n path = \"" + p + "\"\n }\n" }

func TestParseDirs(t *testing.T) {
	got, err := parseDirs("directory\r\nreal C:\\a\r\ndir x y\r\nlink l\r\nfile f\r\nlisted\r\ndirectory\r\nnorca-end\r\n", 2)
	if want := []*dirAnswer{{real: `C:\a`, listed: true, names: []dirEntry{{"x y", true}, {"l", false}, {"f", false}}}, {}}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%+v, %v", got, err)
	}
	for text, want := range map[string]string{
		"directory\nreal /a\nlisted\n":         "no end",
		"":                                     "no end",
		"motd\ndirectory\nlisted\nnorca-end\n": "another answer",
		"directory\nlisted\nnorca-end\n":       "answers for 1 directories, and not for 2",
		"directory\nreal /a\nfile a\ndirectory\nlisted\ndirectory\nlisted\nnorca-end": "answers for 3",
	} {
		if got, err := parseDirs(text, 2); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %+v, %v", text, got, err)
		}
	}
	// Nobody can hide a name behind another one with a line break.
	got, err = parseDirs("directory\nreal /a\nfile ca.pem\nlisted\nreal /b\nx\nlisted\nnorca-end\n", 1)
	if err != nil || got[0].real != "/a" || len(got[0].names) != 3 {
		t.Errorf("%+v, %v", got[0], err)
	}
}

func TestDirs_InAShell(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{"a b/client/x", "a b/.hidden", "a b/..two", "a b/it's", "a b/*", "file"} {
		if runtime.GOOS != "windows" || !strings.Contains(f, "*") {
			writeFile(t, filepath.Join(root, f), "")
		}
	}
	names := []dirEntry{{"..two", false}, {".hidden", false}, {"client", true}, {"it's", false}}
	makeLink(t, filepath.Join(root, "a b"), filepath.Join(root, "link"))
	makeLink(t, filepath.Join(root, "none"), filepath.Join(root, "a b", "gone"))
	names = append(names, dirEntry{"gone", false})
	if runtime.GOOS != "windows" {
		names = append(names, dirEntry{"*", false})
	}
	closed := filepath.Join(root, "closed")
	if err := os.Mkdir(closed, 0o311); err != nil { // open to go through, and nobody can list it
		t.Fatal(err)
	}
	shelltest.Each(t, func(t *testing.T, shell []string) {
		at := shelltest.Path(root)
		out, err := shelltest.Run(t, shell, "", "cd "+connector.ShellQuote(at)+" && pwd -P")
		if err != nil {
			t.Fatal(err)
		}
		real := strings.TrimSpace(out)
		ask := func(list, places []string) []*dirAnswer {
			out, err := shelltest.Run(t, shell, "", dirsLinux(list, places))
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			res, err := parseDirs(out, len(list)+len(places))
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			return res
		}
		got := ask([]string{at + "/a b", at + "/none/x", at + "/file", at + "/file/x", at + "/a b/client/"}, []string{at + "/a b", "/", "/norca-none"})
		sortNames := func(names []dirEntry) []dirEntry {
			return slices.SortedFunc(slices.Values(names), func(a, b dirEntry) int { return strings.Compare(a.name, b.name) })
		}
		for i, want := range []dirAnswer{{real: real + "/a b", names: names, listed: true}, {real: real + "/none/x", listed: true}, {}, {},
			{real: real + "/a b/client", names: []dirEntry{{"x", false}}, listed: true},
			{real: real + "/a b", listed: true}, {real: "/", listed: true}, {real: "/norca-none", listed: true}} {
			if a := got[i]; a.real != want.real || a.listed != want.listed || !slices.Equal(sortNames(a.names), sortNames(want.names)) {
				t.Errorf("%d: %+v, want %+v", i, *a, want)
			}
		}
		if runtime.GOOS != "windows" && os.Getuid() != 0 {
			if got := ask([]string{at + "/closed"}, nil); got[0].listed {
				t.Errorf("%+v", got[0])
			}
		}
		got = ask([]string{at + "/link", at + "/link/client", at + "/link/none", at + "/a b/gone"}, nil)
		if got[0].real != real+"/a b" || got[1].real != real+"/a b/client" || got[2].real != real+"/a b/none" || !got[2].listed || got[3].real != "" || got[3].listed {
			t.Errorf("%+v %+v %+v %+v", got[0], got[1], got[2], got[3])
		}
	})
}

// makeLink makes a link that needs no rights: on Windows a junction, which its shells take for a link too.
func makeLink(t *testing.T, to, link string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		if err := os.Symlink(to, link); err != nil {
			t.Fatal(err)
		}
	} else if out, err := exec.CommandContext(t.Context(), "cmd.exe", "/c", "mklink", "/J", link, to).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

func TestDirs_InPowerShell(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("no Windows")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{`a b\client\x`, `a b\it's`} {
		writeFile(t, filepath.Join(root, f), "")
	}
	makeLink(t, root+`\a b`, root+`\link`)
	makeLink(t, root+`\no`, root+`\gone`)
	circle := t.TempDir()
	makeLink(t, circle+`\b`, circle+`\a`)
	makeLink(t, circle+`\a`, circle+`\b`)
	list := []string{root + `\a b`, strings.ReplaceAll(root, `\`, "/") + "/link", root + `\link\none`, root, root + `\gone`, circle + `\a\x`}
	out, err := exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "$ErrorActionPreference = 'Stop'; "+
		dirsWindows(list, []string{root + `\link\client`})).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	got, err := parseDirs(string(out), len(list)+1)
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	in := []dirEntry{{"client", true}, {"it's", false}}
	for i, want := range []dirAnswer{{real: `\a b`, names: in, listed: true}, {real: `\a b`, names: in, listed: true}, {real: `\a b\none`, listed: true},
		{names: []dirEntry{{"a b", true}, {"gone", false}, {"link", false}}, listed: true}, {real: `\no`, listed: true}, {}, {real: `\a b\client`, listed: true}} {
		if want.listed {
			want.real = root + want.real
		}
		if a := got[i]; !strings.EqualFold(a.real, want.real) || a.listed != want.listed || !slices.Equal(a.names, want.names) {
			t.Errorf("%d: %+v, want %+v", i, *a, want)
		}
	}
}

// A cloned machine has the name of the first one. Nobody can say which one a plan means.
func TestRead_TwoNodesWithOneName(t *testing.T) {
	c := startCluster(t, 1, 2)
	was := c.nodes[0].api
	c.nodes[0].api = func(p, token string) (int, string) {
		status, body := was(p, token)
		return status, strings.ReplaceAll(body, "client-2", "client-1")
	}
	c.nodes[2].files["/etc/norca.d/norca.hcl"] = "name = \"client-1\"\n" + clientConfig
	got := readCluster(t, c, c.options())
	if len(got.Nodes) != 3 {
		t.Fatalf("%+v", got.Nodes)
	}
	for i, other := range []string{"", "n-0002", "n-0001"} {
		n := got.Nodes[i]
		if want := "the client at 127.0.0.1"; other != "" && (!strings.Contains(n.Error, want) || !strings.Contains(n.Error, other)) || other == "" && n.Error != "" {
			t.Errorf("%s %s: %q", n.Name, n.ClientID, n.Error)
		}
	}
}

// A server and a client can be one machine, also when they tell the others two addresses.
func TestRead_ServerAndClientWithOneName(t *testing.T) {
	for _, same := range []bool{true, false} {
		c := startCluster(t, 1, 1)
		was := c.nodes[0].api
		c.nodes[0].api = func(p, token string) (int, string) {
			status, body := was(p, token)
			return status, strings.ReplaceAll(body, "client-1", "server-1")
		}
		c.nodes[1].files["/etc/norca.d/norca.hcl"] = "name = \"server-1\"\n" + clientConfig
		if same {
			for _, h := range c.nodes {
				h.files["/etc/norca.d/norca.hcl"] = "name = \"server-1\"\n" + serverConfig + "client {\n enabled = true\n}\n"
				h.files["/opt/norca/client/client-id"], h.files["/opt/norca/server/node-id"] = "n-0001", "s-1"
			}
		}
		if !same { // each of the two has a client of its own
			c.nodes[0].files["/etc/norca.d/norca.hcl"] = "name = \"server-1\"\n" + serverConfig + "client {\n enabled = true\n}\n"
			c.nodes[0].files["/opt/norca/client/client-id"] = "n-0055"
		}
		got := readCluster(t, c, c.options())
		if n := got.Nodes[0]; same && (len(got.Nodes) != 1 || n.Error != "" || n.Role != RoleServer || n.ClientID != "n-0001" || n.NodePool != "default" || len(n.Drivers) != 2) {
			t.Errorf("one machine: %+v", got.Nodes)
		}
		if !same && (len(got.Nodes) != 2 || !strings.Contains(got.Nodes[0].Error, "the client at 127.0.0.12") || !strings.Contains(got.Nodes[1].Error, "the server at 127.0.0.11")) {
			t.Errorf("two machines: %+v", got.Nodes)
		}
	}
}

// Two agents on the address of a server cannot both be its client.
func TestRead_TwoClientsOfAServer(t *testing.T) {
	c := startCluster(t, 1, 0)
	for _, id := range []string{"n-0001", "n-0002"} {
		c.more = append(c.more, map[string]any{"ID": id, "Name": "server-1", "Address": c.nodes[0].Host, "Status": "ready"})
	}
	if got := readCluster(t, c, c.options()); len(got.Nodes) != 2 || got.Nodes[0].Error == "" || got.Nodes[1].Error == "" {
		t.Errorf("%+v", got.Nodes)
	}
}

// A server that was a client before has an old entry, which is down.
func TestRead_OldEntryOfAServer(t *testing.T) {
	c := startCluster(t, 1, 0)
	for _, address := range []string{"127.0.0.99", c.nodes[0].Host} {
		c.more = []map[string]any{{"ID": "n-0009", "Name": "server-1", "Address": address, "Status": "down"}}
		if got := readCluster(t, c, c.options()); len(got.Nodes) != 1 || got.Nodes[0].Error != "" || got.Nodes[0].ClientID != "" {
			t.Errorf("%s: %+v", address, got.Nodes)
		}
	}
}

// The first server that answers gives the lists.
func TestRead_NextServer(t *testing.T) {
	c := startCluster(t, 2, 0)
	o := c.options()
	o.Servers = []string{"127.0.0.99", c.nodes[1].Host}
	got := readCluster(t, c, o)
	if len(got.Nodes) != 2 || got.Nodes[0].Error != "" {
		t.Errorf("%+v", got.Nodes)
	}
	if len(got.Notes) != 1 || !strings.Contains(got.Notes[0], "the server 127.0.0.99 of the options was not read: ") {
		t.Errorf("notes: %q", got.Notes)
	}
	o.Servers = []string{"127.0.0.98", "127.0.0.99"}
	_, err := Read(t.Context(), o, c.connect)
	if err == nil || !strings.Contains(err.Error(), "127.0.0.98") || !strings.Contains(err.Error(), "127.0.0.99") {
		t.Errorf("got %v", err)
	}
}

// An address of the operator is where the machine is reached. In the cluster it
// keeps its own.
func TestRead_AddressOfTheOperator(t *testing.T) {
	c := startCluster(t, 1, 1)
	c.more = []map[string]any{{"ID": "n-0009", "Name": "client-9", "Address": "10.9.9.9", "Status": "ready"}}
	c.nodes[1].files["/etc/norca.d/norca.hcl"] = "name = \"client-9\"\n" + clientConfig
	c.nodes[1].files["/opt/norca/client/client-id"] = "n-0009"
	o := c.options()
	o.Nodes = map[string]string{"client-9": c.nodes[1].Host}
	got := readCluster(t, c, o)
	if n := nodeNamed(t, got, "client-9"); n.Error != "" || n.Address != c.nodes[1].Host || n.ClusterAddress != "10.9.9.9" {
		t.Errorf("%+v", n)
	}
	// client-1 has the address of the same machine, which is another node.
	if n := nodeNamed(t, got, "client-1"); !strings.Contains(n.Error, "client-9") {
		t.Errorf("the wrong machine was taken: %+v", n)
	}
	o.Nodes = map[string]string{"no-such": "10.0.0.1"}
	if _, err := Read(t.Context(), o, c.connect); err == nil || !strings.Contains(err.Error(), "no-such") {
		t.Errorf("a name that the cluster does not have: %v", err)
	}
}

// A machine of node scaling comes and goes, so nobody connects to it.
func TestRead_Scaled(t *testing.T) {
	c := startCluster(t, 1, 0)
	c.more = []map[string]any{{"ID": "n-0009", "Name": "web-a1", "Address": "127.0.0.99", "Status": "ready", "scaled": true}}
	if n := nodeNamed(t, readCluster(t, c, c.options()), "web-a1"); !n.Scaled || n.Error != "" {
		t.Errorf("%+v", n)
	}
}

// The list keeps the entry of a node that was made again for a while.
// The Variable of node scaling has the key of a CA, which stays where it is.
func TestRead_NodeScaling(t *testing.T) {
	c := startCluster(t, 1, 0)
	if got := readCluster(t, c, c.options()); got.Scaling != nil || got.LinkCA || len(got.Notes) != 0 {
		t.Errorf("%+v", got)
	}
	c.scaling = `{"Path": "nodescaler/bootstrap/eu", "Items": {"node_ca_key": "hunter2", "validity": "60d", "trust_domain": "eu.norca", "join_binary": "/opt/norca-join", "install_script": "#!/bin/sh"}}`
	c.linkCA = `{"Installed": true}`
	got := readCluster(t, c, c.options())
	if got.Scaling == nil || *got.Scaling != (Scaling{Namespace: "scaling", Validity: "60d", TrustDomain: "eu.norca", JoinBinary: "/opt/norca-join", Boot: true}) || !got.LinkCA {
		t.Errorf("%+v %t", got.Scaling, got.LinkCA)
	}
	if strings.Contains(fmt.Sprintf("%+v", got), "hunter2") {
		t.Error("the key is in the result")
	}
}

func TestRead_OldEntryOfANode(t *testing.T) {
	c := startCluster(t, 1, 1)
	c.more = []map[string]any{
		{"ID": "n-0000", "Name": "client-1", "Address": "127.0.0.98", "Status": "down", "ModifyIndex": 90},
		{"ID": "n-9999", "Name": "client-1", "Address": "127.0.0.99", "Status": "down", "ModifyIndex": 91},
	}
	got := readCluster(t, c, c.options())
	if n := nodeNamed(t, got, "client-1"); len(got.Nodes) != 2 || n.ClientID != "n-0001" || n.Error != "" {
		t.Errorf("%+v", got.Nodes)
	}
}

// When all entries of a name are down, the last one that changed counts.
func TestRead_EntriesThatAreDown(t *testing.T) {
	c := startCluster(t, 1, 0)
	for i, index := range []int{90, 92, 91} {
		c.more = append(c.more, map[string]any{"ID": fmt.Sprintf("n-%d", i), "Name": "gone", "Address": fmt.Sprintf("127.0.0.%d", 97+i), "Status": "down", "ModifyIndex": index})
	}
	if n := nodeNamed(t, readCluster(t, c, c.options()), "gone"); n.ClientID != "n-1" {
		t.Errorf("%+v", n)
	}
}

// A server that left is no part of the cluster, and one that failed is.
func TestRead_ServerThatLeft(t *testing.T) {
	c := startCluster(t, 1, 0)
	for _, status := range []string{"left", "failed"} {
		c.members = append(c.members, map[string]any{"Name": status + ".eu", "Addr": "127.0.0.99", "Status": status})
	}
	got := readCluster(t, c, c.options())
	if len(got.Nodes) != 2 || nodeNamed(t, got, "failed").Error == "" {
		t.Errorf("%+v", got.Nodes)
	}
}

// Reading changes nothing on a machine: a change does not go through the
// connection.
func TestRead_ConnectionChangesNothing(t *testing.T) {
	c := startCluster(t, 1, 0)
	r := &run{ctx: t.Context(), options: c.options(), connect: c.connect}
	r.options.Limit = DefaultLimit
	m := r.read(c.nodes[0].Host, "")
	defer m.close()
	if m.Error != "" {
		t.Fatal(m.Error)
	}
	n := len(c.nodes[0].commands)
	_, _ = m.conn.ExecuteCommand("touch /x")
	_ = m.conn.CopyFile(strings.NewReader("x"), "/x", 0o600)
	if h := c.nodes[0]; len(h.commands) != n || len(h.writes) > 0 {
		t.Errorf("ran %q, wrote %q", h.commands[n:], h.writes)
	}
}

// A server can run a client too. It is one node.
func TestRead_ServerWithAClient(t *testing.T) {
	c := startCluster(t, 1, 0)
	c.more = []map[string]any{{"ID": "n-0001", "Name": "server-1", "Address": c.nodes[0].Host, "Status": "ready", "NodePool": "infra"}}
	h := c.nodes[0]
	h.files["/etc/norca.d/norca.hcl"] += "client {\n enabled = true\n}\n"
	h.files["/opt/norca/client/client-id"] = "n-0001"
	got := readCluster(t, c, c.options())
	if n := nodeNamed(t, got, "server-1"); len(got.Nodes) != 1 || n.Role != RoleServer || n.ServerID != "s-1" || n.ClientID != "n-0001" || n.NodePool != "infra" {
		t.Errorf("%+v", got.Nodes)
	}
}

func TestRead_ManyNodes(t *testing.T) {
	c := startCluster(t, 1, 0)
	for i := range 2*pageOfNodes + 1 {
		c.more = append(c.more, map[string]any{"ID": fmt.Sprintf("n-%05d", i), "Name": fmt.Sprintf("web-%d", i), "Status": "ready", "scaled": true})
	}
	if got := readCluster(t, c, c.options()); len(got.Nodes) != 2*pageOfNodes+2 {
		t.Errorf("%d nodes", len(got.Nodes))
	}
}

// An agent can have several files, and settings among its arguments.
func TestRead_FilesOfTheAgent(t *testing.T) {
	c := startCluster(t, 1, 1)
	h := c.nodes[1]
	h.args = []string{"/usr/local/bin/norca", "agent", "-config", "/etc/norca.d", "--config=more.hcl", "-node=client-1",
		"-client", "-meta", "rack=r1", "-servers=10.0.0.1,10.0.0.2", "-log-json=false", "-vault-namespace=x"}
	h.files = map[string]string{"/etc/norca.d/b.hcl": clientConfig, "/etc/norca.d/a.json": "{}", "/etc/norca.d/readme.txt": "x", "/more.hcl": "log_level = \"WARN\"\n",
		"/opt/norca/client/client-id": "n-0001"}
	n := nodeNamed(t, readCluster(t, c, c.options()), "client-1")
	if n.Error != "" {
		t.Fatal(n.Error)
	}
	var paths []string
	for _, f := range n.Config {
		paths = append(paths, f.Path)
	}
	if want := []string{"/etc/norca.d/a.json", "/etc/norca.d/b.hcl", "/more.hcl", argumentsFile}; !slices.Equal(paths, want) {
		t.Fatalf("files %v, want %v", paths, want)
	}
	tree, err := ParseAgentConfig(n.Config)
	if err != nil {
		t.Fatal(err)
	}
	if v := at(t, tree, "client", "meta", "rack"); v.Value != "r1" {
		t.Errorf("meta %q", v.Value)
	}
	if v := at(t, tree, "client", "servers"); len(v.Content) != 2 || v.Content[1].Value != "10.0.0.2" {
		t.Errorf("servers %v", v.Content)
	}
	if v := at(t, tree, "the argument -vault-namespace"); v.Value != "x" {
		t.Errorf("an argument without a key: %q", v.Value)
	}
}

func TestRead_BadFile(t *testing.T) {
	c := startCluster(t, 1, 5)
	c.nodes[1].files["/etc/norca.d/norca.hcl"] = "region = \n = \"hunter2\""
	c.nodes[2].files = map[string]string{}
	c.nodes[3].args = nil
	c.nodes[4].agents = 2
	c.nodes[5].probe = strings.Replace(debianProbe, "ID=debian", "ID=plan9", 1)
	got := readCluster(t, c, c.options())
	for name, want := range map[string]string{
		"client-1": "/etc/norca.d/norca.hcl", "client-2": "/etc/norca.d/norca.hcl is not there", "client-3": "no agent of Norca runs",
		"client-4": "2 agents of Norca run", "client-5": "its operating system is not of a family",
	} {
		if n := nodeNamed(t, got, name); !strings.Contains(n.Error, want) || strings.Contains(n.Error, "hunter2") {
			t.Errorf("%s: %q, want %q", name, n.Error, want)
		}
	}
}

// Each apply needs a management token. Another one can read all lists, and would fail only after
// the restarts of the agents.
func TestRead_KindOfToken(t *testing.T) {
	for _, tt := range []struct{ acl, status, answer, want string }{
		{"true", "200", `{"Type": "client"}`, "the token is no management token (its type is client)"},
		{"true", "200", `{}`, "the token is no management token"},
		{"true", "200", `{"Type": "management"}`, ""},
		{"true", "500", "x", "/v1/acl/token/self: HTTP 500"},
		{"true", "403", "x", "the cluster does not accept the token"},
		{"false", "400", "ACL support disabled", ""},
		{"false", "200", `{"Type": "client"}`, "the token is no management token (its type is client)"}, // another server has ACLs
	} {
		c := startCluster(t, 1, 1)
		c.token = "the-token"
		h := c.nodes[0]
		h.files["/etc/norca.d/norca.hcl"] += "acl {\n enabled = " + tt.acl + "\n}\n"
		h.api = func(p, token string) (int, string) {
			if p == "/v1/acl/token/self" && token == c.token {
				status, _ := strconv.Atoi(tt.status)
				return status, tt.answer
			}
			return c.answer(p, token)
		}
		_, err := Read(t.Context(), c.options(), c.connect)
		if (tt.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%+v: %v", tt, err)
		}
		if _, refused := errors.AsType[*RefusedError](err); refused != strings.Contains(tt.want, "management") {
			t.Errorf("%+v: %v", tt, err)
		}
	}
}

// A list that the token may not read is a note, and not the end.
func TestRead_ListWithoutRight(t *testing.T) {
	c := startCluster(t, 1, 0)
	h := c.nodes[0]
	h.api = func(p, token string) (int, string) {
		if strings.HasPrefix(p, "/v1/releases") || strings.HasPrefix(p, "/v1/vars") || strings.HasPrefix(p, "/v1/mtls") {
			if strings.Contains(p, "vars") {
				return 200, "[{"
			}
			return 403, "Permission denied"
		}
		return c.answer(p, token)
	}
	got := readCluster(t, c, c.options())
	if len(got.Notes) != 4 || !strings.Contains(got.Notes[0], "the token has no right to read this") || !strings.Contains(got.Notes[1], "cannot be read") ||
		!strings.Contains(got.Notes[2], "link CA") || !strings.Contains(got.Notes[3], "node scaling") {
		t.Errorf("notes: %q", got.Notes)
	}
}

// A cluster in the middle of a rotation of its CA is refused. An apply would give all nodes one CA,
// and cut off those that have a certificate of the other one.
// The agent takes the first certificate of the file, which can have the key before it.
func TestRead_FormOfTheCertificate(t *testing.T) {
	bundle, err := testCA(t).Issue(pki.ServerIdentity("eu", []string{"127.0.0.11"}, []string{"api.example.com"}), 1)
	if err != nil {
		t.Fatal(err)
	}
	cert, key := string(bundle.CertPEM), string(bundle.KeyPEM)
	for text, want := range map[string]bool{cert: true, key + cert: true, cert + key: true, key: false, "text": false, "": false, "no file": false,
		"-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n": false} {
		c := startCluster(t, 1, 0)
		c.nodes[0].files["/etc/norca.d/norca.hcl"] += "tls {\n rpc = true\n cert_file = \"/etc/norca.d/tls/cert.pem\"\n}\n"
		if c.nodes[0].files["/etc/norca.d/tls/cert.pem"] = text; text == "no file" {
			delete(c.nodes[0].files, "/etc/norca.d/tls/cert.pem")
		}
		got := readCluster(t, c, c.options())
		s := nodeNamed(t, got, "server-1")
		if known := s.certificate() != nil && slices.Contains(s.certificate().DNSNames, "api.example.com"); known != want {
			t.Errorf("%.40q: the names are known: %t", text, known)
		}
		if notes := strings.Count(strings.Join(got.Notes, "\n"), "the certificate of server-1 was not read, so nobody knows its names: "); (notes == 1) == want || notes > 1 {
			t.Errorf("%.40q: %q", text, got.Notes)
		}
	}
}

func TestRead_RotationOfTheCA(t *testing.T) {
	one, next := string(testCA(t).CertPEM), string(testCA(t).CertPEM)
	for name, test := range map[string]struct {
		ca   []string // of server-1, client-1 and client-2
		want string
	}{
		"trust on all":           {[]string{one + next, one + next, one + next}, "The nodes server-1, client-1, client-2 trust several CAs."},
		"trust on the servers":   {[]string{one + next, one, one}, "The node server-1 trusts several CAs."},
		"two CAs":                {[]string{one, next, next}, "The nodes have 2 different CAs."},
		"one CA":                 {[]string{one, one, one}, ""},
		"one CA in another form": {[]string{one, "# the CA\n" + one, one + one}, ""},
		"no TLS":                 {[]string{one, next, one + next}, ""},
		"not known on a node":    {[]string{one, one, ""}, ""},
	} {
		c := startCluster(t, 1, 2)
		for i, h := range c.nodes {
			if h.files["/etc/norca.d/norca.hcl"] += "tls {\n rpc = " + strconv.FormatBool(name != "no TLS") + "\n ca_file = \"ca.pem\"\n}\n"; test.ca[i] == "" {
				h.files["/etc/norca.d/norca.hcl"] = strings.Replace(h.files["/etc/norca.d/norca.hcl"], " ca_file = \"ca.pem\"\n", "", 1)
			}
			h.files["/ca.pem"] = test.ca[i]
		}
		_, err := Read(t.Context(), c.options(), c.connect)
		_, refused := errors.AsType[*RefusedError](err)
		if refused != (test.want != "") || !refused && err != nil || refused && (!strings.Contains(err.Error(), test.want) || !strings.Contains(err.Error(), "rotate-ca --show") || !strings.Contains(err.Error(), "The deployer can use only one CA")) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The program of the server gets the files and the address of its agent.
func TestRead_AsksWithTLS(t *testing.T) {
	c := startCluster(t, 1, 0)
	h := c.nodes[0]
	h.files["/etc/norca.d/norca.hcl"] += "tls {\n http = true\n rpc = true\n ca_file = \"/etc/norca.d/ca.pem\"\n cert_file = \"pki/c.pem\"\n key_file = \"/k\"\n}\n"
	h.files["/etc/norca.d/ca.pem"], h.files["/pki/c.pem"] = "the CA", "x"
	if got := readCluster(t, c, c.options()); got.Nodes[0].CA != "the CA" {
		t.Errorf("CA %q", got.Nodes[0].CA)
	}
	call := h.commands[slices.IndexFunc(h.commands, func(c string) bool { return strings.Contains(c, "'operator' 'api'") })]
	for _, want := range []string{"NORCA_ADDR='https://127.0.0.1:4646'", "NORCA_CACERT='/etc/norca.d/ca.pem'", "NORCA_CLIENT_CERT='/pki/c.pem'", "NORCA_CLIENT_KEY='/k'"} {
		if !strings.Contains(call, want) {
			t.Errorf("no %s in %s", want, call)
		}
	}
}

// The certificate of a cluster that was set up by hand often has no address, only
// the name of the server.
func TestRead_CertificateWithoutTheAddress(t *testing.T) {
	c := startCluster(t, 1, 0)
	h := c.nodes[0]
	h.files["/etc/norca.d/norca.hcl"] += "tls {\n http = true\n}\n"
	was := h.api
	h.api = func(p, token string) (int, string) {
		if !strings.Contains(h.commands[len(h.commands)-1], "NORCA_TLS_SERVER_NAME='server.eu.norca'") {
			return 499, "Error performing request: x509: certificate is valid for server.eu.norca, not 127.0.0.1"
		}
		return was(p, token)
	}
	if got := readCluster(t, c, c.options()); len(got.Nodes) != 1 {
		t.Errorf("%+v", got.Nodes)
	}
}

// The certificate of an agent says its names. Without it the machine is read all the same.
func TestRead_Certificate(t *testing.T) {
	c := startCluster(t, 1, 1)
	for i, h := range c.nodes {
		h.files["/etc/norca.d/norca.hcl"] += "tls {\n rpc = true\n cert_file = \"/etc/norca.d/tls/cert.pem\"\n}\n"
		if i == 0 {
			h.files["/etc/norca.d/tls/cert.pem"] = "the certificate"
		}
	}
	got := readCluster(t, c, c.options())
	if s, w := nodeNamed(t, got, "server-1"), nodeNamed(t, got, "client-1"); s.Cert != "the certificate" || s.Error != "" || w.Error != "" || w.Cert != "" {
		t.Errorf("%+v %+v", s, w)
	}
	if !slices.ContainsFunc(got.Notes, func(n string) bool {
		return strings.HasPrefix(n, "the certificate of client-1 was not read, so nobody knows its names")
	}) {
		t.Errorf("%q", got.Notes)
	}
}

// The first machine is one that nobody knows anything of.
func TestRead_Windows(t *testing.T) {
	c := startCluster(t, 1, 0)
	c.token = "the-token"
	h := c.nodes[0]
	h.makeWindows(t, "WIN1")
	h.files = map[string]string{"/C:/ProgramData/Norca/config/norca.hcl": "name = \"server-1\"\r\n" + strings.ReplaceAll(windowsText(serverConfig), "\n", "\r\n"),
		dataOfWindows + "/server/node-id": "s-1"}
	got, err := Read(t.Context(), c.options(), c.connect)
	if err != nil {
		t.Fatal(err)
	}
	n := nodeNamed(t, got, "server-1")
	if n.Error != "" || n.Platform != "windows" || n.Facts.Arch != "amd64" || len(n.Config) != 1 || n.Service.Name != "norca" {
		t.Errorf("%+v", n)
	}
	if len(h.files) != 2 || len(h.writes) != 1 || !strings.HasSuffix(h.writes[0], "/token") {
		t.Fatalf("files %v, written %v", h.files, h.writes)
	}
	for _, cmd := range h.commands {
		if strings.Contains(cmd, c.token) {
			t.Error("a command has the token")
		}
	}
	dir := strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(h.writes[0], "/"), "/token"), "/", `\`)
	if !slices.ContainsFunc(h.commands, func(cmd string) bool { return strings.Contains(cmd, "secure_dir '"+dir+"'") }) {
		t.Error("the directory of the token is not private")
	}
}

// A command line of Windows is short, and a node can have many directories.
func TestRead_WindowsWithManyPaths(t *testing.T) {
	c := startCluster(t, 1, 0)
	h := c.nodes[0]
	h.makeWindows(t, "WIN1")
	var volumes strings.Builder
	for i := range 40 {
		fmt.Fprintf(&volumes, " host_volume \"v%d\" {\n path = \"D:\\\\the volumes of the jobs\\\\volume number %d\"\n }\n", i, i)
	}
	h.files = map[string]string{"/C:/ProgramData/Norca/config/norca.hcl": "name = \"server-1\"\n" + windowsText(serverConfig) + "client {\n enabled = true\n" + volumes.String() + "}\n",
		dataOfWindows + "/server/node-id": "s-1"}
	n := nodeNamed(t, readCluster(t, c, c.options()), "server-1")
	if n.Error != "" || len(n.dirs.others) != 40 {
		t.Fatalf("%q, %d volumes", n.Error, len(n.dirs.others))
	}
	for p, a := range n.dirs.answers {
		if n.dirs.key(a.real) != p || !a.listed {
			t.Errorf("the answer for %s is %+v", p, a)
		}
	}
	if a := n.dirs.answers["c:/norca/data"]; a == nil || !slices.Equal(a.names, []dirEntry{{"server", true}}) {
		t.Errorf("%+v", a)
	}
}

// Another login than root becomes root for all but the first question.
func TestRead_Become(t *testing.T) {
	c := startCluster(t, 1, 0)
	o := c.options()
	o.Connection.SSHUser, o.Connection.Become = "ops", true
	h := c.nodes[0]
	for _, by := range []string{"sudo", "doas"} {
		h.commands, h.asRoot = nil, nil
		h.probe = strings.Replace(strings.Replace(debianProbe, "\n0\n", "\n1000\n", 1), "sudo", by, 1)
		got := readCluster(t, c, o)
		wrong := slices.ContainsFunc(h.asRoot, func(s string) bool { return s != by })
		if got.Nodes[0].Error != "" || len(h.asRoot) != len(h.commands)-1 || wrong {
			t.Errorf("%s: %d commands, as root %v: %+v", by, len(h.commands), h.asRoot, got.Nodes[0])
		}
	}
}

func TestRead_Abort(t *testing.T) {
	c := startCluster(t, 1, 0)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Read(ctx, c.options(), c.connect); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
}

// More machines than are read at a time. No connection stays open behind its machine.
func TestRead_MoreMachinesThanAtOnce(t *testing.T) {
	c := startCluster(t, 1, nodesAtOnce+5)
	got := readCluster(t, c, c.options())
	for _, n := range got.Nodes {
		if n.Error != "" || len(n.Config) != 1 {
			t.Errorf("%s: %+v", n.Name, n)
		}
	}
	if c.opened != nodesAtOnce+6 || c.most > nodesAtOnce+1 { // and the server
		t.Errorf("%d connections, %d at one time", c.opened, c.most)
	}
}

// After an abort the file with the token is gone when Read returns: the program can end
// then.
func TestRead_AbortRemovesTheToken(t *testing.T) {
	c := startCluster(t, 1, 0)
	c.token = "the-token"
	h := c.nodes[0]
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h.api = func(string, string) (int, string) { cancel(); return 200, "[]" }
	if _, err := Read(ctx, c.options(), c.connect); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	if left := h.left(); len(h.writes) != 1 || len(left) > 0 {
		t.Errorf("written %v, left %v", h.writes, left)
	}
}

// The agent takes the gossip key of its configuration only at its first start. The key ring
// counts after that, and its first key is the one in use.
func TestRead_GossipKey(t *testing.T) {
	const ring = "/opt/norca/server/serf.keyring"
	for name, tt := range map[string]struct{ encrypt, ring, want, note string }{
		"none":              {"", "", "", ""},
		"the same":          {"b2xk", `["b2xk"]`, "b2xk", ""},
		"another one":       {"b2xk", `["bmV3", "b2xk"]`, "bmV3", "server-1 has another gossip key than its configuration"},
		"only in the ring":  {"", `["bmV3"]`, "bmV3", "server-1 has another gossip key than its configuration"},
		"no ring":           {"b2xk", "", "b2xk", "the key ring of server-1 (" + ring + ") was not read"},
		"a ring that broke": {"b2xk", `["b2xk"`, "b2xk", "the key ring of server-1 (" + ring + ") was not read"},
		"an empty key":      {"b2xk", `[""]`, "b2xk", "the key ring of server-1 (" + ring + ") was not read"},
		"an empty ring":     {"b2xk", `[]`, "b2xk", "the key ring of server-1 (" + ring + ") was not read"},
	} {
		c := startCluster(t, 1, 1)
		h := c.nodes[0]
		if tt.encrypt != "" {
			h.files["/etc/norca.d/norca.hcl"] = strings.Replace(h.files["/etc/norca.d/norca.hcl"], "server {\n", "server {\n encrypt = \""+tt.encrypt+"\"\n", 1)
		}
		c.nodes[1].files[ring] = "of a server that it was before"
		if tt.ring != "" {
			h.files[ring] = tt.ring
		}
		got := readCluster(t, c, c.options())
		p, rest, err := Map(got)
		if err != nil {
			t.Fatal(err)
		}
		if p.Security.GossipEncryptionKey != tt.want {
			t.Errorf("%s: the key %q, want %q", name, p.Security.GossipEncryptionKey, tt.want)
		}
		for _, r := range rest {
			if r.Key == "server.encrypt" {
				t.Errorf("%s: a line for a key that stays: %v", name, r)
			}
		}
		notes := strings.Join(got.Notes, "\n")
		if tt.note == "" && notes != "" || !strings.Contains(notes, tt.note) || strings.Contains(notes, "b2xk") || strings.Contains(notes, "bmV3") {
			t.Errorf("%s: notes %q", name, notes)
		}
	}
}

// What reads the cluster for another package cannot change it.
func TestAsker_OnlyReads(t *testing.T) {
	c := startCluster(t, 1, 0)
	conn, err := c.connect(t.Context(), &config.NodeConfig{Host: c.nodes[0].Host, Platform: "linux", Connection: c.options().Connection})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ask := asker{&api{conn: conn, program: "/usr/local/bin/norca"}}
	if status, _, err := ask.API(t.Context(), "PUT", "/v1/regions", nil); err == nil || status != 0 || len(c.asked) > 0 {
		t.Errorf("status %d, error %v, asked %q", status, err, c.asked)
	}
	if status, body, err := ask.API(t.Context(), "GET", "/v1/regions", nil); err != nil || status != 200 || body != `["eu"]` {
		t.Errorf("status %d, body %q, error %v", status, body, err)
	}
}

func TestAPIAddress(t *testing.T) {
	for _, tt := range []struct{ text, want string }{
		{``, "http://127.0.0.1:4646"},
		{`tls { http = true }`, "https://127.0.0.1:4646"},
		{`tls { rpc = true }`, "http://127.0.0.1:4646"},
		{`ports { http = 14646 }`, "http://127.0.0.1:14646"},
		{`bind_addr = "0.0.0.0"`, "http://127.0.0.1:4646"},
		{`bind_addr = "10.0.0.5"`, "http://10.0.0.5:4646"},
		{"bind_addr = \"10.0.0.5\"\naddresses { http = \"10.0.0.6 127.0.0.1\" }", "http://10.0.0.6:4646"},
		{`bind_addr = "::"`, "http://127.0.0.1:4646"},
		{`bind_addr = "fd00::5"`, "http://[fd00::5]:4646"},
		{`bind_addr = "{{ GetPrivateIP }}"`, "http://192.0.2.7:4646"},
	} {
		tree, err := ParseAgentConfig([]ConfigFile{{"a.hcl", []byte(tt.text)}})
		if err != nil {
			t.Fatal(err)
		}
		if got := apiAddress(tree, "192.0.2.7"); got != tt.want {
			t.Errorf("%s: %s, want %s", tt.text, got, tt.want)
		}
	}
}

// The questions for the agents of a machine run in each shell that a node can
// have. A directory stands for /proc.
func TestLinuxAgents_InAShell(t *testing.T) {
	proc := t.TempDir()
	write := func(p, text string) { writeFile(t, filepath.Join(proc, p), text) }
	write("77/comm", "norca\n")
	write("77/cmdline", "/opt/norca/bin/norca\x00agent\x00-config=/etc/my conf\x00-encrypt=x\x00")
	write("77/environ", "HOME=/\x00PATH=/bin\x00NORCA_TOKEN=hunter2\x00AWS_SECRET_ACCESS_KEY=hunter2\x00my.new-one=1\x00"+
		"LC_ALL=C\x00INVOCATION_ID=5\x00KEY=-----BEGIN\nhunter2MIIB==\nhunter2=x\nEND\x00NORCA_ADDR=y\x00")
	write("77/limits", "Limit                     Soft Limit           Hard Limit           Units     \nMax open files            4096                 524288               files     \n")
	write("77/cgroup", "0::/system.slice/norca.service\n")
	write("78/comm", "norca\n") // a process that runs a task
	write("78/cmdline", "/opt/norca/bin/norca\x00logmon\x00")
	write("80/comm", "norca\n") // another agent
	write("80/cmdline", "/norca\x00agent\x00")
	write("80/limits", "Max open files            unlimited            unlimited            files     \n")
	write("79/comm", "sh\n")
	write("self/comm", "norca\n")
	bin := shelltest.Commands(t, map[string]string{
		"readlink": `case "$1" in */exe) echo "/opt/norca/bin/norca (deleted)";; */cwd) echo /;; esac`,
		"stat":     "echo root", "systemctl": "echo FragmentPath=/lib/systemd/system/norca.service", "uname": "echo machine",
	})
	shelltest.Each(t, func(t *testing.T, shell []string) {
		out, err := shelltest.Run(t, shell, bin, strings.ReplaceAll(linuxAgents, "/proc/", shelltest.Path(proc)+"/"))
		if err != nil {
			t.Fatal(err, out)
		}
		if strings.Contains(out, "hunter2") {
			t.Error("the value of a variable left the machine")
		}
		got, err := parseAgents(out)
		if err != nil {
			t.Fatal(err)
		}
		if got.host != "machine" || len(got.agents) != 2 || got.agents[1].FileLimit != noFileLimit {
			t.Fatalf("%+v", got)
		}
		s := got.agents[0]
		if s.Name != "norca" || s.Unit != "/lib/systemd/system/norca.service" || s.User != "root" || s.FileLimit != 4096 ||
			s.Program != "/opt/norca/bin/norca" || !slices.Equal(s.Env, []string{"AWS_SECRET_ACCESS_KEY", "KEY", "NORCA_ADDR", "NORCA_TOKEN", "my.new-one"}) ||
			!slices.Equal(s.Args, []string{"-config=/etc/my conf", "-encrypt=x"}) {
			t.Errorf("%+v", s)
		}
	})
}

func TestPathKind_InAShell(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "it's", "a.hcl"), "")
	writeFile(t, filepath.Join(dir, "it's", ".b.hcl"), "")
	writeFile(t, filepath.Join(dir, "it's", "sub", "c.hcl"), "")
	shelltest.Each(t, func(t *testing.T, shell []string) {
		for p, want := range map[string]string{
			"it's": "directory\nin .b.hcl\nin a.hcl\nnorca-end\n", "it's/a.hcl": "file\nnorca-end\n", "no": "norca-end\n",
		} {
			out, err := shelltest.Run(t, shell, "", listLinux(shelltest.Path(dir)+"/"+p))
			lines := strings.SplitAfter(out, "\n")
			if len(lines) == 5 {
				slices.Sort(lines[1:3])
			}
			if err != nil || strings.Join(lines, "") != want {
				t.Errorf("%s: %v %q, want %q", p, err, out, want)
			}
		}
	})
}

// What a service of a machine is called, by the group of its process.
func TestServiceName(t *testing.T) {
	for group, want := range map[string]string{
		"0::/system.slice/norca.service":                       "norca",
		"1:name=systemd:/system.slice/orchestrator.service":    "orchestrator",
		"0::/system.slice/system-norca.slice/norca@eu.service": "norca@eu",
		"0::/openrc.norca":     "norca",
		"1:name=openrc:/norca": "norca",
		"0::/user.slice/user-0.slice/user@0.service/app.slice/x": "",
		"0::/":                                "",
		"0::/system.slice/norca.service/init": "norca",
		"4:cpu:/something":                    "",
		"0::/user.slice/user-0.slice/user@0.service/norca.service": "",
	} {
		if got := serviceOf([]string{group}); got != want {
			t.Errorf("%s: %q, want %q", group, got, want)
		}
	}
}

func TestParseAgents_FileLimit(t *testing.T) {
	for line, want := range map[string]int{"files 4096\n": 4096, "files unlimited\n": noFileLimit, "files \n": 0, "": 0} {
		got, err := parseAgents("host a\nprocess 7\n" + line + "arg /norca\narg agent\nunit x\nnorca-end\n")
		if err != nil || len(got.agents) != 1 || got.agents[0].FileLimit != want {
			t.Errorf("%q: %+v %v", line, got, err)
		}
	}
}

// OpenRC does not give each service a group of its own.
func TestParseAgents_OpenRC(t *testing.T) {
	for unit, want := range map[string]string{"/etc/init.d/norca": "norca", "": ""} {
		got, err := parseAgents("host a\nprocess 7\ncgroup 0::/\narg /norca\narg agent\nunit " + unit + "\nnorca-end\n")
		if err != nil || len(got.agents) != 1 || got.agents[0].Name != want || got.agents[0].Unit != unit {
			t.Errorf("%s: %+v %v", unit, got, err)
		}
	}
}

func TestParseAgents_Windows(t *testing.T) {
	got, err := parseWindowsAgents("\ufeff" + `{"Host":"WIN1","Env":["NORCA_ADDR","HTTPS_PROXY","Path"],"Agents":[{"Line":"\"C:\\Program Files\\Norca\\norca.exe\" agent -config \"C:\\ProgramData\\Norca\\config\\norca.hcl\"","Program":"C:\\Program Files\\Norca\\norca.exe","Service":"norca","User":"LocalSystem"},{"Line":"norca.exe logmon","Program":"x","Service":"","User":""}]}` + "\r\nnorca-end\r\n")
	if err != nil {
		t.Fatal(err)
	}
	if got.host != "WIN1" || len(got.agents) != 1 {
		t.Fatalf("%+v", got)
	}
	s := got.agents[0]
	if s.Name != "norca" || s.User != "LocalSystem" || s.Program != `C:\Program Files\Norca\norca.exe` ||
		!slices.Equal(s.Args, []string{"-config", `C:\ProgramData\Norca\config\norca.hcl`}) || !slices.Equal(s.Env, []string{"HTTPS_PROXY", "NORCA_ADDR"}) {
		t.Errorf("%+v", s)
	}
}

// The cluster says which client has Windows, so that no login is lost there.
func TestRead_PlatformOfAClient(t *testing.T) {
	c := startCluster(t, 1, 2)
	h := c.nodes[1]
	h.makeWindows(t, "client-1")
	h.files["/C:/ProgramData/Norca/config/norca.hcl"], h.files[dataOfWindows+"/client/client-id"] = "name = \"client-1\"\n"+windowsText(clientConfig), "n-0001"
	got := readCluster(t, c, c.options())
	if w, l := nodeNamed(t, got, "client-1"), nodeNamed(t, got, "client-2"); w.Error != "" || w.Platform != "windows" || l.Platform != "linux" || c.opened != 3 {
		t.Errorf("%d logins, %+v %+v", c.opened, w, l)
	}
	for system, want := range map[string]string{"": "", "Microsoft Windows 11 Pro": "windows", "alpine": "linux"} {
		if got := platformOf(system); got != want {
			t.Errorf("%q: %q", system, got)
		}
	}
}

// The agent has the name of the machine as DNS knows it. The letters are no other name on
// Windows, neither of a machine nor of a service.
func TestRead_WindowsNames(t *testing.T) {
	c := startCluster(t, 1, 1)
	h := c.nodes[1]
	h.makeWindows(t, "Client-1")
	h.files["/C:/ProgramData/Norca/config/norca.hcl"], h.files[dataOfWindows+"/client/client-id"] = windowsText(clientConfig), "n-0001"
	h.service = "Norca"
	if n := nodeNamed(t, readCluster(t, c, c.options()), "client-1"); n.Error != "" || n.Platform != "windows" || n.Service.Name != "norca" {
		t.Errorf("%+v", n)
	}
	h.makeWindows(t, "client-2")
	if n := nodeNamed(t, readCluster(t, c, c.options()), "client-1"); !strings.Contains(n.Error, "runs the agent client-2") {
		t.Errorf("%+v", n)
	}
}

func TestWindowsWords(t *testing.T) {
	for line, want := range map[string][]string{
		`a b  c`:                 {"a", "b", "c"},
		`"a b" c`:                {"a b", "c"},
		`"C:\a b\\" -x=\"q\"`:    {`C:\a b\`, `-x="q"`},
		`C:\dir\ -x "" y`:        {`C:\dir\`, "-x", "", "y"},
		`-config="C:\a b\n.hcl"`: {`-config=C:\a b\n.hcl`},
	} {
		if got := windowsWords(line); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", line, got, want)
		}
	}
}

// The questions are read by the PowerShell of a Windows machine.
func TestWindowsAgents_InPowerShell(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("no Windows")
	}
	for name, script := range map[string]string{"agents": windowsAgents, "a path": listWindows(t.TempDir()), "directories": dirsWindows([]string{t.TempDir()}, []string{`C:\\none`})} {
		out, err := exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "$ErrorActionPreference = 'Stop'; "+script).CombinedOutput()
		if err != nil || !strings.HasSuffix(strings.TrimSpace(string(out)), "norca-end") {
			t.Fatalf("%s: %v: %s", name, err, out)
		}
		if name == "agents" {
			got, err := parseWindowsAgents(string(out))
			if err != nil {
				t.Fatal(err)
			}
			if own, err := os.Hostname(); err != nil || got.host != own { // as the agent asks for it
				t.Error("the machine has another name for the agent")
			}
		}
		if len(connector.PowerShellCommand(script)) > 8000 {
			t.Errorf("%s is too long for a command line of Windows", name)
		}
	}
}

func TestArguments(t *testing.T) {
	configs, file, err := arguments([]string{"-config=/a", "-server", "-bootstrap-expect", "3", "-config", "/b", "-consul-ssl=false", "-retry-join=x", "-retry-join=y"}, "/")
	if err != nil || !slices.Equal(configs, []string{"/a", "/b"}) {
		t.Fatalf("%v %v", configs, err)
	}
	tree, err := ParseAgentConfig([]ConfigFile{*file})
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"server.enabled": "true", "server.bootstrap_expect": "3", "consul.ssl": "false"} {
		if got := at(t, tree, strings.Split(path, ".")...).Value; got != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
	if got := at(t, tree, "server", "server_join", "retry_join"); len(got.Content) != 2 {
		t.Errorf("retry_join has %d values", len(got.Content))
	}
	if _, file, err := arguments([]string{"-config=/a", "-dev=false"}, "/"); err != nil || file != nil {
		t.Errorf("arguments with nothing but files: %v %v", file, err)
	}
	// A newer agent can have a switch that this program does not know.
	configs, file, err = arguments([]string{"-new-switch", "-config", "/a", "-new-value", "5"}, "/")
	if err != nil || !slices.Equal(configs, []string{"/a"}) || string(file.Data) != `{"the argument -new-switch":"","the argument -new-value":"5"}` {
		t.Errorf("%v %+v %v", configs, file, err)
	}
	if _, _, err := arguments([]string{"-new-switch", "/etc/norca.d"}, "/"); err == nil || !strings.Contains(err.Error(), "-new-switch") {
		t.Errorf("an unknown argument in place of the configuration: %v", err)
	}
	if configs, _, err := arguments([]string{"-server", "-data-dir=/d", "-vault-namespace", "x"}, "/"); err != nil || configs != nil {
		t.Errorf("only arguments: %v %v", configs, err)
	}
	for _, bad := range [][]string{{"-dev"}, {"-dev-connect"}, {"-server=hunter2"}, {"-bootstrap-expect=hunter2"}, {"-region"}, {"-config"}} {
		if _, _, err := arguments(bad, "/"); err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%v: %v", bad, err)
		}
	}
}

// The files beside the unit stay after an apply, and win over the new unit.
func TestDropIns_InAShell(t *testing.T) {
	real := t.TempDir()
	dir := shelltest.Path(real)
	files := map[string]string{
		"env.conf":   "[Service]\nEnvironment=\"A=has B0=b\" 'C=c'\n Environment = D=d=E\n#Environment=OFF=1\nEnvironmentFile=-" + dir + "/va*\nEnvironmentFile=" + dir + "/none\n",
		"start.conf": "[Service]\nExecStart=\nExecStart=/opt/norca agent\n",
		"other.conf": "[Service]\nExecStartPre=/bin/true\n# ExecStart=x\nLimitNOFILE=5\n",
		"vars":       "F=secret value\nexport=1\n# G=1\n",
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(real, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bin := shelltest.Commands(t, map[string]string{"systemctl": `[ "$*" = "show -p DropInPaths norca" ] && echo "DropInPaths=` + dir + `/env.conf ` + dir + `/start.conf ` + dir + `/other.conf ` + dir + `/gone.conf"`})
	if !strings.Contains(linuxAgents, dropInsLinux) {
		t.Error("nobody asks for them")
	}
	shelltest.Each(t, func(t *testing.T, shell []string) {
		out, err := shelltest.Run(t, shell, bin, dropInsLinux)
		want := []string{"drop-in " + dir + "/env.conf", "drop-in-env A", "drop-in-env B0", "drop-in-env C", "drop-in-env D", "drop-in-env F", "drop-in-env export",
			"drop-in " + dir + "/start.conf", "drop-in-start " + dir + "/start.conf", "drop-in " + dir + "/other.conf"}
		if got := strings.Split(strings.TrimSpace(out), "\n"); err != nil || !slices.Equal(got, want) {
			t.Errorf("%v: %q", err, got)
		}
	})
}

func TestRead_DropIns(t *testing.T) {
	c := startCluster(t, 1, 2)
	c.nodes[0].dropIns = "drop-in /etc/systemd/system/norca.service.d/a.conf\ndrop-in-env AWS_REGION\n"
	c.nodes[1].dropIns = "drop-in /x/b.conf\ndrop-in-start /x/b.conf\n"
	got := readCluster(t, c, c.options())
	s := nodeNamed(t, got, "server-1").Service
	if !slices.Equal(s.DropIns, []string{"/etc/systemd/system/norca.service.d/a.conf"}) || !slices.Equal(s.Env, []string{"NORCA_LICENSE"}) {
		t.Errorf("%+v", s)
	}
	if n := nodeNamed(t, got, "client-1"); !strings.Contains(n.Error, "/x/b.conf sets ExecStart, which wins over the service of the deployer") {
		t.Errorf("%+v", n)
	}
	if n := nodeNamed(t, got, "client-2"); n.Error != "" || n.Service.DropIns != nil || !slices.Equal(n.Service.Env, []string{"AWS_REGION", "NORCA_LICENSE"}) {
		t.Errorf("%+v", n)
	}
}
