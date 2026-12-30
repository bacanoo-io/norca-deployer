// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const (
	// nodeCheckAtOnce is how many nodes a check of the daemon talks to at the same
	// time: it is no reason to load a cluster.
	nodeCheckAtOnce = 5
	// nodeCheckLimit ends a check. Ten thousand nodes take a few hours, and ten
	// thousand that do not answer about eight.
	nodeCheckLimit = 24 * time.Hour
)

// NodeCheck is what a NodeChecker found.
type NodeCheck struct {
	// Nodes are the nodes of the plan that an apply installed.
	Nodes []NodePlan
	// Certificates are the ends of the certificates on this machine: cluster_ca,
	// node_ca, libvirt_ca, link_root, and local/<file> for those of a client.
	Certificates map[string]time.Time
	// CertificateFaults say why one that is there is not in Certificates.
	CertificateFaults []string
	Notes             Notes
	// Rotation says what the next apply does beside the differences, when a rotation of the cluster
	// CA does all its steps in one apply.
	Rotation string
	// Stopped: the check took too long, and the nodes that were left were not
	// compared.
	Stopped bool
	// ChangedFiles are the files that the plan names and that changed while the check ran, which
	// reads them once. An apply may have brought the change to some nodes meanwhile, so the check
	// tells nothing else then.
	ChangedFiles []string
}

// NodeChecker compares the installed nodes with the plan, again and again, as the
// command plan does. It changes nothing. The checks run one after the other.
type NodeChecker struct {
	plan  *config.DeploymentPlan
	vault *crypto.Vault
	limit time.Duration
	// addresses are those of the network cards that the checks read, by config.NodeKey.
	addresses map[string]string
	// connect is Runner.connect in a test.
	connect func(*config.NodeConfig) (connector.Connector, error)
}

// NewNodeChecker returns a checker of the nodes of a plan. vault is nil without a
// master key.
func NewNodeChecker(plan *config.DeploymentPlan, vault *crypto.Vault) *NodeChecker {
	return &NodeChecker{plan: plan, vault: vault, limit: nodeCheckLimit, addresses: map[string]string{}}
}

// nodeCheckRun is what the runner of a check has in addition.
type nodeCheckRun struct {
	// addresses are those of NodeChecker.
	addresses map[string]string
	// notRead is, by the datacenter, a node whose address no check has read, so that
	// nobody knows the firewall rules for it on the others.
	notRead map[string]string
}

// runner is that of one check: a runner reads once. It writes the addresses of the nodes into its
// plan, so it has nodes of its own, and the other readers of the plan never see it.
func (c *NodeChecker) runner() *Runner {
	plan := *c.plan
	plan.Inventory.Masters, plan.Inventory.Clients = slices.Clone(plan.Inventory.Masters), slices.Clone(plan.Inventory.Clients)
	r := NewRunner(&plan, c.vault)
	if c.connect != nil {
		r.connect = c.connect
	}
	r.ReadAtOnce = nodeCheckAtOnce
	r.check = &nodeCheckRun{addresses: c.addresses, notRead: map[string]string{}}
	return r
}

// Ready says what the checks lack on this machine: the master key, the key of an SSH
// login, a file of the state. It connects no node. The key of the CA is not needed, and
// nothing looks for it. The warnings are about SSH logins: one that cannot work now, and can
// later, as with a certificate that ended or an SSH agent that is away, is no error.
func (c *NodeChecker) Ready() (warnings []string, err error) {
	r := c.runner()
	defer r.closeReadOnly()
	err = r.openReadOnly(context.Background())
	if err == nil {
		err = r.loadLocal()
	}
	if err == nil {
		err = r.loadGossipKey()
	}
	if err == nil {
		warnings, err = r.readyLogins(context.Background())
	}
	for i, w := range warnings {
		warnings[i] = r.redactor().text(w)
	}
	return warnings, r.redactor().err(err)
}

// Check compares the installed nodes, over connections of its own that are closed when
// it returns. A node with an error is in its NodePlan. The error of Check is one of this
// machine, or the end of ctx. Neither has a secret.
func (c *NodeChecker) Check(ctx context.Context) (res NodeCheck, err error) {
	r := c.runner()
	defer func() {
		if p := recover(); p != nil {
			res, err = NodeCheck{}, r.redactor().err(faultError(p))
		}
	}()
	defer r.closeReadOnly()
	limited, cancel := context.WithTimeout(ctx, c.limit)
	defer cancel()

	masters, clients, err := r.readNodes(limited)
	switch {
	case ctx.Err() != nil:
		return NodeCheck{}, fmt.Errorf("interrupted: %w", ctx.Err())
	case err != nil:
		return NodeCheck{}, r.redactor().err(err)
	}
	maps.Copy(c.addresses, r.addrs.found)
	var installed []*target
	for _, t := range slices.Concat(masters, clients) {
		if !errors.Is(t.err, errNotInstalled) {
			installed = append(installed, t)
		}
	}
	res = NodeCheck{Nodes: r.nodePlans(installed), Notes: r.Notes(), Rotation: r.hurryText(), Stopped: limited.Err() != nil}
	res.Certificates, res.CertificateFaults = r.localCertificateEnds()
	if changed := r.store.ChangedUserFiles(); len(changed) > 0 {
		return NodeCheck{ChangedFiles: changed}, nil
	}
	return res, nil
}

// errNotInstalled is the error of a node of the plan that no apply installed: a check of
// the daemon does not connect it. It has no differences, as it has nothing yet.
var errNotInstalled = errors.New("no apply has installed it")

// installedOnly returns the nodes that a check of the daemon reads, and none that must
// answer: an apply would stop at a server that does not, and the check says that at the
// node. The bastions are not asked ahead, as nodes that are not read may need them.
func (r *Runner) installedOnly(all []*target) (toRead, mustAnswer []*target, err error) {
	for _, t := range all {
		if r.isInstalled(t.node) {
			toRead = append(toRead, t)
		} else {
			t.err = errNotInstalled
		}
	}
	if len(toRead) == 0 {
		return nil, nil, fmt.Errorf("no node of the plan is in the list of installed nodes (%s): run apply on this machine, "+
			"or copy the state of the machine that did (.norca-deployer and certs beside the plan)",
			r.store.Path("nodes-"+r.plan.Metadata.Region+".json"))
	}
	return toRead, nil, nil
}

func (r *Runner) isInstalled(n *config.NodeConfig) bool {
	e := r.installed.Nodes[config.NodeKey(n)]
	return e != nil && e.Installed()
}

// sourceNotRead names a node of which the firewall of t needs an address that no check
// of the daemon has read, "" when there is none.
func (r *Runner) sourceNotRead(t *target) string {
	if r.check == nil || t.isWindows() || !t.needsClient() {
		return ""
	}
	return r.check.notRead[r.plan.NodeDatacenter(t.node)]
}

// notingEnd reads the files of a node as its connection does, and notes the end of the
// certificate at certPath.
func (t *target) notingEnd(certPath string) func(string) ([]byte, error) {
	return func(path string) ([]byte, error) {
		data, err := t.conn.ReadFile(path)
		if err == nil && path == certPath {
			if cert, err := parseCertificatePEM(data); err == nil {
				t.certEnd = cert.NotAfter
			}
		}
		return data, err
	}
}

// localCertificateEnds reads the ends of the certificates on this machine. One that is not
// there has none, and one that nobody can read is in faults.
func (r *Runner) localCertificateEnds() (ends map[string]time.Time, faults []string) {
	ends = map[string]time.Time{}
	add := func(kind, path string) {
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		var cert *x509.Certificate
		if err == nil {
			if cert, err = parseCertificatePEM(data); err != nil {
				err = fmt.Errorf("%s: %w", path, err)
			}
		}
		if err != nil {
			faults = append(faults, r.redactor().text(err.Error()))
			return
		}
		ends[kind] = cert.NotAfter
	}
	for _, ca := range caFiles(r.plan) {
		add(ca.kind, ca.path)
	}
	for _, c := range r.localClientCerts() {
		add("local/"+filepath.Base(c.certPath), c.certPath)
	}
	return ends, faults
}
