// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// sshTimeout is the time limit of a dial and of an SSH handshake, with a
// node and with a bastion.
const sshTimeout = 15 * time.Second

// bastions are the sessions of a run with the bastions of the plan, one for
// each, which all nodes behind it share.
type bastions struct {
	mu     sync.Mutex
	logins map[string]*bastionLogin // by the name of the bastion
}

// bastionLogin is the first login to a bastion. It is tried once: a hundred
// nodes that try a wrong password each would lock its user out. A session
// that breaks later is opened again by the tunnel, which keeps a refusal too.
type bastionLogin struct {
	once   sync.Once
	tunnel *connector.SSHTunnel
	err    error
}

// login returns the entry of a bastion, and makes one at the first call.
func (b *bastions) login(name string) *bastionLogin {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.logins == nil {
		b.logins = map[string]*bastionLogin{}
	}

	l := b.logins[name]
	if l == nil {
		l = &bastionLogin{}
		b.logins[name] = l
	}

	return l
}

// close ends the sessions. The connections of the nodes are closed before:
// they go through them.
func (b *bastions) close() {
	b.mu.Lock()
	logins := b.logins
	b.logins = nil
	b.mu.Unlock()

	for _, l := range logins {
		// Waits for a login in progress, and keeps a late one from starting.
		l.once.Do(func() { l.err = net.ErrClosed })

		if l.tunnel != nil {
			_ = l.tunnel.Close()
		}
	}
}

// bastionError is a login to a bastion that failed. All nodes behind the
// bastion get the same one, which collect reports once.
type bastionError struct{ err error }

func (e *bastionError) Error() string { return e.err.Error() }
func (e *bastionError) Unwrap() error { return e.err }

// atBastion names a bastion in an error.
func atBastion(b *config.BastionConfig, err error) error {
	return fmt.Errorf("bastion %s (%s): %w", b.Name, net.JoinHostPort(b.Host, strconv.Itoa(b.SSHPort)), err)
}

// bastionTunnel returns the tunnel through a bastion with an open session,
// or why the login failed, which it tries once in a run. A login that is known
// not to work is not tried.
func (r *Runner) bastionTunnel(b *config.BastionConfig) (*connector.SSHTunnel, error) {
	l := r.bastions.login(b.Name)
	l.once.Do(func() {
		if l.err = r.faults.bastions[b.Name]; l.err != nil {
			return
		}

		if l.tunnel, l.err = r.openBastion(b); l.err != nil {
			l.err = &bastionError{l.err}
		}
	})

	if l.err != nil {
		return nil, l.err
	}

	return l.tunnel, nil
}

// openBastion logs in to a bastion. Its secrets, paths and host key are
// treated as those of a node (createConnector).
func (r *Runner) openBastion(b *config.BastionConfig) (*connector.SSHTunnel, error) {
	password, passphrase, privateKey := b.SSHPassword, b.SSHKeyPassphrase, b.SSHPrivateKey
	if err := r.resolveSecrets(&password, &passphrase, &privateKey); err != nil {
		return nil, atBastion(b, err)
	}

	check, err := r.hostKeys(b.HostKeyChecking, b.KnownHostsFile, false).Callback()
	if err != nil {
		return nil, atBastion(b, err)
	}

	r.printf("    -> [bastion %s] Connecting (%s)...\n", b.Name, net.JoinHostPort(b.Host, strconv.Itoa(b.SSHPort)))

	timeout := sshTimeout
	if r.reading != nil {
		timeout = min(timeout, r.reading.limit)
	}

	// The tunnel names the bastion in its errors.
	tunnel, err := connector.NewSSHTunnel(connector.TunnelOptions{
		Name:            b.Name,
		Host:            b.Host,
		Port:            b.SSHPort,
		User:            b.SSHUser,
		KeyPath:         r.localFile(b.SSHKeyPath),
		PrivateKeyData:  []byte(privateKey),
		KeyPassphrase:   passphrase,
		Agent:           b.SSHAgent,
		CertificatePath: r.localFile(b.SSHCertificatePath),
		Password:        password,
		HostKeyCallback: check,
		Timeout:         timeout,
		KeepRefusal:     true,
	})
	if err != nil {
		return nil, err
	}

	if err := tunnel.Open(r.abortCtx()); err != nil {
		_ = tunnel.Close()

		return nil, err
	}

	return tunnel, nil
}

// openBastions logs in to the bastions that the nodes of the run need,
// before anything is changed on a node. The nodes get the errors when they
// are connected. A server stops the apply then, but a client and a node that
// leaves are reported at its end, after the servers were changed: for them a
// warning says it now.
func (r *Runner) openBastions(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}

	type need struct {
		bastion *config.BastionConfig
		server  bool // a server is behind it
		nodes   int
		err     error
	}

	needed := map[string]*need{}

	for _, n := range r.nodesOfRun() {
		b, err := r.plan.BastionOf(&n.Connection)
		if err != nil || b == nil || n.Connection.ForwardPort != 0 {
			continue
		}

		if needed[b.Name] == nil {
			needed[b.Name] = &need{bastion: b}
		}

		needed[b.Name].nodes++
		needed[b.Name].server = needed[b.Name].server || n.role == config.RoleMaster
	}

	var wg sync.WaitGroup
	for _, n := range needed {
		wg.Go(func() { _, n.err = r.bastionTunnel(n.bastion) })
	}

	wg.Wait()

	if r.abortCtx().Err() != nil {
		return
	}

	for _, n := range needed {
		if n.err != nil && !n.server {
			r.printf("    [WARN] %v. No server needs this bastion, so the apply goes on. "+
				"It cannot reach the nodes behind it (%d) and fails at the end\n", n.err, n.nodes)
		}
	}
}

// throughBastion sets how a connection reaches its node when that is behind
// a bastion: through a tunnel, or to a port that the bastion forwards. The
// node keeps its address in opts, for the errors and for its host key.
func (r *Runner) throughBastion(c *config.ConnectionConfig, opts *connector.SSHOptions) error {
	b, err := r.plan.BastionOf(c)
	if err != nil || b == nil {
		return err
	}

	if c.ForwardPort == 0 {
		tunnel, err := r.bastionTunnel(b)
		if err != nil {
			return err
		}

		opts.Via = "the bastion " + b.Name
		opts.Dial = tunnel.DialContext

		if rd := r.reading; rd != nil && b.SSHAgent {
			// A session that broke needs a new login, which can wait for the agent. The tunnel
			// says so, if its time is over before that of the node.
			opts.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
				ctx, cancel := context.WithTimeout(ctx, rd.limit*9/10)
				defer cancel()

				return tunnel.DialContext(ctx, network, addr)
			}
		}

		return nil
	}

	addr := net.JoinHostPort(b.Host, strconv.Itoa(c.ForwardPort))
	opts.Via = fmt.Sprintf("the bastion %s (%s)", b.Name, addr)
	opts.Dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}

	return nil
}
