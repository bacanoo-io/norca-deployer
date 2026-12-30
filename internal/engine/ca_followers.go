// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// Whether the machines outside the plan followed a step of a rotation. One that did not is lost
// when the next step begins, so that step waits for all of them.

// The kinds of these machines, by how they get the CAs of a step.
const (
	// kindScaled is made by node scaling and keeps its first CAs until its node group replaces it.
	kindScaled = "scaled"
	// kindJoin gets the CAs with each certificate that norca-join renews.
	kindJoin = "join"
	// kindOther is one of which nothing tells when it got its CAs.
	kindOther = "other"
)

// CARotationConfirmSteps are the steps that Runner.ConfirmCAStep can have.
var CARotationConfirmSteps = []string{string(caTrust), string(caIssue)}

// createdFilter are the machines of node scaling that say when they were made and until when
// their certificate is valid.
const createdFilter = scaledFilter + ` and Meta["norca.cert_expires"] is not empty and Meta["norca.created_at"] is not empty`

const (
	// clockMargin is by how much the clock of the operator can be ahead of that of the servers.
	clockMargin = time.Minute
	// machinesNamed is how many machines one line names.
	machinesNamed = 10
)

// joinReads is of how many machines an apply reads the join record, one request each. The next
// apply goes on with the others.
var joinReads = 1000

// follower is a machine outside the plan.
type follower struct {
	ID, Name, Kind string
	// Follows: it got its CAs in this step, or a person said so.
	Follows bool
	// Down: the servers have no contact with it. It can come back, so it counts.
	Down bool
	// Unread: its certificate can be a new one, and no apply has read that yet.
	Unread bool
	// Protected and Unenforced: the operator never replaces it, also not at the end of its
	// certificate. The machine has the mark for that, or its node group has enforce = false. One with
	// norca-join renews its certificate all the same.
	Protected, Unenforced bool
	// Earliest is when it follows if nobody does anything, zero when nobody knows.
	Earliest time.Time
}

// stays says that no operator replaces the machine.
func (f follower) stays() bool { return f.Protected || f.Unenforced }

// caMachines are the machines outside the plan, or why nobody knows them.
type caMachines struct {
	list []follower
	err  error
	// joinsUntil is until when machines with the CAs of the step before can join, zero when none can
	// any more.
	joinsUntil time.Time
}

// followed says that every machine outside the plan has what the step gives, also one that nobody
// sees yet.
func (m *caMachines) followed() bool {
	return m.err == nil && m.joinsUntil.IsZero() && !slices.ContainsFunc(m.list, func(f follower) bool { return !f.Follows })
}

// open are the machines that did not follow.
func (m *caMachines) open(kind string) []follower {
	return slices.DeleteFunc(slices.Clone(m.list), func(f follower) bool { return f.Follows || f.Kind != kind })
}

// lookAtMachines asks the cluster for the machines outside the plan and notes whether all of them
// followed the step. A cluster that does not answer is no error of the run: the next step waits.
func (r *Runner) lookAtMachines(ctx context.Context, all []*target) error {
	r.caMachines = nil
	step, p := r.rotation.Step, r.caProgress
	if !step.needsMachines() || p.NodeScaling && p.VariableStep != step {
		return nil // no step waits for them, or the machines cannot have followed yet
	}
	var since time.Time
	if p.VariableStep == step {
		since = p.VariableAt
	}
	renewed := len(p.Renewed)
	r.caMachines = r.machinesOf(ctx, all, since)
	return r.noteFollowed(len(p.Renewed) != renewed)
}

// machinesOf asks the cluster for the machines outside the plan. since is when the servers got the
// Variable of the step, zero without one.
func (r *Runner) machinesOf(ctx context.Context, all []*target, since time.Time) *caMachines {
	m := &caMachines{}
	if r.regionBegan(all) { // else there is no cluster yet
		token, err := r.sealToken()
		if err == nil && !since.IsZero() {
			// Before the list of the machines: one that joined in between is in the list then.
			until, over, untilErr := r.machineQuery(ctx, all, token).joinsUntil(since)
			if err = untilErr; !over {
				m.joinsUntil = until
			}
		}
		if err == nil {
			m.list, err = r.followers(ctx, all, token, since)
		}
		m.err = err
	}
	return m
}

// sayLeftBehind names the machines that lose the cluster when the servers of this region get a step
// that another run began, before the first server restarts. That run saw only its own region, and
// what this one noted at its last apply: a machine can have joined since. The step has begun for all
// regions, so this apply goes on.
func (r *Runner) sayLeftBehind(ctx context.Context, all []*target) error {
	step, now := r.rotation.Step, r.caProgress
	// The machines are already on this step. A server can come back from an older disk later.
	if now.Followed == step || now.Confirmed != nil && now.Confirmed.Step == step {
		return nil
	}
	before := map[caStep]caStep{caIssue: caTrust, caDrop: caIssue}[step]
	if before == "" || now.NodeScaling && now.VariableStep != before ||
		!slices.ContainsFunc(takingPart(all), func(t *target) bool { return t.isMaster && t.caLevel >= caHasOld && t.caLevel < step.level() }) {
		return nil
	}
	rot := r.rotation
	defer func() { r.rotation, r.caProgress = rot, now }()
	was, progress := *rot, *now
	was.Step, progress.Renewed = before, slices.Clone(now.Renewed)
	r.rotation, r.caProgress = &was, &progress
	var since time.Time
	if progress.VariableStep == before {
		since = progress.VariableAt
	}
	m := r.machinesOf(ctx, all, since)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("interrupted (nothing was changed on the nodes): %w", err)
	}
	if m.err != nil {
		r.printf("    [WARN] The step %q began in another run. Nobody can tell which machines outside the plan lose the cluster with it: %v\n", step, m.err)
		return nil
	}
	if !m.joinsUntil.IsZero() {
		r.printf("    [WARN] The step %q began in another run, and it also takes the cluster from the machines that boot now, until %s. "+
			"Nobody can name them yet\n", step, m.joinsUntil.Format(minuteLayout))
	}
	unread := 0
	m.list = slices.DeleteFunc(m.list, func(f follower) bool {
		if f.Unread {
			unread++
		}
		return f.Unread
	})
	if names := m.lost(); len(names) > 0 {
		r.printf("    [WARN] The step %q began in another run, and it takes the cluster from %s outside the plan: %s. %s. "+
			"Any other one needs the CA file and a certificate of the next CA, and a restart of its agent\n",
			step, machineCount(len(names)), someNames(names, machinesNamed), m.replaced())
	}
	if unread > 0 {
		r.printf("    [WARN] The step %q began in another run, and no apply has read yet whether %s outside the plan can go on with it\n",
			step, machineCount(unread))
	}
	return nil
}

// regionBegan says that a node of the region can run already.
func (r *Runner) regionBegan(all []*target) bool {
	return r.installed != nil && len(r.installed.Nodes) > 0 ||
		slices.ContainsFunc(all, func(t *target) bool { return t.caLevel >= caHasOld })
}

// noteFollowed writes into the progress of the region whether every machine followed.
func (r *Runner) noteFollowed(changed bool) error {
	p, m, followed := r.caProgress, r.caMachines, caStep("")
	if m.followed() {
		followed = r.rotation.Step
	}
	if p.Followed == followed && p.JoinsUntil.Equal(m.joinsUntil) && !changed {
		return nil
	}
	p.Followed, p.JoinsUntil = followed, m.joinsUntil
	if r.reading != nil {
		return nil
	}
	return r.caRotationFiles().writeRegion(r.plan.Metadata.Region, p)
}

// confirmMachines takes the word of the user for the machines that the deployer cannot place, if it
// is about the step that the rotation has now. A machine that is down is not taken: nobody can
// have looked at it.
func (r *Runner) confirmMachines() error {
	if r.ConfirmCAStep == "" {
		return nil
	}
	step, p, m := r.rotation.Step, r.caProgress, r.caMachines
	no := ""
	switch {
	case r.rotation.hurries():
		no = "a rotation that was begun with --immediately waits for no machine"
	case r.ConfirmCAStep != string(step):
		no = fmt.Sprintf("the rotation of the cluster CA is at the step %q", step)
	case m == nil:
		no = "the Variable of node scaling does not have the CAs of the step yet"
	case m.err != nil:
		no = fmt.Sprintf("the machines are not known: %v", m.err)
	}
	if no != "" {
		r.printf("    [WARN] --ca-rotation-confirm %s was not taken: %s\n", r.ConfirmCAStep, no)
		return nil
	}
	var names []string
	for i := range m.list {
		f := &m.list[i]
		if f.Follows || f.Down || f.Kind != kindOther {
			continue
		}
		if p.Confirmed == nil || p.Confirmed.Step != step {
			p.Confirmed = &caConfirmed{Step: step, Machines: map[string]string{}}
		}
		p.Confirmed.Machines[f.ID], f.Follows = f.Name, true
		names = append(names, f.Name)
	}
	if len(names) == 0 {
		r.printf("    --ca-rotation-confirm %s: no machine needs it\n", step)
		return nil
	}
	r.printf("    You confirmed that %s followed the step %q\n", someNames(names, machinesNamed), step)
	return r.noteFollowed(true)
}

// machineQuery asks the servers one after the other, until one answers.
type machineQuery struct {
	ctx  context.Context
	clis []*remoteCLI
}

func (r *Runner) machineQuery(ctx context.Context, all []*target, token string) *machineQuery {
	q := &machineQuery{ctx: ctx}
	for _, t := range all {
		if t.isMaster && t.conn != nil && t.err == nil {
			q.clis = append(q.clis, t.cli(r, token))
		}
	}
	return q
}

func (q *machineQuery) get(what, path string, v any) (found bool, err error) {
	err = errors.New("no server was reached")
	for i := 0; i < len(q.clis); {
		if q.ctx.Err() != nil {
			return false, q.ctx.Err()
		}
		status, body, callErr := q.clis[i].api(reads, http.MethodGet, path, nil)
		switch {
		case callErr == nil && status == http.StatusNotFound:
			return false, nil
		case callErr == nil && status == http.StatusOK:
			if json.Unmarshal([]byte(body), v) != nil {
				// The text is not shown: it can be a Variable.
				return false, fmt.Errorf("%s: an answer that cannot be read", what)
			}
			q.clis = q.clis[i:] // the next question goes to this one
			return true, nil
		}
		err = apiError(what, status, body, callErr)
		i++
	}
	return false, err
}

func (q *machineQuery) nodes(filter string) ([]clientStub, error) {
	return nodeList(filter, func(query string, page any) error {
		found, err := q.get("the node list", nodesPath+"?"+query, page)
		if err == nil && !found {
			err = errors.New("the node list: HTTP 404")
		}
		return err
	})
}

// groups are the node groups of the region, none when the servers do not know the kind.
func (q *machineQuery) groups() ([]nodeGroup, error) {
	var list []nodeGroup
	_, err := q.get("the node groups", "/v1/objects/"+nodeGroupKind, &list)
	return list, err
}

// joinsUntil is until when a machine can still join that the operator made just before the servers
// got the Variable of the step at since. It has the CAs of before, and nobody sees it until it
// joins. over says that this time is over, by the clock of the servers. Without a node group there
// is no such machine, and the time is zero.
func (q *machineQuery) joinsUntil(since time.Time) (until time.Time, over bool, err error) {
	groups, err := q.groups()
	if err != nil || len(groups) == 0 {
		return time.Time{}, err == nil, err
	}
	now := q.clis[0].answered
	if now.IsZero() {
		return time.Time{}, false, errors.New("the servers do not say what time it is, so nobody knows whether a machine from before the step still boots")
	}
	longest := time.Duration(0)
	for _, g := range groups {
		longest = max(longest, g.joinDeadline())
	}
	until = since.Add(longest + joinSlack)
	return until, now.After(until), nil
}

// followers are the machines of the region that the plan does not have, and which of them have
// the CAs of a step whose Variable the servers got at since. Without that time nothing gives a
// machine new CAs but a person.
func (r *Runner) followers(ctx context.Context, all []*target, token string, since time.Time) ([]follower, error) {
	q := r.machineQuery(ctx, all, token)
	nodes, err := q.nodes("")
	if err != nil {
		return nil, err
	}
	others := r.othersOf(nodes, all)
	if len(others) == 0 {
		return nil, nil
	}
	joins, scaled, made := map[string]bool{}, map[string]bool{}, map[string]bool{}
	if !since.IsZero() {
		// The list has no meta, but the servers can filter by it. So a few lists are enough.
		type idList struct {
			ids    map[string]bool
			filter string
		}
		later := laterThan(since.Add(clockMargin).UTC().Format(time.RFC3339))
		lists := []idList{
			{joins, joinFilter},
			{scaled, createdFilter},
			{made, createdFilter + ` and Meta["norca.created_at"] matches "` + later + `"`},
		}
		// An apply raises a generation when the servers have the Variable, and the operator reads that
		// after the node group, for each machine that it makes. So a machine of the new generation has
		// the CAs of the step, whatever the clocks say.
		for _, group := range slices.Sorted(maps.Keys(r.caProgress.Replaced)) {
			if note := r.caProgress.Replaced[group]; note.Step == r.rotation.Step {
				lists = append(lists, idList{made, inGroup(group) + ` and Meta["norca.node_group_generation"] matches "` + atLeast(note.Generation) + `"`})
			}
		}
		for _, l := range lists {
			list, err := q.nodes(l.filter)
			if err != nil {
				return nil, err
			}
			for i := range list {
				l.ids[list[i].ID] = true
			}
		}
	}
	res := make([]follower, 0, len(others))
	for _, n := range others {
		f := follower{ID: n.ID, Name: cmp.Or(n.Name, n.ID), Kind: kindOther, Down: n.Status == "down"}
		switch {
		case joins[n.ID]:
			f.Kind = kindJoin
		case scaled[n.ID]:
			f.Kind, f.Follows = kindScaled, made[n.ID]
			f.Earliest = since.Add(scaledLife(r.plan))
		}
		res = append(res, f)
	}
	if err := r.readJoins(q, res, since); err != nil {
		return nil, err
	}
	if err := q.readStaying(res); err != nil {
		return nil, err
	}
	// pki send-ca confirms machines of each kind: one that node scaling never replaces can be on the
	// list of the plan.
	for i := range res {
		if f := &res[i]; r.confirmed(f.ID) {
			f.Follows, f.Unread = true, false
		}
	}
	return res, nil
}

// readStaying finds out which machines from before the step the operator never replaces. The kind of
// a machine does not count: without the time of the Variable nobody asked for it.
func (q *machineQuery) readStaying(list []follower) error {
	old := map[string]*follower{}
	for i := range list {
		if f := &list[i]; !f.Follows {
			old[f.ID] = f
		}
	}
	if len(old) == 0 {
		return nil
	}
	mark := func(filter string, set func(*follower)) error {
		nodes, err := q.nodes(filter)
		for i := range nodes {
			if f := old[nodes[i].ID]; f != nil {
				set(f)
			}
		}
		return err
	}
	if err := mark(scaledFilter+` and Meta["norca.scale.protect"] == "true"`, func(f *follower) { f.Protected = true }); err != nil {
		return err
	}
	groups, err := q.groups()
	if err != nil {
		return err
	}
	for _, g := range groups {
		if !g.enforces() {
			if err := mark(scaledFilter+ofGroup(g.name()), func(f *follower) { f.Unenforced = true }); err != nil {
				return err
			}
		}
	}
	return nil
}

// inGroup is the filter of the machines that a node group made.
func inGroup(name string) string {
	return createdFilter + ofGroup(name)
}

func ofGroup(name string) string { return ` and Meta["norca.node_group"] == ` + strconv.Quote(name) }

// atLeast is a regular expression for the whole numbers from n on, n > 0: they have more digits, or
// up to some place they are equal and there they have a larger digit.
func atLeast(n int64) string {
	num := strconv.FormatInt(n, 10)
	ways := []string{num, fmt.Sprintf("[1-9][0-9]{%d,}", len(num))}
	for i, c := range num {
		if c < '9' {
			ways = append(ways, fmt.Sprintf("%s[%c-9][0-9]{%d}", num[:i], c+1, len(num)-i-1))
		}
	}
	return "^(" + strings.Join(ways, "|") + ")$"
}

// readJoins finds out which machines with norca-join got a new certificate, and with it the CAs of
// the step. Their record changes with it. It changes with an address too, so one that changed is
// read. A machine without a record cannot get a certificate any more.
func (r *Runner) readJoins(q *machineQuery, list []follower, since time.Time) error {
	if !slices.ContainsFunc(list, func(f follower) bool { return f.Kind == kindJoin }) {
		return nil
	}
	namespace, prefix := nodeScalingNamespace(r.plan), joinRecordsPath(r.plan.Metadata.Region)
	var records []variableStub
	query := url.Values{"prefix": {prefix}, "namespace": {namespace}}
	if _, err := q.get("the join records", varsPath+"?"+query.Encode(), &records); err != nil {
		return err
	}
	changed := make(map[string]time.Time, len(records))
	for _, v := range records {
		changed[strings.TrimPrefix(v.Path, prefix)] = time.Unix(0, v.ModifyTime).UTC()
	}
	known := make(map[string]bool, len(r.caProgress.Renewed))
	for _, id := range r.caProgress.Renewed {
		known[id] = true
	}
	// A run that only reads cannot note what it found, so it leaves the records to the apply.
	left := joinReads
	if r.reading != nil {
		left = 0
	}
	for i := range list {
		f := &list[i]
		at, has := changed[f.Name]
		switch {
		case f.Kind != kindJoin:
		case !has:
			f.Kind = kindOther
		case known[f.ID]:
			f.Follows = true
		case !at.After(since):
			f.Earliest = renewsAt(at)
		case left == 0:
			f.Unread = true
		default:
			left--
			got, err := r.certificateAt(q, namespace, prefix+f.Name)
			switch {
			case err != nil:
				return err
			case got.IsZero():
				f.Kind = kindOther
			case got.After(since.Add(clockMargin)):
				f.Follows = true
				r.caProgress.Renewed = append(r.caProgress.Renewed, f.ID)
			default:
				f.Earliest = renewsAt(got)
			}
		}
	}
	return nil
}

// certificateAt is when a machine got its certificate from norca-join, zero when its record does
// not say it.
func (r *Runner) certificateAt(q *machineQuery, namespace, path string) (time.Time, error) {
	var record struct{ Items map[string]string }
	query := url.Values{"namespace": {namespace}}
	if _, err := q.get("the join record "+path, "/v1/var/"+path+"?"+query.Encode(), &record); err != nil {
		return time.Time{}, err
	}
	at, err := time.Parse(time.RFC3339, cmp.Or(record.Items["renewed"], record.Items["joined"]))
	if err != nil {
		return time.Time{}, nil //nolint:nilerr // a record without a time tells nothing, as none
	}
	return at.UTC(), nil
}

// renewsAt is when norca-join renews a certificate: after two thirds of its life.
func renewsAt(issued time.Time) time.Time { return issued.Add(joinValidity * 2 / 3) }

// othersOf are the entries of the node list that are no node of the plan and none that an apply
// installed: the step waits for those by itself. A machine that was installed again leaves its old
// entry behind for a while, which does not count.
func (r *Runner) othersOf(nodes []clientStub, all []*target) []*clientStub {
	names, addresses := map[string]bool{}, map[netip.Addr]bool{}
	// onCard is the address that a run read on the network card of the node, "" when nobody knows it.
	add := func(n *config.NodeConfig, onCard string, machine func() string) {
		addr := ipOf(onCard)
		if _, card := r.plan.AddressCard(n); !card {
			addr = ipOf(n.Address())
		}
		switch {
		case n.Hostname != "":
			names[n.Hostname] = true
		case addr.IsValid():
			addresses[addr] = true
		default:
			names[n.Host] = true
			names[machine()] = true
		}
	}
	for _, t := range all {
		add(t.node, r.addrs.found[config.NodeKey(t.node)], func() string { return machineName(t) })
	}
	if r.installed != nil {
		for _, n := range r.installed.Nodes {
			add(&n.Node, n.ClusterAddress, func() string { return n.Node.Host })
		}
	}
	newest := map[string]*clientStub{}
	for i := range nodes {
		n := &nodes[i]
		if old := newest[n.Name]; old == nil || newer(n, old) {
			newest[n.Name] = n
		}
	}
	var res []*clientStub
	for i := range nodes {
		// Two machines can have one name, so an entry is an older one of the same machine only when
		// the servers have no contact with it.
		n := &nodes[i]
		if (n.Status != "down" || n == newest[n.Name]) && !names[n.Name] && !addresses[ipOf(n.Address)] {
			res = append(res, n)
		}
	}
	slices.SortStableFunc(res, func(a, b *clientStub) int { return cmp.Compare(a.Name, b.Name) })
	return res
}

// machineName asks a node for its name, which is that of its agent without a hostname in the plan.
func machineName(t *target) string {
	if t.conn == nil || t.err != nil {
		return ""
	}
	cmd, query := askIdentity, connector.QueryStdout
	if t.isWindows() {
		cmd, query = askIdentityWindows, connector.Query
	}
	out, err := query(t.conn, cmd)
	m := nameRe.FindStringSubmatch(out)
	if err != nil || m == nil {
		return ""
	}
	return m[1]
}

// sayMachines says which machines outside the plan the next step waits for, and until when.
func (r *Runner) sayMachines() {
	m := r.caMachines
	if m == nil || r.rotation.hurries() { // no step waits for them
		return
	}
	step := r.rotation.Step
	if m.err != nil {
		r.printf("    [WARN] The step after %q of the rotation of the cluster CA waits, as nobody can tell which machines run outside the plan: %v\n",
			step, m.err)
		r.saySlowMachines(time.Time{})
		return
	}
	mark := ""
	if r.reading != nil {
		mark = "[WARN] " // a plan shows only the warnings of an apply
	}
	for _, line := range m.lines(step) {
		r.printf("    %s%s\n", mark, line)
	}
	if !m.followed() {
		r.saySlowMachines(m.readyAt())
	}
}

// sayTurnedOff warns when node scaling was turned off in the plan and an apply wrote its bootstrap
// Variable before. No apply gives that the CAs of a step any more.
func (r *Runner) sayTurnedOff() {
	p, step := r.caProgress, r.rotation.Step
	if p.NodeScaling || p.VariableStep == step || step != caTrust && !step.nextSigns() {
		return
	}
	v := nodeScalingVariable{namespace: nodeScalingNamespace(r.plan), path: NodeScalingBootstrapPath(r.plan.Metadata.Region)}
	if prev, _ := r.nodeScalingMarker(v); prev == "" && p.VariableStep == "" {
		return
	}
	r.printf("    [WARN] Node scaling is turned off in the plan, and the %s still has the CAs from before the step %q. "+
		"To go on, turn node_scaling on again and apply: that writes the Variable, and then the machines of node scaling can follow. "+
		"If its operator still runs, it makes machines with the CAs of before, and they cannot join after the rotation\n", v.label(), step)
}

// lines tell of the machines that did not follow the step, those of one kind together.
func (m *caMachines) lines(step caStep) []string {
	names := func(list []follower) string {
		res := make([]string, 0, len(list))
		for _, f := range list {
			res = append(res, f.Name)
		}
		return fmt.Sprintf("%d (%s)", len(list), someNames(res, machinesNamed))
	}
	latest := func(list []follower) time.Time {
		return slices.MaxFunc(list, func(a, b follower) int { return a.Earliest.Compare(b.Earliest) }).Earliest
	}
	var res []string
	add := func(format string, args ...any) { res = append(res, fmt.Sprintf(format, args...)) }

	scaled, joins, other := m.open(kindScaled), m.open(kindJoin), m.open(kindOther)
	staying := slices.DeleteFunc(slices.Clone(scaled), func(f follower) bool { return !f.stays() })
	scaled = slices.DeleteFunc(scaled, follower.stays)
	if len(staying) > 0 {
		add("Machines of node scaling from before the step %q that nobody replaces by itself: %s. They are protected (norca.scale.protect), "+
			"or their node group has enforce = false. Change that, or drain and remove these machines", step, names(staying))
	}
	if len(scaled) > 0 {
		add("Machines of node scaling from before the step %q: %s. Their node groups replace them before their certificates end, around %s at the latest. "+
			"apply with --replace-machines does it now, for all machines of these groups, and their tasks move",
			step, names(scaled), latest(scaled).Format(minuteLayout))
	}
	unread := slices.DeleteFunc(slices.Clone(joins), func(f follower) bool { return !f.Unread })
	behind := slices.DeleteFunc(slices.Clone(joins), func(f follower) bool { return f.Unread })
	if len(behind) > 0 {
		add("Machines that got no certificate from norca-join since the step %q: %s. The last of them renews its own around %s, if a certificate lives 7 days",
			step, names(behind), latest(behind).Format(minuteLayout))
	}
	if len(unread) > 0 {
		add("Machines with a join record that changed since the step %q: %s. The next apply reads whether they have a new certificate", step, names(unread))
	}
	if len(other) > 0 {
		what := "both CAs in the CA file"
		if step == caIssue {
			what = "a certificate of the next CA"
		}
		add("Machines outside the plan of which the deployer cannot tell what they have: %s. Give each of them %s and restart its agent. "+
			"Then run apply with --ca-rotation-confirm %s. `norca-deployer pki send-ca` does all of it for a client in security.pki.ca_copies",
			names(other), what, step)
	}
	down := slices.DeleteFunc(slices.Concat(staying, scaled, joins, other), func(f follower) bool { return !f.Down })
	if len(down) > 0 {
		add("Of these machines, the servers have no contact with %s. A machine can come back, so it counts until the servers forget it", names(down))
	}
	if !m.joinsUntil.IsZero() {
		add("Machines that boot now can still join until %s, with the CAs from before the step %q. The next step waits until then, "+
			"and an apply after that time looks again", m.joinsUntil.Format(minuteLayout), step)
	}
	if can := m.readyAt(); !can.IsZero() && len(scaled)+len(behind) > 0 {
		add("If nobody replaces a machine by hand, the next step can begin around %s", can.Format(minuteLayout))
	}
	return res
}

// readyAt is when all machines followed at the latest if nobody does anything, zero when one of
// them needs a person or an apply.
func (m *caMachines) readyAt() time.Time {
	can := m.joinsUntil
	for _, f := range m.list {
		switch {
		case f.Follows:
		case f.Kind == kindOther || f.Unread || f.Kind == kindScaled && f.stays(): // one with norca-join renews
			return time.Time{}
		case f.Earliest.After(can):
			can = f.Earliest
		}
	}
	return can
}

// minuteLayout is for times that a person waits for.
const minuteLayout = "2006-01-02 15:04 UTC"
