// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// nodesOfRun are the nodes that a run connects: those of the plan, and those that leave and
// are still there, which have no role in the plan. A check of the daemon connects the installed
// ones. A run with a limit connects the selected clients and all servers, as it asks the
// others about the cluster.
//
// Such a run can also need the address of a client that it leaves out (resolveLeftOutAddresses).
// It knows that only later, and goes on when it cannot read the node, so that one is not here.
func (r *Runner) nodesOfRun() []planNode {
	res := slices.DeleteFunc(planNodes(r.plan), func(n planNode) bool {
		if r.check != nil {
			return !r.isInstalled(n.NodeConfig)
		}

		return n.role != config.RoleMaster && !r.Selection.Has(n.NodeConfig)
	})

	if r.check == nil && r.Selection == nil {
		for _, d := range r.decom {
			if !d.Unreachable {
				res = append(res, planNode{NodeConfig: &d.NodeConfig})
			}
		}
	}

	return res
}

// loginFaults are the logins of a run that cannot work, each with the reason. A run that has
// them connects neither these nodes nor the nodes behind these bastions.
type loginFaults struct {
	nodes    map[*config.NodeConfig]error
	bastions map[string]error // each a *bastionError, by the name of the bastion
}

// newLogins looks at the logins of a run that goes on to connect the nodes, and prints the
// warnings. It leaves out a login with a key or a password alone: when that does not work, the
// connection says so at its node, and the run goes on with the others. A check of the daemon
// goes on with the others here too, for an apply and a plan the first fault is the error.
func (r *Runner) newLogins(ctx context.Context) error {
	var (
		warnings []string
		err      error
	)

	if r.check != nil {
		warnings = r.noteLogins(ctx)
	} else {
		warnings, err = r.checkLogins(ctx)
	}

	for _, w := range warnings {
		r.printf("    [WARN] %s\n", w)
	}

	return err
}

// noteLogins is checkLogins for a run that shows what it can: the fault of a login is the error
// of its nodes, as if they were not reached.
func (r *Runner) noteLogins(ctx context.Context) (warnings []string) {
	r.faults = loginFaults{nodes: map[*config.NodeConfig]error{}, bastions: map[string]error{}}

	return r.eachLogin(ctx, false, func(n *config.NodeConfig, b *config.BastionConfig, err error) bool {
		switch {
		case ctx.Err() != nil: // the end of the run is no fault of a login
			return false
		case b != nil:
			r.faults.bastions[b.Name] = &bastionError{atBastion(b, err)}
		default:
			r.faults.nodes[n] = err
		}

		return true
	})
}

// loginFault is why the login to a node, or to the bastion in front of it, cannot work, nil
// when nothing is known. A connection comes to the bastion first.
func (r *Runner) loginFault(n *config.NodeConfig) error {
	if b, err := r.plan.BastionOf(&n.Connection); err == nil && b != nil && n.Connection.ForwardPort == 0 {
		if err := r.faults.bastions[b.Name]; err != nil {
			return err
		}
	}

	return r.faults.nodes[n]
}

// checkLogins says why a login with the agent or a certificate, to a node of the run or to a
// bastion in front of it, cannot work: a file that is not there, a certificate that ended, an
// SSH agent without the key. It connects no machine, and asks only the agent. The error is the
// first fault.
func (r *Runner) checkLogins(ctx context.Context) (warnings []string, err error) {
	warnings = r.eachLogin(ctx, false, func(n *config.NodeConfig, b *config.BastionConfig, fault error) bool {
		err = atLogin(n, b, fault)

		return false
	})

	return warnings, err
}

// readyLogins is checkLogins for all logins, at the start of a daemon that checks the nodes for
// a long time. A fault that can go away meanwhile is a warning.
func (r *Runner) readyLogins(ctx context.Context) (warnings []string, err error) {
	var passing []string

	told := map[string]bool{}

	warnings = r.eachLogin(ctx, true, func(n *config.NodeConfig, b *config.BastionConfig, fault error) bool {
		if _, ok := errors.AsType[*connector.PassingError](fault); !ok {
			err = atLogin(n, b, fault)

			return false
		}

		if !told[fault.Error()] {
			told[fault.Error()] = true
			passing = append(passing, atLogin(n, b, fault).Error()+": until that changes, the check does not reach the nodes with this login")
		}

		return true
	})

	return append(passing, warnings...), err
}

// atLogin names the node or the bastion in the fault of its login.
func atLogin(n *config.NodeConfig, b *config.BastionConfig, fault error) error {
	if b != nil {
		return fmt.Errorf("bastion %s: %w", b.Name, fault)
	}

	return fmt.Errorf("node %s: %w", config.NodeKey(n), fault)
}

// eachLogin checks the logins to the nodes of the run and to the bastions in front of them.
// fault gets each one that cannot work, that of a bastion with the bastion, and says whether to
// go on. A login that many nodes have is checked once, and its fault is one of each of them. A
// warning has the name of the first node or bastion that it is true for, and comes once.
func (r *Runner) eachLogin(ctx context.Context, all bool, fault func(*config.NodeConfig, *config.BastionConfig, error) bool) (warnings []string) {
	limit := sshTimeout
	if r.reading != nil {
		limit = min(limit, r.reading.limit)
	}

	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	logins, seen, warned := connector.NewLoginCheck(ctx, time.Now()), map[string]error{}, map[string]bool{}
	// check resolves the secrets of l, and those of other.
	check := func(name string, l connector.Login, other ...string) error {
		if !all && !l.Agent && l.CertificatePath == "" {
			return nil
		}

		id := fmt.Sprintf("%q", []string{l.User, l.KeyPath, string(l.KeyData), l.KeyPassphrase, l.CertificatePath, fmt.Sprint(l.Agent, l.Forwards), l.Password, fmt.Sprint(other)})
		if err, ok := seen[id]; ok {
			return err
		}

		found, err := r.checkLogin(logins, l, other...)
		seen[id] = err

		for _, w := range found {
			if !warned[w] {
				warned[w] = true
				warnings = append(warnings, name+": "+w)
			}
		}

		return err
	}

	for _, of := range r.nodesOfRun() {
		n := of.NodeConfig
		c := &n.Connection
		if strings.EqualFold(c.Mode, "local") {
			continue
		}

		if err := check("node "+config.NodeKey(n), connector.Login{
			User: c.SSHUser, KeyPath: c.SSHKeyPath, KeyData: []byte(c.SSHPrivateKey), KeyPassphrase: c.SSHKeyPassphrase,
			CertificatePath: c.SSHCertificatePath, Agent: c.SSHAgent, Password: c.SSHPassword,
		}, c.BecomePassword); err != nil && !fault(n, nil, err) {
			return warnings
		}

		b, err := r.plan.BastionOf(c)
		if err != nil && !fault(n, nil, err) {
			return warnings
		}

		if b == nil || c.ForwardPort != 0 {
			continue
		}

		if err := check("bastion "+b.Name, connector.Login{
			User: b.SSHUser, KeyPath: b.SSHKeyPath, KeyData: []byte(b.SSHPrivateKey), KeyPassphrase: b.SSHKeyPassphrase,
			CertificatePath: b.SSHCertificatePath, Agent: b.SSHAgent, Password: b.SSHPassword, Forwards: true,
		}); err != nil && !fault(n, b, err) {
			return warnings
		}
	}

	return warnings
}

// checkLogin checks one login with its secrets resolved, and resolves those of other.
func (r *Runner) checkLogin(logins *connector.LoginCheck, l connector.Login, other ...string) (warnings []string, err error) {
	key := string(l.KeyData)

	values := []*string{&key, &l.KeyPassphrase, &l.Password}
	for i := range other {
		values = append(values, &other[i])
	}

	if err := r.resolveSecrets(values...); err != nil {
		return nil, err
	}

	l.KeyData = []byte(key)
	l.KeyPath, l.CertificatePath = r.localFile(l.KeyPath), r.localFile(l.CertificatePath)

	return logins.Login(l)
}
