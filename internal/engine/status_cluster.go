// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The rights that the requests of a status need. The others need none.
const (
	rightOperator = "operator:read"
	rightNodes    = "node:read"
	rightBackups  = "backup:read"
)

const (
	leaderPath  = "/v1/status/leader"
	peersPath   = "/v1/status/peers"
	membersPath = "/v1/agent/members"
	healthPath  = "/v1/operator/autopilot/health"
	sealPath    = "/v1/operator/seal"
	nodesPath   = "/v1/nodes"
	backupsPath = "/v1/operator/backups"
	selfPath    = "/v1/acl/token/self"
	varsPath    = "/v1/vars"
)

// nodesPerPage is how many clients one answer has. A client is some kilobytes, so the
// list of a large region in one answer would not come in time over a slow connection.
var nodesPerPage = 1000

// The meta of a client that node scaling made (norca.node_group), and of one whose
// certificate norca-join renews.
const (
	scaledFilter = `Meta["norca.node_group"] is not empty`
	joinFilter   = scaledFilter + ` and Meta["norca.identity"] == "join"`
)

// statusReads names the requests of a status. None of them changes anything in the
// cluster: no state, no event, no record of the audit log.
func statusReads(method, path string) bool {
	path, _, _ = strings.Cut(path, "?")
	if method != http.MethodGet {
		return false
	}
	switch path {
	case leaderPath, peersPath, membersPath, healthPath, sealPath, nodesPath, backupsPath, selfPath, varsPath, "/v1/var/" + stackMarkPath:
		return true
	}
	id, ok := strings.CutPrefix(path, "/v1/node/")
	return ok && id != "" && !strings.Contains(id, "/")
}

// serverHealth is a server in the answer of autopilot. Its Version is the version of
// the API and not that of the program, so it is not used.
type serverHealth struct {
	Name, Address, SerfStatus, Role string
	Leader, Healthy, Voter          bool
	ClockAhead                      string
	ClockDiffers                    bool
}

// sealStatus is a server in the answer about the seal.
type sealStatus struct {
	Name, Address, Error                                        string
	Sealed                                                      bool
	Progress, Threshold                                         int
	SecretCoreInitialized, SecretCoreSealed, SecretCoreRecovery bool
}

// member is a server that the servers know of.
type member struct {
	Name string
	Tags map[string]string
}

func (m *member) address() string { return net.JoinHostPort(m.Tags["rpc_addr"], m.Tags["port"]) }

// clientStub is a client in the node list.
type clientStub struct {
	ID, Name, Address, Status, SchedulingEligibility string
	Drain                                            bool
	Attributes                                       map[string]string
	ModifyIndex                                      uint64
}

// entryKey is what the entries with one name are counted by.
type entryKey struct {
	name string
	down bool
}

type backupRecord struct {
	ID, Status, StatusDescription string
	StartedAt, CompletedAt        time.Time
}

type backupSchedule struct {
	Enabled                    bool
	LastSuccess, LastAttempt   time.Time
	LastSuccessID              string
	LastError, DatedAheadID    string
	Overdue, SigningKeyMissing bool
	MissingKeys                []json.RawMessage
}

// clusterState is what the servers said. Each part has the reason for which it is not there.
type clusterState struct {
	// api are the servers that can be asked, the best first.
	api []*nodeState
	// noServer is why no server can be asked, noToken why nothing is asked that needs
	// a token.
	noServer, noToken error
	// tokenErr is what is wrong with the token that there is.
	tokenErr error
	// seesAll: the servers leave nothing out of a list because of a missing right.
	seesAll bool
	// tokenDoubt is what is wrong with the token if every request is refused.
	tokenDoubt   error
	tokenExpired bool

	// leader is the address of the leader, "" without one.
	leader     string
	peers      []string
	peersErr   error
	members    []member
	membersErr error
	health     struct {
		Healthy          bool
		FailureTolerance int
		Servers          []serverHealth
	}
	healthErr error
	seal      struct{ Servers []sealStatus }
	sealErr   error
	clients   []clientStub
	// clientsByName are those of clients, the one that lives when a name has more.
	clientsByName map[string]*clientStub
	// entries is how many entries of the node list a name has.
	entries map[entryKey]int
	// clientsByAddress are those of clients too, chosen in the same way.
	clientsByAddress map[netip.Addr]*clientStub
	clientsErr       error
	others           []*clientStub
	// scaled and joins are the IDs of the clients of node scaling, and of those whose
	// certificate norca-join renews.
	scaled, joins map[string]bool
	scaledErr     error
	backups       struct {
		Backups  []backupRecord
		Schedule backupSchedule
	}
	backupsErr error
	// stackMark says that the Rigger stack of the plan waits since a restore, nil when it does not.
	stackMark    *stackMark
	stackMarkErr error
}

// askCluster asks the servers. Each of them says what it knows of the leader. The rest is
// asked once, from a server that sees the leader if there is one. The seal is not here, see
// askSeal.
func (s *statusRun) askCluster(token string) {
	c := &s.cluster
	token, c.noToken = s.requestToken(token)
	if c.noToken != nil && levelOf(c.noToken) == LevelError {
		c.tokenErr, c.noToken = c.noToken, &levelError{LevelUnknown, "no token"}
	}
	s.askLeader(token)
	if len(c.api) == 0 {
		c.noServer = errors.New("no server was reached")
		if slices.ContainsFunc(s.servers, func(n *nodeState) bool { return s.reading.reached[n.node] }) {
			c.noServer = errors.New("no server answers")
		}
		if s.ctx.Err() != nil {
			c.noServer = errInterrupted
		}
	}
	if c.noServer != nil {
		c.noToken = c.noServer
	}
	c.seesAll = c.noToken == nil && token == ""
	c.peersErr = s.get(peersPath, "", "", &c.peers)
	if c.noToken == nil && token != "" {
		s.checkToken()
	}
	c.membersErr = s.get(membersPath, "", rightNodes, &struct{ Members *[]member }{&c.members})
	if c.leader == "" && c.noToken == nil {
		c.healthErr = &levelError{LevelUnknown, "not asked: no leader"}
	} else if c.healthErr = s.get(healthPath, "", rightOperator, &c.health); c.healthErr == nil && len(c.health.Servers) == 0 {
		c.healthErr = &levelError{LevelWarn, "the leader has not looked at the servers yet"}
	}
	s.askClients()
	if s.plan.Backup != nil && s.plan.Backup.Enabled {
		c.backupsErr = s.get(backupsPath, "", rightBackups, &c.backups)
	}
	if s.hasStack() {
		var v stackMarkVar
		if c.stackMarkErr = s.get("/v1/var/"+stackMarkPath, stackMarkQuery(s.plan), stackMarkRight, &v); c.stackMarkErr == nil {
			if c.stackMark, c.stackMarkErr = v.mark(); c.stackMarkErr != nil {
				c.stackMarkErr = unreadableMark(s.plan, c.stackMarkErr)
			}
		} else if errors.Is(c.stackMarkErr, errNotFound) {
			c.stackMarkErr = nil
		} else if strings.Contains(c.stackMarkErr.Error(), gitops.NoSuchKey) {
			c.stackMarkErr = unreadableMark(s.plan, c.stackMarkErr)
		}
	}
	if c.tokenDoubt != nil {
		s.checkDoubt()
	}
}

// askSeal asks for the seal of the servers, as the last request. The server that is asked asks
// the others one after the other, so one that is slow can hold it up for longer than the
// limit. That says nothing about the server that was asked, and the next one would wait too.
func (s *statusRun) askSeal() {
	s.cluster.sealErr = s.get(sealPath, "", rightOperator, &s.cluster.seal)
}

// checkDoubt looks whether the cluster refused every request with a token that is perhaps
// none.
func (s *statusRun) checkDoubt() {
	c := &s.cluster
	errs := []*error{&c.membersErr, &c.healthErr, &c.clientsErr}
	for _, err := range errs {
		if _, ok := errors.AsType[*rightError](*err); !ok {
			return
		}
	}
	c.tokenErr = c.tokenDoubt
	if !c.tokenExpired {
		return
	}
	c.noToken = &levelError{LevelUnknown, "the ACL token expired"}
	for _, err := range append(errs, &c.backupsErr, &c.stackMarkErr) {
		*err = c.noToken
	}
}

// requestToken is the token of the requests, or why there is none.
func (s *statusRun) requestToken(token string) (string, error) {
	acl := s.plan.Security.ACL
	if token != "" || acl == nil || !acl.Enabled {
		s.reading.keepSecret(token)
		return token, nil
	}
	token, err := s.storedToken()
	if err != nil {
		return "", err
	}
	if token == "" {
		return "", &levelError{LevelUnknown, "no token"}
	}
	s.reading.keepSecret(token)
	return token, nil
}

// checkToken finds out whether the cluster accepts the token. An answer that does not tell is
// left to the requests that follow.
func (s *statusRun) checkToken() {
	c := &s.cluster
	var self struct {
		Type           string
		ExpirationTime *time.Time
	}
	err := s.get(selfPath, "", "", &self)
	if _, ok := errors.AsType[*rightError](err); ok {
		c.tokenErr = errors.New("the cluster does not accept it")
		c.noToken = &levelError{LevelUnknown, "the cluster does not accept the ACL token"}
		return
	}
	c.seesAll = err == nil && self.Type == "management"
	switch end := self.ExpirationTime; {
	case errors.Is(err, errNotFound):
		// The token of a workload is no ACL token, and has rights all the same.
		c.tokenDoubt = errors.New("the cluster does not know it, or it has no right that status needs")
	case err == nil && end != nil && !end.IsZero() && end.Before(s.now):
		// The servers keep a token for a while after its end, and refuse every request
		// with it. By the clock of this machine alone nobody can say that.
		c.tokenDoubt, c.tokenExpired = fmt.Errorf("it expired %s", ago(s.now.Sub(*end))), true
	}
}

// askLeader asks every server that runs who the leader is, side by side.
func (s *statusRun) askLeader(token string) {
	states := map[*target]*nodeState{}
	var ts []*target
	for _, n := range s.servers {
		if n.asked && n.running {
			states[n.target] = n
			ts = append(ts, n.target)
		}
	}
	s.eachNode(ts, func(t *target) {
		n := states[t]
		n.api = t.cli(s.Runner, token)
		n.leaderErr = errors.New("a fault of norca-deployer") // when the next line panics
		n.leaderErr = s.ask(n, leaderPath+"?stale", "", &n.leader)
	})
	for _, t := range ts {
		if n := states[t]; n.leaderErr == nil {
			s.cluster.api = append(s.cluster.api, n)
		}
	}
	// A command takes much longer to start on Windows.
	last := func(n *nodeState) int {
		switch {
		case n.leader == "":
			return 2
		case n.isWindows():
			return 1
		}
		return 0
	}
	slices.SortStableFunc(s.cluster.api, func(a, b *nodeState) int { return last(a) - last(b) })
	if len(s.cluster.api) > 0 {
		s.cluster.leader = s.cluster.api[0].leader
	}
}

var errNotFound = errors.New("HTTP 404")

// ask sends a request to a server and reads its answer into v. An error of the server is
// a *httpError, or a *rightError with right.
func (s *statusRun) ask(n *nodeState, path, right string, v any) error {
	// The private files and the call have one limit together.
	cli := *n.api
	cli.conn = connector.AsOne(cli.conn)
	api := rightAPI{remoteAPI{cli: &cli, reads: statusReads}, right, s.redactor}
	status, out, err := api.API(s.ctx, http.MethodGet, path, nil)
	n.api.secured = cli.secured
	switch {
	case s.ctx.Err() != nil:
		return errInterrupted
	case err != nil:
		return err
	case status == http.StatusNotFound:
		return &answerError{errNotFound}
	case status == http.StatusTooManyRequests && strings.HasPrefix(path, healthPath):
		// A server is not healthy. The answer has them all.
	case status != http.StatusOK:
		err := fmt.Errorf("HTTP %d: %s", status, s.foreign(strings.TrimSpace(out)))
		if status >= http.StatusInternalServerError {
			return &serverError{err}
		}
		return &answerError{err}
	}
	if err := json.Unmarshal([]byte(out), v); err != nil {
		return &answerError{fmt.Errorf("an answer that cannot be read: %w", err)}
	}
	return nil
}

// answerError is the answer of a server that is an error: another server is not asked then.
type answerError struct{ err error }

func (e *answerError) Error() string { return e.err.Error() }
func (e *answerError) Unwrap() error { return e.err }

// serverError is an answer that tells of a fault of the server that sent it, and nothing of the
// cluster: another server may know more.
type serverError struct{ err error }

func (e *serverError) Error() string { return e.err.Error() }
func (e *serverError) Unwrap() error { return e.err }

// get asks the first server, and the next one when that does not answer any more, or has a fault.
// One with a fault is asked last from then on: its next answer may be right. query has no question
// mark. right is what the request needs a token for.
func (s *statusRun) get(path, query, right string, v any) error {
	c := &s.cluster
	if c.noServer != nil {
		return c.noServer
	}
	if right != "" && c.noToken != nil {
		return c.noToken
	}
	// Without a leader each server answers with what it has. The seal has no leader.
	if c.leader == "" {
		query = strings.TrimPrefix(query+"&stale", "&")
	}
	if query != "" {
		path += "?" + query
	}
	var fault error // the first one
	for range len(c.api) {
		n := c.api[0]
		err := s.ask(n, path, right, v)
		if err == nil {
			return nil
		}
		if _, ok := errors.AsType[*serverError](err); ok {
			fault, n.failed = cmp.Or(fault, err), cmp.Or(n.failed, err)
			c.api = append(slices.Clone(c.api[1:]), n)
			continue
		}
		_, isAnswer := errors.AsType[*answerError](err)
		_, isRight := errors.AsType[*rightError](err)
		if isAnswer || isRight || s.ctx.Err() != nil || (strings.HasPrefix(path, sealPath) && connector.OfReading(err)) {
			return err
		}
		n.stopped = err
		if c.api = c.api[1:]; len(c.api) == 0 {
			c.noServer = fmt.Errorf("no server answers any more: %w", err)
			return c.noServer
		}
	}
	return fault
}

// askClients reads the node list, and which of the clients that the plan does not have come
// from node scaling.
func (s *statusRun) askClients() {
	c := &s.cluster
	if c.clients, c.clientsErr = s.clientList(""); c.clientsErr != nil {
		return
	}
	c.clientsByName, c.entries = map[string]*clientStub{}, map[entryKey]int{}
	c.clientsByAddress = make(map[netip.Addr]*clientStub, len(c.clients))
	for i := range c.clients {
		n := &c.clients[i]
		c.entries[entryKey{n.Name, n.Status == "down"}]++
		if old := c.clientsByName[n.Name]; old == nil || newer(n, old) {
			c.clientsByName[n.Name] = n
		}
		addr := ipOf(n.Address)
		if old := c.clientsByAddress[addr]; old == nil || newer(n, old) {
			c.clientsByAddress[addr] = n
		}
	}
	ours := map[string]bool{} // the names of the entries that the nodes of the plan have
	for _, n := range s.clientNodes() {
		if stub := s.client(n); stub != nil {
			ours[stub.Name] = true
		}
	}
	for i := range c.clients {
		n := &c.clients[i]
		// A machine that was installed again leaves its old entry behind for a day.
		if !ours[n.Name] && c.clientsByName[n.Name] == n {
			c.others = append(c.others, n)
		}
	}
	if len(c.others) == 0 {
		return
	}
	if c.scaled, c.scaledErr = s.clientIDs(scaledFilter); c.scaledErr == nil && len(c.scaled) > 0 {
		c.joins, c.scaledErr = s.clientIDs(joinFilter)
	}
}

// newer says which of two entries of a machine is the one that counts: the one that lives,
// else the one that changed last.
func newer(a, b *clientStub) bool {
	if down := b.Status == "down"; down != (a.Status == "down") {
		return down
	}
	return a.ModifyIndex > b.ModifyIndex
}

// clientNodes are the nodes of the plan that run a client.
func (s *statusRun) clientNodes() []*nodeState {
	return slices.DeleteFunc(slices.Concat(s.servers, s.clients), func(n *nodeState) bool { return !n.needsClient() })
}

func (s *statusRun) clientList(filter string) ([]clientStub, error) {
	return nodeList(filter, func(query string, page any) error { return s.get(nodesPath, query, rightNodes, page) })
}

// nodeList reads the node list, a page at a time. The next page starts behind the last ID,
// as the servers sort by it.
func nodeList(filter string, get func(query string, page any) error) ([]clientStub, error) {
	var res []clientStub
	q := url.Values{"per_page": {strconv.Itoa(nodesPerPage)}}
	if filter != "" {
		q.Set("filter", filter)
	}
	for {
		var page []clientStub
		if err := get(q.Encode(), &page); err != nil {
			return nil, err
		}
		if len(res) > 0 && len(page) > 0 && page[0].ID <= res[len(res)-1].ID {
			return nil, errors.New("the servers sent the same page of the node list again")
		}
		res = append(res, page...)
		if len(page) != nodesPerPage {
			return res, nil
		}
		q.Set("next_token", page[len(page)-1].ID+"0")
	}
}

func (s *statusRun) clientIDs(filter string) (map[string]bool, error) {
	list, err := s.clientList(filter)
	res := make(map[string]bool, len(list))
	for i := range list {
		res[list[i].ID] = true
	}
	return res, err
}

// agentName is the name of the agent of a node, "" when nobody knows it. Without a hostname in
// the plan it is the name of the machine.
func (n *nodeState) agentName() string { return cmp.Or(n.node.Hostname, n.name) }

// address is the IP address of a node in the cluster, invalid when nobody knows it: the plan
// can have a name of the DNS, or a network card of a node that was never read.
func (s *statusRun) address(n *nodeState) netip.Addr {
	if _, ok := s.plan.AddressCard(n.node); ok && n.node.FoundAddress == "" {
		return netip.Addr{}
	}
	return ipOf(n.node.Address())
}

// ipOf reads an IP address, which can have a port behind it. A text that is none gives an
// invalid one. An IPv6 address has more than one form, so the texts are not compared.
func ipOf(text string) netip.Addr {
	if host, _, err := net.SplitHostPort(text); err == nil {
		text = host
	}
	addr, _ := netip.ParseAddr(text)
	return addr.Unmap()
}

// errNoName is why nothing can be told about a node that the servers may well know.
var errNoName = &levelError{LevelUnknown, "the plan has no hostname and no IP address for it, and the node did not say its name"}

// canBeFound says whether a node can be told from the others in an answer of the servers.
func (s *statusRun) canBeFound(n *nodeState) bool {
	return n.agentName() != "" || s.address(n).IsValid()
}

// client is the entry of a node of the plan in the node list, nil without one. The agent has the
// address of the plan, and machines of one image often have one name. So the name that a machine
// says counts only when the plan has neither a hostname nor an address.
func (s *statusRun) client(n *nodeState) *clientStub {
	c := &s.cluster
	if addr := s.address(n); n.node.Hostname == "" && addr.IsValid() {
		return c.clientsByAddress[addr]
	}
	return c.clientsByName[n.agentName()]
}

// isServer says whether a server of the plan is the one that the servers call name, which
// can have the region at its end. So can a hostname. A server that is in Raft and that the
// others do not see has no name.
func (s *statusRun) isServer(n *nodeState, name, address string) bool {
	if want := n.agentName(); want != "" && (name == want || name == want+"."+s.plan.Metadata.Region) {
		return true
	}
	addr := s.address(n)
	return (n.node.Hostname == "" || name == "") && addr.IsValid() && addr == ipOf(address)
}

// agentVersion is the version of the agent that runs on a node.
func (s *statusRun) agentVersion(n *nodeState) (string, error) {
	c := &s.cluster
	unknown := errors.New("the servers do not know the node")
	version := ""
	if n.isMaster {
		if c.membersErr != nil {
			return "", c.membersErr
		}
		i := slices.IndexFunc(c.members, func(m member) bool { return s.isServer(n, m.Name, m.address()) })
		switch {
		case i < 0 && !s.canBeFound(n):
			return "", errNoName
		case i < 0:
			return "", unknown
		}
		version = c.members[i].Tags["norca_vsn"]
	} else {
		if c.clientsErr != nil {
			return "", c.clientsErr
		}
		stub := s.client(n)
		switch {
		case stub == nil && !s.canBeFound(n):
			return "", errNoName
		case stub == nil:
			return "", unknown
		}
		version = stub.Attributes["norca.version"]
	}
	if version == "" {
		return "", errors.New("the servers do not have it")
	}
	return version, nil
}

// serverName is the name of the server with an address, or the address. The members tell it,
// and the addresses of the plan when nobody may ask for them.
func (s *statusRun) serverName(address string) string {
	name := address
	for _, n := range s.servers {
		if addr := s.address(n); addr.IsValid() && addr == ipOf(address) {
			name = config.NodeKey(n.node)
		}
	}
	for i := range s.cluster.members {
		if m := &s.cluster.members[i]; m.address() == address {
			name = strings.TrimSuffix(m.Name, "."+s.plan.Metadata.Region)
		}
	}
	return name
}

func (s *statusRun) hasStack() bool { return s.plan.Rigger != nil && s.plan.Rigger.HasStack() }

func (s *statusRun) serverLines() []StatusLine {
	c := &s.cluster
	res := []StatusLine{}
	line := func(kind, name, level, format string, args ...any) {
		res = append(res, StatusLine{Level: level, Kind: kind, Name: name, Detail: fmt.Sprintf(format, args...)})
	}
	if c.tokenErr != nil {
		line("acl_token", "ACL token", LevelWarn, "%v", c.tokenErr)
	}
	s.leaderLine(line)
	res = append(res, s.peersLine())
	tolerance := fmt.Sprintf("%d servers can fail", c.health.FailureTolerance)
	if c.health.FailureTolerance == 1 {
		tolerance = "1 server can fail"
	}
	switch {
	case c.healthErr != nil:
		line("autopilot", "autopilot", levelOf(c.healthErr), "%v", c.healthErr)
	case !c.health.Healthy:
		line("autopilot", "autopilot", LevelWarn, "not healthy, %s", tolerance)
	default:
		line("autopilot", "autopilot", LevelOK, "healthy, %s", tolerance)
	}
	if c.stackMarkErr != nil && s.hasStack() {
		line("rigger_stack", "Rigger stack", levelOf(c.stackMarkErr), "%v", c.stackMarkErr)
	} else if c.stackMark != nil {
		line("rigger_stack", "Rigger stack", LevelWarn, "an apply leaves it out: %s", c.stackMark.waits())
	}
	for _, n := range s.servers {
		res = append(res, s.serverLine(n))
	}
	for i := range c.health.Servers {
		if slices.ContainsFunc(s.servers, func(n *nodeState) bool { return !s.canBeFound(n) }) {
			break // each of them can be one that the plan has
		}
		h := &c.health.Servers[i]
		if !slices.ContainsFunc(s.servers, func(n *nodeState) bool { return s.isServer(n, h.Name, h.Address) }) {
			d := lineDraft{Kind: "server", Name: cmp.Or(strings.TrimSuffix(h.Name, "."+s.plan.Metadata.Region), h.Address)}
			if h.Name == "" && slices.ContainsFunc(s.servers, func(n *nodeState) bool { return !s.address(n).IsValid() }) {
				d.say(LevelWarn, "the other servers do not know its name")
			} else {
				d.say(LevelWarn, "it is not in the plan")
			}
			s.sayHealth(&d, h, nil)
			res = append(res, d.line())
		}
	}
	return res
}

// peersLine compares the servers of Raft with those of the plan.
func (s *statusRun) peersLine() StatusLine {
	c := &s.cluster
	d := lineDraft{Kind: "peers", Name: "peers"}
	if c.peersErr != nil {
		d.say(levelOf(c.peersErr), "%v", c.peersErr)
		return d.line()
	}
	var strangers []string
	allKnown := true
	for _, address := range c.peers {
		known, certain := s.inPlan(address)
		if !known && certain {
			strangers = append(strangers, s.serverName(address))
		}
		allKnown = allKnown && known
	}
	text := strings.Join(strangers, ", ") + " is not in the plan"
	if len(strangers) > 1 {
		text = strings.Join(strangers, ", ") + " are not in the plan"
	}
	switch want := len(s.servers); {
	case len(c.peers) != want:
		servers := "servers"
		if want == 1 {
			servers = "server"
		}
		d.say(LevelWarn, "%d, the plan has %d %s", len(c.peers), want, servers)
		if len(strangers) > 0 {
			d.say(LevelWarn, "%s", text)
		}
	case len(strangers) > 0:
		d.say(LevelWarn, "%d, but %s", want, text)
	case !allKnown:
		d.say(LevelOK, "%d, as many as in the plan", want)
	default:
		d.say(LevelOK, "%d, as in the plan", want)
	}
	return d.line()
}

// inPlan says whether the plan has the server with an address in Raft. That is certain when
// the plan tells the addresses, or when the servers name it.
func (s *statusRun) inPlan(address string) (known, certain bool) {
	addresses, names := true, true
	for _, n := range s.servers {
		addr := s.address(n)
		if addr.IsValid() && addr == ipOf(address) {
			return true, true
		}
		addresses = addresses && addr.IsValid()
		names = names && s.canBeFound(n)
	}
	for i := range s.cluster.members {
		m := &s.cluster.members[i]
		if m.address() == address {
			return slices.ContainsFunc(s.servers, func(n *nodeState) bool { return s.isServer(n, m.Name, address) }), names
		}
	}
	return false, addresses
}

func (s *statusRun) leaderLine(line func(kind, name, level, format string, args ...any)) {
	c := &s.cluster
	var seen []string // the leaders that the servers see
	for _, n := range s.servers {
		if n.leaderErr == nil && n.leader != "" && !slices.Contains(seen, n.leader) {
			seen = append(seen, n.leader)
		}
	}
	switch {
	case len(seen) > 1:
		var views []string
		for _, n := range s.servers {
			if n.leaderErr == nil && n.leader != "" {
				views = append(views, config.NodeKey(n.node)+" sees "+s.serverName(n.leader))
			}
		}
		line("leader", "leader", LevelWarn, "the servers do not agree: %s", strings.Join(views, ", "))
	case len(seen) == 1:
		line("leader", "leader", LevelOK, "%s", s.serverName(seen[0]))
	case s.ctx.Err() != nil:
		line("leader", "leader", LevelUnknown, interruptedText)
	case c.noServer != nil && !slices.ContainsFunc(s.servers, func(n *nodeState) bool { return n.api != nil && n.leaderErr == nil }):
		line("leader", "leader", LevelError, "%v", c.noServer)
	default:
		line("leader", "leader", LevelError, "the servers have no leader")
	}
}

// neverInstalled says that no apply was on a node that the plan has.
func (s *statusRun) neverInstalled(n *nodeState) bool {
	return s.installed != nil && s.installed.Nodes[config.NodeKey(n.node)] == nil && !n.running
}

func (s *statusRun) serverLine(n *nodeState) StatusLine {
	c := &s.cluster
	d := lineDraft{Kind: "server", Name: config.NodeKey(n.node), Host: n.node.Host}
	no := s.noNode(n)
	switch {
	case s.neverInstalled(n) && no == nil:
		d.say(LevelUnknown, "no apply has installed Norca here")
		return d.line()
	case no != nil:
		d.say(LevelUnknown, "%v", no)
	case !n.running:
		d.say(LevelError, "its agent does not run")
	case errors.Is(n.leaderErr, errInterrupted):
		d.say(LevelUnknown, "%v", n.leaderErr)
		return d.line()
	case n.leaderErr != nil:
		d.say(LevelError, "its agent does not answer: %v", n.leaderErr)
	case n.stopped != nil:
		d.say(LevelError, "its agent stopped to answer: %v", n.stopped)
	case n.leader == "":
		d.say(LevelError, "sees no leader")
	case c.healthErr != nil:
		d.say(LevelOK, "sees the leader")
	}
	if n.failed != nil {
		d.say(LevelError, "its agent answers with an error: %v", n.failed)
	}
	if (c.healthErr == nil || c.sealErr == nil) && !s.canBeFound(n) {
		if no == nil {
			d.say(LevelUnknown, "health and seal: %v", errNoName)
		}
		return d.line()
	}
	if c.healthErr == nil {
		i := slices.IndexFunc(c.health.Servers, func(h serverHealth) bool { return s.isServer(n, h.Name, h.Address) })
		if i < 0 {
			d.say(LevelError, "the servers do not know it")
		} else {
			s.sayHealth(&d, &c.health.Servers[i], n)
		}
	}
	if c.sealErr == nil {
		s.saySeal(&d, n)
	}
	// Why nothing is known of the health and the seal is said once, but for a node
	// that says already that it does not answer, and a cluster without a leader.
	if no != nil || (n.stopped != nil && c.noServer != nil) {
		return d.line()
	}
	said := func(err error) bool { return err != nil && n.failed != nil && err.Error() == n.failed.Error() }
	healthErr, sealErr := c.healthErr, c.sealErr
	if (c.leader == "" && c.noToken == nil) || said(healthErr) {
		healthErr = nil
	}
	if said(sealErr) {
		sealErr = nil
	}
	switch {
	case healthErr != nil && sealErr != nil && healthErr.Error() == sealErr.Error():
		d.say(levelOf(healthErr), "health and seal: %v", sealErr)
	default:
		if healthErr != nil {
			d.say(levelOf(healthErr), "health: %v", healthErr)
		}
		if sealErr != nil {
			d.say(levelOf(sealErr), "seal: %v", sealErr)
		}
	}
	return d.line()
}

// sayHealth tells what autopilot has about a server. n is nil for one that the plan does not
// have.
func (s *statusRun) sayHealth(d *lineDraft, h *serverHealth, n *nodeState) {
	d.Leader, d.Voter, d.Healthy = &h.Leader, &h.Voter, &h.Healthy
	switch {
	case h.SerfStatus != "alive":
		level := LevelError
		if n == nil {
			level = LevelWarn
		}
		d.say(level, "the other servers do not reach it (%s)", cmp.Or(h.SerfStatus, "none"))
	case !h.Healthy:
		d.say(LevelWarn, "not healthy")
	}
	if h.ClockDiffers {
		d.say(LevelWarn, "its clock differs from that of the leader by %s", h.ClockAhead)
	}
	if h.Leader {
		d.say(LevelOK, "leader")
	}
	if h.Voter {
		d.say(LevelOK, "voter")
	} else {
		d.say(LevelOK, "no voter (%s)", cmp.Or(h.Role, "unknown"))
	}
}

func (s *statusRun) saySeal(d *lineDraft, n *nodeState) {
	list := s.cluster.seal.Servers
	i := slices.IndexFunc(list, func(x sealStatus) bool { return s.isServer(n, x.Name, x.Address) })
	if i < 0 {
		d.say(LevelWarn, "seal: the servers do not know it")
		return
	}
	x := &list[i]
	if x.Error != "" {
		d.say(LevelWarn, "seal: %s", s.foreign(x.Error))
		return
	}
	d.Sealed = &x.Sealed
	switch {
	case x.Sealed && x.Threshold > 0:
		d.say(LevelError, "sealed (%d of %d shares entered)", x.Progress, x.Threshold)
	case x.Sealed:
		d.say(LevelError, "sealed")
	default:
		d.say(LevelOK, "not sealed")
	}
	switch {
	case x.Sealed:
	case x.SecretCoreRecovery:
		d.say(LevelWarn, "the secret store needs a recovery")
	case x.SecretCoreInitialized && x.SecretCoreSealed:
		d.say(LevelWarn, "the secret store is sealed")
	}
}

func (s *statusRun) clientLines() []StatusLine {
	c := &s.cluster
	res := []StatusLine{}
	nodes := s.clientNodes()
	if len(nodes) == 0 {
		return res
	}
	if c.clientsErr != nil {
		return append(res, StatusLine{Level: levelOf(c.clientsErr), Kind: "client", Detail: c.clientsErr.Error()})
	}
	for _, n := range nodes {
		d := lineDraft{Kind: "client", Name: config.NodeKey(n.node), Host: n.node.Host}
		stub := s.client(n)
		switch {
		case stub != nil:
			sayClient(&d, stub, "")
			s.sayEntries(&d, stub)
		case s.neverInstalled(n) && (n.asked || n.leftOut):
			d.say(LevelUnknown, "no apply has installed Norca here")
		case !s.canBeFound(n) && n.leftOut:
			d.say(LevelUnknown, "the plan has no hostname and no IP address for it, and with --limit it was not asked for its name")
		case !s.canBeFound(n):
			d.say(LevelUnknown, "%v", errNoName)
		default:
			d.say(LevelError, "the servers do not know it")
		}
		res = append(res, d.line())
	}
	return res
}

// sayClient tells the status and the eligibility of a client. prefix says where one comes
// from that the plan does not have. Those of node scaling start, drain and go all the time.
func sayClient(d *lineDraft, n *clientStub, prefix string) {
	d.ID, d.Status, d.Eligibility = n.ID, n.Status, n.SchedulingEligibility
	eligibility, level := n.SchedulingEligibility, LevelOK
	if n.Drain {
		eligibility = "draining"
	}
	moves := d.Kind == "scaled_node"
	if eligibility != "eligible" && !moves {
		level = LevelWarn
	}
	switch n.Status {
	case "ready":
	case "initializing":
		if !moves {
			level = LevelWarn
		}
	case "down", "disconnected":
		level = LevelError
	default:
		level = LevelWarn
	}
	if prefix != "" && level == LevelError {
		level = LevelWarn // nobody promised that the machine stays
	}
	d.say(level, "%s%s, %s", prefix, n.Status, eligibility)
}

// sayEntries tells of the entries that have the name of a client too. A machine that was
// installed again leaves one behind that is down. Two that live are two machines.
func (s *statusRun) sayEntries(d *lineDraft, n *clientStub) {
	for _, down := range []bool{false, true} {
		more := s.cluster.entries[entryKey{n.Name, down}]
		if down == (n.Status == "down") {
			more--
		}
		entries := "entries"
		if more == 1 {
			entries = "entry"
		}
		switch {
		case more <= 0:
		case down:
			d.say(LevelOK, "and %d more %s of this name, down", more, entries)
		default:
			d.say(LevelWarn, "%d more %s of this name, not down", more, entries)
		}
	}
}

func (s *statusRun) otherLines() []StatusLine {
	c := &s.cluster
	res := []StatusLine{}
	// A node of the plan that cannot be found is perhaps one of these.
	hidden := slices.ContainsFunc(s.clientNodes(), func(n *nodeState) bool { return !s.canBeFound(n) })
	for _, n := range c.others {
		d := lineDraft{Name: n.Name, Host: n.Address}
		switch {
		case c.scaledErr != nil:
			d.Kind = "other_node"
			d.say(levelOf(c.scaledErr), "whether node scaling made it: %v", c.scaledErr)
			sayClient(&d, n, "")
		case c.scaled[n.ID]:
			d.Kind = "scaled_node"
			sayClient(&d, n, "node scaling, ")
		case s.wasInstalled(n.Name):
			d.Kind = "joined_node"
			sayClient(&d, n, "installed by an apply, ")
		case hidden:
			d.Kind = "other_node"
			sayClient(&d, n, "perhaps a node of the plan without a hostname, ")
		default:
			d.Kind = "joined_node"
			sayClient(&d, n, "joined by hand, ")
		}
		s.sayEntries(&d, n)
		res = append(res, d.line())
	}
	slices.SortFunc(res, func(a, b StatusLine) int { return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID)) })
	return res
}

func (s *statusRun) wasInstalled(name string) bool {
	// The name can also be the address of a node that was installed without a hostname.
	return s.installed != nil && len(s.installed.KeysOf(&config.NodeConfig{Host: name})) > 0
}

func (s *statusRun) backupLines() []StatusLine {
	res := []StatusLine{}
	if s.plan.Backup == nil {
		return res
	}
	d := lineDraft{Kind: "backup", Name: "last backup"}
	if !s.plan.Backup.Enabled {
		d.say(LevelOK, "not asked: the plan has the backups off")
		return append(res, d.line())
	}
	c := &s.cluster
	if c.backupsErr != nil {
		d.say(levelOf(c.backupsErr), "%v", c.backupsErr)
		return append(res, d.line())
	}
	schedule := &c.backups.Schedule
	last, ahead := s.lastBackup()
	if !schedule.Enabled {
		d.say(LevelWarn, "the servers have the backups of the schedule off, the plan has them on")
	}
	if last == nil {
		d.say(LevelWarn, "there is no backup yet")
	} else {
		s.sayBackup(&d, last, schedule)
	}
	switch {
	case ahead == 1:
		d.say(LevelOK, "one that is dated ahead is left out")
	case ahead > 1:
		d.say(LevelOK, "%d that are dated ahead are left out", ahead)
	}
	if schedule.Overdue {
		d.say(LevelWarn, "the next one is overdue")
	}
	if schedule.SigningKeyMissing {
		d.say(LevelWarn, "the servers have no key to sign backups, and signed them before")
	}
	return append(res, d.line())
}

// lastBackup is the newest backup, nil without one, and how many are left out because a clock
// that was ahead dated them: their time says nothing about which one is the newest. When all
// of them look so and the servers do not say it, the clock of this machine is behind.
func (s *statusRun) lastBackup() (last *backupRecord, ahead int) {
	named := s.cluster.backups.Schedule.DatedAheadID
	var first *backupRecord
	for i := range s.cluster.backups.Backups {
		b := &s.cluster.backups.Backups[i]
		switch {
		case b.Status == "deleting":
		case b.ID == named, b.StartedAt.After(s.now.Add(clockLimit)):
			ahead++
			if first == nil {
				first = b
			}
		case last == nil:
			last = b
		}
	}
	if last == nil && named == "" && first != nil {
		return first, 0
	}
	return last, ahead
}

func (s *statusRun) sayBackup(d *lineDraft, b *backupRecord, schedule *backupSchedule) {
	at := b.CompletedAt
	if at.IsZero() {
		at = b.StartedAt
	}
	at = at.UTC()
	d.ID, d.Status, d.Time = b.ID, b.Status, &at
	level := LevelError
	switch b.Status {
	case "complete":
		level = LevelOK
	case "partial":
		level = LevelWarn
	}
	text := b.Status + ", " + ago(s.now.Sub(at))
	if level != LevelOK && b.StatusDescription != "" {
		text += ": " + s.foreign(b.StatusDescription)
	}
	d.say(level, "%s", text)
	if len(schedule.MissingKeys) > 0 {
		d.say(LevelWarn, "it lacks keys that its state needs")
	}
	never := schedule.LastSuccess.IsZero()
	switch {
	case never && schedule.Enabled:
		d.say(worse(level, LevelWarn), "no backup of the schedule was good until now")
	// The servers count one that lacks a file as good. It may be this one.
	case !never && level != LevelOK && schedule.LastSuccessID != b.ID:
		d.say(level, "the last good one of the schedule is from %s", ago(s.now.Sub(schedule.LastSuccess)))
	}
	if schedule.LastError != "" && !schedule.LastAttempt.Equal(b.StartedAt) {
		d.say(LevelWarn, "the last one of the schedule was not good, %s: %s", ago(s.now.Sub(schedule.LastAttempt)), s.foreign(schedule.LastError))
	}
}

// ago writes how long something is past.
func ago(d time.Duration) string {
	if d < time.Minute {
		return "less than a minute ago"
	}
	return roughly(d) + " ago"
}

// roughly writes a duration of at least a minute in its largest unit.
func roughly(d time.Duration) string {
	unit, n := "minute", int(d/time.Minute)
	switch {
	case d >= 48*time.Hour:
		unit, n = "day", int(d/(24*time.Hour))
	case d >= time.Hour:
		unit, n = "hour", int(d/time.Hour)
	}
	if n != 1 {
		unit += "s"
	}
	return fmt.Sprintf("%d %s", n, unit)
}
