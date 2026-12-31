// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	"github.com/bacanoo-io/norca-deployer/internal/platform/libvirt"
	"github.com/bacanoo-io/norca-deployer/internal/platform/scripts"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// A run that only reads goes the way of an apply up to the restarts, over
// connections that record changes in place of making them. It writes nothing
// below the directory of the plan except the cache of the downloads, and it makes
// no key, no token and no CA: what only an apply can make is named as pending.

// firstApply stands for a value that the first apply makes, in the files that
// have it.
const firstApply = "<made by the first apply>"

// readDirPrefix is the start of the name of the temporary directory of a run. The number
// of the process and a random one follow.
const readDirPrefix = "norca-deployer-read-"

var readDirRe = regexp.MustCompile("^" + readDirPrefix + "([0-9]+)-[0-9]+$")

// removeOldReadDirs removes the directories in the temporary directory of the machine that
// killed runs of this user left: those that are older than a day, and whose process is not
// there. Another process can have the number by now, and then the directory stays.
func removeOldReadDirs() {
	temp := os.TempDir()
	entries, err := os.ReadDir(temp)
	if err != nil {
		return
	}
	for _, e := range entries {
		m := readDirRe.FindStringSubmatch(e.Name())
		if m == nil || !e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil || time.Since(info.ModTime()) < 24*time.Hour || !ownedByUser(info) {
			continue
		}
		if pid, err := strconv.Atoi(m[1]); err == nil && !processRuns(pid) {
			_ = os.RemoveAll(filepath.Join(temp, e.Name()))
		}
	}
}

// processRuns says whether a process has this number. It is true when nobody can tell.
func processRuns(pid int) bool {
	p, err := os.FindProcess(pid) // fails on Windows without such a process
	if err != nil {
		return errors.Is(err, os.ErrPermission)
	}
	defer func() { _ = p.Release() }()
	return !errors.Is(p.Signal(syscall.Signal(0)), os.ErrProcessDone)
}

// defaultReadAtOnce is how many nodes are read at the same time.
const defaultReadAtOnce = 20

// readLimit is how long a run that only reads waits for one answer of a node. The
// slowest questions are those to a package manager, which may load the lists of
// its repositories first.
var readLimit = 3 * time.Minute

// maxAnswer is how large one answer of a node may be in such a run. It is a variable for
// the tests.
var maxAnswer int64 = connector.MaxAnswer

// maxAnswer is the limit for the connection to a node that the run only reads, 0 for none for
// a node that an apply is about.
func (r *Runner) maxAnswer(node *config.NodeConfig) int64 {
	if r.reading == nil && r.Selection.Has(node) {
		return 0
	}
	return maxAnswer
}

// issuedByApply stands for a certificate and its key that an apply issues.
const issuedByApply = "<issued by the apply>"

// Refusal is why an apply would stop, by one of its own checks: before its first change,
// or before the first start of the agents. An error at a server is none, as a step of the
// apply before it can cure it.
type Refusal struct{ Reason string }

// Pending is a value of the local state that no apply made yet: the CA, the
// gossip key.
type Pending struct{ What string }

func (p Pending) String() string { return p.What + ": made by the first apply" }

// NewHostKey is the key of a machine that nobody knew, which an apply would
// record (host_key_checking: tofu).
type NewHostKey struct{ Host, Fingerprint string }

// Notes are what a run that only reads found out beside the changes.
type Notes struct {
	Refusals    []Refusal
	Pending     []Pending
	NewHostKeys []NewHostKey // by their host
	// Warnings are those that an apply prints, without those about a file that it
	// writes and the one about a key of a CA that is stored unencrypted, as this
	// run does not open that key. One that several nodes have is one line.
	Warnings []string
	// Remarks are worth a line in the plan, but are no fault, so an apply does not print them.
	// One that several nodes have is one line.
	Remarks []string
}

// reading is the state of a run that only reads.
type reading struct {
	// ctx ends the run: with the first interrupt, because no step is worth
	// finishing.
	ctx  context.Context
	stop context.CancelFunc
	// unhook takes the run from Runner.Abort, which may live longer.
	unhook func() bool
	// limit is how long the run waits for one answer of a node.
	limit time.Duration
	// dir is a temporary directory for the files of the run: new host keys, and
	// downloads, of which a copy goes to the cache.
	dir string
	// reached are the nodes that were connected.
	reached map[*config.NodeConfig]bool
	// leaving are the nodes that the plan decommissions.
	leaving []*target
	// nftLines are the lines of nftables that the nodes have in common.
	nftLines firewall.NFTLines
	// noCAKey: the key file of the CA does not exist.
	noCAKey bool

	// unasked are the servers that a limited run leaves out and whose release the token of this
	// plan may not read.
	unasked []string

	// before names what an apply does on the nodes before the steps of the cluster, and
	// what can repair an error of the servers: the agents that it (re)starts, those of the
	// nodes with an error, and the nodes with any other change (beforeStack).
	before []string

	mu    sync.Mutex
	notes Notes
	// secrets are what the run decrypted or read (keepSecret).
	secrets []string
	conns   []connector.Connector
}

// openReadOnly makes the run one that only reads, until closeReadOnly. A runner
// reads once.
func (r *Runner) openReadOnly(ctx context.Context) error {
	if r.reading != nil {
		return errors.New("this runner was used already")
	}
	removeOldReadDirs()
	dir, err := os.MkdirTemp("", fmt.Sprintf("%s%d-*", readDirPrefix, os.Getpid()))
	if err != nil {
		return fmt.Errorf("a temporary directory for this run: %w", err)
	}
	rd := &reading{dir: dir, limit: readLimit, reached: map[*config.NodeConfig]bool{}}
	rd.ctx, rd.stop = context.WithCancel(ctx)
	rd.unhook = context.AfterFunc(r.abortCtx(), rd.stop)
	r.reading = rd
	r.store = state.OpenReadOnly(r.plan, r.vault)
	r.store.Out = r.out()
	return nil
}

// readNodes goes the way of an apply up to its first restart, and tells of each
// node in its target. A check that stops an apply is a Refusal and no error, so
// the nodes are read all the same. closeReadOnly ends the run, whatever
// readNodes returns.
func (r *Runner) readNodes(ctx context.Context) (masters, clients []*target, err error) {
	if err := r.openReadOnly(ctx); err != nil {
		return nil, nil, err
	}
	if err := r.loadLocal(); err != nil {
		return nil, nil, err
	}
	if err := errors.Join(r.refuseInRestore(), r.refuseLimited()); err != nil {
		r.reading.refuse(err)
	}
	if err := r.newLogins(r.reading.ctx); err != nil {
		return nil, nil, err
	}
	masters = r.targets(r.plan.Inventory.Masters, true)
	clients = takingPart(r.targets(r.plan.Inventory.Clients, false))
	all := slices.Concat(masters, clients)
	toRead, mustAnswer := all, masters
	ctx = r.reading.ctx
	if r.check == nil {
		if r.Selection == nil { // a limited apply decommissions no node
			r.reading.leaving = r.leavingTargets()
		}
		r.openBastions(ctx)
	} else if toRead, mustAnswer, err = r.installedOnly(all); err != nil {
		return nil, nil, err
	}
	leaving := r.reading.leaving
	r.probeAll(ctx, slices.Concat(toRead, leaving))
	// The checks go through the nodes one after the other, and each node that
	// does not answer any more would hold them up. So all are asked at once
	// first, with the questions of the checks: a connection whose limit is over fails
	// at once from then on.
	r.eachNode(all, func(t *target) {
		if t.err == nil && connector.Answers(t.conn) == nil {
			r.askAhead(t)
		}
	})
	for _, check := range r.checksBeforeChange(ctx, mustAnswer, all) {
		if err := check(); err != nil && ctx.Err() == nil {
			r.reading.refuse(err)
		}
	}
	if r.check == nil { // a check of the daemon compares with the step of now
		if err := r.previewRotation(ctx, all); err != nil && ctx.Err() == nil {
			r.reading.refuse(err)
		}
	}
	if err := r.loadGossipKey(); err != nil {
		return nil, nil, err
	}
	r.pendingToken(masters)
	r.eachNode(slices.Concat(takingPart(all), leaving), func(t *target) {
		if t.err == nil && ctx.Err() == nil {
			if t.leaves != nil {
				t.err = r.readLeaving(t)
			} else {
				t.err = r.readNode(t)
			}
			t.compared = ctx.Err() == nil
		}
	})
	r.warnServerReleases(masters)
	for _, t := range all {
		p := t.preview()
		switch key := config.NodeKey(t.node); {
		case !r.reading.reached[t.node]:
		case t.err != nil || r.needsRestart(t):
			r.reading.before = append(r.reading.before, "the agent of "+key)
		case p != nil && slices.ContainsFunc(p.Changes(), beforeStack):
			r.reading.before = append(r.reading.before, "the changes on "+key)
		}
	}
	r.warnLibvirtVersions(all)
	return masters, clients, nil
}

// askAhead asks a node what checksBeforeChange will ask the nodes one after the other, and
// drops the answers. (resolveAddresses asks them side by side itself.) A
// node can answer one question and hang at the next, for example at a file on a disk
// that is gone. TestPreviewNodes_HangInChecks has these questions.
func (r *Runner) askAhead(t *target) {
	if r.plan.Libvirt.MigrationOn() && r.plan.LibvirtSelects(t.node, t.isMaster) && t.facts != nil {
		_, _ = r.migrationAddress(t)
		_, _, _ = libvirt.ReadRecord(t.conn)
	}
	if t.facts != nil && r.libvirtSelects(t) {
		_ = r.libvirtUserPreflight(t)
	}
	if r.hasCA() {
		_, _ = nodeCA(t.conn, joinPath(t.paths, t.paths.TLSDir, "ca.pem"))
	}
	if r.ca != nil && r.reading.noCAKey {
		if id, err := r.nodeIdentity(t); err == nil {
			certPath, keyPath := t.nodeCertPaths()
			_, _ = r.certDue(t.conn.ReadFile, certPath, keyPath, id)
		}
	}
	if (r.libvirtCA != nil || r.newLibvirtCA) && !t.isWindows() && r.plan.LibvirtSelects(t.node, t.isMaster) {
		_, _ = nodeCA(t.conn, libvirtHostCAPath)
	}
}

// readNode is prepareNode with what an apply does on the node after the restart.
// Many questions to a node take no answer for "no", so a connection that broke
// must not look like a node that lacks everything.
func (r *Runner) readNode(t *target) error {
	err := r.prepareNode(t)
	if err == nil && t.isMaster {
		err = r.openPort(t)
	}
	if err == nil {
		err = scripts.Run(t.conn, r.plan, config.PhasePostInstall, t.scriptTarget(r.out()), r.resolveSecret)
	}
	if lost := connector.Answers(t.conn); lost != nil {
		t.lost = true
		if err == nil {
			err = lost
		}
	}
	return err
}

// closeReadOnly ends the connections and removes the temporary directory.
func (r *Runner) closeReadOnly() {
	rd := r.reading
	if rd == nil {
		return
	}
	rd.unhook()
	rd.stop()
	rd.mu.Lock()
	conns := rd.conns
	rd.conns = nil
	rd.mu.Unlock()
	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Go(func() { _ = c.Close() })
	}
	wg.Wait()
	r.bastions.close() // the connections go through them
	if err := os.RemoveAll(rd.dir); err != nil {
		r.printf("    [WARN] the temporary directory %s of this run is left: %v\n", rd.dir, err)
	}
}

// Notes returns what a run that only reads found out beside the changes. It has no
// secret.
func (r *Runner) Notes() Notes {
	if r.reading == nil {
		return Notes{}
	}
	out := r.redactor()
	r.reading.mu.Lock()
	defer r.reading.mu.Unlock()
	n := r.reading.notes
	res := Notes{slices.Clone(n.Refusals), slices.Clone(n.Pending), slices.Clone(n.NewHostKeys), r.joinWarnings(n.Warnings), r.joinWarnings(n.Remarks)}
	slices.SortFunc(res.NewHostKeys, func(a, b NewHostKey) int { return cmp.Compare(a.Host, b.Host) })
	for i := range res.Refusals {
		res.Refusals[i].Reason = out.text(res.Refusals[i].Reason)
	}
	for i := range res.Pending {
		res.Pending[i].What = out.text(res.Pending[i].What)
	}
	for i := range res.Warnings {
		res.Warnings[i] = out.text(res.Warnings[i])
	}
	for i := range res.Remarks {
		res.Remarks[i] = out.text(res.Remarks[i])
	}
	return res
}

// joinWarnings makes one line of the warnings "[HOST] text" that differ only in their node:
// the text with the number of the nodes and the first names, in the order of the plan. It
// is in the place of the first of them.
func (r *Runner) joinWarnings(warnings []string) []string {
	place, names := map[string]int{}, []string(nil) // of the nodes, by host
	add := func(n *config.NodeConfig) {
		place[n.Host] = len(names)
		names = append(names, config.NodeKey(n))
	}
	for i := range r.plan.Inventory.Masters {
		add(&r.plan.Inventory.Masters[i])
	}
	for i := range r.plan.Inventory.Clients {
		add(&r.plan.Inventory.Clients[i])
	}
	for _, d := range r.decom {
		add(&d.NodeConfig)
	}
	type line struct {
		first string // the warning as it came
		nodes []int
	}
	var lines []*line
	seen, of := map[string]bool{}, map[string]*line{} // of: by the text without the node
	for _, w := range warnings {
		if seen[w] {
			continue
		}
		seen[w] = true
		host, text := warnedNode(w)
		node, known := place[host]
		l := of[text]
		if !known || l == nil {
			l = &line{first: w}
			lines = append(lines, l)
		}
		if known {
			of[text] = l
			l.nodes = append(l.nodes, node)
		}
	}
	res := make([]string, 0, len(lines))
	for _, l := range lines {
		if len(l.nodes) < 2 {
			res = append(res, l.first)
			continue
		}
		slices.Sort(l.nodes)
		const most = 3
		var first []string
		for _, n := range l.nodes[:min(most, len(l.nodes))] {
			first = append(first, names[n])
		}
		more := ""
		if n := len(l.nodes) - most; n > 0 {
			more = fmt.Sprintf(" and %d more", n)
		}
		_, text := warnedNode(l.first)
		res = append(res, fmt.Sprintf("%s (%d nodes: %s%s)", text, len(l.nodes), strings.Join(first, ", "), more))
	}
	return res
}

// warnedNode splits a warning "[HOST] text". host is empty for another one.
func warnedNode(w string) (host, text string) {
	if rest, ok := strings.CutPrefix(w, "["); ok {
		if host, text, ok := strings.Cut(rest, "] "); ok {
			return host, text
		}
	}
	return "", w
}

// refuse notes the error of a check that stops an apply.
func (rd *reading) refuse(err error) {
	rd.mu.Lock()
	defer rd.mu.Unlock()
	rd.notes.Refusals = append(rd.notes.Refusals, Refusal{err.Error()})
}

func (rd *reading) pending(what string) {
	rd.mu.Lock()
	defer rd.mu.Unlock()
	rd.notes.Pending = append(rd.notes.Pending, Pending{what})
}

func (rd *reading) remark(text string) {
	rd.mu.Lock()
	defer rd.mu.Unlock()
	rd.notes.Remarks = append(rd.notes.Remarks, text)
}

func (rd *reading) newHostKey(host, fingerprint string) {
	rd.mu.Lock()
	defer rd.mu.Unlock()
	rd.notes.NewHostKeys = append(rd.notes.NewHostKeys, NewHostKey{host, fingerprint})
}

// Write receives what an apply prints. Only the warnings are worth something
// to a user who asked what an apply would do: "Provisioned (changed)" is not
// true here.
func (rd *reading) Write(p []byte) (int, error) {
	text, ok := bytes.CutPrefix(bytes.TrimSpace(p), []byte("[WARN] "))
	if ok {
		rd.mu.Lock()
		defer rd.mu.Unlock()
		rd.notes.Warnings = append(rd.notes.Warnings, string(text))
	}
	return len(p), nil
}

// openConn connects a node. A run that only reads gets a connection that
// records changes, and closes the one below it at its end. A node that stops to
// answer holds it up for the limit of the run. One whose login is known not to
// work gets no connection.
func (r *Runner) openConn(node *config.NodeConfig) (connector.Connector, error) {
	rd := r.reading
	switch {
	case rd == nil && r.Selection.Has(node):
		return r.connect(node)
	case rd == nil:
		return r.connectLeftOut(node)
	}
	if err := r.loginFault(node); err != nil {
		return nil, err
	}
	conn, err := connector.Limited(rd.ctx, r.connecting.add(node, rd.limit), func() (connector.Connector, error) { return r.connect(node) })
	if err != nil {
		return nil, err
	}
	conn = connector.Limit(rd.ctx, conn, rd.limit)
	rd.mu.Lock()
	defer rd.mu.Unlock()
	rd.conns = append(rd.conns, conn)
	rd.reached[node] = true
	return connector.Preview(conn), nil
}

// connectLimits are the limits for the connections of the nodes that a run only reads, by the key
// of the node. The login of a node gets its limit, and lets it stand still while it waits for the
// SSH agent.
type connectLimits struct {
	mu   sync.Mutex
	each map[string]*connector.Countdown
}

// add makes the limit for the connection of a node. connector.Limited starts it.
func (l *connectLimits) add(node *config.NodeConfig, d time.Duration) *connector.Countdown {
	limit := connector.NewCountdown(d)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.each == nil {
		l.each = map[string]*connector.Countdown{}
	}
	l.each[config.NodeKey(node)] = limit
	return limit
}

// of is the limit for the connection of a node, nil for one that the run is about.
func (l *connectLimits) of(node *config.NodeConfig) *connector.Countdown {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.each[config.NodeKey(node)]
}

// hostKeys is the host key check of a connection. A run that only reads keeps
// new keys in a file of its own, so the second node of the run is checked
// against the key of the first one as in an apply.
func (r *Runner) hostKeys(mode, knownHostsFile string, forwarded bool) connector.HostKeys {
	k := connector.HostKeys{Mode: mode, Files: []string{r.localFile(knownHostsFile)}, Record: r.tofuFile(), Forwarded: forwarded}
	if r.reading != nil {
		k.Files = append(k.Files, k.Record)
		k.Record, k.Temporary = filepath.Join(r.reading.dir, "known_hosts"), true
		k.OnNew = r.reading.newHostKey
	}
	return k
}

// noLocalFile says that the file of an earlier apply or of the user is not
// there.
func noLocalFile(path string) bool {
	_, err := os.Stat(path) //nolint:gosec,nolintlint // G703: a file of the state directory, or one that the operator names. Only the analysis on Windows sees it
	return errors.Is(err, os.ErrNotExist)
}

// previewLeaf records the certificate at certPath as issued when it is due, with
// the reason, and says whether it is. It makes no key: the new content is a mark.
// With the key of the CA a file that cannot be read is replaced, as renewLeaf does.
func (r *Runner) previewLeaf(p *connector.PreviewConn, certPath, keyPath string, due func() (string, error)) (bool, error) {
	why, err := due()
	unread, ok := errors.AsType[*unreadableError](err)
	if ok && (r.reading == nil || !r.reading.noCAKey) {
		why, err = unread.path+" cannot be read", nil
	}
	if err != nil || why == "" {
		return false, err
	}
	detail := issued(certPath, why)
	if ok && unread.path == certPath {
		p.Record(connector.NodeChange{Kind: connector.ChangeUpdate, What: certPath, Detail: detail})
		return true, nil
	}
	if !ok {
		if err := p.CopyFile(strings.NewReader(issuedByApply), keyPath, 0o600); err != nil {
			return false, err
		}
	}
	if err := p.CopyFile(strings.NewReader(issuedByApply), certPath, 0o644); err != nil {
		return false, err
	}
	p.Explain(certPath, detail, keyPath)
	return true, nil
}

// issued tells of a certificate that an apply issues, why as certDue says it.
func issued(certPath, why string) string {
	if why == certPath+" does not exist" {
		return "issued"
	}
	return "issued again (" + strings.TrimPrefix(why, certPath+" ") + ")"
}
