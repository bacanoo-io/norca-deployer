// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// nodesOfRun are the nodes that a run connects: those of the plan, and those that leave and
// are still there. A check of the daemon connects the installed ones.
func (r *Runner) nodesOfRun() []*config.NodeConfig {
	var res []*config.NodeConfig

	for _, nodes := range [][]config.NodeConfig{r.plan.Inventory.Masters, r.plan.Inventory.Clients} {
		for i := range nodes {
			if r.check == nil || r.isInstalled(&nodes[i]) {
				res = append(res, &nodes[i])
			}
		}
	}

	if r.check == nil {
		for _, d := range r.decom {
			if !d.Unreachable {
				res = append(res, &d.NodeConfig)
			}
		}
	}

	return res
}

// newLogins is checkLogins for a run that goes on to connect the nodes. It leaves out a login
// with a key or a password alone: when that does not work, the connection says so at its node,
// and the run goes on with the others.
func (r *Runner) newLogins(ctx context.Context) error {
	warnings, err := r.checkLogins(ctx, false)
	for _, w := range warnings {
		r.printf("    [WARN] %s\n", w)
	}

	return err
}

// checkLogins says why a login to a node of the run, or to a bastion in front of it, cannot
// work: a file that is not there, a certificate that ended, an SSH agent without the key. It
// connects no machine, and asks only the agent. A login that many nodes have is checked once.
// Without all it checks only those with the agent or a certificate.
func (r *Runner) checkLogins(ctx context.Context, all bool) (warnings []string, err error) {
	limit := sshTimeout
	if r.reading != nil {
		limit = min(limit, r.reading.limit)
	}

	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	now, seen := time.Now(), map[string]bool{}
	// check resolves the secrets of l, and those of other.
	check := func(name string, l connector.Login, other ...string) error {
		id := fmt.Sprintf("%q", []string{l.User, l.KeyPath, string(l.KeyData), l.KeyPassphrase, l.CertificatePath, fmt.Sprint(l.Agent), l.Password, fmt.Sprint(other)})
		if seen[id] || !all && !l.Agent && l.CertificatePath == "" {
			return nil
		}

		seen[id] = true

		key := string(l.KeyData)

		values := []*string{&key, &l.KeyPassphrase, &l.Password}
		for i := range other {
			values = append(values, &other[i])
		}

		if err := r.resolveSecrets(values...); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}

		l.KeyData = []byte(key)
		l.KeyPath, l.CertificatePath = r.localFile(l.KeyPath), r.localFile(l.CertificatePath)

		found, err := l.Check(ctx, now)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}

		for _, w := range found {
			warnings = append(warnings, name+": "+w)
		}

		return nil
	}

	for _, n := range r.nodesOfRun() {
		c := &n.Connection
		if strings.EqualFold(c.Mode, "local") {
			continue
		}

		if err := check("node "+config.NodeKey(n), connector.Login{
			User: c.SSHUser, KeyPath: c.SSHKeyPath, KeyData: []byte(c.SSHPrivateKey), KeyPassphrase: c.SSHKeyPassphrase,
			CertificatePath: c.SSHCertificatePath, Agent: c.SSHAgent, Password: c.SSHPassword,
		}, c.BecomePassword); err != nil {
			return warnings, err
		}

		b, err := r.plan.BastionOf(c)
		if err != nil {
			return warnings, err
		}

		if b == nil || c.ForwardPort != 0 {
			continue
		}

		if err := check("bastion "+b.Name, connector.Login{
			User: b.SSHUser, KeyPath: b.SSHKeyPath, KeyData: []byte(b.SSHPrivateKey), KeyPassphrase: b.SSHKeyPassphrase,
			CertificatePath: b.SSHCertificatePath, Agent: b.SSHAgent, Password: b.SSHPassword,
		}); err != nil {
			return warnings, err
		}
	}

	return warnings, nil
}
