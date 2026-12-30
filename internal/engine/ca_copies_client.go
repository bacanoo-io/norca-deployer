// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	"github.com/bacanoo-io/norca-pki"
)

// A client that somebody joined by hand and that is on the list of the plan. It gets the CAs, a
// certificate of its own as a client of the inventory has it, and a restart.

// joinedClient is such a client in a run.
type joinedClient struct {
	*target

	cert, key remoteFile
	id        pki.Identity
	// newCert: the certificate has to be another one.
	newCert bool
	// nodeID is the ID of the client in the cluster, "" when nobody could read it.
	nodeID string
}

// clientLost is the error of a client that has new files and does not run with them, or of one of
// which nobody knows. back are the commands that put the old files in their places again.
type clientLost struct {
	error
	back []string
}

func (e *clientLost) Unwrap() error { return e.error }

// lookAtClient compares what the agent of a client uses with what a client of the inventory has.
func (r *Runner) lookAtClient(cs *caCopies, c *caCopy) error {
	t := r.target(c.node, false)
	t.conn, t.facts = c.conn, c.facts
	var err error
	if t.drivers, err = platform.For(c.facts); err != nil {
		return err
	}
	there, err := service.NamedExists(c.conn, c.facts.Init, service.Name)
	if err != nil {
		return err
	}
	if !there {
		return fmt.Errorf("it has no service %s, so it is no client of the cluster (nothing was changed there)", service.Name)
	}
	if t.agent, err = r.findAgent(t, c.CACopyConfig); err == nil {
		err = t.agent.samePlaces(c.files(), c.CACopyConfig)
	}
	if err != nil {
		return fmt.Errorf("%w (nothing was changed there)", err)
	}
	if err := findProgram(t); err != nil {
		return err
	}
	cl := &joinedClient{target: t, nodeID: t.agent.nodeID(t)}
	c.client, c.path = cl, t.agent.ca
	if err := cs.lookAtFile(c); err != nil {
		return err
	}
	if cl.cert, err = c.files().look(t.agent.cert); err != nil {
		return err
	}
	if cl.key, err = c.files().look(t.agent.key); err != nil {
		return err
	}
	for _, f := range []remoteFile{c.file, cl.cert, cl.key} {
		if !f.there {
			return fmt.Errorf("%s is not there, so it is no client of the cluster (nothing was changed there)", f.path)
		}
	}
	if !cs.knows(&c.bundle) {
		return errors.New("its CA file has no CA of this cluster that the directory of the plan knows, so it can be a client of another " +
			"cluster (nothing was changed there). If it is one of this cluster, give it the CA file, a certificate and a restart by hand")
	}
	if cl.id, err = r.nodeIdentity(t); err != nil {
		return err
	}
	why, err := r.clientCertDue(cl)
	if err != nil {
		return err
	}
	if cl.newCert = why != ""; cl.newCert {
		c.lacks = append(c.lacks, "it needs a new certificate, as "+why)
	}
	switch {
	case c.file.open:
		c.lacks = append(c.lacks, "its agent did not come back yet after the last change")
	case len(c.lacks) == 0 && r.waitsForWord() && r.unproven(cl) == "" && !r.confirmed(cl.nodeID):
		// The files can be from a person, and nobody knows whether the agent has read them.
		c.lacks = append(c.lacks, "the rotation of the cluster CA waits until its agent has restarted with its files")
	}
	return connector.Answers(c.conn)
}

// unproven is why nobody can prove that a client has the files of a step, "" when send-ca can.
func (r *Runner) unproven(cl *joinedClient) string {
	switch {
	case cl.agent.unread != "":
		return "nobody knows whether its agent uses the files of the plan (" + cut(r.redactor().text(cl.agent.unread), maxText/2) + ")"
	case cl.nodeID == "":
		return "the ID of the client cannot be read"
	}
	return ""
}

// clientCertDue is certDue for a client. Without the key of the CA, a certificate that the nodes
// still trust is kept: the client has the cluster with it, and nobody can make another one.
func (r *Runner) clientCertDue(cl *joinedClient) (string, error) {
	why, err := r.certDue(cl.conn.ReadFile, cl.cert.path, cl.key.path, cl.id)
	noKey := r.ca.PrivateKey == nil
	if r.reading != nil {
		noKey = r.reading.noCAKey
	}
	if err != nil || why == "" || !noKey {
		return why, err
	}
	certPEM, err := cl.conn.ReadFile(cl.cert.path)
	if err != nil {
		return "", err
	}
	key, err := cl.conn.ReadFile(cl.key.path)
	if err != nil {
		return "", err
	}
	certs := pemCertificates(certPEM)
	if len(certs) > 0 && trustedBy(certs[0], pemCertificates(r.trustedCAs())) && time.Now().Before(certs[0].NotAfter) && isKeyOf(certPEM, key) {
		return "", nil
	}
	return why, nil
}

func trustedBy(cert *x509.Certificate, cas []*x509.Certificate) bool {
	for _, ca := range cas {
		if cert.CheckSignatureFrom(ca) == nil {
			return true
		}
	}
	return false
}

// waitsForWord says that a step of the rotation waits until somebody says which machines have it.
func (r *Runner) waitsForWord() bool {
	return r.caSet != nil && r.rotation.Step.needsMachines() && r.caJoined && !r.rotation.hurries()
}

// caSent is the note that pki send-ca saw a client run with the files of a step.
type caSent struct {
	Step caStep `json:"step"`
	// Name is that of the entry in the plan.
	Name string `json:"name"`
}

// has says whether the note is about a step. Who has the certificate of the next CA has both CAs.
func (n caSent) has(step caStep) bool { return n.Step == step || n.Step == caIssue && step == caTrust }

// confirmed says that the machine followed the step by the word of a person or of pki send-ca.
func (r *Runner) confirmed(id string) bool {
	p, step := r.caProgress, r.rotation.Step
	return p.Confirmed != nil && p.Confirmed.Step == step && p.Confirmed.Machines[id] != "" || p.Sent[id].has(step)
}

// wordNeeded says what a person has to do before the next step, because send-ca cannot note the
// client. It is there again in each run, as long as the step waits.
func (r *Runner) wordNeeded(c *caCopy) string {
	if c.client == nil || r.caSet == nil || !r.rotation.Step.needsMachines() || r.rotation.hurries() || r.confirmed(c.client.nodeID) {
		return ""
	}
	if why := r.unproven(c.client); why != "" {
		return fmt.Sprintf("The rotation waits for it at the step %q, as %s. When its agent runs with these files, run apply with "+
			"--ca-rotation-confirm %s", r.rotation.Step, why, r.rotation.Step)
	}
	return ""
}

// confirmClient notes that a client runs with the files of the step, so the next one does not wait
// for it. The note stands beside the word of a person, which is about all machines.
func (r *Runner) confirmClient(c *caCopy) error {
	if r.caSet == nil || !r.rotation.Step.needsMachines() || r.rotation.hurries() || r.unproven(c.client) != "" || r.confirmed(c.client.nodeID) {
		return nil
	}
	p := r.caProgress
	if p.Sent == nil {
		p.Sent = map[string]caSent{}
	}
	p.Sent[c.client.nodeID] = caSent{r.rotation.Step, c.Name}
	return r.caRotationFiles().writeRegion(r.plan.Metadata.Region, p)
}

// sendClient gives a client its files, restarts its agent and waits until it has the cluster again.
func (r *Runner) sendClient(cs *caCopies, c *caCopy) error {
	if err := r.openAgain(cs, c); err != nil || len(c.lacks) == 0 {
		return err
	}
	cl, files, open := c.client, c.files(), c.file.open
	var servers []string
	if !open {
		// Without these answers nobody could tell what the change did.
		cli := cl.cli(r, "")
		if err := cli.onlyClient(); err != nil {
			return fmt.Errorf("%w (nothing was changed there)", err)
		}
		leader, err := cli.leader()
		if err != nil {
			return fmt.Errorf("it has no connection to the servers now, so nobody could tell whether it has one afterwards "+
				"(nothing was changed there). Give it its files by hand: %w", err)
		}
		servers = []string{leader}
		if peers, err := cli.peers(); err == nil {
			servers = append(servers, peers...)
		}
	}
	var cert *pki.CertificateBundle
	var err error
	if cl.newCert {
		if cert, err = r.issueLeaf(cl.id, "the client "+c.Name); err != nil {
			return fmt.Errorf("%w%s", err, r.keyHint())
		}
	}
	if !c.bundle.fits() || cl.newCert {
		if err := r.noteSent(&cs.clusterCAs); err != nil {
			return err
		}
		files.clean(c.file.path, cl.cert.path, cl.key.path)
		// While a restart is open, the kept files are those that the agent ran with last.
		if !open {
			if err := files.keep(c.file.path, cl.cert.path, cl.key.path); err != nil {
				return err
			}
		}
		open = true
		if err := r.replaceFiles(c, cert); err != nil {
			return &clientLost{fmt.Errorf("it can have only a part of the new files: %w", err), c.wayBack()}
		}
	}
	if err := r.restartClient(cl, servers); err != nil {
		lost := &clientLost{error: fmt.Errorf("the agent did not come back: %w", err)}
		if open {
			lost.back = c.wayBack()
		}
		return lost
	}
	c.sent = true
	if open {
		c.kept = fmt.Sprintf("The old files are beside the new ones, with %s at the end of their names", keptSuffix)
	}
	if err := r.confirmClient(c); err != nil {
		return err
	}
	if open {
		if err := files.restarted(c.file); err != nil {
			return err
		}
	}
	c.lacks = nil
	return nil
}

func (r *Runner) replaceFiles(c *caCopy, cert *pki.CertificateBundle) error {
	files, mark := c.files(), c.file.mark()
	if !c.bundle.fits() {
		if err := files.replace(c.file, c.bundle.data, mark); err != nil {
			return err
		}
	}
	if cert == nil {
		return nil
	}
	if err := files.replace(c.client.key, cert.KeyPEM, mark); err != nil { // the key first, as for a node
		return err
	}
	return files.replace(c.client.cert, cert.CertPEM, mark)
}

// restartClient restarts the agent and waits for the proof that it runs with its new files: it
// loaded the configuration that names them, and one of the servers of before answers it. servers is
// empty when nobody could ask before.
func (r *Runner) restartClient(cl *joinedClient, servers []string) error {
	if err := cl.drivers.Service.Restart(cl.conn, cl.paths); err != nil {
		return err
	}
	if err := r.waitHealthy(cl.target, 0); err != nil {
		return err
	}
	cli := cl.cli(r, "")
	if err := r.waitFor("connected to the servers", func() (bool, string) {
		leader, err := cli.leader()
		switch {
		case err != nil:
			return false, err.Error()
		case len(servers) > 0 && !slices.Contains(servers, leader):
			return false, "the leader " + leader + " was no server of its cluster before"
		}
		return true, ""
	}); err != nil {
		return err
	}
	if cl.agent.unread != "" {
		return nil // it is not noted
	}
	running, err := service.RunningCommands(cl.conn, cl.isWindows())
	if err != nil {
		return err
	}
	if len(running) != 1 || !running[0].Equal(cl.agent.command) {
		return errors.New("the agent that runs now has another configuration than its service had before")
	}
	return nil
}

// wayBack are the commands that bring back the files that the agent ran with last.
func (c *caCopy) wayBack() []string {
	quote, cp, restart, log := connector.ShellQuote, "cp %s %s", "systemctl restart "+service.Name, "journalctl -u "+service.Name+" -n 50"
	switch c.facts.Init {
	case host.InitOpenRC:
		restart, log = "rc-service "+service.Name+" restart", "grep "+service.Name+" /var/log/messages"
	case host.InitWindows:
		quote, cp, restart, log = connector.PSQuote, "Copy-Item -Force -LiteralPath %s -Destination %s", "Restart-Service "+service.Name, ""
	}
	res := []string{"To go back to the files that it ran with, run these commands there as an administrator:"}
	for _, p := range []string{c.file.path, c.client.cert.path, c.client.key.path} {
		res = append(res, "  "+fmt.Sprintf(cp, quote(p+keptSuffix), quote(p)))
	}
	res = append(res, "  "+restart)
	if log != "" {
		res = append(res, "Why it does not run can be in its log: "+log)
	}
	return res
}
