// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-pki"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const (
	restorePlan = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
security:
  tls_enabled: true
  gossip_encryption_key: AUTO_GENERATE
  acl: {enabled: true, auto_bootstrap: true, management_token_output: token.txt}
backup:
  enabled: true
  schedule: "0 * * * *"
  destination: {name: dr, type: s3, bucket: backups, endpoint: "https://s3.example.com"}
  encryption: {recipients: [age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p]}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1}
    - {host: 10.0.0.2, hostname: s2}
    - {host: 10.0.0.3, hostname: s3}
  clients:
    - {host: 10.0.0.4, hostname: c1}
`
	restoreToken  = "11111111-2222-3333-4444-555555555555"
	survivorID    = "0b0b0b0b-1111-2222-3333-444444444444"
	secretValue   = "hunter2-value"
	restoredID    = "20261224T140000Z-1834567"
	otherBackupID = "20261223T140000Z-1834000"
	// The accessors of the token in the empty server and in the backup.
	newAccessor, oldAccessor = "new-accessor", "old-accessor"
)

// lostCluster are the machines of a plan after the loss of all servers: new ones for the servers,
// and clients that survived. The directory of the plan has the state of the old cluster.
type lostCluster struct {
	*readCluster
	t  *testing.T
	mu sync.Mutex
	// first is the server that gets the backup.
	first string
	// agents are the hosts whose agent runs, by what it started with.
	agents map[string]string
	// boots are the hosts whose agent starts with the machine.
	boots map[string]bool
	// accessor is what the first server knows of the token, "" for nothing.
	accessor string
	// restored: the first server has the state of the backup. unknownToken: the backup does not
	// know the token.
	restored, unknownToken bool
	// tokenType is the type of the token in the backup.
	tokenType string
	// silent: the norca program says that all is well and did nothing.
	silent bool
	// noFirewall: nothing on the first server can close a port.
	noFirewall bool
	// lives: the clients find a leader there.
	lives string
	// seal answers for the seal of the first server.
	seal func() string
	// secrets is the list of the secrets of the backup, and readSecret answers for the value of one.
	secrets     string
	readSecret  func(cmd string) (string, error, bool)
	secretReads int
	// statuses are the binding statuses of the backup, by the namespace and the path of the
	// Variable, and objects its Binding objects, by namespace/name; nil without the kind.
	statuses, objects map[string]string
	// rootKeys are the root keys of the restored state, the active one last. The key material of
	// those in lostKeys is gone, so the servers write no Variable while the last one is of them.
	rootKeys, lostKeys []string
	// keyChange is the number of the change that made the last one.
	keyChange int
	// mark is the Variable that holds the Rigger stack back, as the restore wrote it.
	mark string
	// webhook refuses each change of a Binding object.
	webhook bool
	// node is what the servers have of the client, nil for nothing.
	node func() string
	// more answers a request before the cluster does.
	more func(host, cmd string) (string, error, bool)

	// events are the changes that matter, in their order. One that breaks the rules has a "!".
	events []string
	calls  []string // the calls of the norca program
	access []toolAccess
	facts  string
	// failCall fails a call of the norca program after its work.
	failCall func(args []string) error
	// says are the warnings of a restore that succeeds.
	says func() []string
	// breakAt ends the run at a change: before it, or after it with the answer lost.
	breakAt    int
	breakAfter bool
	changes    int
	lost       bool
	asked      []string
	answerNo   bool
	// missingMount answers for this machine, nil for a machine where all is mounted.
	missingMount func(dir string) (string, error)
	// noWait ends each wait at its first look.
	noWait bool
}

func newLostCluster(t *testing.T, plan string) *lostCluster {
	t.Helper()
	fastPolls(t)
	c := &lostCluster{readCluster: newReadCluster(t, plan), t: t, first: "10.0.0.1", agents: map[string]string{}, boots: map[string]bool{}}
	c.facts = `{"ID": "` + restoredID + `", "Region": "` + c.plan.Metadata.Region + `", "StartedAt": "2026-12-24T14:00:00Z", "NorcaVersion": "0.2.0",
		"RaftIndex": 1834567, "Size": 5000, "HasKeyring": true, "MissingKeys": [],
		"EphemeralDiskJobs": [{"Namespace": "default", "JobID": "cache", "TaskGroup": "redis", "Sticky": true}]}`
	c.seal = func() string { return `{"Servers":[{"Initialized":true}]}` }
	c.node = func() string { return `{"Status":"ready","ModifyIndex":1834600}` }
	for i := range c.plan.Inventory.Clients {
		c.hosts[c.plan.Inventory.Clients[i].Host].files["/var/lib/norca/client/client-id"] = []byte(survivorID + "\n")
	}
	c.secrets = `[{"Namespace":"shop","Path":"db/main pass","CurrentVersion":3}]`
	c.readSecret = func(cmd string) (string, error, bool) {
		if !strings.Contains(cmd, "/v1/secret/db/main%20pass?namespace=shop") {
			return "< HTTP/1.1 404 Not Found\nno such secret", errors.New("exit status 1"), true
		}
		return answer200 + `{"Version":3,"Items":{"password":"` + secretValue + `"}}`, nil, true
	}
	c.statuses = map[string]string{"ops/gitops/web/status": `{"binding":"web","phase":"InSync","lastGoodCommit":"a1"}`}
	for host, h := range c.hosts {
		h.answer = func(cmd string) (string, error, bool) { return c.answer(host, h, cmd) }
	}
	for i := range c.plan.Inventory.Clients {
		c.agents[c.plan.Inventory.Clients[i].Host] = "the old cluster"
	}
	if err := os.MkdirAll(filepath.Join(c.plan.BaseDir(), ".norca-deployer"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.plan.BaseDir(), "token.txt"), []byte(restoreToken), 0o600); err != nil {
		t.Fatal(err)
	}
	return c
}

// change is an event that changes a machine. It is false when the connection ends before it.
func (c *lostCluster) change(event string) bool {
	c.changes++
	if c.changes == c.breakAt && !c.breakAfter {
		c.lost = true
		return false
	}
	c.lost = c.changes == c.breakAt
	if event != "" {
		c.events = append(c.events, event)
	}
	return true
}

func (c *lostCluster) bad(event string) { c.events = append(c.events, "! "+event) }

func (c *lostCluster) portClosed() bool {
	i := len(c.events) - 1
	return i >= 0 && c.events[i] == "close "+c.first
}

func (c *lostCluster) answer(host string, h *previewHost, cmd string) (string, error, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	broken := errors.New("the connection is lost")
	if c.lost {
		return "", broken, true
	}
	done := func(out string) (string, error, bool) {
		if c.lost {
			return "", broken, true
		}
		return out, nil, true
	}
	refused := func(text string) (string, error, bool) { return text, errors.New("exit status 1"), true }
	if c.more != nil {
		if out, err, ok := c.more(host, cmd); ok {
			return out, err, ok
		}
	}
	runs := c.agents[host] != ""
	switch {
	case strings.Contains(cmd, "echo 'norca closed'"):
		if c.noFirewall {
			return done("norca open\nnothing here closes a port\n")
		}
		if !c.change("close " + host) {
			return "", broken, true
		}
		return done("norca closed\n")
	case opensPort(cmd):
		if !c.change("open " + host) {
			return "", broken, true
		}
		h.remove(closedPortFile)
		return done("norca removed\n")
	case strings.Contains(cmd, "systemctl restart norca"):
		file, _ := h.file(agentConfig)
		alone := strings.Contains(string(file), "bootstrap_expect = 1\n") && !strings.Contains(string(file), "retry_join") && !strings.Contains(string(file), "backup {")
		how := "start " + host
		if alone {
			how += " alone"
		}
		if host < "10.0.0.4" && !strings.Contains(string(file), "  encrypt          = \"") {
			c.bad("a server starts without a gossip key")
		}
		if note, _ := h.file(closedPortFile); alone && (note == nil || !c.portClosed() && !c.noFirewall) {
			c.bad("a server without a closed port starts")
		}
		if strings.HasPrefix(host, "10.0.0.") && host < "10.0.0.4" && !alone && !c.restored {
			c.bad("a server starts with its normal file before the backup is there")
		}
		if !c.change(how) {
			return "", broken, true
		}
		c.agents[host] = how
		h.mu.Lock()
		h.dirs["/var/lib/norca/server/raft"] = true
		h.mu.Unlock()
		return done("")
	case strings.Contains(cmd, "systemctl stop norca"):
		if !c.change("stop " + host) {
			return "", broken, true
		}
		delete(c.agents, host)
		return done("")
	case strings.HasPrefix(cmd, "systemctl is-active --quiet norca"):
		if !runs {
			return refused("")
		}
		return done("")
	case strings.HasPrefix(cmd, "# check: norca service enabled"):
		return done(map[bool]string{true: "norca-step yes\n", false: "norca-step no\n"}[c.boots[host]])
	case strings.HasPrefix(cmd, "# check: norca service not enabled"):
		return done(map[bool]string{false: "norca-step yes\n", true: "norca-step no\n"}[c.boots[host]])
	case strings.HasPrefix(cmd, "# apply: norca service enabled"), strings.HasPrefix(cmd, "# apply: norca service not enabled"):
		if !c.change("") {
			return "", broken, true
		}
		c.boots[host] = strings.HasPrefix(cmd, "# apply: norca service enabled")
		return done("")
	case strings.Contains(cmd, "'version'"):
		return done("Norca v0.2.0\nBuildDate 2026-12-01\n")
	case !strings.Contains(cmd, "/v1/") && !strings.Contains(cmd, "'acl' 'bootstrap'"):
		return "", nil, false
	case !runs:
		return refused("connection refused")
	case host == "10.0.0.4" && strings.Contains(cmd, leaderPath):
		if c.lives == "" && len(c.agents) == 1 || c.agents[host] == "the old cluster" && c.lives == "" {
			return refused("< HTTP/1.1 500 Internal Server Error\nNo Norca servers")
		}
		return done(answer200 + `"` + c.lives + `"`)
	case strings.Contains(cmd, "'acl' 'bootstrap'"):
		if c.accessor != "" {
			return refused("Error bootstrapping: ACL bootstrap already done (reset index: 4)")
		}
		if !c.change("bootstrap") {
			return "", broken, true
		}
		c.accessor = newAccessor
		return done(`{"SecretID": "` + restoreToken + `"}`)
	case strings.Contains(cmd, selfPath):
		if c.accessor == "" || c.restored && c.unknownToken {
			return refused("< HTTP/1.1 403 Forbidden\nACL token not found")
		}
		return done(answer200 + `{"AccessorID": "` + c.accessor + `", "Type": "` + cmp.Or(c.tokenType, "management") + `"}`)
	case strings.Contains(cmd, rootKeysPath):
		var keys []string
		for i, id := range c.rootKeys {
			state, index := "inactive", 7
			if i == len(c.rootKeys)-1 {
				state = "active"
			}
			if strings.HasPrefix(id, "new") {
				index = 1834601
			}
			keys = append(keys, fmt.Sprintf(`{"KeyID":%q,"State":%q,"CreateIndex":%d,"ModifyIndex":1834601}`, id, state, index))
		}
		return done(answer200 + "[" + strings.Join(keys, ",") + "]")
	case strings.Contains(cmd, rotateKeyPath):
		if !strings.Contains(cmd, "'-X' 'PUT'") || !c.restored {
			c.bad("another request for a new root key")
		}
		if !c.change("new root key") {
			return "", broken, true
		}
		c.keyChange = c.changes
		c.rootKeys = append(c.rootKeys, fmt.Sprintf("new-%d", len(c.rootKeys)))
		return done(answer200 + `{"Key":{}}`)
	case strings.Contains(cmd, "/v1/var"), strings.Contains(cmd, "/v1/object"):
		m := apiCallRe.FindStringSubmatch(cmd)
		body, _ := h.file(callFile(cmd, "body"))
		status, text := c.stored(m[1], m[2], string(body))
		if c.lost {
			return "", broken, true
		}
		if status != http.StatusOK {
			return refused(fmt.Sprintf("< HTTP/1.1 %d %s\n%s", status, http.StatusText(status), text))
		}
		return done(answer200 + text)
	case strings.Contains(cmd, "/v1/releases"):
		return done(answer200 + `[{"Namespace":"ops","Name":"gitops","Spec":{"Owner":{"Kind":"stack","Namespace":"ops","Name":"platform"}},
			"Status":{"Resources":[{"Type":"job","Namespace":"ops","Name":"norca-gitops"},{"Type":"object","Namespace":"ops","Name":"gitops.norca.io/Binding/shop"}]}}]`)
	case strings.Contains(cmd, "/v1/node/"+survivorID):
		if !c.restored || c.node == nil {
			return refused("< HTTP/1.1 404 Not Found\nnode not found")
		}
		return done(answer200 + c.node())
	case strings.Contains(cmd, nodesPath+"?"):
		return done(answer200 + `[{"ID":"` + survivorID + `","Name":"c1","Status":"ready"}]`)
	case strings.Contains(cmd, "/v1/deployments?"):
		return done(answer200 + "[]")
	case strings.Contains(cmd, "/v1/secrets?namespace="):
		if !c.restored {
			return done(answer200 + "[]")
		}
		return done(answer200 + c.secrets)
	case strings.Contains(cmd, "/v1/secret/"):
		c.secretReads++
		return c.readSecret(cmd)
	case strings.Contains(cmd, "/v1/jobs?"):
		return done(answer200 + map[bool]string{true: `[{"ID": "web"}]`, false: "[]"}[c.restored])
	case strings.Contains(cmd, sealPath):
		return done(answer200 + c.seal())
	case strings.Contains(cmd, "/v1/status/peers"):
		var peers []string
		for _, a := range slices.Sorted(maps.Keys(c.agents)) {
			if a < "10.0.0.4" {
				peers = append(peers, `"`+a+`:4647"`)
			}
		}
		return done(answer200 + "[" + strings.Join(peers, ",") + "]")
	case strings.Contains(cmd, "/v1/operator/raft/configuration"):
		return done(allVote(c.plan))
	}
	return healthyAgent(cmd)
}

// stored answers for the Variables and the objects of the restored state.
func (c *lostCluster) stored(method, target, body string) (int, string) {
	u, err := url.Parse(target)
	if err != nil {
		return http.StatusBadRequest, err.Error()
	}
	if !c.restored {
		c.bad("the empty server is asked for " + u.Path)
	}
	if n := len(c.rootKeys); method == http.MethodPut && strings.HasPrefix(u.Path, "/v1/var/") && n > 0 && slices.Contains(c.lostKeys, c.rootKeys[n-1]) {
		return http.StatusInternalServerError, `variable error: encrypt: no such key "` + c.rootKeys[n-1] + `" in keyring`
	}
	namespace, cas := u.Query().Get("namespace"), u.Query().Get("cas")
	const kind = "gitops.norca.io/Binding"
	switch path, isVar := strings.CutPrefix(u.Path, "/v1/var/"); {
	case u.Path == "/v1/vars":
		list := []map[string]string{{"Namespace": "ops", "Path": "gitops/web/images/status"}, {"Namespace": "ops", "Path": "gitops/web/other"},
			{"Namespace": stackMarkNamespace, "Path": stackMarkPath}}
		for _, key := range slices.Sorted(maps.Keys(c.statuses)) {
			ns, path, _ := strings.Cut(key, "/")
			list = append(list, map[string]string{"Namespace": ns, "Path": path})
		}
		raw, _ := json.Marshal(list)
		return http.StatusOK, string(raw)
	case u.Path == "/v1/var/"+stackMarkPath && method == http.MethodPut:
		if u.Query().Get("namespace") != stackMarkNamespace || u.Query().Get("region") != "eu" {
			return http.StatusBadRequest, target
		}
		if !c.change("hold the stack") {
			return 0, ""
		}
		c.mark = body
		return http.StatusOK, "{}"
	case isVar && method == http.MethodGet:
		st, ok := c.statuses[namespace+"/"+path]
		switch {
		case !ok:
			return http.StatusNotFound, "variable not found"
		case st == "":
			return http.StatusInternalServerError, `variable error: decrypt: no such key "37f2" in keyring`
		}
		return http.StatusOK, `{"ModifyIndex":9,"Items":{"status":` + strconv.Quote(st) + `}}`
	case isVar:
		if strings.Contains(path, "_workbook") && u.Query().Get("region") != "eu" {
			return http.StatusBadRequest, target
		}
		var v struct{ Items map[string]string }
		if err := json.Unmarshal([]byte(body), &v); err != nil {
			return http.StatusBadRequest, err.Error()
		}
		st, ok := c.statuses[namespace+"/"+path]
		if want := map[bool]string{true: "9", false: "0"}[ok]; cas != want && (cas != "" || st != "") {
			return http.StatusConflict, "cas " + cas
		}
		if !c.change("pause " + namespace + "/" + path) {
			return 0, ""
		}
		if c.statuses == nil {
			c.statuses = map[string]string{}
		}
		c.statuses[namespace+"/"+path] = v.Items["status"]
		return http.StatusOK, "{}"
	case u.Path == "/v1/objects/"+kind && c.objects != nil:
		return http.StatusOK, "[" + strings.Join(slices.Collect(maps.Values(c.objects)), ",") + "]"
	case strings.HasPrefix(u.Path, "/v1/object/"+kind+"/"):
		name := namespace + strings.TrimPrefix(u.Path, "/v1/object/"+kind)
		switch {
		case method == http.MethodGet:
			return http.StatusOK, c.objects[name]
		case c.webhook:
			return http.StatusForbidden, `webhook "check" of ` + kind + ` failed: connection refused`
		case !strings.Contains(c.objects[name], `"ModifyIndex":`+cas+`.0`):
			return http.StatusConflict, "cas " + cas
		case !c.change("pause " + name):
			return 0, ""
		}
		c.objects[name] = body
		return http.StatusOK, body
	}
	return http.StatusNotFound, "object kind not found"
}

// paused says whether the binding with this status or object is paused, and why.
func paused(t *testing.T, text string) string {
	t.Helper()
	var st struct {
		Paused      bool
		PauseReason string
		Spec        struct {
			Paused bool
			Reason string `json:"pause_reason"`
		}
	}
	if err := json.Unmarshal([]byte(text), &st); err != nil {
		t.Fatalf("%v: %s", err, text)
	}
	switch {
	case st.Paused:
		return st.PauseReason
	case st.Spec.Paused:
		return st.Spec.Reason
	}
	return "not paused"
}

// refuseWrites answers each write of a Variable with a refusal while it holds.
func (c *lostCluster) refuseWrites(answer string, holds func() bool) {
	c.more = func(_, cmd string) (string, error, bool) {
		if m := apiCallRe.FindStringSubmatch(cmd); m != nil && m[1] == "PUT" && strings.Contains(m[2], "/v1/var/") && holds() {
			return answer, errors.New("exit status 1"), true
		}
		return "", nil, false
	}
}

// call is the norca program of this machine.
func (c *lostCluster) call(_ context.Context, _ string, access toolAccess, args ...string) (string, []string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	line := strings.Join(args, " ")
	c.calls, c.access = append(c.calls, line), append(c.access, access)
	if i := slices.Index(args, "-copy-to"); i >= 0 {
		if err := os.MkdirAll(args[i+1], 0o700); err != nil {
			return "", nil, err
		}
		if len(c.agents) > 1 && c.lives == "" && len(c.events) == 0 {
			c.bad("a server runs before the backup was checked")
		}
		if c.failCall != nil {
			if err := c.failCall(args); err != nil {
				return "", nil, err
			}
		}
		return c.facts, []string{"What the copy says"}, nil
	}
	if c.agents[c.first] == "" {
		return "", nil, errors.New("connection refused")
	}
	if c.restored && !slices.Contains(args, "-force") {
		c.bad("the backup is restored twice")
	}
	if c.restored && c.unknownToken {
		return "", nil, errors.New("Permission denied")
	}
	if c.silent {
		return "", nil, nil
	}
	if !c.change("restore") {
		return "", nil, errors.New("connection reset")
	}
	c.restored, c.accessor = true, oldAccessor
	if c.failCall != nil {
		if err := c.failCall(args); err != nil {
			return "", nil, err
		}
	}
	if c.lost {
		return "", nil, errors.New("connection reset")
	}
	var says []string
	if c.says != nil {
		says = c.says()
	}
	return "Restored the state of the backup\n", says, nil
}

func (c *lostCluster) options() RestoreOptions {
	id := filepath.Join(c.plan.BaseDir(), "identity.txt")
	if err := os.WriteFile(id, []byte("AGE-SECRET-KEY-1ABC\n"), 0o600); err != nil {
		c.t.Fatal(err)
	}
	return RestoreOptions{Backup: "latest", AgeIdentity: id, AllowUnsigned: true, Again: func(from string) string { return "AGAIN --from " + from }}
}

type restoreResult struct {
	out string
	err error
}

// restore is one run of the command.
func (c *lostCluster) restore(set func(*RestoreOptions)) restoreResult {
	c.t.Helper()
	o := c.options()
	if set != nil {
		set(&o)
	}
	r := c.restoreRunner()
	var res restoreResult
	res.out = captureStdout(c.t, func() {
		res.err = r.Restore(c.t.Context(), o, func(_ []string, question string) bool {
			c.asked = append(c.asked, question)
			return !c.answerNo
		})
	})
	c.lost = false
	if said := res.out + fmt.Sprint(res.err); strings.Contains(said, restoreToken) || strings.Contains(said, secretValue) {
		c.t.Errorf("a secret is in the output:\n%s", said)
	}
	return res
}

func (c *lostCluster) restoreRunner() *Runner {
	r := NewRunner(c.plan, nil)
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) { return c.connection(n.Host) }
	r.tools = restoreTools{
		find:    func(context.Context, string) (string, error) { return "/usr/bin/norca", nil },
		version: func(context.Context, string) (string, error) { return "0.2.0", nil },
		call:    c.call,
		forward: func(context.Context, connector.Connector, string) (string, func(), error) {
			return "127.0.0.1:41234", func() {}, nil
		},
		missingMount: func(_ context.Context, dir string) (string, error) {
			if c.missingMount == nil {
				return "", nil
			}
			return c.missingMount(dir)
		},
	}
	return r
}

func (c *lostCluster) applyNow() error {
	r := c.restoreRunner()
	r.Out = io.Discard
	return r.Apply(c.t.Context())
}

func (c *lostCluster) store() *state.Store { return state.New(c.plan, nil) }

// unfinished is the restore in the state directory.
func (c *lostCluster) unfinished() *state.Restore {
	c.t.Helper()
	st, err := c.store().LoadRestore(c.plan.Metadata.Region)
	if err != nil {
		c.t.Fatal(err)
	}
	return st
}

// complete checks a cluster after a restore that came to its end.
func (c *lostCluster) complete() {
	c.t.Helper()
	for _, e := range c.events {
		if strings.HasPrefix(e, "!") {
			c.t.Errorf("broke a rule: %q", c.events)
		}
	}
	for _, m := range c.plan.Inventory.Masters {
		file, _ := c.hosts[m.Host].file(agentConfig)
		if !c.boots[m.Host] || c.agents[m.Host] != "start "+m.Host || !strings.Contains(string(file), "retry_join") || !strings.Contains(string(file), "backup {") {
			c.t.Errorf("%s: starts with the machine %v, runs %q with\n%s", m.Host, c.boots[m.Host], c.agents[m.Host], file)
		}
		if note, _ := c.hosts[m.Host].file(closedPortFile); note != nil {
			c.t.Errorf("the port of %s is still closed", m.Host)
		}
	}
	if !c.restored {
		c.t.Error("no backup was restored")
	}
	// Another directory can have a plan with a workbook.
	if got := c.statuses["default/gitops/_workbook/status"]; got == "" {
		c.t.Error("no apply of another directory knows that its workbook waits")
	}
	if !strings.Contains(c.mark, stackMarkPath) || !strings.Contains(c.mark, restoredID) {
		c.t.Errorf("no apply of another directory knows of the restore: %q", c.mark)
	}
	for _, all := range []map[string]string{c.statuses, c.objects} {
		for name, text := range all {
			if paused(c.t, text) == "not paused" {
				c.t.Errorf("the binding %s is not paused", name)
			}
		}
	}
	if st := c.unfinished(); st != nil {
		c.t.Errorf("the restore is not over: %+v", st)
	}
	store := c.store()
	if id, err := store.EndedRestore(c.plan.Metadata.Region); id == "" || err != nil {
		c.t.Errorf("no restore ended: %v", err)
	}
	if _, err := os.Stat(store.RestoreDir(c.plan.Metadata.Region)); !errors.Is(err, fs.ErrNotExist) {
		c.t.Errorf("the copy of the backup is left: %v", err)
	}
}

const pauseWorkbook = "pause default/gitops/_workbook/status"

func TestRestore(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	before := []string{"acl-policies", "secrets"}
	for _, kind := range before {
		if err := os.WriteFile(c.store().Path(kind), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	res := c.restore(nil)
	if res.err != nil {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	c.complete()
	want := []string{"close 10.0.0.1", "close 10.0.0.1", "start 10.0.0.1 alone", "bootstrap", "restore", "pause ops/gitops/web/status", pauseWorkbook, "hold the stack", "open 10.0.0.1",
		"start 10.0.0.2", "start 10.0.0.3", "start 10.0.0.1", "start 10.0.0.4"}
	if !slices.Equal(c.events, want) {
		t.Errorf("events %q\nwant   %q", c.events, want)
	}
	for _, kind := range before {
		if _, err := os.Stat(c.store().Path(kind)); err == nil {
			t.Errorf("%s of the old cluster is still in force", kind)
		}
	}

	dir := filepath.Join(c.store().RestoreDir("eu"), "copy")
	id := c.options().AgeIdentity
	calls := []string{
		"operator backup restore-bootstrap -region eu -age-identity " + id + " -from s3://backups/norca/eu/ -copy-to " + dir + " -json -endpoint https://s3.example.com",
		"operator backup restore-bootstrap -region eu -age-identity " + id + " -from " + fileURL(dir).String() + "/2026/12/24/" + restoredID,
	}
	if !slices.Equal(c.calls, calls) {
		t.Errorf("calls %q\nwant  %q", c.calls, calls)
	}
	if a := c.access[0]; a.Token != "" || a.Addr != "" || a.noStore {
		t.Errorf("the copy got %+v", a)
	}
	a := c.access[1]
	if a.Token != restoreToken || a.Addr != "https://127.0.0.1:41234" || a.ServerName != "server.eu.norca" || filepath.Base(a.CACert) != "norca-ca.pem" || !a.noStore {
		t.Errorf("the restore got %+v", a)
	}
	if c.secretReads != 1 {
		t.Errorf("%d secrets were read", c.secretReads)
	}
	for _, line := range []string{"The secrets can be read, tried with db/main pass of the namespace shop", "Backup " + restoredID + " of the region eu, taken on 2026-12-24 14:00 UTC (" + ago(time.Since(time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC))) + ") by Norca 0.2.0, 5000 bytes",
		"[WARN] Nobody checked who wrote this backup", "The first server is s1. The servers after it: s2, s3", "default/cache redis", "Stop every GitOps daemon"} {
		if !strings.Contains(res.out, line) {
			t.Errorf("the output has no %q:\n%s", line, res.out)
		}
	}
	if len(c.asked) != 1 {
		t.Errorf("asked %q", c.asked)
	}
	for _, line := range []string{"gitops resume <binding>", "gitops resume --workbook", "--after-restore", "Nobody can tell"} {
		if strings.Contains(res.out, line) != (line == "gitops resume <binding>") {
			t.Errorf("%q in the output:\n%s", line, res.out)
		}
	}

	var known map[string]*state.InstalledNode
	c.changeList(t, func(nodes map[string]*state.InstalledNode) { known = maps.Clone(nodes) })
	for _, name := range []string{"s1", "s2", "s3", "c1"} {
		if e := known[name]; e == nil || !e.Installed() {
			t.Errorf("the state directory does not know that %s runs: %+v", name, e)
		}
	}
	c.events = nil
	c.noLongerNew()
	if err := c.applyNow(); err != nil || len(c.events) != 0 {
		t.Errorf("the apply after it: %v, %q", err, c.events)
	}
}

// A run that ends before a change of a machine is completed by the next one, whichever change that
// is.
func TestRestore_StopBeforeEachStep(t *testing.T) { stopAtEachStep(t, false) }

// The same with a change that was done, whose answer was lost.
func TestRestore_StopAfterEachStep(t *testing.T) { stopAtEachStep(t, true) }

func stopAtEachStep(t *testing.T, after bool) {
	t.Helper()
	for at := 1; ; at++ {
		c := newLostCluster(t, restorePlan)
		c.objects = bindingObjects()
		c.breakAt, c.breakAfter = at, after
		res := c.restore(nil)
		if c.changes < at {
			if at < 17 || res.err != nil {
				t.Errorf("a restore has %d changes only, or fails: %v", c.changes, res.err)
			}
			return
		}
		if st := c.unfinished(); res.err == nil || st == nil || !strings.Contains(res.err.Error(), "Run the same command again") {
			t.Fatalf("%d: the first run: %+v, %v", at, st, res.err)
		}
		if err := c.applyNow(); err == nil || !strings.Contains(err.Error(), "is not over") {
			t.Fatalf("%d: an apply in between: %v", at, err)
		}
		c.breakAt = 0
		second := c.restore(func(o *RestoreOptions) { o.Backup = "" })
		if second.err != nil {
			t.Fatalf("%d: the second run: %v\n%s\nthe first one: %v\nevents %q", at, second.err, second.out, res.err, c.events)
		}
		c.complete()
		if t.Failed() {
			t.Fatalf("%d: the first run ended with: %v\nevents %q", at, res.err, c.events)
		}
	}
}

// The first step finds what is wrong, before a server starts and before a machine changes.
func TestRestore_Refused(t *testing.T) {
	note := func(id string) []byte {
		return []byte("restore " + id + "\nregion eu\nsince 2026-12-30T09:15:00Z\nport 4647\nprogram nft\n")
	}
	raft := func(c *lostCluster, host string) { c.hosts[host].dirs["/var/lib/norca/server/raft"] = true }
	for name, tt := range map[string]struct {
		plan string
		lost func(*lostCluster)
		set  func(*RestoreOptions)
		want string
	}{
		"a server runs":              {lost: func(c *lostCluster) { c.agents["10.0.0.2"] = "old" }, want: "s2 runs an agent"},
		"the first server runs":      {lost: func(c *lostCluster) { c.agents["10.0.0.1"] = "old" }, want: "operator backup restore -full"},
		"a server has a state":       {lost: func(c *lostCluster) { raft(c, "10.0.0.3") }, want: "s3 has the state of a cluster in /var/lib/norca/server/raft"},
		"a client has a leader":      {lost: func(c *lostCluster) { c.lives = "10.9.9.9:4647" }, want: "the client c1 has a leader at 10.9.9.9:4647"},
		"a server does not answer":   {lost: func(c *lostCluster) { c.hosts["10.0.0.2"] = nil }, want: "needs an answer of every server"},
		"the restore of another one": {lost: func(c *lostCluster) { c.hosts["10.0.0.1"].files[closedPortFile] = note("ffff") }, want: "the restore ffff of the region eu"},
		"nobody checks the origin":   {set: func(o *RestoreOptions) { o.AllowUnsigned = false }, want: "--allow-unsigned"},
		"no token":                   {lost: func(c *lostCluster) { _ = os.Remove(filepath.Join(c.plan.BaseDir(), "token.txt")) }, want: "--token-file"},
		"an empty token file":        {set: func(o *RestoreOptions) { o.TokenFile = o.AgeIdentity + ".not" }, want: "it has no token"},
		"no identity":                {set: func(o *RestoreOptions) { o.AgeIdentity = "" }, want: "--age-identity is missing"},
		"no such identity":           {set: func(o *RestoreOptions) { o.AgeIdentity = "nowhere" }, want: "does not exist"},
		"no backup named":            {set: func(o *RestoreOptions) { o.Backup = "" }, want: "--backup is missing"},
		"no ID":                      {set: func(o *RestoreOptions) { o.Backup = "../../etc" }, want: "is no ID of a backup"},
		"two backups":                {set: func(o *RestoreOptions) { o.From = "file:///srv/2026/12/24/" + restoredID }, want: "--backup says latest"},
		"a login in the address":     {set: func(o *RestoreOptions) { o.From = "s3://user:pass@bucket/x" }, want: "has a login in it"},
		"another address":            {set: func(o *RestoreOptions) { o.From = "https://example.com" }, want: "use s3://"},
		"no such node":               {set: func(o *RestoreOptions) { o.AcceptNewHostKey = []string{"s9"} }, want: "no node with this name"},
		"no backup section":          {plan: strings.Replace(restorePlan, "backup:\n  enabled: true", "nothing:\n  enabled: true", 1), want: "--from must name"},
		"the copy fails": {lost: func(c *lostCluster) {
			c.failCall = func([]string) error { return errors.New("age: no identity matched any of the recipients") }
		}, want: "no identity matched"},
		"the copy does not come": {lost: func(c *lostCluster) {
			c.failCall = func([]string) error { return errors.New("no route to host") }
		}, want: "--from file:///DIRECTORY"},
		"the CA of another cluster": {lost: func(c *lostCluster) { c.hosts["10.0.0.2"].files["/etc/norca.d/tls/ca.pem"] = otherCA(t) }, want: "set up with another CA"},
		"a client does not say it": {lost: func(c *lostCluster) {
			noPatience(t, c.readCluster)
			c.more = func(host, cmd string) (string, error, bool) {
				return "connection refused", errors.New("exit status 1"), host == "10.0.0.4" && strings.Contains(cmd, leaderPath)
			}
		}, want: "Stop its agent, and run the restore again: its tasks go on"},
		"a client is gone": {lost: func(c *lostCluster) {
			gone := false
			c.more = func(host, cmd string) (string, error, bool) {
				gone = gone || host == "10.0.0.4" && strings.Contains(cmd, "is-active --quiet norca")
				return "", errors.New("the connection is lost"), gone && host == "10.0.0.4"
			}
		}, want: "the client c1: "},
		"another region": {lost: func(c *lostCluster) { c.facts = strings.Replace(c.facts, `"eu"`, `"us"`, 1) }, want: `of the region "us"`},
		"another backup": {set: func(o *RestoreOptions) { o.Backup = otherBackupID }, want: "is not the wanted one"},
	} {
		t.Run(name, func(t *testing.T) {
			plan := restorePlan
			if tt.plan != "" {
				plan = strings.Replace(restorePlan, restorePlan[strings.Index(restorePlan, "backup:"):strings.Index(restorePlan, "inventory:")], "", 1)
			}
			c := newLostCluster(t, plan)
			if tt.lost != nil {
				tt.lost(c)
			}
			files := map[string]map[string][]byte{}
			for host, h := range c.hosts {
				if h != nil {
					files[host] = filesOf(h)
				}
			}
			res := c.restore(tt.set)
			if res.err == nil || !strings.Contains(res.err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q\n%s", res.err, tt.want, res.out)
			}
			if len(c.events) != 0 || c.changes != 0 || len(c.asked) != 0 {
				t.Errorf("events %q, %d changes, asked %q", c.events, c.changes, c.asked)
			}
			for host, h := range c.hosts {
				if h != nil && !maps.EqualFunc(files[host], filesOf(h), slices.Equal[[]byte]) {
					t.Errorf("%s was written", host)
				}
			}
			if c.unfinished() != nil {
				t.Error("a restore began")
			}
			if _, err := os.Stat(c.store().RestoreDir("eu")); err == nil {
				t.Error("a copy of the backup is left")
			}
		})
	}
}

// The user says no: nothing is left, and the next run asks again.
func TestRestore_NotWanted(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	c.answerNo = true
	if res := c.restore(nil); !errors.Is(res.err, errNotWanted) || len(c.events) != 0 || c.unfinished() != nil {
		t.Fatalf("%v, %q", res.err, c.events)
	}
	if _, err := os.Stat(c.store().RestoreDir("eu")); err == nil {
		t.Error("the copy of the backup is left")
	}
}

// A second run keeps the backup of the first one, also when a newer one is the latest by then.
func TestRestore_KeepsBackup(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	c.breakAt = 5
	if res := c.restore(nil); res.err == nil {
		t.Fatal("the run did not break")
	}
	c.breakAt = 0
	if res := c.restore(func(o *RestoreOptions) { o.Backup = otherBackupID }); res.err == nil || !strings.Contains(res.err.Error(), "goes on with this backup only") {
		t.Fatalf("another backup: %v", res.err)
	}
	// The copy is gone: the run gets the same backup again.
	if err := os.RemoveAll(c.store().RestoreDir("eu")); err != nil {
		t.Fatal(err)
	}
	c.calls = nil
	if res := c.restore(nil); res.err != nil {
		t.Fatal(res.err)
	}
	if !strings.Contains(c.calls[0], "-from s3://backups/norca/eu/2026/12/24/"+restoredID+" ") {
		t.Errorf("the copy: %s", c.calls[0])
	}
	c.complete()
}

// What a later run finds of the first server decides whether it is the one of this restore.
func TestRestore_FirstServerLater(t *testing.T) {
	begin := func(t *testing.T, begun int) (*lostCluster, *previewHost) {
		c := newLostCluster(t, restorePlan)
		c.failCall = func(args []string) error {
			if slices.Contains(args, "-copy-to") {
				return nil
			}
			return errors.New("no space left on device")
		}
		if res := c.restore(nil); res.err == nil {
			t.Fatal("the run did not fail")
		}
		c.failCall = nil
		st := c.unfinished()
		if begun > 0 {
			st.Begun, st.Done = begun, begun-1
			if err := c.store().SaveRestore(st); err != nil {
				t.Fatal(err)
			}
		}
		return c, c.hosts["10.0.0.1"]
	}
	t.Run("the plan has another order", func(t *testing.T) {
		c, _ := begin(t, 0)
		c.plan.Inventory.Masters[0], c.plan.Inventory.Masters[1] = c.plan.Inventory.Masters[1], c.plan.Inventory.Masters[0]
		if res := c.restore(nil); res.err != nil {
			t.Fatal(res.err)
		}
		c.complete()
	})
	t.Run("the plan does not have it", func(t *testing.T) {
		c, _ := begin(t, 0)
		c.plan.Inventory.Masters = c.plan.Inventory.Masters[1:]
		c.changeList(t, func(nodes map[string]*state.InstalledNode) { delete(nodes, "s1") })
		if res := c.restore(nil); res.err == nil || !strings.Contains(res.err.Error(), "the server s1, which the plan does not have any more") {
			t.Fatal(res.err)
		}
	})
	t.Run("its file is gone", func(t *testing.T) {
		c, h := begin(t, 0)
		delete(h.files, closedPortFile)
		delete(c.agents, "10.0.0.1")
		if res := c.restore(nil); res.err != nil {
			t.Fatal(res.err)
		}
		c.complete()
	})
	t.Run("another agent runs there", func(t *testing.T) {
		c, h := begin(t, stepPrepare)
		delete(h.files, closedPortFile)
		if res := c.restore(nil); res.err == nil || !strings.Contains(res.err.Error(), "s1 runs an agent") {
			t.Fatal(res.err)
		}
	})
	t.Run("it lost its state after the others came", func(t *testing.T) {
		c, h := begin(t, stepOpen)
		clear(h.dirs)
		if res := c.restore(nil); res.err == nil || !strings.Contains(res.err.Error(), "has lost its state after the other servers could join it") {
			t.Fatal(res.err)
		}
	})
	t.Run("the copy is of another backup", func(t *testing.T) {
		c, _ := begin(t, 0)
		c.calls = nil
		if err := os.WriteFile(filepath.Join(c.store().RestoreDir("eu"), factsFile), []byte(`{"ID": "`+otherBackupID+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if res := c.restore(nil); res.err != nil || !strings.Contains(c.calls[0], "-copy-to") {
			t.Fatalf("%v, %q", res.err, c.calls)
		}
	})
}

// A client whose agent stands still keeps its tasks and reaches nobody.
func TestRestore_ClientStopped(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	delete(c.agents, "10.0.0.4")
	if res := c.restore(nil); res.err != nil {
		t.Fatal(res.err)
	}
	c.complete()
}

// A client that gives no answer does not hold up the others, and the end names it.
func TestRestore_ClientAway(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	c.more = func(host, _ string) (string, error, bool) {
		return "", errors.New("no route to host"), host == "10.0.0.4"
	}
	res := c.restore(nil)
	if res.err != nil || !strings.Contains(res.out, "[WARN] The client c1 is left out: ") ||
		!strings.Contains(res.out, "    Clients that gave no answer to the deployer, so an apply must prepare them: c1\n") || slices.Contains(c.events, "start 10.0.0.4") {
		t.Fatalf("%v, %q\n%s", res.err, c.events, res.out)
	}
	c.complete()
}

// The first server was built again while the restore was not over: the restore begins there again.
func TestRestore_FirstServerRebuilt(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	c.failCall = func(args []string) error {
		if slices.Contains(args, "-copy-to") {
			return nil
		}
		return errors.New("no space left on device")
	}
	if res := c.restore(nil); res.err == nil {
		t.Fatal("the run did not fail")
	}
	c.failCall, c.restored, c.accessor, c.events = nil, false, "", nil
	delete(c.agents, "10.0.0.1")
	h := c.hosts["10.0.0.1"]
	clear(h.files)
	clear(h.dirs)
	res := c.restore(nil)
	if res.err != nil || !strings.Contains(res.out, "The first server s1 has no state any more") {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	c.complete()
}

// All servers stop while the others join. The one with the state of the backup starts first.
func TestRestore_AllServersStop(t *testing.T) {
	for stopped, want := range map[string]string{"10.0.0.2": "start 10.0.0.1", "10.0.0.3": "start 10.0.0.1"} {
		c := newLostCluster(t, restorePlan)
		c.more = func(host, cmd string) (string, error, bool) {
			if host == stopped && strings.Contains(cmd, "systemctl restart norca") {
				return "no power", errors.New("exit status 1"), true
			}
			return "", nil, false
		}
		if res := c.restore(nil); res.err == nil || c.unfinished().Begun != stepOpen {
			t.Fatalf("the first run: %v", res.err)
		}
		c.more, c.events = nil, nil
		clear(c.agents)
		if res := c.restore(nil); res.err != nil {
			t.Fatalf("%v\n%s", res.err, res.out)
		}
		c.complete()
		if starts := slices.DeleteFunc(c.events, func(e string) bool { return !strings.HasPrefix(e, "start") }); starts[0] != want {
			t.Errorf("the servers start in the order %q", starts)
		}
	}
}

// The state of a server can be in another directory than that of the plan, and the disk with it can
// be away. The first is refused, and the second is said before the question.
func TestRestore_OtherDataDir(t *testing.T) {
	const old = "data_dir = \"/var/lib/norca\"\nserver {\n  enabled = true\n%s}\n"
	for name, tt := range map[string]struct {
		config, state, want string
	}{
		"of its service":      {"", "/var/lib/norca/server/raft", "s2 has the state of a cluster in /var/lib/norca/server/raft"},
		"the state":           {fmt.Sprintf(old, ""), "/var/lib/norca/server/raft", "s2 has the state of a cluster in /var/lib/norca/server/raft"},
		"of the server alone": {fmt.Sprintf(old, "  data_dir = \"/srv/raft-data\"\n"), "/srv/raft-data/raft", "s2 has the state of a cluster in /srv/raft-data/raft"},
		"not readable":        {"data_dir = {", "", "is no configuration that can be read"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newLostCluster(t, restorePlan)
			for i := range c.plan.Inventory.Masters {
				c.plan.Inventory.Masters[i].PathOverrides = &config.PathConfig{DataDir: "/data/norca"}
			}
			h := c.hosts["10.0.0.2"]
			if h.files[agentConfig] = []byte(tt.config); tt.config == "" {
				delete(h.files, agentConfig)
				h.files[service.UnitPath] = []byte("ExecStart=/usr/local/bin/norca agent -config=/srv/etc/\n")
				h.files["/srv/etc/norca.hcl"] = []byte(fmt.Sprintf(old, ""))
			}
			h.dirs[tt.state] = true
			res := c.restore(nil)
			if res.err == nil || !strings.Contains(res.err.Error(), tt.want) || c.unfinished() != nil || len(c.events) > 0 {
				t.Errorf("got %v, events %q", res.err, c.events)
			}
		})
	}

	c := newLostCluster(t, restorePlan)
	c.hosts["10.0.0.2"].files[agentConfig] = []byte(fmt.Sprintf(old, ""))
	const want = "[WARN] s2 has the configuration of an agent (" + agentConfig + ") and no state of a cluster"
	c.breakAt = 5
	res := c.restore(nil)
	question := strings.Index(res.out, "Stop every GitOps daemon")
	if i := strings.Index(res.out, want); i < 0 || i > question || strings.Contains(res.out, "s3 has the configuration") {
		t.Errorf("no warning before the question:\n%s", res.out)
	}
	// The restore wrote the configurations itself by now.
	c.breakAt = 0
	if res = c.restore(nil); res.err != nil || strings.Contains(res.out, "no state of a cluster") {
		t.Errorf("a later run: %v\n%s", res.err, res.out)
	}
	c.complete()
}

// A server whose machine is gone holds up the restore, with and without an earlier run. The error
// names the way on, and that way works.
func TestRestore_ServerGone(t *testing.T) {
	for _, late := range []bool{false, true} {
		c := newLostCluster(t, restorePlan)
		if late {
			c.more = func(host, cmd string) (string, error, bool) {
				return "no", errors.New("exit status 1"), host == "10.0.0.4" && strings.Contains(cmd, "systemctl restart norca")
			}
			if res := c.restore(nil); res.err == nil || c.unfinished().Begun != stepClients {
				t.Fatalf("the first run: %v", res.err)
			}
			c.more = nil
		}
		c.hosts["10.0.0.3"] = nil
		res := c.restore(nil)
		if res.err == nil || !strings.Contains(res.err.Error(), "move its server from inventory.masters to inventory.decommission, with unreachable: true") {
			t.Fatalf("late %t: %v", late, res.err)
		}
		if got := strings.Contains(res.err.Error(), "Only s1, the first server, must stay in the plan"); got != late {
			t.Errorf("late %t: %v", late, res.err)
		}

		inv := &c.plan.Inventory
		inv.Decommission = []config.DecommissionNode{{NodeConfig: inv.Masters[2], Unreachable: true}}
		inv.Decommission[0].Role = config.RoleMaster
		inv.Masters = inv.Masters[:2]
		res = c.restore(nil)
		if res.err != nil {
			t.Fatalf("late %t: %v", late, res.err)
		}
		c.complete()
		if i := strings.Index(res.out, "[WARN] Nobody asked the server s3"); i < 0 || i > strings.Index(res.out, "Stop every GitOps daemon") {
			t.Errorf("late %t: a server that nobody asked is not named before the question:\n%s", late, res.out)
		}
	}
}

// A server that left the plan can still run, with the clients of the region.
func TestRestore_ServerThatLeft(t *testing.T) {
	const left = "  decommission:\n    - {host: 10.0.0.9, hostname: s9, role: master, connection: {ssh_user: root}%s}\n"
	for name, tt := range map[string]struct{ more, runs, want string }{
		"runs":         {"", "old", "s9, which the plan decommissions, runs an agent"},
		"does not run": {"", "", ""},
		"no answer":    {"", "gone", "set unreachable: true"},
		"gone":         {", unreachable: true", "gone", ""},
	} {
		t.Run(name, func(t *testing.T) {
			c := newLostCluster(t, restorePlan+fmt.Sprintf(left, tt.more))
			h := newPreviewHost(c.plan, "amd64", debianProbe)
			h.answer = func(cmd string) (string, error, bool) { return c.answer("10.0.0.9", h, cmd) }
			if c.hosts["10.0.0.9"] = h; tt.runs == "gone" {
				c.hosts["10.0.0.9"] = nil
			} else if tt.runs != "" {
				c.agents["10.0.0.9"] = tt.runs
			}
			c.answerNo = true
			res := c.restore(nil)
			if tt.want == "" && !errors.Is(res.err, errNotWanted) || tt.want != "" && !strings.Contains(fmt.Sprint(res.err), tt.want) {
				t.Errorf("%v, want %q", res.err, tt.want)
			}
			if got := strings.Contains(res.out, "Nobody asked the server s9 of inventory.decommission"); got != (name == "gone") {
				t.Errorf("a server that nobody asked is named: %t\n%s", got, res.out)
			}
		})
	}
	for name, removed := range map[string]bool{"unknown": false, "removed": true} {
		c := newLostCluster(t, restorePlan+"  decommission:\n    - {host: 10.0.0.9, hostname: s9, role: master}\n    - {host: 10.0.0.8, hostname: c8, role: client}\n")
		if removed {
			inst, err := c.store().LoadInstalled("eu")
			if err != nil {
				t.Fatal(err)
			}
			inst.Removed = append(inst.Removed, state.RemovedNode{Name: "s9", Host: "10.0.0.9"})
			if err := c.store().SaveInstalled(inst); err != nil {
				t.Fatal(err)
			}
		}
		c.answerNo = true
		res := c.restore(nil)
		if got := strings.Contains(res.out, "Nobody asked the server s9"); !errors.Is(res.err, errNotWanted) || got == removed || strings.Contains(res.out, "Nobody asked the server c8") {
			t.Errorf("%s: %v\n%s", name, res.err, res.out)
		}
	}
}

// Only a voter can be a cluster of its own. It comes before the others also when it is not the
// first one of the plan.
func TestRestore_FirstVoter(t *testing.T) {
	c := newLostCluster(t, strings.Replace(restorePlan, "hostname: s1}", "hostname: s1, server_settings: {role: standby}}", 1))
	c.first = "10.0.0.2"
	c.breakAt, c.breakAfter = 9, true
	for c.unfinished() == nil || c.unfinished().Begun < stepOpen {
		c.lost, c.changes = false, 0
		if res := c.restore(nil); res.err == nil {
			t.Fatal("the run did not break")
		}
		c.breakAt++
	}
	c.breakAt, c.events = 0, nil
	clear(c.agents)
	if res := c.restore(nil); res.err != nil {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	c.complete()
	if starts := slices.DeleteFunc(c.events, func(e string) bool { return !strings.HasPrefix(e, "start") }); starts[0] != "start 10.0.0.2" {
		t.Errorf("the servers start in the order %q", starts)
	}
}

// A plan without ACLs has no token that tells the empty state from the one of the backup.
func TestRestore_NoACL(t *testing.T) {
	c := newLostCluster(t, strings.Replace(restorePlan, "acl: {enabled: true, auto_bootstrap: true, management_token_output: token.txt}", "acl: {enabled: false}", 1))
	record := c.store().Path("namespaces")
	if err := os.WriteFile(record, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	fails := true
	c.failCall = func(args []string) error {
		if fails && !slices.Contains(args, "-copy-to") {
			return errors.New("the connection is lost")
		}
		return nil
	}
	if res := c.restore(nil); res.err == nil {
		t.Fatal("the run did not fail")
	}
	fails = false
	if _, err := os.Stat(record); err == nil {
		t.Error("a record of the old cluster is still in force")
	}
	if res := c.restore(nil); res.err != nil || !strings.Contains(res.out, "has the state of the backup already. The backup goes into it once more") {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	c.complete()
}

// The exit status of the norca program is not enough.
func TestRestore_NotProved(t *testing.T) {
	for want, set := range map[string]func(*lostCluster){
		"still has its empty state":           func(c *lostCluster) { c.silent = true },
		"To give it up, stop the agents":      func(c *lostCluster) { c.silent = true },
		"is a disk of its own":                func(c *lostCluster) { c.silent = true },
		"the token is one of the type client": func(c *lostCluster) { c.tokenType = "client" },
	} {
		c := newLostCluster(t, restorePlan)
		set(c)
		if res := c.restore(nil); res.err == nil || !strings.Contains(res.err.Error(), want) || slices.Contains(c.events, "open 10.0.0.1") {
			t.Errorf("%s: %v, %q", want, res.err, c.events)
		}
	}
}

// The norca program ends well also when the store of the secrets stays closed. Then nobody can read
// a secret, and no other server may join.
func TestRestore_Secrets(t *testing.T) {
	seal := func(rest string) func() string {
		return func() string { return `{"Servers":[{"Initialized":true` + rest + `}]}` }
	}
	refused := func(string) (string, error, bool) {
		return "< HTTP/1.1 500 Internal Server Error\nno key " + strings.Repeat("x", 3), errors.New("exit status 1"), true
	}
	broken := func(string) (string, error, bool) { return answer200 + `{"Items":"` + secretValue, nil, true }
	for name, tt := range map[string]struct {
		set   func(*lostCluster)
		want  string // of the error, "" for none
		says  string
		reads int
	}{
		"closed":     {func(c *lostCluster) { c.seal = seal(`,"SecretCoreInitialized":true,"SecretCoreSealed":true`) }, "the open store of the secrets", "", 0},
		"not active": {func(c *lostCluster) { c.seal = seal(`,"SecretCoreInitialized":true`) }, "it is closed", "", 0},
		"active and sealed": {func(c *lostCluster) {
			c.seal = seal(`,"SecretCoreInitialized":true,"SecretCoreActive":true,"SecretCoreSealed":true`)
		}, "it is closed", "", 0},
		"no key": {func(c *lostCluster) { c.seal = seal(`,"SecretCoreInitialized":true,"SecretCoreRecovery":true`) }, "norca operator unseal -recover -address=https://10.0.0.1:4646 -region=eu -ca-cert=", "", 0},
		"open":   {func(c *lostCluster) { c.seal = seal(`,"SecretCoreInitialized":true,"SecretCoreActive":true`) }, "", "The secrets can be read", 1},
		"open later": {func(c *lostCluster) {
			asked := 0
			c.seal = func() string {
				asked++
				return seal(fmt.Sprintf(`,"SecretCoreInitialized":true,"SecretCoreRecovery":%t,"SecretCoreActive":%t`, asked < 3, asked > 4))()
			}
			c.noWait = false
		}, "", "The secrets can be read", 1},
		"no secret":   {func(c *lostCluster) { c.secrets = "[]" }, "", "The backup has no secret to read", 0},
		"cannot read": {func(c *lostCluster) { c.readSecret = refused }, "the secret db/main pass of the namespace shop cannot be read", "", 1},
		"no answer":   {func(c *lostCluster) { c.readSecret = broken }, "the answer cannot be read", "", 1},
		"only gone ones": {func(c *lostCluster) {
			c.secrets = `[{"Path":"a","Namespace":"x"},{"Path":"b","CurrentVersion":1,"Deleted":true},{"Path":"c","CurrentVersion":1,"Destroyed":true},
				{"Path":"d","CurrentVersion":1,"ExpiresAt":"2020-01-01T00:00:00Z"},{"Path":"e","Namespace":"x","CurrentVersion":1}]`
		}, "", "The backup has no secret to read", 1},
	} {
		t.Run(name, func(t *testing.T) {
			c := newLostCluster(t, restorePlan)
			c.noWait = true
			tt.set(c)
			if c.noWait {
				noPatience(t, c.readCluster)
			}
			res := c.restore(nil)
			if tt.want == "" && res.err != nil || !strings.Contains(fmt.Sprint(res.err), tt.want) || !strings.Contains(res.out, tt.says) {
				t.Errorf("%v, want %q\n%s", res.err, tt.want, res.out)
			}
			if tt.want != "" && slices.Contains(c.events, "open 10.0.0.1") {
				t.Error("the port was opened")
			}
			if tt.want == "" && c.secretReads != tt.reads || c.secretReads < tt.reads || tt.reads == 0 && c.secretReads != 0 {
				t.Errorf("%d secrets were read, want %d", c.secretReads, tt.reads)
			}
		})
	}
}

// bindingObjects are the objects of the operator in the backup: one of a stack, and one that somebody
// paused before.
func bindingObjects() map[string]string {
	return map[string]string{
		"ops/shop": `{"Group":"gitops.norca.io","Kind":"Binding","Namespace":"ops","Name":"shop","ModifyIndex":7.0,"Spec":{"stack":"shop","size":12345678901234567890}}`,
		"ops/old":  `{"Group":"gitops.norca.io","Kind":"Binding","Namespace":"ops","Name":"old","ModifyIndex":8.0,"Spec":{"paused":true,"pause_reason":"incident"}}`,
	}
}

// Whatever would bring the state of Git is paused before a second machine reaches the cluster.
func TestRestore_Bindings(t *testing.T) {
	const reason = "restored from backup " + restoredID
	c := newLostCluster(t, restorePlan+`
workbook: {path: book}
gitops:
  enabled: true
  bindings:
    - {name: workbook, forgejo: {url: "https://git.example/a.git"}, policy: {mode: plan-only}}
    - {name: young, namespace: ops, forgejo: {url: "https://git.example/a.git"}, policy: {mode: plan-only}}
    - {name: web, namespace: ops, forgejo: {url: "https://git.example/a.git"}, policy: {mode: plan-only}}
    - {name: far, region: us, forgejo: {url: "https://git.example/a.git"}, policy: {mode: plan-only}}
`)
	c.objects = bindingObjects()
	c.statuses["shop/gitops/young/status"] = `{}`
	c.statuses["default/gitops/_workbook/status"] = `{}` // of another directory, and no binding
	c.statuses["ops/gitops/workbook/status"] = `{"lastGoodCommit":"c3"}`
	c.statuses["ops/gitops/stopped/status"] = `{"paused":true,"pauseReason":"incident"}`
	c.statuses["ops/gitops/rolled/status"] = `{"paused":true,"pauseReason":"rolled back","pausedHead":"b2"}`
	res := c.restore(nil)
	if res.err != nil {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	c.complete()
	for name, want := range map[string]string{"ops/gitops/web/status": reason, "ops/gitops/rolled/status": reason, "ops/gitops/stopped/status": "incident",
		"ops/gitops/young/status": reason, "shop/gitops/young/status": reason, "ops/gitops/workbook/status": reason,
		"default/gitops/workbook/status": reason, "default/gitops/_workbook/status": reason} {
		if got := c.statuses[name]; got == "" || paused(t, got) != want || strings.Contains(got, "b2") {
			t.Errorf("%s: %s, want the reason %q", name, got, want)
		}
	}
	if len(c.statuses) != 8 {
		t.Errorf("statuses %q", c.statuses)
	}
	if !strings.Contains(c.statuses["ops/gitops/web/status"], `"lastGoodCommit":"a1"`) {
		t.Errorf("the status lost a part: %s", c.statuses["ops/gitops/web/status"])
	}
	if got := c.objects["ops/shop"]; paused(t, got) != reason || !strings.Contains(got, "12345678901234567890") {
		t.Errorf("the object: %s", got)
	}
	if got := paused(t, c.objects["ops/old"]); got != "incident" {
		t.Errorf("the object that was paused before: %q", got)
	}
	if last, open := slices.Index(c.events, "pause ops/shop"), slices.Index(c.events, "open 10.0.0.1"); last < 0 || open < last {
		t.Errorf("events %q", c.events)
	}
	for _, line := range []string{"9 bindings are paused", "\n      web of the namespace ops\n", "\n      workbook of the namespace default\n", "\n      workbook of the namespace ops\n", "gitops resume --workbook", "\n      the object ops/old\n",
		"the object ops/shop, which belongs to the release ops/gitops of the stack ops/platform: its next run ends the pause", "gitops resume --object <namespace>/<name>"} {
		if !strings.Contains(res.out, line) {
			t.Errorf("the output has no %q:\n%s", line, res.out)
		}
	}
}

// A cluster without a binding says nothing of them at the end.
func TestRestore_NoBindings(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	c.statuses = nil
	res := c.restore(nil)
	if res.err != nil || strings.Contains(res.out, "gitops resume") || strings.Contains(res.out, "bindings are paused:") {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	c.complete()
}

// A webhook can need a job that runs on a client, and no client is there yet.
func TestRestore_BindingRefused(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	c.objects, c.webhook = bindingObjects(), true
	res := c.restore(nil)
	if res.err == nil || !strings.Contains(res.err.Error(), "the Binding object ops/shop is not paused") || !strings.Contains(res.err.Error(), `webhook "check"`) {
		t.Fatalf("%v", res.err)
	}
	if slices.Contains(c.events, "open 10.0.0.1") || c.unfinished().Begun != stepPause {
		t.Errorf("events %q", c.events)
	}
	c.webhook = false
	if res := c.restore(nil); res.err != nil {
		t.Fatal(res.err)
	}
	c.complete()
}

// The end says what waits for somebody. A question without an answer does not fail the restore.
func TestRestore_Report(t *testing.T) {
	answers := map[string]string{
		nodesPath + "?":    `[{"ID":"1","Name":"c1","Status":"ready"},{"ID":"2","Name":"c7","Status":"down"},{"ID":"3","Name":"gone","Status":"down"}]`,
		"/v1/jobs?":        `[{"ID":"web","Status":"running"},{"ID":"db","Status":"running"},{"ID":"x","Status":"pending"},{"ID":"y","Status":"dead"}]`,
		"/v1/deployments?": `[{"ID":"d1","Namespace":"shop","JobID":"web","Status":"pending","Gate":{}},{"ID":"d2","Status":"pending"},{"ID":"d3","Status":"successful","Gate":{"Decision":"approved"}},{"ID":"d4","Status":"pending","Gate":{"Decision":"approved"}},{"ID":"d5","Status":"cancelled","Gate":{}}]`,
		"rigger.norca.io/Operation?": `[{"Namespace":"ops","Name":"op-new","ModifyIndex":1834570,"Spec":{"stack":"platform"},"Status":{"phase":"Interrupted"}},
			{"Name":"op-old","ModifyIndex":5,"Status":{"phase":"Interrupted"}},{"Name":"op-good","ModifyIndex":1834570,"Status":{"phase":"Succeeded"}}]`,
	}
	plan := restorePlan + `
rigger: {stack_dir: stack}
secrets:
  bootstrap:
    - {path: db/app, items: {password: x}, overwrite: true}
    - {type: variable, path: jobs/app, namespace: shop, items: {a: b}, overwrite: true}
    - {path: db/once, items: {password: x}}
`
	for name, fails := range map[string]bool{"all answers": false, "no answer": true} {
		t.Run(name, func(t *testing.T) {
			c := newLostCluster(t, plan)
			inst, err := c.store().LoadInstalled("eu")
			if err != nil {
				t.Fatal(err)
			}
			inst.Removed = []state.RemovedNode{{Name: "gone"}}
			if err := c.store().SaveInstalled(inst); err != nil {
				t.Fatal(err)
			}
			c.more = func(_, cmd string) (string, error, bool) {
				if c.unfinished() == nil || c.unfinished().Begun < stepEnd {
					return "", nil, false
				}
				for path, out := range answers {
					if strings.Contains(cmd, path) {
						if fails {
							return "< HTTP/1.1 500 Internal Server Error\nno leader", errors.New("exit status 1"), true
						}
						return answer200 + out, nil, true
					}
				}
				return "", nil, false
			}
			res := c.restore(nil)
			if res.err != nil {
				t.Fatal(res.err)
			}
			c.complete()
			want := []string{"\n    These GitOps bindings are paused:\n      web of the namespace ops\n",
				":\n      secret db/app of the namespace default\n      variable jobs/app of the namespace shop\n", "norca-deployer apply --after-restore\n"}
			if fails {
				want = append(want, "Nobody can tell which clients are ready: 500: no leader", "Nobody can tell which jobs run", "Nobody can tell which deployments", "Nobody can tell which operations")
			} else {
				want = append(want, "Clients: 1 of 3 are ready\n      not ready: c7 (down), gone (down)\n      removed after the backup, so they do not come back: gone\n",
					"Jobs: 4, of which 2 run, 1 wait and 1 are over\n", "The deployment d1 of the job shop/web waits for an approval\n",
					"The operation op-new of the stack ops/platform ran during the backup")
			}
			for _, line := range want {
				if !strings.Contains(res.out, line) {
					t.Errorf("the output has no %q:\n%s", line, res.out)
				}
			}
			for _, no := range []string{"d2", "d3", "d4", "d5", "op-old", "op-good", "db/once"} {
				if strings.Contains(res.out, no) {
					t.Errorf("the output has %q:\n%s", no, res.out)
				}
			}
		})
	}
}

// The clients come back by themselves. The restore waits for each, and says which one needs
// somebody.
func TestRestore_FollowClients(t *testing.T) {
	const back = `{"Status":"ready","ModifyIndex":1834600}`
	later := func(first string) func(*lostCluster) {
		return func(c *lostCluster) {
			asked := 0
			c.node = func() string {
				if asked++; asked < 4 {
					return first
				}
				return back
			}
		}
	}
	never := func(answer string) func(*lostCluster) {
		return func(c *lostCluster) {
			noPatience(t, c.readCluster)
			c.node = func() string { return answer }
		}
	}
	const warn = "[WARN] The client c1 is not back: "
	for name, tt := range map[string]struct {
		set  func(*lostCluster)
		says string
	}{
		"back at once":        {later(back), "[10.0.0.4] has the state of the restored cluster"},
		"of the backup":       {later(`{"Status":"ready","ModifyIndex":1834567}`), "[10.0.0.4] has the state of the restored cluster"},
		"resyncs":             {later(`{"Status":"initializing","ModifyIndex":1834599,"Resync":{"Reason":"lineage"}}`), "[10.0.0.4] has the state of the restored cluster"},
		"never comes":         {never(`{"Status":"ready","ModifyIndex":1834567}`), warn + "it has not reached the servers since the restore"},
		"is down":             {never(`{"Status":"down","ModifyIndex":1834600}`), warn + "its status is down"},
		"does not end":        {never(`{"Status":"ready","ModifyIndex":1834600,"Resync":{}}`), warn + "it still stops the tasks"},
		"waits for somebody":  {later(`{"Status":"ready","ModifyIndex":1834600,"Resync":{"Manual":true}}`), "[WARN] These clients are not back: c1. Norca does not resync these clients by itself"},
		"is not in the state": {func(c *lostCluster) { noPatience(t, c.readCluster); c.node = nil }, warn + "the servers do not know it"},
		"has no ID": {func(c *lostCluster) {
			noPatience(t, c.readCluster)
			delete(c.hosts["10.0.0.4"].files, "/var/lib/norca/client/client-id")
		}, warn + "its agent has no ID yet"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newLostCluster(t, restorePlan)
			tt.set(c)
			res := c.restore(nil)
			if res.err != nil || strings.Count(res.out, tt.says) != 1 || strings.Contains(res.out, warn) != strings.Contains(tt.says, warn) {
				t.Errorf("%v, want %q\n%s", res.err, tt.says, res.out)
			}
			// The report repeats who is missing.
			if strings.Contains(res.out, "    Clients that were not back in time: c1\n") != strings.Contains(tt.says, warn) ||
				strings.Contains(res.out, "    Clients that wait for a resync by hand (step 11 has the procedure): c1\n") != strings.Contains(tt.says, "resync these clients") {
				t.Errorf("the report:\n%s", res.out)
			}
			c.complete()
		})
	}
}

// An interrupt while the restore waits for a client ends the run, and the next one waits again.
func TestRestore_FollowInterrupted(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	ctx, stop := context.WithCancel(t.Context())
	c.node = func() string { stop(); return `{"Status":"down","ModifyIndex":1834600}` }
	var err error
	captureStdout(t, func() { err = c.restoreRunner().Restore(ctx, c.options(), func([]string, string) bool { return true }) })
	if st := c.unfinished(); err == nil || st == nil || st.Begun != stepClients {
		t.Fatalf("%v, %+v", err, st)
	}
	c.node = func() string { return `{"Status":"ready","ModifyIndex":1834600}` }
	c.events = nil
	c.noLongerNew()
	if res := c.restore(nil); res.err != nil || len(c.events) != 0 || !strings.Contains(res.out, "has the state of the restored cluster") {
		t.Fatalf("%v, %q\n%s", res.err, c.events, res.out)
	}
	c.complete()
}

// The norca program only sees that its connection ended. The way through SSH says why.
func TestRestore_ConnectionLost(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	r := c.restoreRunner()
	calls := 0
	r.tools.forward = func(context.Context, connector.Connector, string) (string, func(), error) {
		calls++
		if calls == 1 { // nobody listens yet, and that says nothing about the way
			return "", nil, errors.New("connection refused")
		}
		if calls == 3 {
			return "", nil, errors.New("the SSH server closed the connection")
		}
		return "127.0.0.1:41234", func() {}, nil
	}
	c.failCall = func(args []string) error {
		if slices.Contains(args, "-copy-to") {
			return nil
		}
		return errors.New("unexpected EOF")
	}
	var err error
	captureStdout(t, func() { err = r.Restore(t.Context(), c.options(), func([]string, string) bool { return true }) })
	if err == nil || !strings.Contains(err.Error(), "unexpected EOF (the SSH server closed the connection)") {
		t.Error(err)
	}
}

// The rule and the file of a restore that ended do not stop the next one.
func TestRestore_AfterAnother(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	c.endedRestoreOf(t, "ffff")
	c.hosts["10.0.0.2"].files[closedPortFile] = []byte("restore ffff\nregion eu\nsince 2026-12-30T09:15:00Z\nport 4647\nprogram nft\n")
	if res := c.restore(nil); res.err != nil || c.events[0] != "open 10.0.0.2" {
		t.Fatalf("%v, %q", res.err, c.events)
	}
	c.complete()
}

// Nothing on the first server closes the port. The user does it, and says so.
func TestRestore_RPCPortClosed(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	c.noFirewall = true
	res := c.restore(nil)
	if res.err == nil || !strings.Contains(res.err.Error(), "--rpc-port-closed") || c.agents["10.0.0.1"] != "" {
		t.Fatalf("%v, %q", res.err, c.events)
	}
	if note, err := firewall.ReadClosed(c.hosts["10.0.0.1"], false); note == nil || err != nil {
		t.Errorf("the server does not say that a restore has it: %v", err)
	}
	res = c.restore(func(o *RestoreOptions) { o.RPCPortClosed = true })
	if res.err != nil || !strings.Contains(res.out, "you say that no other machine reaches the port 4647 of s1") {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	c.complete()
}

// The state directory is lost: the token comes from a file, and the clients get the new CA.
func TestRestore_WithoutLocalState(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	oldCA := otherCA(t)
	c.hosts["10.0.0.4"].files["/etc/norca.d/tls/ca.pem"] = oldCA
	if err := os.Remove(filepath.Join(c.plan.BaseDir(), "token.txt")); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(restoreToken+"\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.plan.Security.PKI = &config.PKIConfig{CACopies: []config.CACopyConfig{{Name: "monitoring", Address: "10.0.0.50", Path: copiedCA}}}
	res := c.restore(func(o *RestoreOptions) { o.TokenFile = file })
	if res.err != nil || !strings.Contains(res.out, "These clients trust another CA than the one of this directory. They cannot come back before step 11: c1") {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	c.complete()
	// The end of a rotation keeps an old CA under the same name.
	old := pemCertificates(oldCA)[0]
	kept := filesBelow(t, filepath.Join(c.plan.BaseDir(), "certs", "retired"))
	path := filepath.Join(c.plan.BaseDir(), "certs", "retired", "norca-ca-"+fingerprint(old)[:16]+".pem")
	if got := pemCertificates([]byte(kept[path])); len(kept) != 1 || len(got) != 1 || !got[0].Equal(old) || strings.Contains(kept[path], "PRIVATE") {
		t.Errorf("the old CA is not in certs/retired/: %q", slices.Collect(maps.Keys(kept)))
	}
	// The machines outside the plan have the old one too, and pki send-ca knows it by this file.
	r := c.restoreRunner()
	r.store = c.store()
	if err := r.loadPKI(); err != nil {
		t.Fatal(err)
	}
	if cas, err := r.clusterCAs(); err != nil || len(cas.trusted) != 1 || cas.trusted[0].Equal(old) || !slices.ContainsFunc(cas.others, old.Equal) {
		t.Errorf("pki send-ca does not know the old CA: %+v, %v", cas, err)
	}
	if !strings.Contains(res.out, "\n  norca-deployer pki send-ca\n") {
		t.Errorf("the end does not name the machines outside the plan:\n%s", res.out)
	}
	if token, _, err := c.store().ReadSecret(filepath.Join(c.plan.BaseDir(), "token.txt")); token != restoreToken {
		t.Errorf("the token is not kept: %v", err)
	}
}

// The agent of the first server stops, and its port is closed once more, before a second run
// touches the node: an update of the machine can have loaded other rules.
func TestRestore_ClosesAgain(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	fails := true
	c.failCall = func(args []string) error {
		if fails && !slices.Contains(args, "-copy-to") {
			return errors.New("the connection is lost")
		}
		return nil
	}
	if res := c.restore(nil); res.err == nil {
		t.Fatal("the run did not fail")
	}
	c.events, fails = nil, false
	if res := c.restore(nil); res.err != nil {
		t.Fatal(res.err)
	}
	c.complete()
	if want := []string{"stop 10.0.0.1", "close 10.0.0.1", "close 10.0.0.1", "start 10.0.0.1 alone", "restore", "pause ops/gitops/web/status", pauseWorkbook, "hold the stack", "open 10.0.0.1"}; !slices.Equal(c.events[:9], want) {
		t.Errorf("events %q, want %q first", c.events, want)
	}
}

// Two runs at the same time, and a restore during a rotation of the CA.
func TestRestore_NotNow(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	unlock, err := lockFile(c.store().Path("restore-eu.lock"), false)
	if err != nil {
		t.Fatal(err)
	}
	res := c.restore(nil)
	unlock()
	if res.err == nil || !strings.Contains(res.err.Error(), "another restore of this region runs now") {
		t.Errorf("two at a time: %v", res.err)
	}

	// No node knows the next CA yet.
	rotating := newCACluster(t)
	rotating.rotate(RotateCAOptions{})
	rotating.plan.Backup = c.plan.Backup
	c.plan = rotating.plan
	if res := c.restore(nil); res.err == nil || !strings.Contains(res.err.Error(), `at the step "prepared"`) || !strings.Contains(res.err.Error(), "`norca-deployer pki rotate-ca --cancel` ends the rotation") ||
		strings.Contains(res.err.Error(), "move these files") {
		t.Errorf("a rotation: %v", res.err)
	}

	// The cluster of another region needs the files of the rotation.
	eu := newCACluster(t)
	us := eu.beside(caPlanUS)
	eu.rotate(RotateCAOptions{})
	for range 2 {
		eu.applied()
		us.applied()
	}
	eu.applied()
	eu.want(caDrop)
	eu.plan.Backup = c.plan.Backup
	c.plan = eu.plan
	if res := c.restore(nil); res.err == nil || !strings.Contains(res.err.Error(), "The regions us use this directory too") || !strings.Contains(res.err.Error(), "ca-rotation-eu.json") ||
		!strings.Contains(res.err.Error(), "make a copy of the directory") {
		t.Errorf("a rotation of two regions: %v", res.err)
	}
}

// A plan can name the files of its CA. They stay, and so does what this CA signed.
func TestRestore_InRotationOfOwnCA(t *testing.T) {
	for _, tt := range []struct {
		step caStep
		cli  bool // the other CA signed it
	}{{caTrust, false}, {caIssue, true}} {
		c, _ := lostInRotation(t, tt.step, false, true)
		res := c.restore(nil)
		err := fmt.Sprint(res.err)
		if !strings.Contains(err, "goes on with the CA that the plan names") || !strings.Contains(err, "ca-rotation.json") || !strings.Contains(err, "norca-ca-next.pem") ||
			strings.Contains(err, "norca-ca.pem") || strings.Contains(err, filepath.Base(ownCACert)+"\n") || strings.Contains(err, "cli.pem") != tt.cli {
			t.Fatalf("%s: %s", tt.step, err)
		}
		moveNamed(t, res.err, filesBelow(t, filepath.Join(c.plan.BaseDir(), "certs")))
		if res := c.restore(nil); res.err != nil || strings.Contains(res.out, "trust another CA") || len(c.leftClients(res.out)) > 0 {
			t.Errorf("%s: %v\n%s", tt.step, res.err, res.out)
		}
		c.complete()
	}
}

// The token is not one of the backup: the command says so, and the right one goes on.
func TestRestore_UnknownToken(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	c.unknownToken = true
	fails := true
	c.failCall = func(args []string) error {
		if fails && !slices.Contains(args, "-copy-to") {
			return errors.New("the connection is lost")
		}
		return nil
	}
	if res := c.restore(nil); res.err == nil || !strings.Contains(res.err.Error(), "the connection is lost") {
		t.Fatalf("the first run: %v", res.err)
	}
	fails = false
	for range 2 {
		res := c.restore(nil) // the server has the state of the backup from the run before
		if res.err == nil || !strings.Contains(res.err.Error(), "the backup does not know the management token") {
			t.Fatalf("a run after it: %v", res.err)
		}
		if slices.Contains(c.events, "open 10.0.0.1") {
			t.Error("the port was opened")
		}
	}
	c.unknownToken = false // as with the right --token-file
	if res := c.restore(nil); res.err != nil {
		t.Fatal(res.err)
	}
	c.complete()
}

// A run between the bootstrap and the restore of the state has another token than the one before.
// That is not taken for the state of the backup.
func TestRestore_OtherTokenFile(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	stop := func([]string) error { return errors.New("no space left on device") }
	c.more = func(_, cmd string) (string, error, bool) {
		return "< HTTP/1.1 403 Forbidden\nACL token not found", errors.New("exit status 1"), c.accessor != "" && strings.Contains(cmd, selfPath)
	}
	if res := c.restore(nil); !errors.Is(res.err, errOtherToken) && !strings.Contains(fmt.Sprint(res.err), "does not know the token of its bootstrap") {
		t.Fatalf("the bootstrap: %v", res.err)
	}
	if res := c.restore(nil); !errors.Is(res.err, errOtherToken) || c.restored {
		t.Fatalf("the bootstrap again: %v", res.err)
	}
	st := c.unfinished()
	st.Begun, st.Done, st.Accessor = stepSeal, stepSeal, newAccessor
	if err := c.store().SaveRestore(st); err != nil {
		t.Fatal(err)
	}
	if res := c.restore(nil); !errors.Is(res.err, errOtherToken) || c.restored {
		t.Fatalf("the restore: %v", res.err)
	}
	c.more, c.failCall = nil, func(args []string) error {
		if !slices.Contains(args, "-copy-to") {
			return stop(args)
		}
		return nil
	}
	if res := c.restore(nil); res.err == nil || !strings.Contains(res.err.Error(), "no space left") {
		t.Fatalf("the right token: %v", res.err)
	}
}

// The key of the secret store comes after the state. A run that ended between them does both
// again.
func TestRestore_WithoutKey(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	recovers := true
	c.failCall = func(args []string) error {
		if slices.Contains(args, "-copy-to") {
			return nil
		}
		return errors.New("the state is restored, but the key of the secret store is not")
	}
	c.seal = func() string {
		return fmt.Sprintf(`{"Servers":[{"Initialized":true,"SecretCoreInitialized":true,"SecretCoreActive":%t,"SecretCoreRecovery":%t}]}`, !recovers, recovers)
	}
	if res := c.restore(nil); res.err == nil {
		t.Fatal("the run did not fail")
	}
	c.failCall = func(args []string) error {
		recovers = recovers && !slices.Contains(args, "-force")
		return nil
	}
	if res := c.restore(nil); res.err != nil || !strings.HasSuffix(c.calls[len(c.calls)-1], " -force") {
		t.Fatalf("%v, %q", res.err, c.calls)
	}
	c.complete()
}

// A backup without a keyring has no key for the store of the secrets, so a second run does not
// put the state there once more.
func TestRestore_NoKeyring(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	c.facts = strings.Replace(c.facts, `"HasKeyring": true`, `"HasKeyring": false`, 1)
	fails := true
	c.failCall = func(args []string) error {
		if fails && !slices.Contains(args, "-copy-to") {
			return errors.New("the connection is lost")
		}
		return nil
	}
	asked := 0
	c.seal = func() string {
		asked++
		return `{"Servers":[{"Initialized":true,"SecretCoreInitialized":true,"SecretCoreRecovery":true}]}`
	}
	if res := c.restore(nil); res.err == nil || !strings.Contains(res.out, "The backup has no keyring") {
		t.Fatalf("the first run: %v", res.err)
	}
	calls := len(c.calls)
	fails = false
	res := c.restore(nil)
	if asked != 1 {
		t.Errorf("the seal was asked %d times: nothing opens the store while the restore waits", asked)
	}
	if len(c.calls) != calls+1 || !strings.Contains(c.calls[calls], " -force") {
		t.Errorf("a call that did not end is not done again: %q", c.calls[calls:])
	}
	if res.err == nil || !strings.Contains(res.err.Error(), "norca operator unseal -recover") || slices.Contains(c.events, "open 10.0.0.1") {
		t.Fatalf("the store is closed: %v, %q", res.err, c.events)
	}
	// The holders of the shares opened it.
	c.seal = func() string {
		return `{"Servers":[{"Initialized":true,"SecretCoreInitialized":true,"SecretCoreActive":true}]}`
	}
	// The key of the Variables is lost, so nobody reads the old status again.
	c.statuses["ops/gitops/web/status"] = ""
	c.rootKeys, c.lostKeys = []string{"37f2"}, []string{"37f2"}
	res = c.restore(nil)
	if res.err != nil {
		t.Fatal(res.err)
	}
	c.complete()
	if want := "nobody can read these: the Variables, the values of the Consul KV"; !strings.Contains(res.out, want) {
		t.Errorf("the report does not say %q:\n%s", want, res.out)
	}
}

// lostKeyCluster is a cluster whose backup lacks root keys, all of them or one.
func lostKeyCluster(t *testing.T, keyring bool) *lostCluster {
	t.Helper()
	c := newLostCluster(t, restorePlan)
	c.statuses["ops/gitops/web/status"] = ""
	c.rootKeys, c.lostKeys = []string{"1a1a", "37f2"}, []string{"1a1a", "37f2"}
	if keyring {
		c.lostKeys = c.lostKeys[1:]
		c.facts = strings.Replace(c.facts, `"MissingKeys": []`, `"MissingKeys": [{"KeyID":"37f2","NeededFor":"3 variables"}]`, 1)
	} else {
		c.facts = strings.Replace(c.facts, `"HasKeyring": true`, `"HasKeyring": false`, 1)
	}
	return c
}

// Without the active root key the servers refuse each write of a Variable, and with it the pauses.
// The restore makes one new key, also when a run stops at that change or beside it.
func TestRestore_NewRootKey(t *testing.T) {
	run := func(keyring bool, at int, after bool) *lostCluster {
		t.Helper()
		c := lostKeyCluster(t, keyring)
		c.breakAt, c.breakAfter = at, after
		res := c.restore(nil)
		if at > 0 {
			if res.err == nil {
				t.Fatalf("stop at %d: the first run did not stop", at)
			}
			c.breakAt = 0
			res = c.restore(nil)
		}
		if res.err != nil {
			t.Fatalf("keyring %t, stop at %d: %v\n%s", keyring, at, res.err, res.out)
		}
		c.complete()
		if len(c.rootKeys) != 3 {
			t.Errorf("keyring %t, stop at %d: the root keys %q, want one new one", keyring, at, c.rootKeys)
		}
		if i := slices.Index(c.events, "new root key"); i < slices.Index(c.events, "restore") || i > slices.Index(c.events, "pause ops/gitops/web/status") {
			t.Errorf("keyring %t, stop at %d: events %q", keyring, at, c.events)
		}
		says := []string{"[WARN] The backup had no keyring, so nobody can read these: the Variables", "The secrets of the secret store can be read"}
		if keyring {
			says = []string{"[WARN] The backup lacked the key 37f2, so nobody can read 3 variables"}
		}
		for _, want := range says {
			if !strings.Contains(res.out, want) {
				t.Errorf("the report does not say %q:\n%s", want, res.out)
			}
		}
		return c
	}
	run(true, 0, false)
	at := run(false, 0, false).keyChange
	for _, after := range []bool{false, true} {
		for i := at - 1; i <= at+1; i++ {
			run(false, i, after)
		}
	}
}

// A key that the servers still have stays the active one, and a server that makes no new key stops
// the restore before the port opens.
func TestRestore_RootKeyStays(t *testing.T) {
	c := lostKeyCluster(t, true)
	c.rootKeys, c.lostKeys = []string{"37f2", "1a1a"}, []string{"37f2"}
	if res := c.restore(nil); res.err != nil || len(c.rootKeys) != 2 {
		t.Errorf("%v, the root keys %q", res.err, c.rootKeys)
	}
	c.complete()

	c = newLostCluster(t, restorePlan)
	c.rootKeys = []string{"37f2"}
	c.more = func(_, cmd string) (string, error, bool) {
		return "", errors.New("nothing to ask"), strings.Contains(cmd, "/v1/operator/keyring")
	}
	if res := c.restore(nil); res.err != nil || len(c.rootKeys) != 1 {
		t.Errorf("a whole keyring: %v, the root keys %q", res.err, c.rootKeys)
	}

	c = lostKeyCluster(t, false)
	c.more = func(_, cmd string) (string, error, bool) {
		return "< HTTP/1.1 500 Internal Server Error\nno leader", errors.New("exit status 1"), strings.Contains(cmd, rotateKeyPath)
	}
	if res := c.restore(nil); res.err == nil || !strings.Contains(res.err.Error(), "the first server made no new key") || !strings.Contains(res.err.Error(), "no leader") ||
		slices.Contains(c.events, "open 10.0.0.1") {
		t.Errorf("no new key: %v, events %q", res.err, c.events)
	}
}

// The norca program goes on when a part of the backup fails, and says so only in a warning. The first
// time the restore stops, because the next run can repair it. The report has the warnings again.
func TestRestore_Warnings(t *testing.T) {
	const kv, other = "The Consul KV was not restored: no responders", "Root keys not restored on s2.eu: timeout"
	restores := func(c *lostCluster) int {
		return len(slices.DeleteFunc(slices.Clone(c.events), func(e string) bool { return e != "restore" }))
	}
	report := func(out string) string { return out[strings.LastIndex(out, "Clients: "):] }

	c := newLostCluster(t, restorePlan)
	says := []string{other}
	c.says = func() []string { return says }
	res := c.restore(nil)
	if res.err != nil || strings.Count(res.out, "[WARN] "+other) != 2 || !strings.Contains(report(res.out), other) || restores(c) != 1 {
		t.Errorf("a warning: %v, restored %d times\n%s", res.err, restores(c), res.out)
	}
	if !strings.Contains(res.out, "[WARN] What the copy says") || strings.Contains(res.out, "backup contents") {
		t.Errorf("the warnings:\n%s", res.out)
	}
	c.complete()

	for _, w := range []string{kv, "The secret store of the backup could not be re-wrapped: timeout"} {
		for _, heals := range []bool{true, false} {
			c := newLostCluster(t, restorePlan)
			says := []string{other, w}
			c.says = func() []string { return says }
			res := c.restore(nil)
			if res.err == nil || !strings.Contains(res.err.Error(), w) || !strings.Contains(res.err.Error(), "step 7") || !strings.Contains(res.err.Error(), "The next run restores the backup once more") {
				t.Fatalf("%s: the first run: %v", w, res.err)
			}
			if heals {
				says = nil
			}
			res = c.restore(nil)
			if res.err != nil || restores(c) != 2 || !strings.HasSuffix(c.calls[len(c.calls)-1], " -force") {
				t.Fatalf("%s: the second run: %v, %q", w, res.err, c.calls)
			}
			c.complete()
			if got := strings.Contains(report(res.out), w); got == heals {
				t.Errorf("%s: repaired %t, the report:\n%s", w, heals, report(res.out))
			}
			if got := strings.Contains(report(res.out), "norca operator backup restore -consul-kv PATH:KEY "+restoredID); got != (w == kv && !heals) {
				t.Errorf("%s: repaired %t, the way by hand is there: %t", w, heals, got)
			}
		}
	}

	// Without the keyring nobody can restore the Consul KV, so a second time does not help.
	c = newLostCluster(t, restorePlan)
	c.facts = strings.Replace(c.facts, `"HasKeyring": true`, `"HasKeyring": false`, 1)
	c.says = func() []string { return []string{kv} }
	res = c.restore(nil)
	if res.err != nil || restores(c) != 1 || !strings.Contains(report(res.out), kv) || strings.Contains(res.out, "backup contents") {
		t.Errorf("without a keyring: %v, restored %d times\n%s", res.err, restores(c), res.out)
	}
}

// A status that cannot be read is replaced only when the backup says that its key is lost.
func TestRestore_StatusNotRead(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	c.statuses["ops/gitops/web/status"] = ""
	res := c.restore(nil)
	if res.err == nil || !strings.Contains(res.err.Error(), "the binding web of the namespace ops is not paused") || c.statuses["ops/gitops/web/status"] != "" {
		t.Errorf("%v, %q", res.err, c.statuses)
	}
	if slices.Contains(c.events, "open 10.0.0.1") {
		t.Errorf("events %q", c.events)
	}
}

// A person runs the norca program on a machine without any setting for the new cluster.
func TestNorcaByHand(t *testing.T) {
	r := &Runner{plan: loadPlan(t, restorePlan)}
	r.plan.Security.TLSEnabled, r.plan.Security.VerifyHTTPSClient = true, true
	s := &restoreRun{r: r, first: &target{node: &config.NodeConfig{Host: "fd00::7", ClusterAddress: "10.1.0.1"}}, token: "t0ken-of-the-old-one"}
	certs := filepath.Join(r.plan.BaseDir(), "certs")
	ca, _, _ := caPaths(r.plan)
	file := func(flag, path string) string {
		if strings.Contains(path, " ") {
			path = `"` + path + `"`
		}
		return " " + flag + "=" + path
	}
	want := "norca operator unseal -address=https://[fd00::7]:4646 -region=eu" + file("-ca-cert", ca) + " -tls-server-name=server.eu.norca" +
		file("-client-cert", filepath.Join(certs, "cli.pem")) + file("-client-key", filepath.Join(certs, "cli-key.pem")) + "\n"
	got := s.norcaByHand("operator unseal")
	if !strings.Contains(got, want) || !strings.Contains(got, "NORCA_TOKEN") || strings.Contains(got, s.token) {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}

	r.plan.Security.TLSEnabled, r.plan.Security.PKI = true, &config.PKIConfig{CACertPath: "own ca/ca.pem", CAKeyPath: "own ca/key.pem"}
	s.first.node.Connection.Mode, s.token = "local", ""
	got = s.norcaByHand("operator unseal")
	if !strings.Contains(got, "-address=https://10.1.0.1:4646 ") || !strings.Contains(got, `ca.pem" `) || strings.Contains(got, "NORCA_TOKEN") {
		t.Errorf("got\n%s", got)
	}
}

// A webhook for Variables refuses the pause of each binding and the mark of the stack. The error
// says how a person goes on, and that way ends the restore.
func TestRestore_VariablesRefused(t *testing.T) {
	const webhook = "admission:\n  webhooks:\n    - {name: check, url: \"http://check.example:8080/v\", resources: [variable]}\n"
	const answer = "< HTTP/1.1 500 Internal Server Error\nadmission webhook \"check\" failed: connection refused"
	for name, statuses := range map[string]bool{"a binding": true, "only the stack": false} {
		t.Run(name, func(t *testing.T) {
			c := newLostCluster(t, restorePlan+webhook)
			if !statuses {
				c.statuses = map[string]string{}
			}
			c.refuseWrites(answer, func() bool {
				return strings.Contains(string(c.hosts["10.0.0.1"].files[agentConfig]), "check.example")
			})
			res := c.restore(nil)
			if res.err == nil || slices.Contains(c.events, "open 10.0.0.1") || c.unfinished().Begun != stepPause {
				t.Fatalf("%v, events %q", res.err, c.events)
			}
			contains(t, res.err.Error(), `webhook "check" failed`, "out of admission.webhooks in the plan, and run the restore again", "put it back and apply",
				"norca admission-policy delete -address=", " NAME")
			c.plan.Admission = nil
			if res := c.restore(nil); res.err != nil {
				t.Fatal(res.err)
			}
			c.complete()
		})
	}

	// Any other refusal has another way out, or ends by itself.
	c := newLostCluster(t, restorePlan)
	c.refuseWrites("< HTTP/1.1 500 Internal Server Error\nNo cluster leader", func() bool { return true })
	if res := c.restore(nil); res.err == nil || strings.Contains(res.err.Error(), "admission") {
		t.Errorf("%v", res.err)
	}
}

// An admission policy that came back with the backup can refuse the mark too.
func TestRestore_PolicyRefuses(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	c.refuseWrites("< HTTP/1.1 403 Forbidden\nvariable write denied by admission control: no writes", func() bool { return true })
	if res := c.restore(nil); res.err == nil || !strings.Contains(res.err.Error(), "norca admission-policy delete -address=") {
		t.Errorf("%v", res.err)
	}
}

// The backup lacks a key, and a status cannot be read for another reason. It stays as it is: it
// has the last good commit, and the commits that somebody rejected.
func TestRestore_StatusOfABusyServer(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	c.rootKeys, c.lostKeys = []string{"37f2", "1a1a"}, []string{"37f2"}
	c.facts = strings.Replace(c.facts, `"MissingKeys": []`, `"MissingKeys": [{"KeyID":"37f2","NeededFor":"3 variables"}]`, 1)
	const path = "gitops/web/status"
	before, asked := c.statuses["ops/"+path], false
	c.more = func(_, cmd string) (string, error, bool) {
		m := apiCallRe.FindStringSubmatch(cmd)
		if m == nil || !strings.Contains(m[2], "/v1/var/"+path) {
			return "", nil, false
		}
		if m[1] == "PUT" {
			t.Error("the status was written")
		}
		asked = true
		return "< HTTP/1.1 500 Internal Server Error\nrpc error: No cluster leader", errors.New("exit status 1"), true
	}
	if res := c.restore(nil); res.err == nil || !strings.Contains(res.err.Error(), "No cluster leader") || !asked || c.statuses["ops/"+path] != before {
		t.Errorf("%v, asked %t", res.err, asked)
	}
}

// The shares of the new server are made by people. The restore waits for them, and says what to
// do.
func TestRestore_SealShares(t *testing.T) {
	c := newLostCluster(t, strings.Replace(restorePlan, "backup:\n", "keyring: {seal: shares}\nbackup:\n", 1))
	asked := 0
	c.seal = func() string {
		asked++
		switch {
		case asked < 3:
			return `{"Servers":[{"Sealed":true}]}`
		case asked < 5:
			return `{"Config":{"Rewrap":{"ID":"x"}},"Servers":[{"Sealed":false,"Initialized":true}]}`
		case asked < 7:
			return `{"Servers":[{"Sealed":true,"Initialized":true}]}`
		}
		return `{"Servers":[{"Initialized":true}]}`
	}
	res := c.restore(nil)
	if res.err != nil {
		t.Fatal(res.err)
	}
	for _, line := range []string{"norca operator keyring rewrap -to shares -address=https://10.0.0.1:4646 -region=eu -ca-cert=",
		"norca operator unseal -address=https://10.0.0.1:4646 -region=eu -ca-cert="} {
		if strings.Count(res.out, line) != 1 {
			t.Errorf("%q comes %d times:\n%s", line, strings.Count(res.out, line), res.out)
		}
	}
	c.complete()

	// The other servers are sealed after their start too. The next one waits for them.
	c = newLostCluster(t, strings.Replace(restorePlan, "backup:\n", "keyring: {seal: shares}\nbackup:\n", 1))
	sealed := map[string]int{"10.0.0.2": 3, "10.0.0.3": 3}
	c.more = func(host, cmd string) (string, error, bool) {
		if sealed[host] == 0 || !strings.Contains(cmd, sealPath) {
			return "", nil, false
		}
		sealed[host]--
		return answer200 + `{"Servers":[{"Sealed":true,"Initialized":true}]}`, nil, true
	}
	if res := c.restore(nil); res.err != nil || sealed["10.0.0.2"]+sealed["10.0.0.3"] != 0 || strings.Count(res.out, "is sealed. Waiting") != 2 {
		t.Errorf("%v, %v\n%s", res.err, sealed, res.out)
	}

	// The first server restarts in a second run, and is sealed again.
	c = newLostCluster(t, strings.Replace(restorePlan, "backup:\n", "keyring: {seal: shares}\nbackup:\n", 1))
	c.failCall = func(args []string) error {
		if !slices.Contains(args, "-copy-to") {
			return errors.New("the connection is lost")
		}
		return nil
	}
	if res := c.restore(nil); res.err == nil {
		t.Fatal("the run did not fail")
	}
	looks := 0
	c.failCall = nil
	c.seal = func() string {
		looks++
		return fmt.Sprintf(`{"Servers":[{"Sealed":%t,"Initialized":true}]}`, looks < 3)
	}
	if res := c.restore(nil); res.err != nil || !strings.Contains(res.out, "It is sealed.") {
		t.Errorf("the second run: %v\n%s", res.err, res.out)
	}
}

// Two regions share a directory. The restore of one leaves the state and the apply of the other
// alone.
func TestRestore_SecondRegion(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	c.breakAt = 5
	if res := c.restore(nil); res.err == nil {
		t.Fatal("the run did not break")
	}
	c.plan.Metadata.Region = "us"
	if err := c.restoreRunner().refuseRestoreOf(t); err != nil {
		t.Errorf("the other region: %v", err)
	}
	if st := c.unfinished(); st != nil {
		t.Errorf("the other region has %+v", st)
	}
	c.plan.Metadata.Region = "eu"
	c.breakAt = 0
	if res := c.restore(nil); res.err != nil {
		t.Fatal(res.err)
	}
	c.complete()
}

// refuseRestoreOf is what an apply of the plan asks first.
func (r *Runner) refuseRestoreOf(t *testing.T) error {
	t.Helper()
	store, err := state.Open(r.plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.store = store
	return r.refuseInRestore()
}

// Rebuilt servers have new host keys. All of them are listed, and each needs its flag.
func TestRestore_NewHostKeys(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	r := c.restoreRunner()
	otherType := false
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
		if n.Host == "10.0.0.3" || slices.Contains(r.acceptHostKeys, n.Hostname) {
			return c.connection(n.Host)
		}
		if otherType && n.Host == "10.0.0.2" {
			return nil, errors.New("ssh: handshake failed: ssh: no common algorithm for host key; we offered: [ssh-ed25519], peer offered: [ssh-rsa]")
		}
		return nil, fmt.Errorf("ssh: handshake failed: %w", &connector.ChangedHostKeyError{Host: n.Host, Fingerprint: "SHA256:" + n.Hostname})
	}
	run := func(accept ...string) (out string, err error) {
		o := c.options()
		o.AcceptNewHostKey = accept
		out = captureStdout(t, func() { err = r.Restore(t.Context(), o, func([]string, string) bool { return false }) })
		return out, err
	}
	_, err := run("s1")
	if err == nil || !strings.Contains(err.Error(), "\n - s2 shows the key SHA256:s2\n - c1 shows the key SHA256:c1\n") || strings.Contains(err.Error(), "s1 shows") {
		t.Errorf("the servers: %v", err)
	}
	otherType = true
	if _, err = run("s1"); err == nil || !strings.Contains(err.Error(), "\n - s2 has no key of the recorded type any more\n") {
		t.Errorf("a key of another type: %v", err)
	}
	out, err := run("s1", "s2")
	if !errors.Is(err, errNotWanted) || !strings.Contains(out, "[WARN] The client c1 shows the key SHA256:c1") {
		t.Errorf("a client only: %v\n%s", err, out)
	}
}

// The SSH server of the first server forbids the way to the API. That is found before a server
// starts, and not when the state of the backup should go there.
func TestRestore_NoForwarding(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	r := c.restoreRunner()
	r.tools.forward = func(context.Context, connector.Connector, string) (string, func(), error) {
		return "", nil, fmt.Errorf("the port: %w", connector.ErrNoForwarding)
	}
	var err error
	captureStdout(t, func() { err = r.Restore(t.Context(), c.options(), nil) })
	if !errors.Is(err, connector.ErrNoForwarding) || !strings.Contains(err.Error(), "s1 through its SSH server") || c.changes != 0 {
		t.Errorf("%v, %q", err, c.events)
	}
}

func TestRestore_From(t *testing.T) {
	for _, tt := range []struct {
		dest             config.BackupDestinationConfig
		from, id, result string
	}{
		{config.BackupDestinationConfig{Type: "s3", Bucket: "b"}, "", "latest", "s3://b/norca/eu/"},
		{config.BackupDestinationConfig{Type: "s3", Bucket: "b", Prefix: "/x/${region}/"}, "", restoredID, "s3://b/x/eu/2026/12/24/" + restoredID},
		{config.BackupDestinationConfig{Type: "s3", Bucket: "b", Prefix: "/"}, "", "latest", "s3://b/"},
		{config.BackupDestinationConfig{Type: "directory", Path: "/srv/my backups"}, "", "latest", "file:///srv/my%20backups/norca/eu/"},
		{config.BackupDestinationConfig{}, "file:///C:/copy/eu/", restoredID, "file:///C:/copy/eu/2026/12/24/" + restoredID},
		{config.BackupDestinationConfig{}, "s3://c/2026/12/24/" + restoredID + "/", "", "s3://c/2026/12/24/" + restoredID},
		{config.BackupDestinationConfig{}, "s3://c/2026/12/24/" + restoredID, restoredID, "s3://c/2026/12/24/" + restoredID},
	} {
		plan := &config.DeploymentPlan{Metadata: config.MetadataConfig{Region: "eu"}, Backup: &config.BackupConfig{Destination: tt.dest}}
		s := &restoreRun{r: &Runner{plan: plan}, o: RestoreOptions{From: tt.from, Backup: tt.id}}
		if u, err := s.from(); err != nil || u.String() != tt.result {
			t.Errorf("%+v: %v, %v", tt, u, err)
		}
	}
	for dir, want := range map[string]string{`C:/x y`: "file:///C:/x%20y", "//host/share/x": "file://host/share/x", "/srv": "file:///srv"} {
		if got := fileURL(dir).String(); got != want {
			t.Errorf("%s: %s, want %s", dir, got, want)
		}
	}
}

// Nothing in the state directory of a restore is a secret.
func TestRestore_StateHasNoSecret(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	c.breakAt = 5
	c.restore(nil)
	data, err := os.ReadFile(c.store().RestorePath("eu"))
	if err != nil || strings.Contains(string(data), restoreToken) {
		t.Fatalf("%v: %s", err, data)
	}
	var st state.Restore
	if err := json.Unmarshal(data, &st); err != nil || st.ID == "" || st.First != "s1" || st.Backup != restoredID || time.Since(st.StartedAt) > time.Hour {
		t.Errorf("%+v, %v", st, err)
	}
	conn := c.hosts["10.0.0.1"]
	note, err := firewall.ReadClosed(conn, false)
	if err != nil || note == nil || note.ID != st.ID || !note.Since.Equal(st.StartedAt) {
		t.Errorf("the first server knows %+v, %v", note, err)
	}
	for _, call := range c.calls {
		if strings.Contains(call, restoreToken) || strings.Contains(call, "AGE-SECRET") {
			t.Errorf("a secret in the arguments: %s", call)
		}
	}
}

func otherCA(t *testing.T) []byte {
	t.Helper()
	ca, err := pki.NewCA("the old cluster", 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ca.CertPEM
}

// A plan in the directory of a restore that is not over says that an apply is refused, and does
// not take the restore for that of somebody else.
func TestRestore_PlanSaysIt(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	c.breakAt = 5
	c.restore(nil)
	r := c.restoreRunner()
	r.Out = io.Discard
	_, err := r.previewNodes(t.Context())
	refusals := fmt.Sprint(r.Notes().Refusals)
	if err != nil || !strings.Contains(refusals, "step 7 of 12 did not end") || strings.Contains(refusals, "nothing here says that it is over") {
		t.Errorf("%v, %s", err, refusals)
	}
}

// What the norca program gets from the plan and the flags.
func TestRestore_Calls(t *testing.T) {
	key := "-----BEGIN PUBLIC KEY-----\nx\n-----END PUBLIC KEY-----"
	c := newLostCluster(t, restorePlan)
	c.plan.Backup.Destination.ForcePathStyle = true
	r := c.restoreRunner()
	r.store = c.store()
	r.backupSigning.trustedKeys = []string{key}
	s := &restoreRun{r: r, token: restoreToken, tool: "norca", o: RestoreOptions{Backup: restoredID, AgeIdentity: "id"}}
	s.o.S3.Region, s.o.S3.CredentialsFile, s.o.S3.Profile, s.o.S3.CAFile = "r1", "creds", "p", "ca"
	if err := s.fetch(t.Context()); err == nil || !strings.Contains(err.Error(), "does not say which") {
		t.Errorf("a backup without its signer: %v", err)
	}
	c.facts = strings.Replace(c.facts, `"Size"`, `"SignedBy": "abc", "Size"`, 1)
	if err := s.fetch(t.Context()); err != nil {
		t.Fatal(err)
	}
	keys := s.copyFile(trustedFile)
	want := " -from s3://backups/norca/eu/2026/12/24/" + restoredID + " -trusted-keys " + keys + " -copy-to " + s.copyFile(copyDir) +
		" -json -endpoint https://s3.example.com -force-path-style -s3-region r1 -credentials-file creds -profile p -ca-file ca"
	if got := c.calls[len(c.calls)-1]; !strings.HasSuffix(got, want) {
		t.Errorf("the call %s\nwant ... %s", got, want)
	}
	if data, err := os.ReadFile(keys); string(data) != key+"\n" || err != nil {
		t.Errorf("the trusted keys: %q, %v", data, err)
	}

	c.plan.Security.TLSEnabled = false
	if a := s.access("127.0.0.1:1"); a.Addr != "http://127.0.0.1:1" || a.CACert != "" || a.ServerName != "" || a.Token != restoreToken {
		t.Errorf("without TLS: %+v", a)
	}
	c.plan.Security.TLSEnabled, c.plan.Security.VerifyHTTPSClient = true, true
	if a := s.access("127.0.0.1:1"); a.ClientCert == "" || a.ClientKey == "" {
		t.Errorf("with client certificates: %+v", a)
	}
}

// The plan takes the norca program from a package or a file. So its version says nothing, and the
// restore compares the two programs.
func TestRestore_OtherProgram(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	c.more = func(_, cmd string) (string, error, bool) {
		return "Norca v0.1.9\n", nil, strings.Contains(cmd, "'version'")
	}
	r := c.restoreRunner()
	s := &restoreRun{r: r, tool: "norca"}
	s.first = r.target(&c.plan.Inventory.Masters[0], true)
	if err := r.openTarget(s.first); err != nil {
		t.Fatal(err)
	}
	for source, want := range map[string]bool{config.ReleaseHostPackage: true, config.ReleaseLocalPath: true, "": false} {
		c.plan.Release.Source = source
		if err := s.sameProgram(t.Context()); (err != nil) != want || want && !strings.Contains(err.Error(), `is 0.2.0, and the one of the server s1 is "0.1.9"`) &&
			!strings.Contains(err.Error(), `is "v0.1.9"`) {
			t.Errorf("%q: %v", source, err)
		}
	}
}

// rotatingPlan is a region with everything that lives in certs/: the cluster CA, the libvirt CA, a
// link root and a node CA.
const rotatingPlan = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
security:
  tls_enabled: true
  gossip_encryption_key: AUTO_GENERATE
  verify_https_client: true
  pki: {generate_worker_pool_cert: true}
libvirt: {migration: {enabled: true}}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1}
    - {host: 10.0.0.2, hostname: s2}
    - {host: 10.0.0.3, hostname: s3}
  clients:
    - {host: 10.0.0.4, hostname: c1}
`

// lostInRotation is a region that lost its servers at a step of a rotation. Its client lives and
// has the files of that step. With ownCA the plan names the files of its CA.
func lostInRotation(t *testing.T, step caStep, cancel, ownCA bool) (*lostCluster, *caCluster) {
	t.Helper()
	ca, o := caClusterOf(t, loadPlan(t, rotatingPlan)), RotateCAOptions{}
	if ownCA {
		o, _ = ca.ownCA()
		ca.plan.Security.PKI.GenerateWorkerPoolCert = true
	}
	ca.applied()
	if _, err := IssueNodeCA(ca.plan, NodeCAOptions{}); err != nil {
		t.Fatal(err)
	}
	certs := filepath.Join(ca.plan.BaseDir(), "certs")
	if _, err := createLinkRoot(filepath.Join(certs, config.LinkRootCertFile), filepath.Join(certs, config.LinkRootKeyFile), nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := IssueIntermediate(ca.plan, IntermediateOptions{Name: "mesh", Years: 1}); err != nil {
		t.Fatal(err)
	}
	ca.rotate(o)
	ca.to(step)
	if cancel {
		ca.cancel()
	}
	c := newLostCluster(t, restorePlan)
	ca.plan.Security.RegionLinks = &config.RegionLinksConfig{CA: config.LinkCAAutoGenerate, CADir: "certs"}
	ca.plan.Backup, ca.plan.Security.ACL, ca.plan.Upgrade.HealthTimeout = c.plan.Backup, c.plan.Security.ACL, 1
	c.plan = ca.plan
	if err := os.WriteFile(filepath.Join(c.plan.BaseDir(), "token.txt"), []byte(restoreToken), 0o600); err != nil {
		t.Fatal(err)
	}
	maps.Copy(c.hosts["10.0.0.4"].files, filesOf(ca.hosts["10.0.0.4"]))
	return c, ca
}

// filesBelow are the files of a directory, by their paths.
func filesBelow(t *testing.T, dir string) map[string]string {
	t.Helper()
	res := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		res[path] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// moveNamed moves the files that an error names on lines of their own into another directory.
func moveNamed(t *testing.T, err error, files map[string]string) (aside string, moved map[string]string) {
	t.Helper()
	aside, moved = t.TempDir(), map[string]string{}
	for line := range strings.Lines(err.Error()) {
		if path := strings.TrimSpace(line); files[path] != "" {
			moved[filepath.Base(path)] = files[path]
			if err := os.Rename(path, filepath.Join(aside, filepath.Base(path))); err != nil {
				t.Fatal(err)
			}
		}
	}
	return aside, moved
}

// A restore does not go on in a rotation. Its error names the files to move, and with these alone
// out of the way the region comes back: the client gets the new CA, and what else is in certs/
// stays as it is.
func TestRestore_InRotation(t *testing.T) {
	for _, tt := range []struct {
		step   caStep
		cancel bool
	}{{caTrust, false}, {caTrust, true}, {caIssue, false}} {
		t.Run(fmt.Sprintf("%s, given up %v", tt.step, tt.cancel), func(t *testing.T) {
			c, _ := lostInRotation(t, tt.step, tt.cancel, false)
			certs := filepath.Join(c.plan.BaseDir(), "certs")
			before := filesBelow(t, certs)
			res := c.restore(nil)
			if res.err == nil || !strings.Contains(res.err.Error(), "a rotation of the cluster CA is at the step") || strings.Contains(res.err.Error(), "--cancel") ||
				!strings.Contains(res.err.Error(), "do not delete them") || len(c.events) > 0 {
				t.Fatalf("%v, events %q", res.err, c.events)
			}
			if !maps.Equal(before, filesBelow(t, certs)) {
				t.Error("the restore changed certs/")
			}

			aside, moved := moveNamed(t, res.err, before)
			for _, name := range []string{"norca-ca.pem", "norca-ca-key.pem", "ca-rotation.json", "cli.pem", "cli-key.pem", "client-pool.pem", "client-pool-key.pem",
				"node-ca-eu.pem", "node-ca-eu-key.pem", "node-ca-eu-chain.pem", "mesh-ca.pem", "mesh-ca-key.pem", "mesh-ca-chain.pem"} {
				if moved[name] == "" {
					t.Errorf("the error does not name %s: %v", name, res.err)
				}
			}
			stay := filesBelow(t, certs)
			for _, name := range []string{"libvirt-ca-eu.pem", "libvirt-ca-eu-key.pem", config.LinkRootCertFile, config.LinkRootKeyFile} {
				if stay[filepath.Join(certs, name)] == "" {
					t.Errorf("%s has to stay", name)
				}
			}

			res = c.restore(nil)
			if res.err != nil || !strings.Contains(res.out, "trust another CA than the one of this directory") {
				t.Fatalf("%v\n%s", res.err, res.out)
			}
			c.complete()
			if len(c.leftClients(res.out)) > 0 {
				t.Errorf("the client did not come back:\n%s", res.out)
			}
			after := filesBelow(t, certs)
			for path, text := range stay {
				if after[path] != text {
					t.Errorf("%s is another file after the restore", filepath.Base(path))
				}
			}
			ca, _ := c.hosts["10.0.0.4"].file(nodeCAFile)
			if string(ca) != after[filepath.Join(certs, "norca-ca.pem")] || strings.Contains(before[filepath.Join(certs, "norca-ca.pem")], string(ca)) {
				t.Error("the client has not the new CA")
			}
			for name, text := range moved {
				if got, err := os.ReadFile(filepath.Join(aside, name)); err != nil || string(got) != text {
					t.Errorf("%s was not kept: %v", name, err)
				}
			}
			c.plan.Security.RegionLinks = nil // no server of the test answers for links
			if err := c.applyNow(); err != nil {
				t.Errorf("the next apply: %v", err)
			}
		})
	}
}

// A CA that the plan names is the user's. Nothing goes into certs/ then.
func TestRestore_OldCAWithOwnCA(t *testing.T) {
	r := &Runner{plan: loadPlan(t, restorePlan)}
	r.plan.Security.PKI = &config.PKIConfig{CACertPath: "own/ca.pem", CAKeyPath: "own/key.pem"}
	s := &restoreRun{r: r, oldCAs: pemCertificates(otherCA(t))}
	if err := s.retireOldCAs(); err != nil || !noLocalFile(filepath.Join(r.plan.BaseDir(), "certs")) {
		t.Errorf("%v, or certs/ is there", err)
	}
}

// A person moved the certificate of the old CA away and forgot its key, which is nowhere else.
func TestRestore_KeepsAnOldKey(t *testing.T) {
	c, _ := lostInRotation(t, caIssue, false, false)
	certs := filepath.Join(c.plan.BaseDir(), "certs")
	aside, moved := moveNamed(t, c.restore(nil).err, filesBelow(t, certs))
	const name = "norca-ca-key.pem"
	if err := os.Rename(filepath.Join(aside, name), filepath.Join(certs, name)); err != nil {
		t.Fatal(err)
	}
	res := c.restore(nil)
	if res.err != nil {
		t.Fatal(res.err)
	}
	c.complete()
	var kept string
	for path, text := range filesBelow(t, certs) {
		if text == moved[name] {
			kept = path
		}
	}
	if !strings.HasPrefix(filepath.Base(kept), name+".before-") || !strings.Contains(res.out, "It is kept in "+kept) {
		t.Errorf("the old key is in %q\n%s", kept, res.out)
	}
}

// The first name can be taken, by a run in the same second.
func TestSetAside_WritesOverNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key.pem")
	names := map[string]bool{}
	for i := range 20 {
		if err := os.WriteFile(path, []byte(strconv.Itoa(i)), 0o600); err != nil {
			t.Fatal(err)
		}
		aside, err := setAside(path)
		if err != nil {
			t.Fatal(err)
		}
		names[aside] = true
	}
	if len(names) != 20 || len(filesBelow(t, filepath.Dir(path))) != 20 {
		t.Errorf("names %v", names)
	}
}

// The key of the CA is lost and its certificate is not. A rotation cannot help a restore.
func TestRestore_CAWithoutKey(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	ca, err := pki.NewCA("the old cluster", 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	cert, _, _ := caPaths(c.plan)
	if err := errors.Join(os.MkdirAll(filepath.Dir(cert), 0o700), os.WriteFile(cert, ca.CertPEM, 0o600)); err != nil {
		t.Fatal(err)
	}
	res := c.restore(nil)
	if res.err == nil || strings.Contains(res.err.Error(), "--lost-key") || strings.Contains(res.err.Error(), "apply again") ||
		!strings.Contains(res.err.Error(), "move "+cert+" into another directory too, and run the restore again") {
		t.Fatalf("%v", res.err)
	}
	if err := os.Rename(cert, filepath.Join(t.TempDir(), "old.pem")); err != nil {
		t.Fatal(err)
	}
	if res := c.restore(nil); res.err != nil {
		t.Fatal(res.err)
	}
	c.complete()

	// The files that a plan names are the user's. No restore makes others.
	r := &Runner{plan: c.plan, restoring: true}
	r.plan.Security.PKI = &config.PKIConfig{CACertPath: "own/ca.pem", CAKeyPath: "own/key.pem"}
	if got := r.keyHint(); !strings.Contains(got, "name another CA in security.pki") || strings.Contains(got, "--lost-key") {
		t.Errorf("a CA of the plan: %q", got)
	}
}

// leftClients are the lines of the report about clients that are not back.
func (c *lostCluster) leftClients(out string) []string {
	var res []string
	for line := range strings.Lines(out) {
		if strings.Contains(line, "Clients that ") {
			res = append(res, line)
		}
	}
	return res
}
