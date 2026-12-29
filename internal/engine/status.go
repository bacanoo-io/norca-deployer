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
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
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
	// Kind says what the line is about: node, installed_nodes (the list of them on this
	// machine); acl_token, leader, peers, autopilot,
	// server; client; scaled_node, joined_node, other_node (when it cannot be told
	// which of the two); cluster_ca, node_ca,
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

// StatusReport is how a cluster is, by the sections of the command status.
type StatusReport struct {
	// Level is the worst one of all lines.
	Level string

	Nodes, Servers, Clients, OtherNodes, Certificates, Backup []StatusLine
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
	pending    bool
	pendingErr error
	cert       *x509.Certificate
	certErr    error
	// api is the CLI of a server, and leader what the server says of the leader.
	api       *remoteCLI
	leader    string
	leaderErr error
	// stopped is why a server that answered at first is not asked any more.
	stopped error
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

	masters := r.targets(r.plan.Inventory.Masters, true)
	clients := r.targets(r.plan.Inventory.Clients, false)
	s.servers, s.clients = statesOf(masters), statesOf(clients)
	r.openBastions(s.ctx)
	s.askNodes(slices.Concat(s.servers, s.clients))
	s.askCluster(token)

	s.report.Nodes = s.nodeLines()
	s.report.Servers = s.serverLines()
	s.report.Clients = s.clientLines()
	s.report.OtherNodes = s.otherLines()
	s.report.Certificates = s.certificateLines()
	s.report.Backup = s.backupLines()
	s.clean()
	if err := s.ctx.Err(); err != nil {
		return s.report, fmt.Errorf("interrupted: %w", err)
	}
	return s.report, nil
}

// clean takes the secrets out of the report and gives it its level.
func (s *statusRun) clean() {
	out := s.redactor()
	s.report.Level = LevelOK
	for _, section := range s.report.sections() {
		for i := range *section {
			l := &(*section)[i]
			for _, text := range []*string{&l.Name, &l.VersionPlan, &l.VersionFile, &l.VersionAgent, &l.Status, &l.Eligibility, &l.ID} {
				if *text != "" {
					*text = out.title(*text)
				}
			}
			l.Detail = out.text(l.Detail)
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
	if s.decom, _, err = resolveDecommission(s.plan, inst); err != nil {
		s.decom = nil
		s.listLine = &StatusLine{Level: LevelWarn, Kind: "installed_nodes", Name: "decommission", Detail: err.Error()}
	}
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

func (s *statusRun) askNode(n *nodeState) {
	n.running = n.drivers.Service.IsRunning(n.conn)
	n.version, n.versionErr = programVersion(n.target)
	n.pending, n.pendingErr = n.conn.FileExists(restartMarker(n.target))
	if s.plan.Security.TLSEnabled {
		n.cert, n.certErr = nodeCertificate(n.target)
	}
	// Each question takes no answer for "no".
	if err := connector.Answers(n.conn); err != nil {
		n.lost, n.err = true, err
		return
	}
	n.asked = true
}

var versionRe = regexp.MustCompile(`(?m)^Norca (v[0-9][0-9A-Za-z.+-]*)\s*$`)

// programVersion asks the program on a node for its version.
func programVersion(t *target) (string, error) {
	cmd, query := connector.ShellQuote(t.paths.BinDir+"/norca")+" version", connector.QueryStdout
	if t.isWindows() {
		cmd, query = "& "+connector.PSQuote(t.paths.BinDir+`\norca.exe`)+" version", connector.Query
	}
	out, err := query(t.conn, cmd)
	if err != nil {
		return "", err
	}
	m := versionRe.FindStringSubmatch(out)
	if m == nil {
		return "", errors.New("the program does not say it")
	}
	return m[1], nil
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
	for _, n := range slices.Concat(s.servers, s.clients) {
		res = append(res, s.nodeLine(n))
	}
	if s.listLine != nil {
		res = append(res, *s.listLine)
	}
	if s.installed == nil {
		return res
	}
	inPlan := map[string]bool{}
	for _, n := range slices.Concat(s.servers, s.clients) {
		inPlan[config.NodeKey(n.node)] = true
	}
	leaving := map[string]bool{}
	for _, d := range s.decom {
		if key, e := s.installed.Lookup(config.NodeKey(&d.NodeConfig)); e != nil {
			leaving[key] = true
		}
	}
	for _, key := range s.installed.Keys() {
		if inPlan[key] {
			continue
		}
		e := s.installed.Nodes[key]
		d := lineDraft{Kind: "node", Name: key, Host: e.Node.Host, Role: e.Role}
		if leaving[key] {
			d.say(LevelUnknown, "not read: the next apply decommissions it")
		} else {
			d.say(LevelWarn, "an apply installed it, and it is not in the plan")
		}
		res = append(res, d.line())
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
		s.agentVersion(&d, n)
	}
	if n.pendingErr != nil {
		d.say(LevelWarn, "restart marker: %v", n.pendingErr)
	} else {
		d.RestartPending = &n.pending
		if n.pending {
			d.say(LevelWarn, "an apply left the restart of the agent open")
		}
	}
	return d.line()
}

// agentVersion compares the agent that runs with the program. The servers know it.
func (s *statusRun) agentVersion(d *lineDraft, n *nodeState) {
	version, err := s.cluster.agentVersion(s, n)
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
