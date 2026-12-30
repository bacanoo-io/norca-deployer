// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The copies of the cluster CA on machines that are no nodes of the plan: monitoring, computers of
// operators, clients that somebody joined by hand. pki send-ca keeps them right. An apply only
// tells who is behind, because it does not know what else runs there.

// CACopyState is how it is with the CA of a machine.
type CACopyState string

// The states of a machine.
const (
	CACopyHas    CACopyState = "has"    // it had the CA before this run
	CACopyNew    CACopyState = "new"    // this run gave it the CA
	CACopyBehind CACopyState = "behind" // it needs the CA
	CACopyFailed CACopyState = "failed" // nobody could look, or give it the CA
	CACopyLeft   CACopyState = "left"   // it needs the CA, and the run ended before its turn
)

// CACopy is a machine with what a run found or did there. The texts have no secret.
type CACopy struct {
	Machine string
	State   CACopyState
	// Detail says what it lacks, or what went wrong.
	Detail string
	// Notes are whole sentences about it that are no fault: certificates that the deployer does not
	// know, and where the file is behind a link. Warnings are about what a person has to do.
	Notes, Warnings []string
	// Back are the lines that say how a client gets its old files back. Nobody shortens them.
	Back []string

	// name is that of the entry. answered: the machine could be asked, whatever it said.
	name     string
	answered bool
	// behind: the CA, or a file that the agent uses, is not that of the step. The copy of
	// certs/cli.pem does not count.
	behind bool
}

// Lines are what there is to say about the machine beside String.
func (c *CACopy) Lines() []string {
	res := slices.Clone(c.Notes)
	for _, w := range c.Warnings {
		res = append(res, "[WARN] "+w)
	}
	return append(res, c.Back...)
}

// Fine says that the machine has the CA now.
func (c *CACopy) Fine() bool { return c.State == CACopyHas || c.State == CACopyNew }

// String is the machine in a line.
func (c *CACopy) String() string {
	switch c.State {
	case CACopyHas:
		return c.Machine + " has the CA"
	case CACopyNew:
		text := c.Machine + " has the CA now"
		if c.Detail != "" {
			text += ". " + c.Detail
		}
		return text
	case CACopyBehind:
		return c.Machine + " is behind: " + c.Detail
	case CACopyLeft:
		return c.Machine + " was left out, and it still needs the CA"
	default:
		return c.Machine + ": " + c.Detail
	}
}

// CACopies is what a run found or did.
type CACopies struct {
	// CAs are those that the nodes trust, and Step the one of a rotation that runs.
	CAs      []string
	Step     string
	Machines []CACopy
	Warnings []string
}

// Missing are the machines without the CA of the nodes.
func (c *CACopies) Missing() []string {
	var res []string
	for i := range c.Machines {
		if !c.Machines[i].Fine() {
			res = append(res, c.Machines[i].Machine)
		}
	}
	return res
}

// caCopy is a machine of a run.
type caCopy struct {
	*config.CACopyConfig

	node  *config.NodeConfig
	conn  connector.Connector
	facts *host.Facts
	// path and file are the CA file, as the last look found it.
	path   string
	file   remoteFile
	bundle caBundle
	// lacks is what the machine needs, empty when it has all.
	lacks []string
	// client is the agent of a client that somebody joined by hand.
	client *joinedClient
	// pair is the copy of certs/cli.pem and its key, nil when the machine gets none.
	pair *pairCopy
	// sent: this run changed something there. kept says where the old files are.
	sent bool
	kept string
	left bool
	// rests are the files that runs that were cut off left there, and swept says that this run
	// removed all of them.
	rests []string
	swept bool
	err   error
	// answered: the machine could be asked, whatever it said.
	answered bool
}

func (c *caCopy) files() remoteFiles {
	return remoteFiles{conn: c.conn, windows: c.node.Platform == "windows"}
}

// places are the files that a run writes there.
func (c *caCopy) places() []remoteFile {
	res := []remoteFile{c.file}
	if c.client != nil {
		res = append(res, c.client.cert, c.client.key)
	}
	if c.pair != nil {
		res = append(res, c.pair.cert, c.pair.key)
	}
	return slices.DeleteFunc(res, func(f remoteFile) bool { return f.path == "" })
}

// sweep removes what runs that were cut off left there, when it is old enough.
func (c *caCopy) sweep() error {
	var paths []string
	for _, f := range c.places() {
		paths = append(paths, f.path)
	}
	left, err := c.files().clean(paths...)
	if err != nil {
		return err
	}
	c.rests, c.swept = left, len(left) == 0
	return nil
}

// caCopies are the machines of a run with the CAs that they need.
type caCopies struct {
	clusterCAs

	list []*caCopy
	// cli is the pair of the operator, nil when no machine gets it.
	cli *cliPair
}

var errNoCopies = errors.New("the plan names no machine in security.pki.ca_copies, and there is no --to: name a machine with [user@]host[:port]:/path")

// copiesOf are the machines of --to, or else those of the plan. The CA of the run is loaded.
func (r *Runner) copiesOf(to []config.CACopyConfig) (*caCopies, error) {
	list := to
	if len(to) == 0 {
		list = r.plan.CACopies()
	}
	cas, err := r.clusterCAs()
	if err != nil {
		return nil, err
	}
	res := &caCopies{clusterCAs: cas}
	for i := range list {
		if list[i].CLI && r.plan.Security.VerifyHTTPSClient && res.cli == nil {
			res.cli = r.readCLIPair()
		}
		res.list = append(res.list, &caCopy{CACopyConfig: &list[i], node: r.plan.CACopyNode(&list[i]), path: list[i].Path})
	}
	return res, nil
}

func (cs *caCopies) close() {
	var wg sync.WaitGroup
	for _, c := range cs.list {
		if c.conn != nil {
			wg.Go(func() { _ = c.conn.Close() })
		}
	}
	wg.Wait()
}

// checkCopies refuses a call that cannot do anything, before a machine is asked.
func (r *Runner) checkCopies(to []config.CACopyConfig) error {
	switch {
	case !r.plan.Security.TLSEnabled:
		return errNoTLS
	case len(to) == 0 && len(r.plan.CACopies()) == 0:
		return errNoCopies
	}
	return r.plan.ValidateCACopies(to)
}

var errNoCAYet = errors.New("the cluster has no CA in this directory yet: apply the plan first")

// ShowCA says which machines have the CAs that the nodes trust now. It changes nothing and opens no
// private key of the directory. to, if there is one, takes the place of the list in the plan.
func (r *Runner) ShowCA(ctx context.Context, to []config.CACopyConfig) (*CACopies, error) {
	if err := r.checkCopies(to); err != nil {
		return nil, err
	}
	if err := r.openReadOnly(ctx); err != nil {
		return nil, err
	}
	defer r.closeReadOnly()
	if err := r.loadPKI(); err != nil {
		return nil, err
	}
	if r.newCA {
		return nil, errNoCAYet
	}
	err := r.serversHaveTheCA()
	_, inRestore := errors.AsType[openRestoreError](err)
	switch {
	case err == nil:
	case r.reading.ctx.Err() != nil:
		return nil, err
	case errors.Is(err, errNoServer):
		r.printf("    [WARN] %v. This list is right only if this directory is not an old copy\n", err)
	case inRestore:
		r.printf("    [WARN] %v\n", err)
	default:
		return nil, err
	}
	cs, err := r.copiesOf(to)
	if err != nil {
		return nil, err
	}
	defer cs.close()
	r.lookAtCopies(cs, statusLimit)
	res := r.reportCopies(cs)
	return res, r.reading.ctx.Err()
}

// SendCA gives the CAs that the nodes trust now to the machines that do not have them. One that
// fails does not stop the others. After an interrupt the machine whose turn it is is finished.
func (r *Runner) SendCA(ctx context.Context, to []config.CACopyConfig) (*CACopies, error) {
	if err := r.checkCopies(to); err != nil {
		return nil, err
	}
	store, err := state.Open(r.plan, r.vault)
	if err != nil {
		return nil, err
	}
	r.store = store
	store.Out = r.out()
	// Alone: an apply that takes the next step now would make the files of this run old ones.
	files := r.caRotationFiles()
	unlock, err := files.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	if !files.none() {
		if _, err := files.read(); err != nil { // finishes a change that stopped
			return nil, err
		}
	}
	if err := r.loadPKI(); err != nil {
		return nil, err
	}
	if r.newCA {
		return nil, errNoCAYet
	}
	defer r.bastions.close()
	if err := r.serversHaveTheCA(); err != nil {
		return nil, fmt.Errorf("%w (nothing was sent)", err)
	}
	cs, err := r.copiesOf(to)
	if err != nil {
		return nil, err
	}
	defer cs.close()
	r.printf("    The nodes trust %s\n", describeCAs(cs.trusted))
	r.lookAtCopies(cs, readLimit)
	r.sendCopies(ctx, cs)
	res := r.reportCopies(cs)
	if err := interruptedErr(ctx, res); err != nil {
		return res, err
	}
	if missing := res.Missing(); len(missing) > 0 {
		what := "the CA of the nodes"
		if cs.cli != nil {
			what += " or the current certs/" + config.CLICertName
		}
		return res, fmt.Errorf("%d of %d machines do not have %s: %s. Run the command again when that is repaired: "+
			"it leaves out who has the CA", len(missing), len(res.Machines), what, strings.Join(missing, ", "))
	}
	return res, nil
}

func interruptedErr(ctx context.Context, res *CACopies) error {
	missing := res.Missing()
	if ctx.Err() == nil || len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("interrupted. These machines do not have the CA of the nodes: %s: %w", strings.Join(missing, ", "), ctx.Err())
}

var errNoServer = errors.New("no server of the plan says which CA it has")

// openRestoreError is the error of a run while a restore of the region is not over. Until its end
// no client may come: the servers do not have their state yet, or nobody can reach them. The
// restore can also be given up, and its CA with it.
type openRestoreError struct{ error }

func (e openRestoreError) Unwrap() error { return e.error }

// serversHaveTheCA compares the CA of this directory with that of the servers. A directory that is
// an old copy would give the machines an old CA, and take the new one from them.
func (r *Runner) serversHaveTheCA() error {
	if err := r.refuseInRestore(); err != nil {
		return openRestoreError{err}
	}
	masters := r.targets(r.plan.Inventory.Masters, true)
	defer closeAll(masters)
	r.eachNode(masters, func(t *target) {
		t.conn, t.facts, t.err = r.openLimited(t.node, statusLimit)
		if t.err != nil {
			t.conn = nil
			return
		}
		if t.cas, t.err = nodeCAs(t.conn, caPath(t)); t.err == nil {
			t.err = connector.Answers(t.conn)
		}
		if t.err == nil {
			t.err = r.noClosedPort(t)
		}
	})
	for _, t := range masters {
		if inRestore, ok := errors.AsType[openRestoreError](t.err); ok {
			return inRestore
		}
	}
	var why []string
	answered := 0
	for _, t := range masters {
		switch {
		case t.err != nil:
			why = append(why, config.NodeKey(t.node)+" ("+r.whyOf(t.err)+")")
		case len(t.cas) == 0:
			why = append(why, config.NodeKey(t.node)+" (it has no CA file)")
		default:
			answered++
		}
	}
	if answered == 0 {
		return fmt.Errorf("%w: %s", errNoServer, fewNames(why))
	}
	return r.checkClusterCA(masters)
}

// noClosedPort finds the restore of another directory, by the port that it closed.
func (r *Runner) noClosedPort(t *target) error {
	closed, over, err := r.askClosedPort(t.conn, t.isWindows())
	switch {
	case err != nil:
		return err
	case closed == nil:
		return nil
	case over:
		return openRestoreError{fmt.Errorf("%s, left the RPC port of the server %s closed. The next apply opens it, so run that first", closed.Restore, config.NodeKey(t.node))}
	}
	return openRestoreError{fmt.Errorf("%s, closed the RPC port of the server %s, and nothing here says that it is over. "+
		"Run this command again after its end. An apply says how to go on with the restore, and how to end it", closed.Restore, config.NodeKey(t.node))}
}

func (r *Runner) whyOf(err error) string { return cut(r.redactor().text(err.Error()), maxText) }

// openLimited connects a machine that need not be one that the deployer can set up: it does not
// check the distribution. A machine that stops to answer holds the run up for the limit, if there
// is one.
func (r *Runner) openLimited(node *config.NodeConfig, limit time.Duration) (connector.Connector, *host.Facts, error) {
	ctx := r.abortCtx()
	var conn connector.Connector
	var err error
	if limit == 0 {
		conn, err = r.connect(node)
	} else {
		conn, err = connector.Limited(ctx, r.connecting.add(node, limit), func() (connector.Connector, error) { return r.connect(node) })
	}
	if err != nil {
		return nil, nil, fmt.Errorf("connection error: %w", err)
	}
	if limit != 0 {
		conn = connector.Limit(ctx, conn, limit)
	}
	if r.reading != nil {
		conn = connector.Preview(conn)
	}
	facts, _, err := host.Probe(conn, node)
	if err == nil {
		err = facts.ChooseEscalation(node.Connection.Become && !strings.EqualFold(node.Connection.Mode, "local"), node.Connection.BecomeMethod)
	}
	if err == nil {
		err = connector.SetEscalation(conn, connector.Escalation(facts.Escalation))
	}
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, facts, nil
}

// lookAtCopies asks all machines what they have.
func (r *Runner) lookAtCopies(cs *caCopies, limit time.Duration) {
	slots := make(chan struct{}, defaultReadAtOnce)
	var wg sync.WaitGroup
	for _, c := range cs.list {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			if c.conn, c.facts, c.err = r.openLimited(c.node, limit); c.err != nil {
				c.conn = nil
				return
			}
			c.err = r.lookAtCopy(cs, c)
			c.answered = c.err == nil || connector.Answers(c.conn) == nil
		})
	}
	wg.Wait()
}

func (r *Runner) lookAtCopy(cs *caCopies, c *caCopy) error {
	c.lacks, c.pair = nil, nil
	look := r.lookAtPlace
	if c.Client {
		look = r.lookAtClient
	}
	if err := look(cs, c); err != nil {
		return err
	}
	if c.CLI && cs.cli != nil {
		c.pair = cs.lookAtPair(c)
	}
	c.rests = nil
	for _, f := range c.places() {
		for _, name := range f.left {
			if !slices.Contains(c.rests, name) {
				c.rests = append(c.rests, name)
			}
		}
	}
	return connector.Answers(c.conn)
}

// lookAtPlace looks at the CA file of a machine that is no client, and at its service.
func (r *Runner) lookAtPlace(cs *caCopies, c *caCopy) error {
	if err := cs.lookAtFile(c); err != nil {
		return err
	}
	if c.Restart != "" {
		there, err := service.NamedExists(c.conn, c.facts.Init, c.Restart)
		switch {
		case err != nil:
			return err
		case !there:
			return fmt.Errorf("it has no service %s (nothing was changed there)", c.Restart)
		case c.file.open && c.bundle.fits():
			c.lacks = append(c.lacks, "the service "+c.Restart+" did not restart yet after the last change")
		}
	}
	return nil
}

// lookAtFile compares the CA file of a machine with the CAs of the nodes.
func (cs *caCopies) lookAtFile(c *caCopy) (err error) {
	if c.file, err = c.files().look(c.path); err != nil {
		return err
	}
	var there []bundlePart
	if c.file.there {
		data, err := c.conn.ReadFile(c.file.path)
		if err != nil {
			return err
		}
		c.file.data = append([]byte{}, data...)
		if there, err = readBundle(data); err != nil {
			return fmt.Errorf("%s stays as it is: %w", c.path, err)
		}
	}
	c.bundle = cs.mergeBundle(there)
	switch {
	case !c.file.there:
		c.lacks = append(c.lacks, c.path+" is not there yet")
	default:
		if len(c.bundle.missing) > 0 {
			c.lacks = append(c.lacks, "it does not have "+describeCAs(c.bundle.missing))
		}
		if len(c.bundle.old) > 0 {
			c.lacks = append(c.lacks, "it still has "+describeCAs(c.bundle.old)+", which the nodes do not trust any more")
		}
	}
	return nil
}

// sendCopies goes through the machines one after the other: two of them can be a pair of which one
// has to run. The clients come last. When one does not come back, the others stay as they are.
func (r *Runner) sendCopies(ctx context.Context, cs *caCopies) {
	lost := false
	list := slices.Clone(cs.list)
	slices.SortStableFunc(list, func(a, b *caCopy) int {
		switch {
		case a.Client == b.Client:
			return 0
		case b.Client:
			return -1
		}
		return 1
	})
	for _, c := range list {
		switch {
		case c.err != nil || len(c.lacks) == 0 && !c.pair.due(): // only leftovers can go
		case ctx.Err() != nil || lost && c.Client:
			c.left = true
		case c.Client:
			if c.err = r.sendClient(cs, c); c.err == nil && c.pair.due() {
				c.pair.err = cs.sendPair(c, "") // its agent does not use the pair
			}
			_, lost = errors.AsType[*clientLost](c.err)
		default:
			c.err = r.sendFile(cs, c)
		}
		if c.err == nil && !c.left && len(c.rests) > 0 {
			c.err = c.sweep()
		}
		state := r.stateOf(cs, c)
		mark := "[OK]"
		if !state.Fine() {
			mark = "[WARN]"
		}
		r.printf("    %s %s\n", mark, state.String())
		for _, line := range state.Lines() {
			r.printf("         %s\n", line)
		}
	}
}

// openAgain connects a machine again before its change and looks once more. The connection of the
// look has a limit for each answer, and a restart takes the time that it needs. The others before it
// can have taken minutes, and somebody may have changed the file.
func (r *Runner) openAgain(cs *caCopies, c *caCopy) (err error) {
	_ = c.conn.Close()
	conn, facts, err := r.openLimited(c.node, 0)
	if err != nil {
		c.conn = nil
		return err
	}
	c.conn, c.facts = conn, facts
	return r.lookAtCopy(cs, c)
}

// sendFile writes the CA file of a machine, and the pair of the operator if it gets one. Then it
// restarts the service once for both.
func (r *Runner) sendFile(cs *caCopies, c *caCopy) error {
	if err := r.openAgain(cs, c); err != nil {
		return err
	}
	mark := ""
	if c.Restart != "" {
		mark = c.file.mark()
	}
	if !c.bundle.fits() {
		if err := r.noteSent(&cs.clusterCAs); err != nil {
			return err
		}
		if c.file.there {
			if err := c.files().keep(c.file.path); err != nil {
				return err
			}
		}
		if err := c.files().replace(c.file, c.bundle.data, mark); err != nil {
			return err
		}
		if c.file.there {
			c.kept = "The old file is " + c.file.path + keptSuffix
		}
		c.file.open = c.Restart != ""
	}
	if c.pair.due() {
		// The service needs its restart for the CA also when this fails.
		if c.pair.err = cs.sendPair(c, mark); c.pair.err == nil {
			c.file.open = c.Restart != ""
		}
	}
	if c.Restart != "" && c.file.open {
		err := service.RestartNamed(c.conn, c.facts.Init, c.Restart)
		if err == nil {
			err = c.files().restarted(c.file)
		}
		if err != nil {
			return fmt.Errorf("it has the CA now, but %w. The next run restarts the service again", err)
		}
	}
	c.sent = c.sent || len(c.lacks) > 0
	c.lacks = nil
	return nil
}

// stateOf is a machine for the user.
func (r *Runner) stateOf(cs *caCopies, c *caCopy) CACopy {
	s := CACopy{Machine: c.String(), State: CACopyHas, name: c.Name, answered: c.answered, behind: c.err != nil || len(c.lacks) > 0}
	if text := cs.foreignText(c.bundle.foreign); text != "" {
		s.Notes = append(s.Notes, text)
	}
	if c.file.linked {
		s.Notes = append(s.Notes, fmt.Sprintf("%s is a link to %s, and everything that reads that file gets the CAs too", c.path, c.file.path))
	}
	if text := r.wordNeeded(c); text != "" {
		s.Warnings = append(s.Warnings, text)
	}
	switch {
	case c.err != nil:
		s.State, s.Detail = CACopyFailed, r.whyOf(c.err)
		if lost, ok := errors.AsType[*clientLost](c.err); ok {
			s.Detail, s.Back = s.Detail+". No other client was changed after it", lost.back
		}
	case c.left:
		s.State = CACopyLeft
	default:
		r.sayPair(c, &s)
	}
	switch {
	case c.swept:
		s.Notes = append(s.Notes, "The files that an earlier run left there when it was cut off are gone")
	case len(c.rests) > 0:
		text := fmt.Sprintf("an earlier run that was cut off left files there, and one can be a private key: %s. `norca-deployer pki send-ca` "+
			"removes them when they are older than one hour", someNames(c.rests, machinesNamed))
		switch s.State {
		case CACopyHas, CACopyNew:
			s.State, s.Detail = CACopyBehind, text
		default:
			s.Detail += ". Also " + text
		}
	}
	return s
}

// sayPair is stateOf for a machine whose CA file could be read. The copy of certs/cli.pem counts as
// the CA does.
func (r *Runner) sayPair(c *caCopy, s *CACopy) {
	lacks, p := c.lacks, c.pair
	if p.due() {
		lacks = append(slices.Clone(lacks), p.lacks)
	}
	switch {
	case p != nil && p.err != nil:
		s.State, s.Detail = CACopyFailed, r.whyOf(p.err)
		if len(lacks) > 0 {
			s.Detail += ". Also " + strings.Join(lacks, ", and ")
		} else {
			s.Detail += ". It has the CA"
		}
	case len(lacks) > 0:
		s.State, s.Detail = CACopyBehind, strings.Join(lacks, ", and ")
	case c.sent || p != nil && p.sent:
		s.State, s.Detail = CACopyNew, c.kept
	}
	if p != nil && p.err == nil && p.lacks == "" {
		s.Notes = append(s.Notes, "Its "+p.cert.path+" is the current one")
	}
	if p != nil && p.err == nil && p.whole && p.key.readers && !p.sent {
		s.Warnings = append(s.Warnings, p.key.path+" there can be read by others than its owner, and whoever has read it can connect "+
			"to the API as an operator. Take their rights away. If one of them must not have it, make a new CA")
	}
}

func (r *Runner) reportCopies(cs *caCopies) *CACopies {
	res := &CACopies{}
	for _, ca := range cs.trusted {
		res.CAs = append(res.CAs, describeCA(ca))
	}
	if r.caSet != nil {
		res.Step = string(r.caSet.Step)
	}
	for _, c := range cs.list {
		res.Machines = append(res.Machines, r.stateOf(cs, c))
	}
	if r.reading != nil {
		res.Warnings = slices.Clone(r.Notes().Warnings)
	}
	return res
}
