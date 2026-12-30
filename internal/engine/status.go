// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The levels of a StatusLine, from the best to the worst. LevelUnknown is for what
// nobody gave the means to look at, or what cannot be known in a cluster that is well. What
// is not known because something fails is worse.
const (
	LevelOK      = "ok"
	LevelUnknown = "unknown"
	LevelWarn    = "warn"
	LevelError   = "error"
)

var levels = []string{LevelOK, LevelUnknown, LevelWarn, LevelError}

func worse(a, b string) string {
	if slices.Index(levels, b) > slices.Index(levels, a) {
		return b
	}
	return a
}

// levelError is why something is not known, with the level that this has.
type levelError struct{ level, reason string }

func (e *levelError) Error() string { return e.reason }

// levelOf is the level of a line that has nothing but the reason why it says nothing. It is
// LevelUnknown only when nobody gave the means to look: no token, or one without the right.
// A server that does not answer as it should is an error: a cluster that cannot be asked must
// not look like one that is well.
func levelOf(err error) string {
	if e, ok := errors.AsType[*levelError](err); ok {
		return e.level
	}
	if _, ok := errors.AsType[*rightError](err); ok || errors.Is(err, errInterrupted) {
		return LevelUnknown
	}
	return LevelError
}

// sideLevelOf is levelOf for a thing that another line tells too, or that matters less.
func sideLevelOf(err error) string {
	if level := levelOf(err); level != LevelError {
		return level
	}
	return LevelWarn
}

// statusLimit is how long a status waits for one answer of a node.
var statusLimit = 10 * time.Second

// StatusLine says how one thing is. It has no secret. The fields after Detail are the
// facts behind it, as far as they are known.
type StatusLine struct {
	Level string
	// Kind says what the line is about: node, addresses (one that two nodes have),
	// installed_nodes (the list of them on this machine); acl_token, leader, peers, autopilot,
	// server; client; scaled_node, joined_node, other_node (when it cannot be told
	// which of the two); cluster_ca, ca_rotation, ca_copy, node_ca,
	// libvirt_ca, link_root, node_certificate, local_certificate, scaled_certificate,
	// join_record; backup.
	Kind string
	// Name is empty when the line is about the whole section.
	Name   string
	Detail string

	Host, Role string
	// Reached, Running and RestartPending are of a node: it was reached, its service
	// runs, and an apply left the restart of the agent open.
	Reached, Running, RestartPending *bool
	// The versions of the plan, of the program on the node, and of the agent that runs. The
	// plan has one only for a release that is downloaded.
	VersionPlan, VersionFile, VersionAgent string
	// Leader, Voter, Healthy and Sealed are of a server.
	Leader, Voter, Healthy, Sealed *bool
	// Status and Eligibility are those of a client in the node list. Status is that of
	// a backup too.
	Status, Eligibility string
	// ID is that of a client or of a backup.
	ID string
	// End is the end of a certificate. Time is that of the last backup, and of the last
	// change of a join record.
	End, Time *time.Time
}

// clockLimit is how far the clock of a node may be from the one of this machine. With more
// one of the two is wrong, and so is perhaps what the lines say about the ends of the
// certificates.
const clockLimit = 5 * time.Minute

// StatusReport is how a cluster is, by the sections of the command status.
type StatusReport struct {
	// Level is the worst one of all lines.
	Level string

	Nodes, Servers, Clients, OtherNodes, Certificates, Backup []StatusLine

	// Warnings are about this machine and not about the cluster: the certificate for a login
	// that ends soon. They do not count for Level.
	Warnings []string
}

func (s *StatusReport) sections() []*[]StatusLine {
	return []*[]StatusLine{&s.Nodes, &s.Servers, &s.Clients, &s.OtherNodes, &s.Certificates, &s.Backup}
}

// lineDraft collects what there is to say in a line. What is worse comes first.
type lineDraft struct {
	StatusLine

	said []saying
}

type saying struct{ level, text string }

func (d *lineDraft) say(level, format string, args ...any) {
	d.said = append(d.said, saying{level, fmt.Sprintf(format, args...)})
}

func (d *lineDraft) line() StatusLine {
	res := d.StatusLine
	res.Level = LevelOK
	slices.SortStableFunc(d.said, func(a, b saying) int { return slices.Index(levels, b.level) - slices.Index(levels, a.level) })
	var text strings.Builder
	for i, s := range d.said {
		res.Level = worse(res.Level, s.level)
		switch {
		case i == 0:
		case d.said[i-1].level == LevelOK:
			text.WriteString(", ")
		default:
			text.WriteString("; ")
		}
		text.WriteString(s.text)
	}
	res.Detail = text.String()
	return res
}

// nodeState is what a node said about itself.
type nodeState struct {
	*target

	// asked: the node was asked to the end.
	asked      bool
	running    bool
	version    string
	versionErr error
	// name is that of the machine, "" when the node did not say it.
	name string
	// clockOff is how far its clock is ahead of the one of this machine, below 0 when it
	// is behind.
	clockOff   time.Duration
	pending    bool
	pendingErr error
	// port is what the server knows of an RPC port that a restore closed. portOurs: this
	// directory knows that the restore is over.
	port     *firewall.Closed
	portOurs bool
	portErr  error
	cert     *x509.Certificate
	certErr  error
	// cards are the addresses of its network cards, if the plan names one for its address.
	cards    []cardAddress
	cardsErr error
	// api is the CLI of a server, and leader what the server says of the leader.
	api       *remoteCLI
	leader    string
	leaderErr error
	// stopped is why a server that answered at first is not asked any more, and failed its first
	// answer that tells of a fault of its own.
	stopped, failed error
}

// statusRun is a run of Status.
type statusRun struct {
	*Runner

	ctx              context.Context
	now              time.Time
	servers, clients []*nodeState
	cluster          clusterState
	report           *StatusReport
	// listLine is there when the list of the installed nodes cannot be used.
	listLine *StatusLine
	// addressLines are about addresses that more than one node has.
	addressLines []StatusLine
	// sharedDiskErrs are the disks that two nodes see, by the key of a node.
	sharedDiskErrs map[string][]error
	// unknownDisksErr is why an apply takes no new disk now.
	unknownDisksErr error
}

// Status says how the nodes, the cluster and the certificates are. It changes nothing: not
// on a node, not in the cluster, and not in the directory of the plan. token is that of the
// requests to the servers; "" is the management token of the deployer. A runner does this
// once.
//
// What is wrong or cannot be told is a line. The error is a fault of this machine, or the end
// of ctx, with what was read until then.
func (r *Runner) Status(ctx context.Context, token string) (*StatusReport, error) {
	if err := r.openReadOnly(ctx); err != nil {
		return nil, err
	}
	defer r.closeReadOnly()
	r.reading.limit = statusLimit
	s := &statusRun{Runner: r, ctx: r.reading.ctx, now: time.Now(), report: &StatusReport{}}
	s.loadInstalled()
	s.report.Warnings = r.noteLogins(s.ctx)

	masters := r.targets(r.plan.Inventory.Masters, true)
	clients := r.targets(r.plan.Inventory.Clients, false)
	s.servers, s.clients = statesOf(masters), statesOf(clients)
	r.openBastions(s.ctx)
	s.askNodes(s.askedNodes())
	s.findAddresses(s.askedNodes())
	s.decideStorage(s.askedNodes())
	s.askCluster(token)
	s.report.Certificates = s.certificateLines() // it asks the servers too
	s.askSeal()

	s.report.Nodes = s.nodeLines()
	s.report.Servers = s.serverLines()
	s.report.Clients = s.clientLines()
	s.report.OtherNodes = s.otherLines()
	s.report.Backup = s.backupLines()
	s.clean()
	if err := s.ctx.Err(); err != nil {
		return s.report, fmt.Errorf("interrupted: %w", err)
	}
	return s.report, nil
}

// The longest texts, in characters: a text that somebody else wrote, a name, and all that a
// line says. An answer of a server can have megabytes, and is in the line of each node.
const (
	maxText   = 300
	maxName   = 200
	maxDetail = 1000
)

// cut makes a text shorter. The secrets must be out of it: a part of one is not found later.
func cut(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return fmt.Sprintf("%s... (%d more characters)", string(runes[:limit]), len(runes)-limit)
}

// foreign is a text of a server for a line.
func (s *statusRun) foreign(text string) string { return cut(s.redactor().text(text), maxText) }

// clean takes the secrets out of the report, cuts what is too long, and gives the report its
// level.
func (s *statusRun) clean() {
	out := s.redactor()
	s.report.Level = LevelOK
	for _, section := range s.report.sections() {
		for i := range *section {
			l := &(*section)[i]
			for _, text := range []*string{&l.Name, &l.VersionPlan, &l.VersionFile, &l.VersionAgent, &l.Status, &l.Eligibility, &l.ID, &l.Host} {
				if *text != "" {
					*text = cut(out.title(*text), maxName)
				}
			}
			l.Detail = cut(out.text(l.Detail), maxDetail)
			s.report.Level = worse(s.report.Level, l.Level)
		}
	}
}

// loadInstalled reads the list of the installed nodes. Without it the nodes of the plan can
// still be read, but the next apply does not run.
func (s *statusRun) loadInstalled() {
	inst, err := s.store.LoadInstalled(s.plan.Metadata.Region)
	if err != nil {
		s.listLine = &StatusLine{Level: LevelWarn, Kind: "installed_nodes", Name: "installed nodes", Detail: err.Error()}
		return
	}
	s.installed = inst
	if s.decom, s.unlisted, err = resolveDecommission(s.plan, inst); err != nil {
		s.decom = nil
		s.listLine = &StatusLine{Level: LevelWarn, Kind: "installed_nodes", Name: "decommission", Detail: err.Error()}
	}
}

// askedNodes are the nodes that the run connects: all of the plan, or with a limit the servers
// and the selected clients. The servers are needed for the lines about the cluster.
func (s *statusRun) askedNodes() []*nodeState {
	return slices.DeleteFunc(slices.Concat(s.servers, s.clients), func(n *nodeState) bool { return n.leftOut && !n.isMaster })
}

// ownNodes are the nodes that the lines of the nodes are about.
func (s *statusRun) ownNodes() []*nodeState {
	return slices.DeleteFunc(slices.Concat(s.servers, s.clients), func(n *nodeState) bool { return n.leftOut })
}

func statesOf(ts []*target) []*nodeState {
	res := make([]*nodeState, 0, len(ts))
	for _, t := range ts {
		res = append(res, &nodeState{target: t})
	}
	return res
}

// askNodes connects to the nodes and asks each of them.
func (s *statusRun) askNodes(nodes []*nodeState) {
	states := make(map[*target]*nodeState, len(nodes))
	ts := make([]*target, 0, len(nodes))
	for _, n := range nodes {
		states[n.target] = n
		ts = append(ts, n.target)
	}
	s.eachForwardedLast(ts, func(t *target) {
		if s.ctx.Err() != nil {
			t.err = s.ctx.Err()
			return
		}
		if t.err = s.openTarget(t); t.err == nil {
			s.askNode(states[t])
		}
	})
}

// findAddresses gives the nodes the addresses that were read on their network cards. The others
// get those of their last apply, by which the servers know them.
func (s *statusRun) findAddresses(asked []*nodeState) {
	s.addrs = newFoundAddresses()
	for _, n := range asked {
		card, ok := s.plan.AddressCard(n.node)
		if ok && n.asked && n.cardsErr == nil {
			s.addrs.take(config.NodeKey(n.node), card, n.cards)
		}
	}
	for _, problem := range s.fillAddresses() {
		s.addressLines = append(s.addressLines, StatusLine{Level: LevelWarn, Kind: "addresses", Name: "addresses", Detail: "an apply stops: " + problem})
	}
}

func (s *statusRun) askNode(n *nodeState) {
	n.running = n.drivers.Service.IsRunning(n.conn)
	n.askProgram()
	n.pending, n.pendingErr = n.conn.FileExists(restartMarker(n.target))
	if n.isMaster {
		n.port, n.portOurs, n.portErr = s.askClosedPort(n.conn, n.isWindows())
	}
	if s.plan.Security.TLSEnabled {
		n.cert, n.certErr = nodeCertificate(n.target)
	}
	if _, ok := s.plan.AddressCard(n.node); ok {
		n.cards, n.cardsErr = readCards(n.conn, n.isWindows())
	}
	n.storageErr = s.readStorage(n.target)
	// Each question takes no answer for "no".
	if err := connector.Answers(n.conn); err != nil {
		n.lost, n.err = true, err
		return
	}
	n.asked = true
}

var (
	versionRe  = regexp.MustCompile(`(?m)^Norca (v[0-9][0-9A-Za-z.+-]*)\s*$`)
	nameRe     = regexp.MustCompile(`(?m)^norca-name (\S+)\s*$`)
	timeRe     = regexp.MustCompile(`(?m)^norca-time ([0-9]+)\s*$`)
	identityRe = regexp.MustCompile(`norca-(name|time)[^\n]*\n`)
)

// The questions for the name of a machine, which is the name of an agent without one in its
// configuration, and for its time. They go before the version, in the same command.
const (
	askIdentity        = `echo "norca-name $(uname -n)"; echo "norca-time $(date +%s)"; `
	askIdentityWindows = `"norca-name $([System.Net.Dns]::GetHostName())"; "norca-time $([DateTimeOffset]::UtcNow.ToUnixTimeSeconds())"; `
)

// askProgram asks the program on a node for its version, and the machine for its name and its
// time.
func (n *nodeState) askProgram() {
	cmd, query := askIdentity+connector.ShellQuote(n.paths.BinDir+"/norca")+" version", connector.QueryStdout
	if n.isWindows() {
		cmd, query = askIdentityWindows+"& "+connector.PSQuote(n.paths.BinDir+`\norca.exe`)+" version", connector.Query
	}
	start := time.Now()
	out, err := query(n.conn, cmd)
	end := time.Now()
	if m := nameRe.FindStringSubmatch(out); m != nil {
		n.name = m[1]
	}
	if m := timeRe.FindStringSubmatch(out); m != nil {
		if sec, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			n.clockOff = outside(time.Unix(sec, 0), start.Add(-time.Second), end)
		}
	}
	if err != nil {
		n.versionErr = errors.New(identityRe.ReplaceAllString(err.Error(), ""))
		return
	}
	m := versionRe.FindStringSubmatch(out)
	if m == nil {
		n.versionErr = errors.New("the program does not say it")
		return
	}
	n.version = m[1]
}

// outside is how far a time is after to, or before from as a negative duration.
func outside(at, from, to time.Time) time.Duration {
	switch {
	case at.Before(from):
		return at.Sub(from)
	case at.After(to):
		return at.Sub(to)
	}
	return 0
}

// errNoCertificate says that a file was read and has no certificate.
var errNoCertificate = errors.New("has no certificate that can be read")

// nodeCertificate reads the certificate of a node, and not its key.
func nodeCertificate(t *target) (*x509.Certificate, error) {
	path, _ := t.nodeCertPaths()
	data, err := t.conn.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cert, err := parseCertificatePEM(data)
	if err != nil {
		return nil, fmt.Errorf("%s %w", path, errNoCertificate)
	}
	return cert, nil
}

func sameVersion(a, b string) bool { return strings.TrimPrefix(a, "v") == strings.TrimPrefix(b, "v") }

// withV writes a version as the program does.
func withV(version string) string {
	if version == "" {
		return ""
	}
	return "v" + strings.TrimPrefix(version, "v")
}

// interruptedText is what a line says about a thing that the end of the run left open.
const interruptedText = "interrupted"

var errInterrupted = errors.New(interruptedText)

func (s *statusRun) nodeLines() []StatusLine {
	res := []StatusLine{}
	for _, n := range s.ownNodes() {
		res = append(res, s.nodeLine(n))
	}
	res = append(res, s.addressLines...)
	if s.listLine != nil {
		res = append(res, *s.listLine)
	}
	if s.installed == nil || s.Selection != nil {
		return res
	}
	inPlan := map[string]bool{}
	for _, n := range slices.Concat(s.servers, s.clients) {
		inPlan[config.NodeKey(n.node)] = true
	}
	leaving := map[string]*config.NodeConfig{}
	for _, d := range s.decom {
		leaving[leavingKey(s.installed, d)] = &d.NodeConfig
	}
	for _, key := range s.installed.Keys() {
		if inPlan[key] {
			continue
		}
		e := s.installed.Nodes[key]
		d := lineDraft{Kind: "node", Name: key, Host: e.Node.Host, Role: e.Role}
		if n := leaving[key]; n == nil {
			d.say(LevelWarn, "an apply installed it, and it is not in the plan")
		} else if err := s.loginFault(n); err != nil {
			d.say(LevelError, "not read: the next apply cannot decommission it, as its SSH login cannot work: %v", err)
		} else {
			d.say(LevelUnknown, "not read: the next apply decommissions it")
		}
		res = append(res, d.line())
	}
	for _, n := range s.unlisted {
		if leavesByName(s.installed, n) {
			d := lineDraft{Kind: "node", Name: n.Hostname, Host: n.Host, Role: n.Role}
			d.say(LevelUnknown, "not read: the next apply decommissions it, if the cluster still has it")
			res = append(res, d.line())
		}
	}
	return res
}

// planVersion is the version that the plan promises. For a local file and for a package of
// the node release.version promises nothing: it is a free text, or the default of the loader.
func (s *statusRun) planVersion() string {
	switch s.plan.Release.Source {
	case config.ReleaseOfficial, config.ReleaseCustomURL:
		return s.plan.Release.Version
	}
	return ""
}

func (s *statusRun) nodeLine(n *nodeState) StatusLine {
	reached := s.reading.reached[n.node]
	d := lineDraft{Kind: "node", Name: config.NodeKey(n.node), Host: n.node.Host, Role: roleOf(n.isMaster)}
	plan := s.planVersion()
	d.VersionPlan = withV(plan)
	switch {
	case !n.asked && s.ctx.Err() != nil:
		d.say(LevelUnknown, interruptedText)
		return d.line()
	case !reached:
		d.Reached = &reached
		d.say(LevelError, "not reached: %v", n.err)
		return d.line()
	case !n.asked:
		d.Reached = &reached
		d.say(LevelError, "reached, but it could not be read: %v", n.err)
		return d.line()
	}
	d.Reached, d.Running = &reached, &n.running
	d.VersionFile = n.version
	noProgram := n.versionErr != nil && !n.running
	if noProgram && s.installed != nil && s.installed.Nodes[d.Name] == nil {
		d.say(LevelWarn, "no apply has installed Norca here")
		s.sayStorage(&d, n)
		return d.line()
	}
	if n.running {
		d.say(LevelOK, "running")
	} else {
		d.say(LevelError, "the service does not run")
	}
	switch {
	case n.versionErr != nil:
		d.say(LevelWarn, "version of the program: %v", n.versionErr)
	case plan != "" && !sameVersion(n.version, plan):
		d.say(LevelWarn, "the program is %s, the plan has %s", n.version, withV(plan))
	default:
		d.say(LevelOK, "%s", n.version)
	}
	if n.running {
		s.sayAgentVersion(&d, n)
	}
	if card, ok := s.plan.AddressCard(n.node); ok && n.cardsErr != nil {
		d.say(LevelWarn, "%v", n.cardsErr)
	} else if ok && addressOf(card, n.cards) == "" {
		d.say(LevelWarn, "%s", noAddress(card, n.cards))
	}
	if n.clockOff.Abs() > clockLimit {
		where := "ahead of"
		if n.clockOff < 0 {
			where = "behind"
		}
		d.say(LevelWarn, "its clock is %s %s the one of this machine", roughly(n.clockOff.Abs()), where)
	}
	if n.pendingErr != nil {
		d.say(LevelWarn, "restart marker: %v", n.pendingErr)
	} else {
		d.RestartPending = &n.pending
		if n.pending {
			d.say(LevelWarn, "an apply left the restart of the agent open")
		}
	}
	s.sayStorage(&d, n)
	switch {
	case n.portErr != nil:
		d.say(LevelWarn, "%v", n.portErr)
	case n.port != nil && n.portOurs:
		d.say(LevelWarn, "%s, closed its RPC port, and the next apply opens it", n.port.Restore)
	case n.port != nil:
		d.say(LevelWarn, "%s, closed its RPC port", n.port.Restore)
	}
	return d.line()
}

// sayAgentVersion compares the agent that runs with the program. The servers know it.
func (s *statusRun) sayAgentVersion(d *lineDraft, n *nodeState) {
	version, err := s.agentVersion(n)
	switch d.VersionAgent = withV(version); {
	case err != nil:
		d.say(sideLevelOf(err), "version of the running agent: %v", err)
	case n.version != "" && !sameVersion(version, n.version):
		d.say(LevelWarn, "the running agent is %s, not the installed program", withV(version))
	}
}

// noNode is why a node cannot tell something, nil when it was asked.
func (s *statusRun) noNode(n *nodeState) error {
	switch {
	case n.asked:
		return nil
	case s.ctx.Err() != nil:
		return errInterrupted
	case !s.reading.reached[n.node]:
		return errors.New("the node was not reached")
	}
	return errors.New("the node could not be read")
}

// storedToken is the management token that apply stored, "" when there is none.
func (s *statusRun) storedToken() (string, error) {
	token, _, err := s.store.ReadSecret(s.plan.ResolveLocalPath(s.plan.Security.ACL.ManagementTokenOutput))
	switch {
	case errors.Is(err, state.ErrNoMasterKey):
		return "", &levelError{LevelUnknown, fmt.Sprintf("the stored management token: %v", err)}
	case err != nil:
		return "", fmt.Errorf("the stored management token: %w", err)
	}
	return token, nil
}
