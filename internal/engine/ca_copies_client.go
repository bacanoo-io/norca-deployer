// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/hashicorp/hcl"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

// A client that somebody joined by hand and that is on the list of the plan. It gets the CAs, a
// certificate of its own as a client of the inventory has it, and a restart.

// joinedAgent is what the agent of such a client uses.
type joinedAgent struct {
	ca, cert, key string
	// dataDir and port are empty when nobody could find them.
	dataDir string
	port    int
	// plain: the HTTP API has no TLS.
	plain bool
}

func (a *joinedAgent) env(plan *config.DeploymentPlan) map[string]string {
	scheme := "https"
	if a.plain {
		scheme = "http"
	}
	return map[string]string{
		"NORCA_REGION": plan.Metadata.Region,
		"NORCA_ADDR":   fmt.Sprintf("%s://127.0.0.1:%d", scheme, cmp.Or(a.port, plan.Network.Ports.HTTP)),
		"NORCA_CACERT": a.ca, "NORCA_CLIENT_CERT": a.cert, "NORCA_CLIENT_KEY": a.key,
	}
}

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

var (
	errClientLost = errors.New("the agent did not come back")
	errPathsOfIt  = errors.New("set path, cert_path and key_path of the client in the plan")
)

// readAgent reads the settings of an agent. It understands only values that are written out, as
// the agent has no others.
func readAgent(data []byte) (a *joinedAgent, err error) {
	defer func() {
		if recover() != nil { // the decoder does that for some texts
			a, err = nil, errors.New("it is no configuration of an agent")
		}
	}()
	var conf struct {
		DataDir string `hcl:"data_dir"`
		Ports   []struct {
			HTTP int `hcl:"http"`
		} `hcl:"ports"`
		TLS []struct {
			HTTP bool   `hcl:"http"`
			CA   string `hcl:"ca_file"`
			Cert string `hcl:"cert_file"`
			Key  string `hcl:"key_file"`
		} `hcl:"tls"`
	}
	if hcl.Unmarshal(data, &conf) != nil {
		return nil, errors.New("it is no configuration of an agent") // the error could have a secret of the file
	}
	a = &joinedAgent{dataDir: conf.DataDir, plain: true}
	for _, p := range conf.Ports {
		a.port = cmp.Or(p.HTTP, a.port)
	}
	for _, t := range conf.TLS {
		a.ca, a.cert, a.key = cmp.Or(t.CA, a.ca), cmp.Or(t.Cert, a.cert), cmp.Or(t.Key, a.key)
		a.plain = a.plain && !t.HTTP
	}
	return a, nil
}

// findAgent finds the files of the agent: those of the plan, or else those that its configuration
// names, if that is one file.
func findAgent(t *target, c *config.CACopyConfig) (*joinedAgent, error) {
	agent, err := configuredAgent(t)
	if c.Path != "" {
		if err != nil {
			agent = &joinedAgent{}
		}
		agent.ca, agent.cert, agent.key = c.Path, c.CertPath, c.KeyPath
		return agent, nil
	}
	if err != nil {
		return nil, fmt.Errorf("its files cannot be found: %w: %w", err, errPathsOfIt)
	}
	whole := func(p string) bool { return strings.HasPrefix(p, "/") }
	if t.isWindows() {
		whole = func(p string) bool { return len(p) > 3 && p[1] == ':' }
	}
	if !whole(agent.ca) || !whole(agent.cert) || !whole(agent.key) {
		return nil, fmt.Errorf("its files cannot be found: the configuration does not have whole paths in tls.ca_file, cert_file and key_file: %w", errPathsOfIt)
	}
	return agent, nil
}

func configuredAgent(t *target) (*joinedAgent, error) {
	configs, err := t.drivers.Service.Configs(t.conn)
	switch {
	case err != nil:
		return nil, err
	case len(configs) != 1:
		return nil, fmt.Errorf("the service %s has %d times -config, and not once", service.Name, len(configs))
	}
	data, err := t.conn.ReadFile(configs[0])
	if err != nil {
		return nil, fmt.Errorf("%s cannot be read as one file: %w", configs[0], err)
	}
	agent, err := readAgent(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", configs[0], err)
	}
	return agent, nil
}

// findProgram finds the norca program, which the wait after the restart needs.
func findProgram(t *target) error {
	name := "norca"
	if t.isWindows() {
		name = "norca.exe"
	}
	there, err := t.conn.FileExists(joinPath(t.paths, t.paths.BinDir, name))
	if err != nil || there {
		return err
	}
	if !t.isWindows() {
		out, _ := connector.QueryStdout(t.conn, "command -v norca")
		if found := strings.TrimSpace(out); strings.HasPrefix(found, "/") && path.Base(found) == name && !strings.Contains(found, "\n") {
			paths := *t.paths
			paths.BinDir = path.Dir(found)
			t.paths = &paths
			return nil
		}
	}
	return fmt.Errorf("the program %s is not in %s, and without it nobody can tell whether the agent comes back (nothing was changed there)", name, t.paths.BinDir)
}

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
	if t.agent, err = findAgent(t, c.CACopyConfig); err != nil {
		return err
	}
	if err := findProgram(t); err != nil {
		return err
	}
	cl := &joinedClient{target: t}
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
	cl.nodeID = clientIDOf(t)
	switch {
	case c.file.open:
		c.lacks = append(c.lacks, "its agent did not come back yet after the last change")
	case len(c.lacks) == 0 && cl.nodeID != "" && r.waitsForWord() && !r.confirmed(cl.nodeID):
		// The files can be from a person, and nobody knows whether the agent has read them.
		c.lacks = append(c.lacks, "the rotation of the cluster CA waits until its agent has restarted with its files")
	}
	return connector.Answers(c.conn)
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

// clientIDOf reads the ID that the agent has in the cluster.
func clientIDOf(t *target) string {
	paths := *t.paths
	paths.DataDir = cmp.Or(t.agent.dataDir, paths.DataDir)
	out, err := connector.QueryStdout(t.conn, askIDs(&paths))
	if err != nil {
		return ""
	}
	for _, m := range toldIDRe.FindAllStringSubmatch(out, -1) {
		if strings.EqualFold(m[1], "client") {
			return strings.ToLower(m[2])
		}
	}
	return ""
}

// waitsForWord says that a step of the rotation waits until somebody says which machines have it.
func (r *Runner) waitsForWord() bool {
	return r.caSet != nil && r.rotation.Step.needsMachines() && r.caJoined && !r.rotation.hurries()
}

// confirmed says that the machine is one of those that followed the step by the word of a person or
// of pki send-ca.
func (r *Runner) confirmed(id string) bool {
	c := r.caProgress.Confirmed
	return c != nil && c.Step == r.rotation.Step && c.Machines[id] != ""
}

// confirmClient notes that a client runs with the files of the step, so the next one does not wait
// for it.
func (r *Runner) confirmClient(c *caCopy) error {
	cl := c.client
	if r.caSet == nil || !r.rotation.Step.needsMachines() || r.rotation.hurries() {
		return nil
	}
	step := r.rotation.Step
	if cl.nodeID == "" || !r.caJoined {
		why := "the ID of the client cannot be read"
		if !r.caJoined {
			why = "no apply of this region has begun the step yet"
		}
		r.printf("    [WARN] The rotation does not know that %s has the step %q: %s. When all such machines have it, run apply with "+
			"--ca-rotation-confirm %s\n", c, step, why, step)
		return nil
	}
	if r.confirmed(cl.nodeID) {
		return nil
	}
	p := r.caProgress
	if p.Confirmed == nil || p.Confirmed.Step != step {
		p.Confirmed = &caConfirmed{Step: step, Machines: map[string]string{}}
	}
	p.Confirmed.Machines[cl.nodeID] = c.Name
	return r.caRotationFiles().writeRegion(r.plan.Metadata.Region, p)
}

// sendClient gives a client its files, restarts its agent and waits until it is ready.
func (r *Runner) sendClient(cs *caCopies, c *caCopy) error {
	// The look has a limit for each answer. A restart takes the time that it needs, as in an apply.
	_ = c.conn.Close()
	c.conn = nil
	conn, facts, err := r.openLimited(c.node, 0)
	if err != nil {
		return err
	}
	c.conn, c.facts = conn, facts
	if err := r.lookAtCopy(cs, c); err != nil || len(c.lacks) == 0 {
		return err
	}
	cl, files, open := c.client, c.files(), c.file.open
	if !open {
		if _, _, err := cl.cli(r, "").api(reads, http.MethodGet, "/v1/agent/health?type=client", nil); err != nil {
			return fmt.Errorf("its agent does not answer, so nobody could tell whether it comes back (nothing was changed there). "+
				"Start it first: %w", err)
		}
	}
	changes := !c.bundle.fits() || cl.newCert
	var cert *pki.CertificateBundle
	if cl.newCert {
		if cert, err = r.issueLeaf(cl.id, "the client "+c.Name); err != nil {
			return fmt.Errorf("%w%s", err, r.keyHint())
		}
	}
	if changes {
		if err := r.noteSent(&cs.clusterCAs); err != nil {
			return err
		}
		// While a restart is open, the kept files are those that the agent ran with last.
		if !open {
			if err := files.keep(c.file.path, cl.cert.path, cl.key.path); err != nil {
				return err
			}
		}
		open = true
	}
	if open {
		c.kept = fmt.Sprintf("The old files are beside the new ones, with %s at the end of their names", keptSuffix)
	}
	if !c.bundle.fits() {
		if err := files.replace(c.file, c.bundle.data, c.file.mark()); err != nil {
			return err
		}
	}
	if cert != nil { // the key first, as for a node
		if err := files.replace(cl.key, cert.KeyPEM, c.file.mark()); err != nil {
			return err
		}
		if err := files.replace(cl.cert, cert.CertPEM, c.file.mark()); err != nil {
			return err
		}
	}
	err = cl.drivers.Service.Restart(cl.conn, cl.paths)
	if err == nil {
		err = r.waitHealthy(cl.target, 0)
	}
	if err != nil {
		back := ""
		if open {
			back = fmt.Sprintf(". To go back, copy %s, %s and %s over the files without %s and restart the service %s",
				c.file.path+keptSuffix, cl.cert.path+keptSuffix, cl.key.path+keptSuffix, keptSuffix, service.Name)
		}
		return fmt.Errorf("%w, and no other client was changed after it: %w%s", errClientLost, err, back)
	}
	c.sent = true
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
