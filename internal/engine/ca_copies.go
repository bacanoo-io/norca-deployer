// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"crypto/x509"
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
	// Detail says what it lacks, or what went wrong. Foreign names the certificates that the
	// deployer does not know.
	Detail, Foreign string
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
	// sent: this run changed something there. kept says where the old files are.
	sent bool
	kept string
	left bool
	err  error
}

func (c *caCopy) files() remoteFiles { return remoteFiles{c.conn, c.node.Platform == "windows"} }

// caCopies are the machines of a run with the CAs that they need.
type caCopies struct {
	clusterCAs

	list []*caCopy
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
// private key. to, if there is one, takes the place of the list in the plan.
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
	if err := r.serversHaveTheCA(); errors.Is(err, errNoServer) && r.reading.ctx.Err() == nil {
		r.printf("    [WARN] %v. This list is right only if this directory is not an old copy\n", err)
	} else if err != nil {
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
		return res, fmt.Errorf("%d of %d machines do not have the CA of the nodes: %s. Run the command again when that is repaired: "+
			"it leaves out who has the CA", len(missing), len(res.Machines), strings.Join(missing, ", "))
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

// serversHaveTheCA compares the CA of this directory with that of the servers. A directory that is
// an old copy would give the machines an old CA, and take the new one from them.
func (r *Runner) serversHaveTheCA() error {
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
	})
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
		})
	}
	wg.Wait()
}

func (r *Runner) lookAtCopy(cs *caCopies, c *caCopy) error {
	c.lacks = nil
	if c.Client {
		return r.lookAtClient(cs, c)
	}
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
	return connector.Answers(c.conn)
}

// lookAtFile compares the CA file of a machine with the CAs of the nodes.
func (cs *caCopies) lookAtFile(c *caCopy) (err error) {
	if c.file, err = c.files().look(c.path); err != nil {
		return err
	}
	var there []*x509.Certificate
	if c.file.there {
		data, err := c.conn.ReadFile(c.file.path)
		if err != nil {
			return err
		}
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
		case c.err != nil || len(c.lacks) == 0:
		case ctx.Err() != nil || lost && c.Client:
			c.left = true
		case c.Client:
			c.err = r.sendClient(cs, c)
			lost = errors.Is(c.err, errClientLost)
		default:
			c.err = r.sendFile(cs, c)
		}
		state := r.stateOf(cs, c)
		mark := "[OK]"
		if !state.Fine() {
			mark = "[WARN]"
		}
		r.printf("    %s %s\n", mark, state.String())
		if state.Foreign != "" {
			r.printf("         %s\n", state.Foreign)
		}
	}
}

// sendFile writes the CA file of a machine and restarts its service.
func (r *Runner) sendFile(cs *caCopies, c *caCopy) error {
	// The others before it can have taken minutes, and somebody may have changed the file.
	if err := r.lookAtCopy(cs, c); err != nil {
		return err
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
		mark := ""
		if c.Restart != "" {
			mark = c.file.mark()
		}
		if err := c.files().replace(c.file, c.bundle.data, mark); err != nil {
			return err
		}
		if c.file.there {
			c.kept = "The old file is " + c.file.path + keptSuffix
		}
		c.file.open = c.Restart != ""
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
	c.lacks, c.sent = nil, true
	return nil
}

// stateOf is a machine for the user.
func (r *Runner) stateOf(cs *caCopies, c *caCopy) CACopy {
	s := CACopy{Machine: c.String(), State: CACopyHas, Foreign: cs.foreignText(c.bundle.foreign)}
	switch {
	case c.err != nil:
		s.State, s.Detail = CACopyFailed, r.whyOf(c.err)
	case c.left:
		s.State = CACopyLeft
	case len(c.lacks) > 0:
		s.State, s.Detail = CACopyBehind, strings.Join(c.lacks, ", and ")
	case c.sent:
		s.State, s.Detail = CACopyNew, c.kept
	}
	return s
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
