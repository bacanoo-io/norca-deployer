// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// fakeMachine is a client in the node list of a cluster.
type fakeMachine struct {
	ID, Name, Address, Status string
	ModifyIndex               uint64
	meta                      map[string]string
	// record is its join record, nil without one, and changed is when the servers wrote it.
	record  map[string]string
	changed time.Time
}

// fakeMachines is the part of the API of a cluster that knows its nodes and the Variables of node
// scaling.
type fakeMachines struct {
	mu   sync.Mutex
	list []*fakeMachine
	// now is the clock of the servers.
	now time.Time
	// bootstrap are the items of the Variable, nil before the first write.
	bootstrap map[string]string
	// fails has the requests, by a part of their path, that the servers answer with an error.
	fails string
	calls []string
	// groups are the node groups, and releases the answer about those that own them. When
	// somebody else changes a group, changes counts it down, and each write is too late.
	groups   map[string]nodeGroup
	releases string
	changes  int
}

func newFakeMachines() *fakeMachines {
	return &fakeMachines{now: time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)}
}

var metaRe = regexp.MustCompile(`^Meta\["([^"]+)"\] (is not empty|== "([^"]*)"|matches "([^"]*)")$`)

// fits says whether a filter of the node list takes a machine.
func (m *fakeMachine) fits(filter string) bool {
	for part := range strings.SplitSeq(filter, " and ") {
		p := metaRe.FindStringSubmatch(part)
		if p == nil {
			panic("a filter that the fake does not know: " + part)
		}
		value := m.meta[p[1]]
		switch {
		case p[2] == "is not empty" && value != "",
			strings.HasPrefix(p[2], "==") && value == p[3],
			strings.HasPrefix(p[2], "matches") && regexp.MustCompile(p[4]).MatchString(value):
		default:
			return false
		}
	}
	return true
}

func (f *fakeMachines) answer(cmd string, body func() []byte) (string, error, bool) {
	call := apiCallRe.FindStringSubmatch(cmd)
	if call == nil {
		return "", nil, false
	}
	path, query, _ := strings.Cut(call[2], "?")
	q, err := url.ParseQuery(query)
	if err != nil {
		return "", err, true
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(v any) (string, error, bool) {
		data, err := json.Marshal(v)
		return answer200 + "< Date: " + f.now.UTC().Format(http.TimeFormat) + "\n" + string(data), err, true
	}
	isVar := strings.HasPrefix(path, "/v1/var")
	group, isGroup := strings.CutPrefix(path, "/v1/object/norca.io/NodeGroup/")
	isList := path == "/v1/objects/norca.io/NodeGroup"
	if path != nodesPath && path != "/v1/releases" && !isVar && !isGroup && !isList {
		return "", nil, false
	}
	f.calls = append(f.calls, call[1]+" "+call[2])
	if f.fails != "" && strings.Contains(call[2], f.fails) {
		return "< HTTP/1.1 500 Internal Server Error\nbroken", errors.New("exit status 1"), true
	}
	switch {
	case path == "/v1/releases":
		return answer200 + cmp.Or(f.releases, "[]"), nil, true
	case isList:
		return reply(slices.Collect(maps.Values(f.groups)))
	case isGroup && f.groups[group] == nil:
		return "< HTTP/1.1 404 Not Found\nno object", errors.New("exit status 1"), true
	case isGroup && call[1] == "GET":
		return reply(f.groups[group])
	case isGroup:
		index := wholeNumber(f.groups[group]["ModifyIndex"])
		if f.changes > 0 {
			f.changes--
			index++
			f.groups[group]["ModifyIndex"] = json.Number(strconv.FormatInt(index, 10))
		}
		if q.Get("cas") != strconv.FormatInt(index, 10) {
			return "< HTTP/1.1 409 Conflict\ncas conflict", errors.New("exit status 1"), true
		}
		var g nodeGroup
		if err := json.Unmarshal(body(), &g); err != nil {
			return "", err, true
		}
		g["ModifyIndex"] = json.Number(strconv.FormatInt(index+1, 10))
		f.groups[group] = g
		return reply(g)
	case path == nodesPath:
		list := []*fakeMachine{}
		for _, m := range f.list {
			if m.ID >= q.Get("next_token") && (q.Get("filter") == "" || m.fits(q.Get("filter"))) {
				list = append(list, m)
			}
		}
		slices.SortFunc(list, func(a, b *fakeMachine) int { return cmp.Compare(a.ID, b.ID) })
		if n, _ := strconv.Atoi(q.Get("per_page")); n > 0 && len(list) > n {
			list = list[:n]
		}
		return reply(list)
	case path == varsPath:
		list := []variableStub{}
		for _, m := range f.list {
			if m.record != nil {
				list = append(list, variableStub{q.Get("prefix") + m.Name, m.changed.UnixNano()})
			}
		}
		return reply(list)
	case call[1] == "PUT":
		if strings.Contains(path, "/bootstrap/") {
			var v struct{ Items map[string]string }
			if err := json.Unmarshal(body(), &v); err != nil {
				return "", err, true
			}
			f.bootstrap = v.Items
		}
		return reply(map[string]any{"ModifyTime": f.now.UnixNano()})
	}
	for _, m := range f.list {
		if m.record != nil && strings.HasSuffix(path, "/join/eu/"+m.Name) {
			return reply(map[string]any{"Path": path, "Items": m.record})
		}
	}
	return "< HTTP/1.1 404 Not Found\nno Variable", errors.New("exit status 1"), true
}

func (f *fakeMachines) count(part string) int {
	n := 0
	for _, call := range f.calls {
		if strings.Contains(call, part) {
			n++
		}
	}
	return n
}

func (f *fakeMachines) conn() *connector.FakeConnector {
	c := connector.NewFakeConnector()
	c.Handler = func(cmd string) (string, error, bool) {
		if out, err, ok := f.answer(cmd, func() []byte { return c.Files[callFile(cmd, "body")] }); ok {
			return out, err, ok
		}
		return "", nil, true
	}
	return c
}

func joinedByHand(name string) *fakeMachine {
	return &fakeMachine{ID: "id-" + name, Name: name, Address: "10.9.0.1", Status: "ready"}
}

// scaledAt is a machine that node scaling made at a time.
func scaledAt(name string, created time.Time) *fakeMachine {
	m := joinedByHand(name)
	m.meta = map[string]string{"norca.node_group": "web", "norca.created_at": created.Format(time.RFC3339),
		"norca.cert_expires": created.Add(60 * day).Format(time.RFC3339)}
	return m
}

// joinedAt is one whose certificate norca-join renews.
func joinedAt(name string, joined, renewed, changed time.Time) *fakeMachine {
	m := scaledAt(name, joined)
	delete(m.meta, "norca.cert_expires")
	m.meta["norca.identity"] = "join"
	m.record, m.changed = map[string]string{"joined": joined.Format(time.RFC3339)}, changed
	if !renewed.IsZero() {
		m.record["renewed"] = renewed.Format(time.RFC3339)
	}
	return m
}

func isDown(m *fakeMachine) *fakeMachine {
	m.Status = "down"
	return m
}

// lookRun is a runner at a step whose Variable the servers got at since, with a cluster of
// machines, and its nodes.
func lookRun(t *testing.T, step caStep, since time.Time, machines ...*fakeMachine) (*Runner, []*target, *fakeMachines, *rotationCase) {
	t.Helper()
	c := newRotationCase(t, nil, false).at(t, step)
	install(t, c.plan, nil, "eu", "s1")
	f := newFakeMachines()
	f.list = machines
	ts := c.nodes()
	ts[0].conn = f.conn()
	r := c.loaded(t)
	r.Out = &strings.Builder{}
	installed, err := state.New(c.plan, nil).LoadInstalled("eu")
	if err != nil {
		t.Fatal(err)
	}
	r.installed, r.caJoined = installed, true
	if !since.IsZero() {
		r.caProgress.NodeScaling, r.caProgress.VariableStep, r.caProgress.VariableAt = true, step, since
	}
	return r, ts, f, c
}

// A machine followed a step when it got its CAs after the Variable of the step was there. One of
// which nobody can tell it needs a person.
func TestFollowers(t *testing.T) {
	since := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	before, after := since.Add(-day), since.Add(time.Hour)
	never := time.Time{}
	noCreated := scaledAt("x", after)
	delete(noCreated.meta, "norca.created_at")
	noRecord := joinedAt("x", after, never, after)
	noRecord.record = nil
	noTime := joinedAt("x", after, never, after)
	delete(noTime.record, "joined")
	for name, tt := range map[string]struct {
		machine *fakeMachine
		since   time.Time
		want    follower
	}{
		"scaled before":                    {scaledAt("x", before), since, follower{Kind: kindScaled, Earliest: since.Add(60 * day)}},
		"scaled after":                     {scaledAt("x", after), since, follower{Kind: kindScaled, Follows: true, Earliest: since.Add(60 * day)}},
		"scaled so close that clocks tell": {scaledAt("x", since.Add(time.Minute)), since, follower{Kind: kindScaled, Earliest: since.Add(60 * day)}},
		"scaled a second later":            {scaledAt("x", since.Add(time.Minute+time.Second)), since, follower{Kind: kindScaled, Follows: true, Earliest: since.Add(60 * day)}},
		"scaled before, down":              {isDown(scaledAt("x", before)), since, follower{Kind: kindScaled, Down: true, Earliest: since.Add(60 * day)}},
		"scaled after, down":               {isDown(scaledAt("x", after)), since, follower{Kind: kindScaled, Down: true, Follows: true, Earliest: since.Add(60 * day)}},
		"scaled without its time":          {noCreated, since, follower{Kind: kindOther}},
		"joined before":                    {joinedAt("x", before, never, before), since, follower{Kind: kindJoin, Earliest: before.Add(112 * time.Hour)}},
		"joined after":                     {joinedAt("x", after, never, after), since, follower{Kind: kindJoin, Follows: true}},
		"renewed after":                    {joinedAt("x", before, after, after), since, follower{Kind: kindJoin, Follows: true}},
		"renewed before":                   {joinedAt("x", before.Add(-day), before, before), since, follower{Kind: kindJoin, Earliest: before.Add(112 * time.Hour)}},
		"another address after":            {joinedAt("x", before.Add(-day), before, after), since, follower{Kind: kindJoin, Earliest: before.Add(112 * time.Hour)}},
		"renewed so close":                 {joinedAt("x", before, since.Add(time.Minute), after), since, follower{Kind: kindJoin, Earliest: since.Add(time.Minute + 112*time.Hour)}},
		"no join record":                   {noRecord, since, follower{Kind: kindOther}},
		"a join record without a time":     {noTime, since, follower{Kind: kindOther}},
		"joined by hand":                   {joinedByHand("x"), since, follower{Kind: kindOther}},
		"joined by hand, down":             {isDown(joinedByHand("x")), since, follower{Kind: kindOther, Down: true}},
		"scaled, but no Variable":          {scaledAt("x", after), never, follower{Kind: kindOther}},
		"joined, but no Variable":          {joinedAt("x", after, never, after), never, follower{Kind: kindOther}},
	} {
		t.Run(name, func(t *testing.T) {
			r, ts, _, _ := lookRun(t, caTrust, tt.since, tt.machine)
			got, err := r.followers(t.Context(), ts, "", tt.since)
			tt.want.ID, tt.want.Name = "id-x", "x"
			if err != nil || len(got) != 1 || got[0] != tt.want {
				t.Errorf("got %+v, %v\nwant %+v", got, err, tt.want)
			}
		})
	}
}

// The operator never replaces a protected machine, and none of a group with enforce = false.
func TestFollowers_Staying(t *testing.T) {
	since := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	machine := func(name, group, protect string, created time.Time) *fakeMachine {
		m := scaledAt(name, created)
		m.meta["norca.node_group"], m.meta["norca.scale.protect"] = group, protect
		return m
	}
	old := since.Add(-day)
	r, ts, f, _ := lookRun(t, caTrust, since, machine("a", "web", "", old), machine("b", "web", "true", old), machine("c", "web", "false", old),
		machine("d", "db", "", old), machine("e", "db", "true", since.Add(time.Hour)))
	f.groups = map[string]nodeGroup{"web": groupOf(t, `{"enforce": true}`), "db": groupOf(t, `{"enforce": false}`)}
	for name, g := range f.groups {
		g["Name"] = name
	}
	got, err := r.followers(t.Context(), ts, "", since)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range got {
		if m.Protected != (m.Name == "b") || m.Unenforced != (m.Name == "d") {
			t.Errorf("got %+v", m)
		}
	}

	// --replace-machines does not raise a group for a protected machine alone.
	out := &strings.Builder{}
	f.list, r.ReplaceMachines, r.Out = f.list[1:2], true, out
	if err := errors.Join(r.lookAtMachines(t.Context(), ts), r.replaceMachines(t.Context(), ts)); err != nil {
		t.Fatal(err)
	}
	if contains(t, out.String(), "nobody replaces a protected machine", "b"); f.groups["web"].generation() != 0 {
		t.Error("the group was raised")
	}
}

// The nodes of the plan and those that an apply installed are no machines outside the plan. A node
// without a hostname is found by its address, else by the name of its machine. An older entry of a
// machine that was installed again does not count.
func TestFollowers_NodesOfThePlan(t *testing.T) {
	entry := func(name, address, status string, index uint64) *fakeMachine {
		return &fakeMachine{ID: fmt.Sprintf("%s-%s-%d", name, status, index), Name: name, Address: address, Status: status, ModifyIndex: index}
	}
	r, ts, _, _ := lookRun(t, caTrust, time.Time{},
		entry("s1", "10.0.0.1", "ready", 1), entry("s1", "10.0.0.1", "down", 9),
		entry("vm-7", "10.0.7.7", "ready", 1), entry("vm-8", "10.0.8.8", "ready", 1), entry("machine-9", "10.0.9.9", "ready", 1),
		entry("installed", "10.0.6.6", "ready", 1),
		entry("again", "10.9.9.9", "down", 1), entry("again", "10.9.9.9", "ready", 2), entry("again", "10.9.9.9", "down", 3))
	named := connector.NewFakeConnector()
	named.Handler = func(string) (string, error, bool) { return "norca-name machine-9\nnorca-time 1\n", nil, true }
	r.installed.Nodes["installed"] = &state.InstalledNode{Node: config.NodeConfig{Host: "ssh.example", Hostname: "installed"}}
	ts = append(ts[:1],
		&target{node: &config.NodeConfig{Host: "10.0.7.7"}},
		&target{node: &config.NodeConfig{Host: "ssh2.example", ClusterAddress: "10.0.8.8"}},
		&target{node: &config.NodeConfig{Host: "ssh3.example"}, conn: named})
	got, err := r.followers(t.Context(), ts, "", time.Time{})
	if err != nil || len(got) != 1 || got[0].Name != "again" || got[0].Down {
		t.Errorf("got %+v, %v", got, err)
	}
}

// Two machines that run count, also when somebody gave them one name.
func TestFollowers_OneName(t *testing.T) {
	a, b, gone := joinedByHand("localhost"), joinedByHand("localhost"), isDown(joinedByHand("localhost"))
	a.ID, b.ID, gone.ID, b.ModifyIndex, gone.ModifyIndex = "id-a", "id-b", "id-c", 5, 9
	r, ts, _, _ := lookRun(t, caTrust, time.Time{}, a, b, gone)
	got, err := r.followers(t.Context(), ts, "", time.Time{})
	if err != nil || len(got) != 2 || got[0].ID != "id-a" || got[1].ID != "id-b" {
		t.Errorf("got %+v, %v", got, err)
	}
	// Somebody confirmed the first one before the second one was there.
	r.caProgress.Confirmed = &caConfirmed{Step: caTrust, Machines: map[string]string{"id-a": "localhost"}}
	got, err = r.followers(t.Context(), ts, "", time.Time{})
	if err != nil || len(got) != 2 || !got[0].Follows || got[1].Follows {
		t.Errorf("got %+v, %v", got, err)
	}
}

// A region of 10,000 machines takes a few lists. The join records that changed are read once, some
// in each apply.
func TestFollowers_ManyMachines(t *testing.T) {
	since := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	was, wasPage := joinReads, nodesPerPage
	joinReads, nodesPerPage = 4, 20
	t.Cleanup(func() { joinReads, nodesPerPage = was, wasPage })
	var machines []*fakeMachine
	for i := range 30 {
		machines = append(machines, scaledAt(fmt.Sprintf("scaled-%02d", i), since.Add(-day)))
	}
	for i := range 10 {
		machines = append(machines, joinedAt(fmt.Sprintf("join-%02d", i), since.Add(-day), since.Add(time.Hour), since.Add(time.Hour)))
	}
	// Nobody has to read a record that did not change.
	machines = append(machines, joinedAt("old", since.Add(-day), time.Time{}, since.Add(-day)))
	r, ts, f, c := lookRun(t, caTrust, since, machines...)
	unread := func() int {
		n := 0
		for _, m := range r.caMachines.list {
			if m.Unread {
				n++
			}
		}
		return n
	}
	for i, tt := range []struct{ reads, left int }{{4, 6}, {4, 2}, {2, 0}, {0, 0}} {
		f.calls = nil
		if err := r.lookAtMachines(t.Context(), ts); err != nil || r.caMachines.err != nil {
			t.Fatal(err, r.caMachines.err)
		}
		if got := unread(); got != tt.left {
			t.Errorf("look %d: %d machines are not read, want %d", i, got, tt.left)
		}
		if lists, reads := f.count(nodesPath+"?"), f.count("/v1/var/"); lists != 8 || reads != tt.reads {
			t.Errorf("look %d: %d pages, %d records", i, lists, reads)
		}
		// Another run goes on with what the last one noted.
		reg, err := c.reader().readRegion(c.rot, "eu")
		if err != nil || len(reg.Renewed) != 10-tt.left {
			t.Fatalf("look %d: %+v, %v", i, reg, err)
		}
		r.caProgress = reg
	}

	// A run that only reads leaves the records and the disk alone.
	r.caProgress.Renewed, f.calls = nil, nil
	r.reading = &reading{}
	before := dirTree(t, c.plan.BaseDir())
	if err := r.lookAtMachines(t.Context(), ts); err != nil || unread() != 10 || f.count("/v1/var/") != 0 {
		t.Errorf("%v, %d not read, %q", err, unread(), f.calls)
	}
	sameTree(t, before, dirTree(t, c.plan.BaseDir()))
}

// Who cannot ask the cluster does not know the machines, and the step waits. An apply says why.
func TestLookAtMachines_Unknown(t *testing.T) {
	since := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	for name, tt := range map[string]struct {
		change func(*Runner, []*target, *fakeMachines)
		want   string
	}{
		"no server":  {func(_ *Runner, ts []*target, _ *fakeMachines) { ts[0].conn = nil }, "no server was reached"},
		"no list":    {func(_ *Runner, _ []*target, f *fakeMachines) { f.fails = "/v1/nodes?per_page" }, "broken"},
		"no filter":  {func(_ *Runner, _ []*target, f *fakeMachines) { f.fails = "created_at" }, "broken"},
		"no records": {func(_ *Runner, _ []*target, f *fakeMachines) { f.fails = "/v1/vars" }, "broken"},
		"no record":  {func(_ *Runner, _ []*target, f *fakeMachines) { f.fails = "/v1/var/" }, "broken"},
		"no token": {func(r *Runner, _ []*target, _ *fakeMachines) {
			r.plan.Security.ACL = &config.ACLConfig{Enabled: true, ManagementTokenOutput: "certs/token"}
		}, "management token"},
	} {
		t.Run(name, func(t *testing.T) {
			r, ts, f, c := lookRun(t, caTrust, since, joinedAt("j", since.Add(-day), since.Add(time.Hour), since.Add(time.Hour)))
			out := r.Out.(*strings.Builder)
			if err := r.lookAtMachines(t.Context(), ts); err != nil || r.caProgress.Followed != caTrust {
				t.Fatalf("%+v, %v", r.caProgress, err)
			}
			r.caProgress.Renewed = nil
			tt.change(r, ts, f)
			r.ConfirmCAStep = "trust"
			if err := errors.Join(r.lookAtMachines(t.Context(), ts), r.confirmMachines()); err != nil {
				t.Fatal(err)
			}
			r.sayMachines()
			contains(t, out.String(), "[WARN] The step after \"trust\"", tt.want, "--ca-rotation-confirm trust was not taken")
			reg, err := c.reader().readRegion(c.rot, "eu")
			if err != nil || reg.Followed != "" {
				t.Errorf("the file says %+v, %v", reg, err)
			}
		})
	}
}

// The second server is asked when the first one does not know.
func TestFollowers_NextServer(t *testing.T) {
	r, ts, _, _ := lookRun(t, caTrust, time.Time{}, joinedByHand("x"))
	bad := newFakeMachines()
	bad.fails = nodesPath
	first := *ts[0]
	first.conn = bad.conn()
	got, err := r.followers(t.Context(), append([]*target{&first}, ts...), "", time.Time{})
	if err != nil || len(got) != 1 {
		t.Errorf("got %+v, %v", got, err)
	}
}

// Nobody asks a cluster that is not there yet, nor for the machines of a step that does not wait
// for them, nor before they can have followed.
func TestLookAtMachines_NotAsked(t *testing.T) {
	r, ts, f, _ := lookRun(t, caTrust, time.Time{}, joinedByHand("x"))
	clear(r.installed.Nodes)
	if err := r.lookAtMachines(t.Context(), ts); err != nil || len(f.calls) > 0 || r.caProgress.Followed != caTrust {
		t.Errorf("a new region: %q, %+v, %v", f.calls, r.caProgress, err)
	}
	ts[1].caLevel = caHasOld
	if err := r.lookAtMachines(t.Context(), ts); err != nil || len(f.calls) == 0 || r.caProgress.Followed != "" {
		t.Errorf("a region without its list: %q, %+v, %v", f.calls, r.caProgress, err)
	}
	r, ts, f, _ = lookRun(t, caDrop, time.Time{}, joinedByHand("x"))
	if err := r.lookAtMachines(t.Context(), ts); err != nil || len(f.calls) > 0 || r.caMachines != nil {
		t.Errorf("the last step: %q, %v", f.calls, err)
	}
	r, ts, f, _ = lookRun(t, caIssue, time.Time{}, joinedByHand("x"))
	r.caProgress.NodeScaling, r.caProgress.VariableStep = true, caTrust
	r.ConfirmCAStep = "issue"
	if err := errors.Join(r.lookAtMachines(t.Context(), ts), r.confirmMachines()); err != nil || len(f.calls) > 0 {
		t.Errorf("without the Variable: %q, %v", f.calls, err)
	}
	contains(t, r.Out.(*strings.Builder).String(), "was not taken: the Variable of node scaling")
}

// A person confirms the machines that the deployer cannot place, for one step. A machine that came
// later, one that is down and one of node scaling are not among them.
func TestConfirmMachines(t *testing.T) {
	since := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	r, ts, f, c := lookRun(t, caTrust, since, joinedByHand("a"), joinedByHand("b"), scaledAt("new", since.Add(time.Hour)))
	look := func(confirm string, want caStep) string {
		t.Helper()
		out := &strings.Builder{}
		r.Out, r.ConfirmCAStep = out, confirm
		if err := errors.Join(r.lookAtMachines(t.Context(), ts), r.confirmMachines()); err != nil {
			t.Fatal(err)
		}
		reg, err := c.reader().readRegion(c.rot, "eu")
		if want == "" && reg == nil {
			reg = &caRegion{}
		}
		if err != nil || reg.Followed != want || r.caProgress.Followed != want {
			t.Errorf("the file says %+v, %v, want %q", reg, err, want)
		}
		r.sayMachines()
		return out.String()
	}
	contains(t, look("", ""), "2 (a, b)", "both CAs in the CA file", "--ca-rotation-confirm trust")
	contains(t, look("issue", ""), "--ca-rotation-confirm issue was not taken: the rotation of the cluster CA is at the step \"trust\"")
	contains(t, look("trust", caTrust), "You confirmed that a, b followed the step \"trust\"")
	if got := look("", caTrust); got != "" {
		t.Errorf("it asks again: %s", got)
	}
	contains(t, look("trust", caTrust), "no machine needs it")

	f.list = append(f.list, joinedByHand("later"))
	if got := look("", ""); !strings.Contains(got, "1 (later)") {
		t.Errorf("a new machine: %s", got)
	}
	f.list[3].Status = "down"
	contains(t, look("trust", ""), "no machine needs it", "no contact with 1 (later)")
	f.list[3].Status = "ready"
	f.list[2].meta["norca.created_at"] = since.Add(-time.Hour).Format(time.RFC3339)
	contains(t, look("trust", ""), "You confirmed that later followed", "Machines of node scaling from before the step \"trust\": 1 (new)")

	// The word is for one step.
	r.rotation.Step, r.caProgress.VariableStep = caIssue, caIssue
	contains(t, look("", ""), "3 (a, b, later)", "a certificate of the next CA", "--ca-rotation-confirm issue")
}

// A client that somebody joined by hand gets nothing from an apply. The rotation waits for it
// before each step that would cut it off, until the user says that it has what it needs. The
// cluster of the test finds a start that cuts an agent off.
func TestApplyRotation_MachineByHand(t *testing.T) {
	c := newCACluster(t)
	c.machines.list = []*fakeMachine{joinedByHand("extra")}
	c.copies("extra")
	c.rotate(RotateCAOptions{})
	contains(t, c.applied(), "outside the plan of which the deployer cannot tell", "1 (extra)", "--ca-rotation-confirm trust")
	for range 2 {
		contains(t, c.applied(), "1 (extra)", "--ca-rotation-confirm trust")
		c.want(caTrust)
	}
	if out := c.applied("c1"); !strings.Contains(out, "1 (extra)") {
		t.Errorf("a limited run does not name it:\n%s", out)
	}
	c.flags = func(r *Runner) { r.ConfirmCAStep = "trust" }
	c.applied("c1")
	c.flags = nil
	if reg, err := newCARotationFiles(c.plan, state.New(c.plan, nil), true).readRegion(readRotation(t, c.plan, nil), "eu"); err != nil || reg.Confirmed != nil {
		t.Errorf("a limited run confirmed %+v, %v", reg.Confirmed, err)
	}
	for _, h := range c.hosts {
		h.writes = 0
	}
	r, _ := c.newRun()
	if _, err := c.previewWith(t, r); err != nil {
		t.Fatal(err)
	}
	contains(t, strings.Join(r.Notes().Warnings, "\n"), "1 (extra)", "--ca-rotation-confirm trust")

	c.copies("extra")
	contains(t, c.confirming(caTrust), "You confirmed", `from the step "trust" to "issue"`, "1 (extra)", "--ca-rotation-confirm issue")
	c.want(caIssue)
	contains(t, c.confirming(caTrust), "was not taken", "--ca-rotation-confirm issue")
	c.want(caIssue)
	c.copies("extra")
	contains(t, c.confirming(caIssue), `from the step "issue" to "drop"`)
	c.copies("extra")
	if step := c.step(); step != "" {
		t.Errorf("the rotation is at the step %q", step)
	}
	contains(t, c.confirming(caIssue), "was not taken: there is no rotation")
}

// Who cannot ask the cluster waits, and the rest of the apply goes on.
func TestApplyRotation_MachinesUnknown(t *testing.T) {
	c := newCACluster(t)
	c.rotate(RotateCAOptions{})
	c.machines.fails = nodesPath
	for range 2 {
		contains(t, c.applied(), "[WARN] The step after \"trust\"", "broken", "[SUCCESS]")
		c.want(caTrust)
	}
	c.machines.fails = ""
	c.applied()
	c.want(caIssue)
}

// The lines name at most ten machines, and the time from which the next step can begin.
func TestCAMachines_Lines(t *testing.T) {
	at := time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)
	m := &caMachines{}
	for i := range 12 {
		m.list = append(m.list, follower{Name: fmt.Sprintf("s%02d", i), Kind: kindScaled, Earliest: at.Add(48 * time.Hour)})
	}
	m.list = append(m.list, follower{Name: "j1", Kind: kindJoin, Earliest: at, Down: true}, follower{Name: "j2", Kind: kindJoin, Earliest: at.Add(-time.Hour)},
		follower{Name: "ok", Kind: kindJoin, Follows: true, Down: true})
	text := strings.Join(m.lines(caTrust), "\n")
	contains(t, text, "12 (s00, s01, s02, s03, s04, s05, s06, s07, s08, s09 and 2 more)", "2027-01-06 10:00 UTC at the latest",
		"2 (j1, j2)", "around 2027-01-04 10:00 UTC", "no contact with 1 (j1)", "the next step can begin around 2027-01-06 10:00 UTC")
	if strings.Contains(text, "ok") || strings.Contains(text, "confirm") || strings.Contains(text, "changed since") {
		t.Errorf("got\n%s", text)
	}
	m.joinsUntil = at.Add(72 * time.Hour)
	contains(t, strings.Join(m.lines(caTrust), "\n"), "still join until 2027-01-07 10:00 UTC", "the next step can begin around 2027-01-07 10:00 UTC")
	m.joinsUntil = time.Time{}
	stay := &caMachines{list: append(slices.Clone(m.list), follower{Name: "p1", Kind: kindScaled, Protected: true, Down: true}, follower{Name: "p2", Kind: kindScaled, Unenforced: true})}
	text = strings.Join(stay.lines(caTrust), "\n")
	contains(t, text, "nobody replaces by itself: 2 (p1, p2)", "norca.scale.protect", "enforce = false", ": 12 (s00", "no contact with 2 (p1, j1)")
	if strings.Contains(text, "can begin around") {
		t.Errorf("a time that nobody knows:\n%s", text)
	}
	contains(t, stay.replaced(), "but not of 2 machines: p1, p2. They are protected")
	joined := &caMachines{list: []follower{{Name: "p3", Kind: kindJoin, Earliest: at, Unenforced: true}, {Name: "p4", Kind: kindOther, Follows: true, Protected: true}}}
	contains(t, strings.Join(joined.lines(caTrust), "\n"), "the next step can begin around 2027-01-04 10:00 UTC")
	contains(t, joined.replaced(), "but not of 1 machine: p3. They are protected")
	m.list = append(m.list, follower{Name: "u1", Kind: kindJoin, Unread: true})
	text = strings.Join(m.lines(caTrust), "\n")
	contains(t, text, "2 (j1, j2)", "1 (u1)", "The next apply reads")
	if strings.Contains(text, "can begin around") {
		t.Errorf("a time that nobody knows:\n%s", text)
	}
	if got := (&caMachines{list: m.list[14:15]}).lines(caTrust); got != nil {
		t.Errorf("all followed: %q", got)
	}
}

// The plan can have a node without a hostname whose address is on a network card. The servers have
// it by the address that a run read there, and its host is another one.
func TestFollowers_NodeOnACard(t *testing.T) {
	here, listed, other := joinedByHand("localhost"), joinedByHand("ip-1"), joinedByHand("else")
	here.Address, listed.Address, other.Address = "10.8.0.7", "10.8.0.8", "10.8.0.9"
	r, ts, _, _ := lookRun(t, caTrust, time.Time{}, here, listed, other)
	r.plan.Network.ClusterNetwork = "10.8.0.0/24"
	ts = append(ts[:1], &target{node: &config.NodeConfig{Host: "10.8.0.9"}, conn: connector.NewFakeConnector()})
	r.addrs.found = map[string]string{"10.8.0.9": "10.8.0.7"}
	r.installed.Nodes["ssh.example"] = &state.InstalledNode{Node: config.NodeConfig{Host: "ssh.example"}, ClusterAddress: "10.8.0.8"}
	got, err := r.followers(t.Context(), ts, "", time.Time{})
	if err != nil || len(got) != 1 || got[0].Name != "else" {
		t.Errorf("got %+v, %v", got, err)
	}
}
